package main

// Long-term alpha price archive.
//
// The warmer in price_history.go already fetches OHLCV candles for four
// ranges, but it keeps only the latest close points in memory. Every closed
// candle it fetches is also written here, so the price history grows for as
// long as the dashboard runs. Nothing older than the first fetch can be
// stored: the archive starts when the dashboard first saw a candle.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

/* price sources a stored row can name */
const (
	sourceGecko       = "geckoterminal"
	sourceBittensorAI = "bittensor.ai"
)

type priceCandle struct {
	T         int64   `json:"t"`
	Timeframe string  `json:"timeframe"`
	Source    string  `json:"source"`
	Open      float64 `json:"open"`
	High      float64 `json:"high"`
	Low       float64 `json:"low"`
	Close     float64 `json:"close"`
	Volume    float64 `json:"volume"`
	FetchedAt int64   `json:"fetchedAt"`
	/* trades in the interval when the source reports it, else null */
	Trades *int64 `json:"trades"`
	/* the source carried the previous price into an interval with no trade */
	Carried bool `json:"carried"`
	/* set on served rows: why this source was shown, and which other sources
	   also hold the same interval */
	Choice     string   `json:"choice,omitempty"`
	AlsoStored []string `json:"alsoStored,omitempty"`
	/* the RPC endpoint label when the source is an RPC endpoint */
	Endpoint string `json:"endpoint,omitempty"`
	/* cross-source checks (price_validation.go): a stale or outlier row is
	   kept and listed but never served; a disputed interval has no majority */
	Stale    bool `json:"stale,omitempty"`
	Outlier  bool `json:"outlier,omitempty"`
	Disputed bool `json:"disputed,omitempty"`
	/* on served rows: valid rows that agree with the served close (itself
	   included), out of the valid rows compared, and the excluded sources */
	Agreed   int      `json:"agreed,omitempty"`
	Compared int      `json:"compared,omitempty"`
	Excluded []string `json:"excluded,omitempty"`
}

/* archive timeframes and their candle length in seconds */
var candleSteps = map[string]int64{"5m": 300, "1h": 3600, "4h": 14400, "1d": 86400}

/* candleTimeframe names the candle size a fetch spec asks for */
func candleTimeframe(spec ohlcvSpec) (string, int64) {
	var unit int64
	var suffix string
	switch spec.timeframe {
	case "minute":
		unit, suffix = 60, "m"
	case "hour":
		unit, suffix = 3600, "h"
	case "day":
		unit, suffix = 86400, "d"
	default:
		return "", 0
	}
	return fmt.Sprintf("%d%s", spec.aggregate, suffix), unit * int64(spec.aggregate)
}

const priceCandlesDDL = `CREATE TABLE IF NOT EXISTS %s (
		timeframe TEXT NOT NULL,
		ts INTEGER NOT NULL,
		source TEXT NOT NULL DEFAULT 'geckoterminal',
		open REAL NOT NULL,
		high REAL NOT NULL,
		low REAL NOT NULL,
		close REAL NOT NULL,
		volume REAL NOT NULL,
		fetched_at INTEGER NOT NULL,
		trades INTEGER,
		carried INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (timeframe, ts, source)
	)`

/*
ensurePriceArchiveSchema creates the archive, or moves an archive from before

	sources were stored to the keyed-by-source layout. SQLite cannot change a
	primary key in place, so the table is rebuilt in one transaction. Every old
	row came from GeckoTerminal, the only writer at the time.
*/
func ensurePriceArchiveSchema(db *sql.DB) error {
	if _, err := db.Exec(fmt.Sprintf(priceCandlesDDL, "price_candles")); err != nil {
		return fmt.Errorf("price archive schema: %w", err)
	}
	has, err := tableHasColumn(db, "price_candles", "source")
	if err != nil {
		return fmt.Errorf("price archive schema: %w", err)
	}
	if !has {
		if err := migratePriceCandlesSource(db); err != nil {
			return fmt.Errorf("price archive migration: %w", err)
		}
	}
	if err := ensureCoverageSchema(db); err != nil {
		return err
	}
	return ensureSourceStateSchema(db)
}

func tableHasColumn(db *sql.DB, table, col string) (bool, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, err
		}
		if name == col {
			return true, nil
		}
	}
	return false, rows.Err()
}

func migratePriceCandlesSource(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		`DROP TABLE IF EXISTS price_candles_v2`,
		fmt.Sprintf(priceCandlesDDL, "price_candles_v2"),
		`INSERT INTO price_candles_v2 (timeframe, ts, source, open, high, low, close, volume, fetched_at)
			SELECT timeframe, ts, 'geckoterminal', open, high, low, close, volume, fetched_at FROM price_candles`,
		`DROP TABLE price_candles`,
		`ALTER TABLE price_candles_v2 RENAME TO price_candles`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

/*
storeCandles keeps every closed GeckoTerminal candle once. The newest candle of

	a fetch is usually still open and its close moves until the period ends, so
	it is left out: with INSERT OR IGNORE a partial value would never be corrected.
*/
func storeCandles(db *sql.DB, timeframe string, step int64, candles []priceCandle, now time.Time) (int, error) {
	return storeSourceCandles(db, sourceGecko, timeframe, step, candles, now)
}

/*
storeSourceCandles writes closed candles under one source name. A row of

	another source for the same interval is never touched, and a row this source
	already stored is kept as it is.
*/
func storeSourceCandles(db *sql.DB, source, timeframe string, step int64, candles []priceCandle, now time.Time) (int, error) {
	if db == nil || source == "" || timeframe == "" || step <= 0 || len(candles) == 0 {
		return 0, nil
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT OR IGNORE INTO price_candles
		(timeframe, ts, source, open, high, low, close, volume, fetched_at, trades, carried)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	added := 0
	for _, c := range candles {
		if c.T <= 0 || c.T+step > now.Unix() {
			continue
		}
		var trades any
		if c.Trades != nil {
			trades = *c.Trades
		}
		carried := 0
		if c.Carried {
			carried = 1
		}
		res, err := stmt.Exec(timeframe, c.T, source, c.Open, c.High, c.Low, c.Close, c.Volume, now.Unix(), trades, carried)
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			added++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if added > 0 {
		/* coverage is a summary of the stored rows, so a failed recount loses nothing */
		_ = refreshCoverage(db, source, timeframe)
	}
	return added, nil
}

/*
readCandles returns every stored row of one timeframe, oldest first, and

	for one interval the sources in name order
*/
func readCandles(db *sql.DB, timeframe string) ([]priceCandle, error) {
	out := []priceCandle{}
	if db == nil {
		return out, nil
	}
	rows, err := db.Query(`SELECT ts, source, open, high, low, close, volume, fetched_at, trades, carried
		FROM price_candles WHERE timeframe = ? ORDER BY ts ASC, source ASC`, timeframe)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		c := priceCandle{Timeframe: timeframe}
		var trades sql.NullInt64
		var carried int64
		if err := rows.Scan(&c.T, &c.Source, &c.Open, &c.High, &c.Low, &c.Close, &c.Volume, &c.FetchedAt, &trades, &carried); err != nil {
			return nil, err
		}
		if trades.Valid {
			n := trades.Int64
			c.Trades = &n
		}
		c.Carried = carried != 0
		out = append(out, c)
	}
	return out, rows.Err()
}

/* the reasons a served row names for its source */
const (
	choiceOnly     = "only source"
	choicePriority = "first in source order"
	choiceTraded   = "traded interval preferred over a carried one"
)

/*
sourcePriority is the order in which sources fill one interval:

	bittensor.ai first, Taostats second, and the GeckoTerminal live quote last.
*/
var sourcePriority = map[string]int{sourceBittensorAI: 0, sourceTaostats: 1, sourceGecko: 2}

/*
mergeSources picks one row per interval from rows sorted by time, with the

	staleness check off. A real closed row beats a carried one, an outlier is
	passed over, and otherwise the source order decides. Values are never
	averaged or mixed: the chosen row is served as stored, and the other
	sources are named in AlsoStored.
*/
func mergeSources(rows []priceCandle) []priceCandle {
	_, merged, _ := validateRows(rows, "", time.Time{})
	return merged
}

func sourceRank(c priceCandle) int {
	r, ok := sourcePriority[c.Source]
	if !ok {
		r = len(sourcePriority)
	}
	if c.Carried {
		r += 10
	}
	return r
}

type priceArchivePayload struct {
	Timeframe   string `json:"timeframe"`
	StepSeconds int64  `json:"stepSeconds"`
	/* "merged" (one row per interval) or "all" (every stored row) */
	View  string `json:"view"`
	Count int    `json:"count"`
	/* stored rows per source, before the merge */
	Sources map[string]int `json:"sources"`
	/* every source in priority order, with its state in this install */
	SourceStates []sourceState `json:"sourceStates"`
	/* what each source holds for this timeframe, in source order */
	Coverage []coverageRow `json:"coverage"`
	/* the expected interval starts (first and last) and the missing ones, with
	   the sources already asked for them */
	WindowFrom int64    `json:"windowFrom"`
	WindowTo   int64    `json:"windowTo"`
	Gaps       []gapRun `json:"gaps"`
	/* stale, outlier and disputed counts from the stored rows only */
	Validation validationSummary `json:"validation"`
	Candles    []priceCandle     `json:"candles"`
}

/*
handlePriceArchive serves the stored candles of one timeframe (daily by

	default), one row per interval with its source named. view=all serves every
	stored row instead, ordered by time and then source. An empty archive is
	count 0 and an empty list, never null.
*/
func handlePriceArchive(db *sql.DB) http.HandlerFunc {
	return handlePriceArchiveEnv(db, os.Getenv)
}

func handlePriceArchiveEnv(db *sql.DB, getenv func(string) string) http.HandlerFunc {
	return handlePriceArchiveFill(db, getenv, nil, time.Now)
}

/*
handlePriceArchiveFill also starts the gap filler in the background when the

	served timeframe has a gap. The page never waits for it, and the filler
	itself reads local coverage before it asks any source.
*/
func handlePriceArchiveFill(db *sql.DB, getenv func(string) string, filler *gapFiller, clock func() time.Time) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		tf := strings.TrimSpace(r.URL.Query().Get("timeframe"))
		if tf == "" {
			tf = "1d"
		}
		step, ok := candleSteps[tf]
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "timeframe must be 5m, 1h, 4h or 1d"})
			return
		}
		view := "merged"
		if r.URL.Query().Get("view") == "all" {
			view = "all"
		}
		rows, err := readCandles(db, tf)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "price archive read failed"})
			return
		}
		sources := map[string]int{}
		for _, c := range rows {
			sources[c.Source]++
		}
		now := clock()
		all, merged, check := validateRows(rows, tf, now)
		candles := all
		if view == "merged" {
			candles = merged
		}
		from, to, _ := coverageWindow(tf, now)
		gaps := []gapRun{}
		if db != nil {
			if g, err := findGaps(db, tf, now); err == nil && g != nil {
				gaps = g
			}
		}
		if len(gaps) > 0 {
			filler.kick(now, false)
		}
		_ = json.NewEncoder(w).Encode(priceArchivePayload{
			Timeframe: tf, StepSeconds: step, View: view, Count: len(candles), Sources: sources,
			SourceStates: priceSourceStates(db, getenv), Coverage: coverageWithChecks(readCoverage(db, tf), check),
			WindowFrom: from, WindowTo: to, Gaps: gaps, Validation: check, Candles: candles,
		})
	}
}
