package main

// First-class TAO/USD price tracking beside SN25 alpha.
//
// TAO/USD uses:
//   - Live TAO/USD observations (CoinGecko simple/price or fallback GeckoTerminal
//     quote_token_price_usd) kept in an in-memory live tail for Live Quotes /
//     short observation windows. Cached archive rows never make a current quote
//     fresh, and live WebSocket lookups continue refreshing while visible.
//   - Verified TAO/USD historical sources stored in tao_price_candles:
//       * CoinGecko /api/v3/coins/bittensor/ohlc (OHLC candle: 30m, 4h, 4d)
//       * CoinGecko /api/v3/coins/bittensor/market_chart (price sample)
//       * Coinbase Exchange /products/TAO-USD/candles (OHLC candle, keyless)
//       * Kraken /0/public/OHLC (OHLC candle, keyless)
//       * Taostats /v1/price/history?asset=TAO (price sample, when TAOSTATS_API_KEY is set)
//   - Metadata-only endpoints (Taostats /v1/coingecko/asset and /v1/coingecko/pair),
//     SN25 alpha endpoints (bittensor.ai, GeckoTerminal pool OHLCV), and chain-only
//     WebSocket RPCs are NEVER treated as TAO/USD history sources.
//
// Candidate selection is capability- and coverage-driven (no fixed provider
// priority list): cached rows form the coverage map and validation base first,
// missing closed slots rank eligible sources by coverage, interval fidelity
// (OHLC candle over price sample), finality, timestamp alignment, freshness,
// measured latency from real calls, and remaining published rate-limit headroom,
// with immediate zero-sleep failover on error, 429/403/Cloudflare 1010 or cooldown.
// Near-equal candidates rotate by persisted least-recently-used state, so one
// provider cannot be picked run after run. Failures feed the shared REST
// cooldown registry as well as the per-source state.
// Overlap validation runs strictly on cached rows (2 sources: 10% direct dispute
// threshold; 3+ sources: median outlier), and never averages or blends rows.

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

/* vars so tests can redirect to local fixture servers */
var (
	taoOHLCBaseURL        = "https://api.coingecko.com/api/v3/coins/bittensor/ohlc"
	taoMarketChartBaseURL = "https://api.coingecko.com/api/v3/coins/bittensor/market_chart"
	taoCoinbaseBaseURL    = "https://api.exchange.coinbase.com/products/TAO-USD/candles"
	taoKrakenBaseURL      = "https://api.kraken.com/0/public/OHLC"
	/* Kraken's published row cap per answer, plus the still-open row */
	taoKrakenMaxRows = 720
)

const (
	taoNoHistoryLabel = "no source returned TAO history for this range"

	taoKindOHLC        = "OHLC candle"
	taoKindPriceSample = "price sample"

	taoEndpointCoinGeckoOHLC        = "/api/v3/coins/bittensor/ohlc"
	taoEndpointCoinGeckoMarketChart = "/api/v3/coins/bittensor/market_chart"
	taoEndpointCoinGeckoSimplePrice = "/api/v3/simple/price"
	taoEndpointGeckoTerminalPool    = "/api/v2/networks/bittensor/pools/0-25"
	taoEndpointCoinbaseCandles      = "/products/TAO-USD/candles"
	taoEndpointKrakenOHLC           = "/0/public/OHLC"
	taoEndpointTaostatsPriceHistory = "/v1/price/history"

	/* Real published per-minute ceilings (never invent smaller caps). */
	taoCoinGeckoPerMinLimit = 30  /* CoinGecko Demo/Public published ceiling: 30 req/min */
	taoTaostatsPerMinLimit  = 5   /* Taostats Free tier published ceiling: 5 req/min */
	taoCoinbasePerMinLimit  = 600 /* Coinbase Exchange public REST: 10 req/s per IP */
	taoKrakenPerMinLimit    = 60  /* Kraken public REST: 1 req/s */

	/* Real published page sizes, used for pagination, never as a history cap. */
	taoCoinbaseMaxCandles = 300 /* Coinbase Exchange candles endpoint */

	/* Cross-source overlap threshold: 10% for two-source dispute and 3+ median outlier. */
	taoDisputeThreshold = 0.10

	taoFillMinInterval = 2 * time.Minute

	/* a keyed source block lifts after this long, so a temporary refusal recovers */
	taoBlockedCooldown = 6 * time.Hour

	/* a publication lag this close is not a reason to keep a source out of the
	   rotation; a source hours behind still ranks below */
	taoFreshnessBand = 30 * time.Minute

	/* a 5xx or transport failure parks the host briefly, so a dead endpoint is not hammered */
	taoTransientCooldown = 2 * time.Minute

	/* a runaway guard on the Taostats page loop, not a history cap: the published
	   per-minute budget stops the loop far sooner */
	taostatsMaxHistoryPages = 20

	/* CoinGecko Demo revises OHLC values for up to two days after a candle
	   closes. A row fetched inside that window is provisional: a later fetch
	   may replace its close. A row fetched after it is final and is kept. */
	coingeckoRevisionWindow = 48 * time.Hour
)

/* errTaoBudgetExhausted means the published per-minute budget was spent before a request */
var errTaoBudgetExhausted = errors.New("published per-minute budget spent")

/*
errTaoReserveFailed means the local request log could not record a request that

	was about to go out. It is a database failure, not the provider's quota, so a
	fill must report it as its own failure instead of as a spent budget.
*/
var errTaoReserveFailed = errors.New("tao request reservation failed")

/*
errTaoStoreFailed marks a local candle write that failed inside a fetch which
stores its own rows. It is not the provider's answer, so a fill reports it even
when other rows of the same fetch, or of its gap fill, were stored.
*/
var errTaoStoreFailed = errors.New("tao candle store failed")

var taoCandleSteps = map[string]int64{
	"30m": 1800,
	"4h":  14400,
	"4d":  345600,
}

var taoCoverageSlots = map[string]int{
	"30m": 48,  /* 24h of 30m intervals (1H and 24H ranges) */
	"4h":  180, /* 30d of 4h intervals (7D and 30D ranges) */
	"4d":  91,  /* ~365d of 4d intervals (ALL range) */
}

var taoWarmOrder = []string{"30m", "4h", "4d"}

func normalizeTaoTimeframe(raw string) (tf string, step int64, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		s = "30m"
	}
	switch strings.ToLower(s) {
	case "30m", "1h", "24h":
		return "30m", taoCandleSteps["30m"], true
	case "4h", "7d", "30d":
		return "4h", taoCandleSteps["4h"], true
	case "4d", "all":
		return "4d", taoCandleSteps["4d"], true
	default:
		return "", 0, false
	}
}

/*
isVerifiedTaoHistorySource returns true ONLY for endpoints verified to serve
real TAO/USD historical series. Metadata endpoints (/v1/coingecko/asset,
/v1/coingecko/pair), SN25 alpha endpoints (bittensor.ai, geckoterminal pool
OHLCV), and chain-only WebSocket RPC endpoints are explicitly rejected.
*/
func isVerifiedTaoHistorySource(source, endpoint string) bool {
	src := strings.ToLower(strings.TrimSpace(source))
	ep := strings.ToLower(strings.TrimSpace(endpoint))
	if strings.Contains(ep, "/coingecko/asset") || strings.Contains(ep, "/coingecko/pair") {
		return false
	}
	if src == sourceBittensorAI || src == sourceGecko || strings.HasPrefix(src, sourceBittensorRPC) || src == taostatsRPCLabel {
		return false
	}
	switch src {
	case sourceCoinGecko:
		return ep == taoEndpointCoinGeckoOHLC || ep == taoEndpointCoinGeckoMarketChart
	case sourceCoinbase:
		return strings.EqualFold(ep, taoEndpointCoinbaseCandles)
	case sourceKraken:
		return strings.EqualFold(ep, taoEndpointKrakenOHLC)
	case sourceTaostats:
		return ep == taoEndpointTaostatsPriceHistory
	default:
		return false
	}
}

func taoDefaultEndpoint(source, kind string) string {
	switch source {
	case sourceCoinGecko:
		if kind == taoKindPriceSample {
			return taoEndpointCoinGeckoMarketChart
		}
		return taoEndpointCoinGeckoOHLC
	case sourceCoinbase:
		return taoEndpointCoinbaseCandles
	case sourceKraken:
		return taoEndpointKrakenOHLC
	case sourceTaostats:
		return taoEndpointTaostatsPriceHistory
	default:
		return ""
	}
}

func taoDefaultKind(source, endpoint string) string {
	if endpoint == taoEndpointCoinGeckoOHLC || endpoint == taoEndpointCoinbaseCandles || endpoint == taoEndpointKrakenOHLC {
		return taoKindOHLC
	}
	if endpoint == taoEndpointCoinGeckoMarketChart || endpoint == taoEndpointTaostatsPriceHistory || source == sourceTaostats {
		return taoKindPriceSample
	}
	return taoKindOHLC
}

/* taoCandle is one stored row; FetchedNS is the sub-second part of its stamp */
type taoCandle struct {
	T          int64    `json:"t"`
	Timeframe  string   `json:"timeframe"`
	Source     string   `json:"source"`
	Endpoint   string   `json:"endpoint"`
	Kind       string   `json:"kind"`
	Open       float64  `json:"open"`
	High       float64  `json:"high"`
	Low        float64  `json:"low"`
	Close      float64  `json:"close"`
	Volume     *float64 `json:"volume"` /* CoinGecko OHLC & Taostats price history report no volume; always null */
	FetchedAt  int64    `json:"fetchedAt"`
	Carried    bool     `json:"carried,omitempty"`
	Outlier    bool     `json:"outlier,omitempty"`
	Disputed   bool     `json:"disputed,omitempty"`
	Agreed     int      `json:"agreed,omitempty"`
	Compared   int      `json:"compared,omitempty"`
	Choice     string   `json:"choice,omitempty"`
	AlsoStored []string `json:"alsoStored,omitempty"`
	Excluded   []string `json:"excluded,omitempty"`
	/* the candle width the source actually served, in seconds; 0 when a price
	   sample carries no interval or the row predates this column */
	Granularity int64 `json:"granularity,omitempty"`
	/* the sub-second part of the observation stamp: two requests that parse
	   the same slot can land in one second, and the later observation must
	   still order above the earlier one. Plumbing for the upsert, not part of
	   the served JSON. */
	FetchedNS int64 `json:"-"`
}

/*
ensureTaoRequestLog creates the TAO path's request log. The SN25 archive path

	reads it too, because the Taostats per-minute budget is shared between the
	two paths, so both schema entry points create it.
*/
func ensureTaoRequestLog(db *sql.DB) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS tao_source_requests (
			source TEXT NOT NULL,
			at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS tao_source_requests_at ON tao_source_requests (source, at)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("tao price schema: %w", err)
		}
	}
	return nil
}

func ensureTaoPriceSchema(db *sql.DB) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS tao_price_candles (
			timeframe TEXT NOT NULL,
			ts INTEGER NOT NULL,
			source TEXT NOT NULL DEFAULT 'coingecko',
			endpoint TEXT NOT NULL DEFAULT '',
			kind TEXT NOT NULL DEFAULT 'OHLC candle',
			open REAL NOT NULL,
			high REAL NOT NULL,
			low REAL NOT NULL,
			close REAL NOT NULL,
			fetched_at INTEGER NOT NULL,
			fetched_ns INTEGER NOT NULL DEFAULT 0,
			carried INTEGER NOT NULL DEFAULT 0,
			granularity INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (timeframe, ts, source)
		)`,
		`CREATE TABLE IF NOT EXISTS tao_source_state (
			source TEXT PRIMARY KEY,
			state TEXT NOT NULL,
			detail TEXT NOT NULL,
			until INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL,
			updated_ns INTEGER NOT NULL DEFAULT 0
		)`,
		/* persisted round-robin: the least recently used near-equal source is
		   picked first, so no provider is chosen run after run */
		`CREATE TABLE IF NOT EXISTS tao_source_rotation (
			source TEXT PRIMARY KEY,
			last_used INTEGER NOT NULL DEFAULT 0,
			uses INTEGER NOT NULL DEFAULT 0
		)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("tao price schema: %w", err)
		}
	}
	if err := ensureTaoRequestLog(db); err != nil {
		return err
	}
	/* Migrate a tao_source_state table from an earlier build: the sub-second
	   part of a stamp orders two writes made in the same second. */
	if has, err := tableHasColumn(db, "tao_source_state", "updated_ns"); err != nil {
		return fmt.Errorf("tao price schema inspect updated_ns: %w", err)
	} else if !has {
		if _, err := db.Exec(`ALTER TABLE tao_source_state ADD COLUMN updated_ns INTEGER NOT NULL DEFAULT 0`); err != nil {
			if aerr := taoColumnAfterAlterFailed(db, "tao_source_state", "updated_ns", err); aerr != nil {
				return aerr
			}
		}
	}
	/* Migrate pre-existing tao_price_candles tables in place. */
	for _, col := range []struct {
		name string
		ddl  string
	}{
		{"endpoint", `ALTER TABLE tao_price_candles ADD COLUMN endpoint TEXT NOT NULL DEFAULT ''`},
		{"kind", `ALTER TABLE tao_price_candles ADD COLUMN kind TEXT NOT NULL DEFAULT 'OHLC candle'`},
		{"carried", `ALTER TABLE tao_price_candles ADD COLUMN carried INTEGER NOT NULL DEFAULT 0`},
		{"granularity", `ALTER TABLE tao_price_candles ADD COLUMN granularity INTEGER NOT NULL DEFAULT 0`},
		{"fetched_ns", `ALTER TABLE tao_price_candles ADD COLUMN fetched_ns INTEGER NOT NULL DEFAULT 0`},
	} {
		has, err := tableHasColumn(db, "tao_price_candles", col.name)
		if err != nil {
			return fmt.Errorf("tao price schema inspect %s: %w", col.name, err)
		}
		if !has {
			if _, err := db.Exec(col.ddl); err != nil {
				if aerr := taoColumnAfterAlterFailed(db, "tao_price_candles", col.name, err); aerr != nil {
					return aerr
				}
			}
		}
	}
	return cleanupCoinGeckoOHLCSlots(db)
}

/*
taoColumnAfterAlterFailed decides whether a failed ALTER is harmless. run and

	serve share one database and can both see a missing column; after one adds
	it the other's ALTER fails with a duplicate column. The schema is read
	again and the error is dropped only when the column is really there now.
*/
func taoColumnAfterAlterFailed(db *sql.DB, table, name string, alterErr error) error {
	if has, err := tableHasColumn(db, table, name); err == nil && has {
		return nil
	}
	return fmt.Errorf("tao price schema migrate %s.%s: %w", table, name, alterErr)
}

/*
cleanupCoinGeckoOHLCSlots drops CoinGecko OHLC rows stored with the candle's
close time as its slot start, the layout earlier builds of this branch wrote.
The marker row keeps it one-time: rows stored by this build keep their place.
Nothing released ever wrote the old layout, so this touches dev databases only.

The marker is claimed by the first write of one transaction, before the rows
are read or deleted. run and serve can both find it missing; the loser waits on
the write lock and then sees the marker, instead of deleting rows the winner is
about to have written.
*/
func cleanupCoinGeckoOHLCSlots(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS tao_schema_migrations (
		name TEXT PRIMARY KEY,
		applied_at INTEGER NOT NULL
	)`); err != nil {
		return fmt.Errorf("tao price schema marker: %w", err)
	}
	const name = "coingecko_ohlc_interval_start"
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("tao price schema cleanup: %w", err)
	}
	defer tx.Rollback()
	/* INSERT OR IGNORE is the first statement, so the write lock is taken
	   before the marker is read: a concurrent process cannot check the marker,
	   decide it is missing and run its DELETE after this one commits */
	res, err := tx.Exec(`INSERT OR IGNORE INTO tao_schema_migrations (name, applied_at) VALUES (?, ?)`,
		name, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("tao price schema marker write: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("tao price schema marker write: %w", err)
	} else if n == 0 {
		/* another process applied the migration first */
		return tx.Commit()
	}
	if _, err := tx.Exec(`DELETE FROM tao_price_candles WHERE source = ? AND kind = ?`, sourceCoinGecko, taoKindOHLC); err != nil {
		return fmt.Errorf("tao price schema cleanup: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("tao price schema cleanup: %w", err)
	}
	return nil
}

/* the one-day offset CoinGecko's 4-day candles carry from the epoch grid */
const coingecko4dOffset = 86400

/*
coingeckoOHLCAligned tells whether a provider start fits this timeframe's grid.

	Only 4-day candles carry an offset; the shorter grids are the epoch grid.
*/
func coingeckoOHLCAligned(start int64, tf string, step int64) bool {
	if start%step == 0 {
		return true
	}
	return tf == "4d" && (start-coingecko4dOffset)%step == 0
}

/*
parseCoinGeckoTaoOHLC parses [[ts_ms, open, high, low, close], ...] into

	closed TAO/USD OHLC candles aligned to step. CoinGecko reports the close
	time of each candle, so the stored timestamp is closeTime - step, the
	interval start. A row not aligned to step is skipped, and a row whose
	interval has not closed yet (close time after now) is dropped; a row
	closing exactly at now is kept.

	CoinGecko's 4-day candles sit one day off the epoch grid, the same offset
	the archive groups by in validateTaoRows. A 4-day start on either grid is
	a real candle, and the provider's own start is stored rather than snapped
	to the epoch grid.
*/
func parseCoinGeckoTaoOHLC(raw []byte, tf string, step int64, now time.Time) ([]taoCandle, error) {
	var rows [][]float64
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("coingecko tao ohlc: %w", err)
	}
	out := make([]taoCandle, 0, len(rows))
	for _, r := range rows {
		if len(r) < 5 {
			continue
		}
		closeSec := int64(r[0]) / 1000
		start := closeSec - step
		o, h, l, c := r[1], r[2], r[3], r[4]
		if start <= 0 || !finite(o) || !finite(h) || !finite(l) || !finite(c) || o <= 0 || h <= 0 || l <= 0 || c <= 0 {
			continue
		}
		if !coingeckoOHLCAligned(start, tf, step) {
			continue /* not an interval start this timeframe can hold */
		}
		if closeSec > now.Unix() {
			continue /* interval still open: never store a partial candle */
		}
		out = append(out, taoCandle{
			T:           start,
			Timeframe:   tf,
			Source:      sourceCoinGecko,
			Endpoint:    taoEndpointCoinGeckoOHLC,
			Kind:        taoKindOHLC,
			Open:        o,
			High:        h,
			Low:         l,
			Close:       c,
			FetchedAt:   now.Unix(),
			Granularity: step,
		})
	}
	return out, nil
}

/*
parseCoinGeckoTaoMarketChart parses {"prices": [[ts_ms, price], ...]} into
closed bucketed price samples (never synthesized into OHLC wicks).
*/
func parseCoinGeckoTaoMarketChart(raw []byte, tf string, step int64, now time.Time) ([]taoCandle, error) {
	var body struct {
		Prices [][]float64 `json:"prices"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(raw), &body); err != nil {
		return nil, fmt.Errorf("coingecko tao market_chart: %w", err)
	}
	type sample struct {
		at int64
		px float64
	}
	bySlot := map[int64]sample{}
	for _, r := range body.Prices {
		if len(r) < 2 {
			continue
		}
		ts := int64(r[0]) / 1000
		px := r[1]
		if ts <= 0 || !finite(px) || px <= 0 {
			continue
		}
		slot := (ts / step) * step
		if slot+step > now.Unix() {
			continue /* open interval */
		}
		if prev, seen := bySlot[slot]; seen && prev.at >= ts {
			continue
		}
		bySlot[slot] = sample{at: ts, px: px}
	}
	slots := make([]int64, 0, len(bySlot))
	for s := range bySlot {
		slots = append(slots, s)
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i] < slots[j] })
	out := make([]taoCandle, 0, len(slots))
	for _, s := range slots {
		px := bySlot[s].px
		out = append(out, taoCandle{
			T:         s,
			Timeframe: tf,
			Source:    sourceCoinGecko,
			Endpoint:  taoEndpointCoinGeckoMarketChart,
			Kind:      taoKindPriceSample,
			Open:      px,
			High:      px,
			Low:       px,
			Close:     px,
			FetchedAt: now.Unix(),
		})
	}
	return out, nil
}

/*
stampTaoCandles gives every parsed candle the observation time of the request
that returned it. Two fills can parse the same slot, and the fill that started
first can reach the provider last: the stored order must follow the
observation, not the fill's start, or the older close wins the upsert.
*/
func stampTaoCandles(candles []taoCandle, obs time.Time) {
	for i := range candles {
		candles[i].FetchedAt = obs.Unix()
		candles[i].FetchedNS = int64(obs.Nanosecond())
	}
}

/*
parseTaostatsTaoHistory parses Taostats /v1/price/history?asset=TAO rows into

	closed bucketed price samples (labeled "price sample", never OHLC candles).
	A page that filled the published limit may be cut off mid-slot, and without
	pagination metadata there is no way to know, so its newest bucket is dropped.
*/
func parseTaostatsTaoHistory(raw []byte, tf string, step int64, now time.Time) ([]taoCandle, error) {
	var body struct {
		Data []taostatsPriceRow `json:"data"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(raw), &body); err != nil {
		return nil, fmt.Errorf("taostats tao price history: %w", err)
	}
	return taostatsPriceCandles(body.Data, tf, step, now, len(body.Data) < taostatsLimit), nil
}

/*
taostatsPriceCandles folds one answer's rows into closed buckets. complete says

	the rows reach the end of the requested window: only then is the newest bucket
	a finished slot. A cut-off answer drops it instead, because the sample stored
	for a bucket is never corrected and could be an early price of the interval.
*/
func taostatsPriceCandles(rows []taostatsPriceRow, tf string, step int64, now time.Time, complete bool) []taoCandle {
	type sample struct {
		at int64
		px float64
	}
	bySlot := map[int64]sample{}
	for _, r := range rows {
		t, err := parseTaostatsTime(r.CreatedAt)
		if err != nil || !r.Price.ok || !finite(r.Price.v) || r.Price.v <= 0 {
			continue
		}
		ts := t.Unix()
		slot := (ts / step) * step
		if slot+step > now.Unix() {
			continue
		}
		if prev, seen := bySlot[slot]; seen && prev.at >= ts {
			continue
		}
		bySlot[slot] = sample{at: ts, px: r.Price.v}
	}
	if !complete {
		var newest int64
		first := true
		for slot := range bySlot {
			if first || slot > newest {
				newest, first = slot, false
			}
		}
		if !first {
			delete(bySlot, newest)
		}
	}
	slots := make([]int64, 0, len(bySlot))
	for s := range bySlot {
		slots = append(slots, s)
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i] < slots[j] })
	out := make([]taoCandle, 0, len(slots))
	for _, s := range slots {
		px := bySlot[s].px
		out = append(out, taoCandle{
			T:         s,
			Timeframe: tf,
			Source:    sourceTaostats,
			Endpoint:  taoEndpointTaostatsPriceHistory,
			Kind:      taoKindPriceSample,
			Open:      px,
			High:      px,
			Low:       px,
			Close:     px,
			FetchedAt: now.Unix(),
		})
	}
	return out
}

func storeTaoCandles(db *sql.DB, tf string, step int64, candles []taoCandle, now time.Time) (int, error) {
	if db == nil || tf == "" || step <= 0 || len(candles) == 0 {
		return 0, nil
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	/* Never overwrite a closed OHLC candle or another source's row; allow
	   upgrading a same-source price sample or carried row to a closed OHLC candle.
	   CoinGecko can still revise a candle for two days after it closes, so a
	   CoinGecko close fetched inside that window is provisional: a later close
	   for the slot may replace it. A row fetched after the window is final and
	   is kept, and every other source's closed candles stay immutable. A
	   provisional row yields only to a newer observation: two fills can fetch
	   the same candle, and the fill that commits last may have started first,
	   so its older close must not replace the corrected one already stored. */
	stmt, err := tx.Prepare(`INSERT INTO tao_price_candles
		(timeframe, ts, source, endpoint, kind, open, high, low, close, fetched_at, fetched_ns, carried, granularity)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(timeframe, ts, source) DO UPDATE SET
			endpoint = excluded.endpoint,
			kind = excluded.kind,
			open = excluded.open,
			high = excluded.high,
			low = excluded.low,
			close = excluded.close,
			fetched_at = excluded.fetched_at,
			fetched_ns = excluded.fetched_ns,
			carried = excluded.carried,
			granularity = excluded.granularity
		WHERE (excluded.kind = 'OHLC candle' AND tao_price_candles.kind != 'OHLC candle')
		   OR (excluded.carried = 0 AND tao_price_candles.carried != 0)
		   OR (excluded.kind = 'OHLC candle' AND tao_price_candles.kind = 'OHLC candle'
		       AND tao_price_candles.source = ?
		       AND tao_price_candles.fetched_at < tao_price_candles.ts + ?
		       AND (excluded.fetched_at > tao_price_candles.fetched_at
		            OR (excluded.fetched_at = tao_price_candles.fetched_at
		                AND excluded.fetched_ns > tao_price_candles.fetched_ns)))`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	/* the candle's own width plus the provider's revision window: a row
	   fetched before its close time plus this many seconds is provisional */
	revisable := step + int64(coingeckoRevisionWindow/time.Second)
	/* the stamp is the candle's own observation: a fill that started earlier
	   but observed later must still order above the other one. A row stored
	   without its own stamp carries the store time. */
	added := 0
	for _, c := range candles {
		if c.T <= 0 || c.T+step > now.Unix() || !(c.Close > 0) || !finite(c.Close) {
			continue
		}
		src := strings.TrimSpace(c.Source)
		if src == "" {
			src = sourceCoinGecko
		}
		kind := strings.TrimSpace(c.Kind)
		if kind == "" {
			kind = taoDefaultKind(src, c.Endpoint)
		}
		ep := strings.TrimSpace(c.Endpoint)
		if ep == "" {
			ep = taoDefaultEndpoint(src, kind)
		}
		gran := c.Granularity
		if gran <= 0 && kind == taoKindOHLC {
			gran = step
		}
		carried := 0
		if c.Carried {
			carried = 1
		}
		o, h, l := c.Open, c.High, c.Low
		if !finite(o) || o <= 0 {
			o = c.Close
		}
		if !finite(h) || h <= 0 {
			h = c.Close
		}
		if !finite(l) || l <= 0 {
			l = c.Close
		}
		fetchedAt, fetchedNS := c.FetchedAt, c.FetchedNS
		if fetchedAt <= 0 {
			fetchedAt, fetchedNS = now.Unix(), int64(now.Nanosecond())
		}
		res, err := stmt.Exec(tf, c.T, src, ep, kind, o, h, l, c.Close, fetchedAt, fetchedNS, carried, gran, sourceCoinGecko, revisable)
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			added++
		}
	}
	return added, tx.Commit()
}

func readTaoCandles(db *sql.DB, tf string) ([]taoCandle, error) {
	out := []taoCandle{}
	if db == nil {
		return out, nil
	}
	rows, err := db.Query(`SELECT ts, source, endpoint, kind, open, high, low, close, fetched_at, carried, granularity
		FROM tao_price_candles WHERE timeframe = ? ORDER BY ts ASC, source ASC`, tf)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		c := taoCandle{Timeframe: tf}
		var carried int64
		if err := rows.Scan(&c.T, &c.Source, &c.Endpoint, &c.Kind, &c.Open, &c.High, &c.Low, &c.Close, &c.FetchedAt, &carried, &c.Granularity); err != nil {
			return nil, err
		}
		c.Carried = carried != 0
		if c.Kind == "" {
			c.Kind = taoDefaultKind(c.Source, c.Endpoint)
		}
		if c.Endpoint == "" {
			c.Endpoint = taoDefaultEndpoint(c.Source, c.Kind)
		}
		if c.Granularity <= 0 && c.Kind == taoKindOHLC {
			/* rows stored before the column existed were native-width candles */
			c.Granularity = taoCandleSteps[tf]
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

/* ---------- Cache-only overlap validation (no network calls) -------------- */

func taoTwoSourceDisputed(a, b float64) bool {
	mean := (a + b) / 2
	if mean <= 0 {
		return false
	}
	return math.Abs(a-b)/mean > taoDisputeThreshold
}

func taoSourceLatencyMs(source string) (int64, bool) {
	rec, ok := sourceTelemetry.get("rest:" + source)
	if !ok || !rec.HasLatency {
		return 0, false
	}
	return rec.LatencyMs, true
}

/*
taoRowBetter compares two cached candidate rows for the same interval using
row quality only (never a fixed provider priority list):
 1. True OHLC candle over price sample
 2. Non-carried/final row over carried row
 3. Newer FetchedAt (freshness)
 4. Lower measured call latency when both have real telemetry
 5. Deterministic tie-break by Source/Endpoint
*/
func taoRowBetter(a, b taoCandle) bool {
	aOHLC, bOHLC := a.Kind == taoKindOHLC, b.Kind == taoKindOHLC
	if aOHLC != bOHLC {
		return aOHLC
	}
	if a.Carried != b.Carried {
		return !a.Carried
	}
	if a.FetchedAt != b.FetchedAt {
		return a.FetchedAt > b.FetchedAt
	}
	aLat, aHas := taoSourceLatencyMs(a.Source)
	bLat, bHas := taoSourceLatencyMs(b.Source)
	if aHas && bHas && aLat != bLat {
		return aLat < bLat
	}
	if a.Source != b.Source {
		return a.Source < b.Source
	}
	return a.Endpoint < b.Endpoint
}

/*
taoSlotDisputed flags the outlier rows inside one interval and reports whether

	that interval has no majority. Only rows of the same interval may be passed
	here: a close from another interval is not evidence about this one.
*/
func taoSlotDisputed(rows []taoCandle, valid []int) bool {
	switch {
	case len(valid) == 2:
		return taoTwoSourceDisputed(rows[valid[0]].Close, rows[valid[1]].Close)
	case len(valid) >= 3:
		closes := make([]float64, len(valid))
		for k, i := range valid {
			closes[k] = rows[i].Close
		}
		med := median(closes)
		agree := 0
		for _, i := range valid {
			if closeDev(rows[i].Close, med) > taoDisputeThreshold {
				rows[i].Outlier = true
			} else {
				agree++
			}
		}
		if agree*2 <= len(valid) {
			for _, i := range valid {
				rows[i].Outlier = false
			}
			return true
		}
	}
	return false
}

/*
validateTaoSlot checks one display bucket. Agreement is only between rows that

	observe the same interval: a CoinGecko 4-day candle starts one day off the
	epoch grid, so it belongs to the same bucket as an epoch-grid candle while
	its close is a day later, and comparing the two would dispute two correct
	candles. The bucket's rows are therefore split by their own interval start,
	and inside one start one row per provider speaks: a provider can hold both
	an OHLC candle and a sample for the same interval, and counting both would
	turn two independent providers into a three-row vote that could label the
	other provider an outlier. Both rows stay in the raw view, the better one
	speaks for its provider, and the served row is the best row of any start.
*/
func validateTaoSlot(group []taoCandle) ([]taoCandle, int, bool) {
	rows := append([]taoCandle(nil), group...)
	starts := make([]int64, 0, 2)
	byStart := map[int64][]int{}
	for i := range rows {
		c := rows[i].Close
		if rows[i].Carried || !(c > 0) || !finite(c) {
			continue
		}
		if _, seen := byStart[rows[i].T]; !seen {
			starts = append(starts, rows[i].T)
		}
		byStart[rows[i].T] = append(byStart[rows[i].T], i)
	}
	sort.Slice(starts, func(i, j int) bool { return starts[i] < starts[j] })

	type agreement struct {
		/* one row per provider that speaks for it in this interval */
		valid []int
		/* the interval's sources disagree with no majority */
		disputed bool
	}
	groups := make(map[int64]agreement, len(starts))
	/* Choose ONE real stored row; never average or blend. */
	chosen := -1
	for _, start := range starts {
		perProvider := map[string]int{}
		for _, i := range byStart[start] {
			if j, ok := perProvider[rows[i].Source]; !ok || taoRowBetter(rows[i], rows[j]) {
				perProvider[rows[i].Source] = i
			}
		}
		valid := make([]int, 0, len(perProvider))
		for _, i := range perProvider {
			valid = append(valid, i)
		}
		sort.Slice(valid, func(i, j int) bool { return valid[i] < valid[j] })
		groups[start] = agreement{valid: valid, disputed: taoSlotDisputed(rows, valid)}
		for _, i := range valid {
			if !rows[i].Outlier && (chosen < 0 || taoRowBetter(rows[i], rows[chosen])) {
				chosen = i
			}
		}
	}
	if chosen < 0 {
		for i := range rows {
			if rows[i].Close > 0 && finite(rows[i].Close) && (chosen < 0 || taoRowBetter(rows[i], rows[chosen])) {
				chosen = i
			}
		}
	}
	for i := range rows {
		rows[i].Disputed = groups[rows[i].T].disputed
	}
	if chosen < 0 {
		return rows, -1, false
	}

	best := &rows[chosen]
	/* the served row reports the agreement of the interval it closes */
	own := groups[best.T]
	best.Compared = len(own.valid)
	if best.Carried || best.Outlier {
		best.Agreed = 0
	} else {
		best.Agreed = 1
		for _, i := range own.valid {
			if i == chosen || rows[i].Outlier {
				continue
			}
			if own.disputed {
				if !taoTwoSourceDisputed(rows[i].Close, best.Close) {
					best.Agreed++
				}
			} else {
				best.Agreed++
			}
		}
	}

	if len(rows) == 1 {
		best.Choice = choiceOnly
		return rows, chosen, true
	}

	hadOutlier, hadSample, hadCarried := false, false, false
	for i := range rows {
		if i == chosen {
			continue
		}
		label := rows[i].Source
		if rows[i].Endpoint != "" {
			label = rows[i].Source + " (" + rows[i].Endpoint + ")"
		}
		best.AlsoStored = append(best.AlsoStored, label)
		if rows[i].Outlier {
			hadOutlier = true
			best.Excluded = append(best.Excluded, rows[i].Source+" (outlier)")
		}
		if best.Kind == taoKindOHLC && rows[i].Kind != taoKindOHLC {
			hadSample = true
		}
		if !best.Carried && rows[i].Carried {
			hadCarried = true
		}
	}
	switch {
	case hadOutlier:
		best.Choice = "outlier source excluded"
	case hadSample:
		best.Choice = "OHLC candle preferred over price sample"
	case hadCarried:
		best.Choice = "closed row preferred over carried"
	default:
		best.Choice = "highest-ranked cached row"
	}
	return rows, chosen, true
}

/*
validateTaoRows validates overlapping cached TAO rows without making any API
calls. Two sources compare directly with a 10% dispute threshold; three or
more use median outlier. Values are never averaged or blended.

Rows are grouped by the archive bucket start for display, not by the raw stored
timestamp: CoinGecko reports 4-day intervals one day off the epoch grid, and a
source that folds 1-day rows into a 4-day candle starts on the grid. Both
belong in one bucket for the chart, but their closes are a day apart, so the
agreement check inside validateTaoSlot only compares rows of the same interval.
*/
func validateTaoRows(rows []taoCandle) (all []taoCandle, merged []taoCandle, sum validationSummary) {
	all = make([]taoCandle, 0, len(rows))
	merged = []taoCandle{}
	sum = validationSummary{
		OutlierLimitPct: int(math.Round(taoDisputeThreshold * 100)),
		Disputed:        []int64{},
		BySource:        map[string]sourceValidation{},
	}
	slotOf := func(c taoCandle) int64 {
		step := taoCandleSteps[c.Timeframe]
		if step <= 0 {
			return c.T
		}
		return (c.T / step) * step
	}
	for i := 0; i < len(rows); {
		slot := slotOf(rows[i])
		j := i
		for j < len(rows) && slotOf(rows[j]) == slot {
			j++
		}
		labelled, chosen, ok := validateTaoSlot(rows[i:j])
		disputed := false
		for _, c := range labelled {
			if c.Disputed {
				disputed = true
			}
			if c.Outlier {
				v := sum.BySource[c.Source]
				v.Outliers++
				sum.Outliers++
				sum.BySource[c.Source] = v
			}
			row := c
			row.AlsoStored, row.Excluded, row.Choice, row.Agreed, row.Compared = nil, nil, "", 0, 0
			all = append(all, row)
		}
		if len(labelled) > 0 && disputed {
			sum.Disputed = append(sum.Disputed, slot)
		}
		if ok {
			merged = append(merged, labelled[chosen])
		}
		i = j
	}
	return all, merged, sum
}

/* ---------- Coverage map & published rate-limit tracking ------------------ */

func taoExpectedWindow(tf string, now time.Time) (first, last int64, ok bool) {
	step, n := taoCandleSteps[tf], taoCoverageSlots[tf]
	if step <= 0 || n <= 0 {
		return 0, 0, false
	}
	last = (now.Unix()/step)*step - step
	first = last - int64(n-1)*step
	return first, last, true
}

/*
findTaoMissingSlots inspects cached rows as the coverage map and validation
base. Any already-closed historical slot satisfied by a verified (non-carried,
non-outlier) cached row is excluded from missing slots, avoiding unnecessary
REST calls. A CoinGecko close still inside its revision window counts too: the
minute budget must not refetch the same slots on every fill, and the next fetch
that covers the slot replaces the provisional close instead.
*/
func findTaoMissingSlots(db *sql.DB, tf string, now time.Time) ([]int64, error) {
	missing, _, err := taoCoverageScan(db, tf, now)
	return missing, err
}

/*
taoFinalFetchLead is how long before a slot leaves the provider's range the
final fetch is scheduled. The request has to start early enough that its own
range still covers the slot, and two warmer passes must be able to catch the
window, so the refresh stays one bounded attempt instead of a loop.
*/
const taoFinalFetchLead = 15 * time.Minute

/*
findTaoProvisionalSlots returns the slots whose served close is a CoinGecko
OHLC close the provider may still revise and that are about to leave the
provider's range. Such a slot is coverage, not a gap: its cached row keeps
being served, and the fill makes the one fetch that can still return the slot,
so the revision-aware upsert sees the final close instead of leaving a
provisional value in place forever.
*/
func findTaoProvisionalSlots(db *sql.DB, tf string, now time.Time) ([]int64, error) {
	_, provisional, err := taoCoverageScan(db, tf, now)
	return provisional, err
}

/*
taoCoverageScan reads the cached rows once and returns the expected window's
missing slots and the slots whose served close is a provisional CoinGecko
close that is due its final fetch.
*/
func taoCoverageScan(db *sql.DB, tf string, now time.Time) (missing, provisional []int64, err error) {
	first, last, ok := taoExpectedWindow(tf, now)
	if !ok {
		return nil, nil, fmt.Errorf("unknown tao timeframe %q", tf)
	}
	step := taoCandleSteps[tf]
	cached, err := readTaoCandles(db, tf)
	if err != nil {
		return nil, nil, err
	}
	_, merged, _ := validateTaoRows(cached)
	/* a row fetched before its close plus the revision window is provisional:
	   the provider may still correct it */
	revisable := step + int64(coingeckoRevisionWindow/time.Second)
	/* the last request that still covers the slot starts this long before the
	   slot leaves the provider's range: after that bound the provider returns
	   no row for it, so the refresh must not be attempted again */
	span := int64(taoCoverageSlots[tf]) * step
	dueFrom := span - int64(taoFinalFetchLead/time.Second)
	have := make(map[int64]bool, len(merged))
	for _, c := range merged {
		if c.Carried || c.Outlier || !(c.Close > 0) || !finite(c.Close) {
			continue
		}
		if c.T < first || c.T > last+step-1 {
			continue
		}
		slot := first + ((c.T-first)/step)*step
		have[slot] = true
		if c.Source == sourceCoinGecko && c.Kind == taoKindOHLC &&
			c.FetchedAt < slot+revisable &&
			c.FetchedAt < slot+dueFrom &&
			now.Unix() >= slot+dueFrom && now.Unix() < slot+span {
			provisional = append(provisional, slot)
		}
	}
	for ts := first; ts <= last; ts += step {
		if !have[ts] {
			missing = append(missing, ts)
		}
	}
	return missing, provisional, nil
}

/*
taoBudgetMu makes the TAO path's budget check and its request record one step.

	The warmer goroutine and the gap filler both call fillTaoTimeframe, so two
	fills can otherwise both see one request left and go over the published
	limit. It is released before the fetch, so a slow source never holds it.
*/
var taoBudgetMu sync.Mutex

/*
taoSourceRequestsSince counts this install's TAO requests to one source in the
window. A failed read is a local fault, so it is returned apart from the count:
treating it as a spent budget would report a provider quota stop that never
happened, and would skip the reservation-error path that names the database
fault.
*/
func taoSourceRequestsSince(db *sql.DB, source string, since time.Time) (int, error) {
	if db == nil {
		return 0, nil
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM tao_source_requests WHERE source = ? AND at > ?`,
		source, since.Unix()).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

/*
taoRequestsUsedSince counts every request this install made to a source in the

	window. Taostats is reached by the SN25 archive path and the TAO/USD history
	path, and each path keeps its own log, so the published per-minute budget is
	one shared counter: the sum of both logs. Other sources have one caller.
*/
func taoRequestsUsedSince(db *sql.DB, source string, since time.Time) (int, error) {
	if db == nil {
		return 0, nil
	}
	n, err := taoSourceRequestsSince(db, source, since)
	if err != nil {
		return 0, err
	}
	if source != sourceTaostats {
		return n, nil
	}
	m, err := sourceRequestsSinceErr(db, source, since)
	if err != nil {
		return 0, err
	}
	return n + m, nil
}

/*
recordTaoSourceRequest reserves one request in the shared log before it is sent,

	so a crash cannot hide one. The error comes from the reservation itself: a fill
	must not fetch when its request could not be logged. Pruning is best effort,
	because a failed delete does not undo a reservation that was written.
*/
func recordTaoSourceRequest(db *sql.DB, source string, at time.Time) error {
	if db == nil {
		return nil
	}
	if _, err := db.Exec(`INSERT INTO tao_source_requests (source, at) VALUES (?, ?)`, source, at.Unix()); err != nil {
		return err
	}
	_, _ = db.Exec(`DELETE FROM tao_source_requests WHERE source = ? AND at < ?`, source, at.Add(-2*time.Hour).Unix())
	return nil
}

/*
taoStateStampNS is the sub-second part of a state stamp, for ordering two
writes that land in the same second. A caller that carries only whole seconds
is placed at the start of its second, so a refusal stamped with the moment its
answer arrived still wins over a success whose fill saw that same second.
*/
func taoStateStampNS(s sourceState) int64 {
	if s.UpdatedNS != 0 || s.UpdatedAt == 0 {
		return s.UpdatedNS
	}
	return s.UpdatedAt * int64(time.Second)
}

func setTaoSourceState(db *sql.DB, s sourceState) {
	if db == nil {
		return
	}
	_, _ = db.Exec(`INSERT INTO tao_source_state (source, state, detail, until, updated_at, updated_ns) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(source) DO UPDATE SET state = excluded.state, detail = excluded.detail,
		until = excluded.until, updated_at = excluded.updated_at, updated_ns = excluded.updated_ns`,
		s.Source, s.State, s.Detail, s.Until, s.UpdatedAt, taoStateStampNS(s))
}

/*
setTaoSourceStateIfNotOlder records a state that may not replace a newer one.

	A success is stamped with the moment its request went out, and a refusal with
	the moment its answer arrived, so the stamps order requests: a success from a
	request that started before another fill's refusal must not clear the block
	that refusal wrote. The stamps are compared down to the nanosecond, because
	two requests overlap inside one second: on whole seconds alone the earlier
	success and the later refusal tie, and `>=` would let the success win. A
	success that is not older, such as a retry that started after the refusal,
	still replaces the stored state.
*/
func setTaoSourceStateIfNotOlder(db *sql.DB, s sourceState) {
	if db == nil {
		return
	}
	_, _ = db.Exec(`INSERT INTO tao_source_state (source, state, detail, until, updated_at, updated_ns) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(source) DO UPDATE SET state = excluded.state, detail = excluded.detail,
		until = excluded.until, updated_at = excluded.updated_at, updated_ns = excluded.updated_ns
		WHERE excluded.updated_at > tao_source_state.updated_at
			OR (excluded.updated_at = tao_source_state.updated_at
				AND excluded.updated_ns >= tao_source_state.updated_ns)`,
		s.Source, s.State, s.Detail, s.Until, s.UpdatedAt, taoStateStampNS(s))
}

/*
taoStateWriteObserved, when set by a test, runs just before a guarded state

	write executes its statement, so the test can commit a competing refusal
	while the write cannot run. It is nil outside tests.
*/
var taoStateWriteObserved func()

/*
setTaoSourceStateUnlessRefused records a state only while no live refusal for
the same key is stored, and the check is part of the write.

	A refusal says the provider will not answer this key for hours; a later
	non-blocking failure, or the shorter wait of a rate limit from another
	request still in flight, must not lift it and let ranking retry the refused
	key. Reading the row first and writing after would leave room for a refusal
	recorded between the two steps to be replaced, so the guarded upsert reads
	and writes as one statement: a refusal that lands first always stands. A
	refusal is stored with the fingerprint of the key it refused, appended to
	its detail; a row with no fingerprint refuses every key. An expired
	refusal, a refusal for another key, or no row at all leaves the write free.
*/
func setTaoSourceStateUnlessRefused(db *sql.DB, s sourceState, key string, now time.Time) bool {
	if db == nil {
		return false
	}
	/* a test that must land a competing refusal between the decision and the
	   statement observes the write here; nil outside tests */
	if taoStateWriteObserved != nil {
		taoStateWriteObserved()
	}
	marker := "[key " + keyFingerprint(key) + "]"
	res, err := db.Exec(`INSERT INTO tao_source_state (source, state, detail, until, updated_at, updated_ns) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(source) DO UPDATE SET state = excluded.state, detail = excluded.detail,
		until = excluded.until, updated_at = excluded.updated_at, updated_ns = excluded.updated_ns
		WHERE NOT (tao_source_state.state = ? AND tao_source_state.until > ?
			AND (instr(tao_source_state.detail, '[key ') = 0
				OR substr(tao_source_state.detail, -length(?)) = ?))`,
		s.Source, s.State, s.Detail, s.Until, s.UpdatedAt, taoStateStampNS(s),
		stateUnavailable, now.Unix(), marker, marker)
	if err != nil {
		return false
	}
	n, err := res.RowsAffected()
	return err == nil && n > 0
}

func getTaoSourceState(db *sql.DB, source string) (sourceState, bool) {
	if db == nil {
		return sourceState{}, false
	}
	s := sourceState{Source: source}
	err := db.QueryRow(`SELECT state, detail, until, updated_at, updated_ns FROM tao_source_state WHERE source = ?`, source).
		Scan(&s.State, &s.Detail, &s.Until, &s.UpdatedAt, &s.UpdatedNS)
	return s, err == nil
}

/*
clearTaoSourceStateIfVersion clears a stored block only while it is still the
one the caller read.

	Ranking can read a block and another fill can record a new refusal before the
	delete lands. Deleting by source alone would then drop that newer refusal, and
	the next fill would retry a key the provider just refused. The delete carries
	the version that was read, so a changed row survives; the caller re-reads it
	and ranks the provider with the state now stored.
*/
func clearTaoSourceStateIfVersion(db *sql.DB, st sourceState) bool {
	if db == nil {
		return false
	}
	res, err := db.Exec(`DELETE FROM tao_source_state WHERE source = ? AND updated_at = ? AND updated_ns = ?`,
		st.Source, st.UpdatedAt, st.UpdatedNS)
	if err != nil {
		return false
	}
	n, err := res.RowsAffected()
	return err == nil && n > 0
}

/* keyFingerprint is a short, non-reversible fingerprint of a source key */
func keyFingerprint(key string) string {
	k := strings.TrimSpace(key)
	if k == "" {
		return "nokey"
	}
	sum := sha256.Sum256([]byte(k))
	return hex.EncodeToString(sum[:6])
}

/* taoKeyFingerprintIn reads the fingerprint a blocked state was recorded with */
func taoKeyFingerprintIn(detail string) string {
	const pre, suf = "[key ", "]"
	i := strings.LastIndex(detail, pre)
	if i < 0 {
		return ""
	}
	rest := detail[i+len(pre):]
	if j := strings.Index(rest, suf); j >= 0 {
		return rest[:j]
	}
	return ""
}

/* stripKeyFingerprint keeps the stored marker out of the reasons the page shows */
func stripKeyFingerprint(detail string) string {
	const pre = "[key "
	i := strings.LastIndex(detail, pre)
	if i < 0 {
		return detail
	}
	return strings.TrimSpace(detail[:i])
}

/*
taoBlockCanClear tells whether a stored unavailable block should lift: no

	expiry was ever recorded (a row from an earlier build), the expiry has
	passed, or the configured key changed. COINGECKO_REFRESH=1 and
	TAOSTATS_REFRESH=1 bypass the block altogether in the caller.
*/
func taoBlockCanClear(st sourceState, s taoHistorySource, now time.Time) bool {
	if st.Until == 0 || now.Unix() >= st.Until {
		return true
	}
	stored := taoKeyFingerprintIn(st.Detail)
	if stored == "" {
		return false
	}
	return stored != keyFingerprint(s.Key)
}

/* ---------- Capability & coverage-ranked TAO history orchestrator --------- */

type taoSourceAttempt struct {
	Source    string `json:"source"`
	Endpoint  string `json:"endpoint"`
	Kind      string `json:"kind"`
	Outcome   string `json:"outcome"` /* "ok", "failed", "skipped" */
	Reason    string `json:"reason,omitempty"`
	LatencyMs *int64 `json:"latencyMs,omitempty"`
	At        int64  `json:"at,omitempty"`
	/* the candle width the source serves for this timeframe, in seconds */
	Granularity int64 `json:"granularity,omitempty"`
}

type taoHistorySource struct {
	ID               string
	Source           string
	Endpoint         string
	TelemetryID      string
	Kind             string
	Verified         bool
	TrueOHLC         bool
	ClosedFinal      bool
	TimestampAligned bool
	FreshnessLag     time.Duration
	MaxHistorySpan   time.Duration /* 0 = unbounded */
	/* MaxRows is the most source rows one answer holds, open candle included;
	   the coverable window is then the closed rows at the source's own width */
	MaxRows         int
	MaxSlotsPerCall int  /* 0 = unbounded; one HTTP page, never a history cap */
	Paginated       bool /* the fetch pages past MaxSlotsPerCall instead of stopping there */
	PerMinLimit     int  /* real published ceiling */
	NeedsKey        bool
	KeyEnv          string
	Key             string
	Refresh         bool
	Host            func() string
	SupportsTF      func(tf string) bool
	Fetch           func(client *http.Client, tf string, step int64, missing []int64, now time.Time, admit func() error) ([]taoCandle, time.Duration, error)
}

/* admitTaoRequest reserves one request, when the caller wired a reservation */
func admitTaoRequest(admit func() error) error {
	if admit == nil {
		return nil
	}
	return admit()
}

/*
coverableCount counts the missing starts this source can answer. A span or a row

	cap bounds the window from the past: rows older than that are not served by
	the endpoint, so they must not make the source look like better coverage than
	it is. A page that is not paginated bounds the count to one page.
*/
func (s taoHistorySource) coverableCount(tf string, step int64, missing []int64, now time.Time) int {
	if len(missing) == 0 {
		return 0
	}
	span := s.MaxHistorySpan
	if s.MaxRows > 1 {
		if gran := taoSourceGranularity(s.Source, tf); gran > 0 {
			/* the last row of such an answer is the open candle: it is not stored */
			span = time.Duration(s.MaxRows-1) * time.Duration(gran) * time.Second
		}
	}
	var cutoff int64
	if span > 0 {
		cutoff = now.Add(-span).Unix()
	}
	n := 0
	for _, ts := range missing {
		if span > 0 && ts+step <= cutoff {
			continue
		}
		n++
	}
	if s.MaxSlotsPerCall > 0 && !s.Paginated && n > s.MaxSlotsPerCall {
		return s.MaxSlotsPerCall
	}
	return n
}

type taoRankedCandidate struct {
	Source           taoHistorySource
	CoverageCount    int
	TrueOHLC         bool
	ClosedFinal      bool
	TimestampAligned bool
	FreshnessLag     time.Duration
	HasLatency       bool
	LatencyMs        int64
	BudgetRemaining  int
	BudgetHeadroom   float64
}

func taoCandidateBetter(a, b taoRankedCandidate) bool {
	if a.CoverageCount != b.CoverageCount {
		return a.CoverageCount > b.CoverageCount
	}
	if a.TrueOHLC != b.TrueOHLC {
		return a.TrueOHLC
	}
	if a.ClosedFinal != b.ClosedFinal {
		return a.ClosedFinal
	}
	if a.TimestampAligned != b.TimestampAligned {
		return a.TimestampAligned
	}
	if a.FreshnessLag != b.FreshnessLag {
		return a.FreshnessLag < b.FreshnessLag
	}
	if a.HasLatency && b.HasLatency && a.LatencyMs != b.LatencyMs {
		return a.LatencyMs < b.LatencyMs
	}
	if math.Abs(a.BudgetHeadroom-b.BudgetHeadroom) > 1e-6 {
		return a.BudgetHeadroom > b.BudgetHeadroom
	}
	return a.Source.ID < b.Source.ID
}

/* ---------- persisted round-robin for near-equal candidates --------------- */

/* taoRotation is one source's persisted use: a logical clock and a count */
type taoRotation struct {
	LastUsed int64
	Uses     int64
}

/*
loadTaoRotation reads the persisted round-robin state. A missing table or a
read error means no rotation history, which simply falls back to the ranked
order instead of stopping the fill.
*/
func loadTaoRotation(db *sql.DB) map[string]taoRotation {
	out := map[string]taoRotation{}
	if db == nil {
		return out
	}
	rows, err := db.Query(`SELECT source, last_used, uses FROM tao_source_rotation`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var r taoRotation
		if rows.Scan(&id, &r.LastUsed, &r.Uses) == nil {
			out[id] = r
		}
	}
	return out
}

/*
recordTaoRotation marks a source as used. last_used is a logical clock: each

	attempt is stamped strictly above this attempt's wall-clock second and above
	every last_used already stored, for every source, so the database keeps the
	global order of attempts even when two land in the same second. The least
	recently used source is therefore picked first on the next run.
*/
func recordTaoRotation(db *sql.DB, id string, at time.Time) {
	if db == nil || id == "" {
		return
	}
	_, _ = db.Exec(`INSERT INTO tao_source_rotation (source, last_used, uses)
		VALUES (?, max((SELECT coalesce(max(last_used), 0) FROM tao_source_rotation), ?) + 1, 1)
		ON CONFLICT(source) DO UPDATE SET
			last_used = excluded.last_used,
			uses = tao_source_rotation.uses + 1`, id, at.Unix())
}

/*
taoNearEqual tells whether two candidates are close enough that choosing
either is a fair call: same coverage, fidelity, finality and alignment,
freshness within half an hour, latency within a quarter, and budget headroom
within a quarter. Measured latency still separates a clearly slow source, and
a source hours behind on publication still ranks below.
*/
func taoNearEqual(a, b taoRankedCandidate) bool {
	if a.CoverageCount != b.CoverageCount || a.TrueOHLC != b.TrueOHLC ||
		a.ClosedFinal != b.ClosedFinal || a.TimestampAligned != b.TimestampAligned {
		return false
	}
	if d := a.FreshnessLag - b.FreshnessLag; d > taoFreshnessBand || d < -taoFreshnessBand {
		return false
	}
	if a.HasLatency && b.HasLatency {
		lo, hi := a.LatencyMs, b.LatencyMs
		if lo > hi {
			lo, hi = hi, lo
		}
		if lo > 0 && float64(hi) > float64(lo)*1.25 {
			return false
		}
	}
	if math.Abs(a.BudgetHeadroom-b.BudgetHeadroom) > 0.25 {
		return false
	}
	return true
}

/* taoRotationBefore orders a near-equal band by least recent use */
func taoRotationBefore(a, b taoRankedCandidate, rot map[string]taoRotation) bool {
	ra, rb := rot[a.Source.ID], rot[b.Source.ID]
	if ra.LastUsed != rb.LastUsed {
		return ra.LastUsed < rb.LastUsed
	}
	if ra.Uses != rb.Uses {
		return ra.Uses < rb.Uses
	}
	if a.HasLatency && b.HasLatency && a.LatencyMs != b.LatencyMs {
		return a.LatencyMs < b.LatencyMs
	}
	if math.Abs(a.BudgetHeadroom-b.BudgetHeadroom) > 1e-6 {
		return a.BudgetHeadroom > b.BudgetHeadroom
	}
	return a.Source.ID < b.Source.ID
}

/*
taoSourceSkipReason names why a source may not be asked now, or "" when it may.
Ranking and the provisional refresh share it, so a provider with a stored
refusal is not reached through a path that skipped the check. An explicit
refresh, a passed expiry or a changed key lifts the block, but only the row
that was read: another fill can record a new refusal between that read and the
delete, and that refusal must stand.
*/
func taoSourceSkipReason(db *sql.DB, s taoHistorySource, tf string, now time.Time) string {
	if !s.Verified {
		return "unverified TAO/USD history source"
	}
	if s.NeedsKey && strings.TrimSpace(s.Key) == "" {
		return "not configured (" + s.KeyEnv + " not set)"
	}
	if s.SupportsTF != nil && !s.SupportsTF(tf) {
		return "timeframe " + tf + " not supported"
	}
	st, hasSt := getTaoSourceState(db, s.Source)
	if hasSt && st.State == stateUnavailable && (s.Refresh || taoBlockCanClear(st, s, now)) {
		/* the changed state is re-read and used as stored, so a newer
		   refusal that survived the delete is not ranked as free */
		if clearTaoSourceStateIfVersion(db, st) {
			st, hasSt = sourceState{}, false
		} else {
			st, hasSt = getTaoSourceState(db, s.Source)
		}
	}
	var hostUntil time.Time
	if s.Host != nil {
		if until, blocked := restCooldowns.blocked(s.Host(), now); blocked {
			hostUntil = until
		}
	}
	switch {
	case hasSt && st.State == stateUnavailable:
		reason := "blocked (" + stripKeyFingerprint(st.Detail) + ")"
		if !hostUntil.IsZero() {
			reason += ", host in cooldown until " + hostUntil.UTC().Format(time.RFC3339)
		}
		return reason
	case (hasSt && st.Until > now.Unix()) || !hostUntil.IsZero():
		until := hostUntil
		if hasSt && st.Until > now.Unix() {
			if u := time.Unix(st.Until, 0).UTC(); u.After(until) {
				until = u
			}
		}
		return "in cooldown until " + until.UTC().Format(time.RFC3339)
	}
	return ""
}

/*
rankTaoCandidates filters verified, configured, healthy and non-cooling
candidates with remaining published budget headroom, and ranks them
dynamically by:
 1. Missing slots coverable
 2. Interval fidelity (true OHLC over price sample)
 3. Closed/final rows over carried/partial
 4. Timestamp alignment
 5. Freshness
 6. Measured latency from real calls
 7. Remaining budget headroom

Near-equal candidates are then ordered by persisted least-recently-used state,
so equal sources take turns instead of one provider being chosen every run.

The returned error is a local fault that stopped the ranking, never a provider
condition: a request log that cannot be read cannot prove the budget is free,
so the fill must report the fault instead of reading the run as clean.
*/
func rankTaoCandidates(db *sql.DB, sources []taoHistorySource, tf string, step int64, missing []int64, now time.Time) ([]taoRankedCandidate, []taoSourceAttempt, error) {
	var ranked []taoRankedCandidate
	var skipped []taoSourceAttempt
	var rankErr error

	for _, s := range sources {
		if why := taoSourceSkipReason(db, s, tf, now); why != "" {
			skipped = append(skipped, taoSourceAttempt{
				Source: s.Source, Endpoint: s.Endpoint, Kind: s.Kind,
				Granularity: taoAttemptGranularity(s, tf),
				Outcome:     "skipped", Reason: why, At: now.Unix(),
			})
			continue
		}
		cov := s.coverableCount(tf, step, missing, now)
		if cov <= 0 {
			skipped = append(skipped, taoSourceAttempt{
				Source: s.Source, Endpoint: s.Endpoint, Kind: s.Kind,
				Granularity: taoAttemptGranularity(s, tf),
				Outcome:     "skipped", Reason: "does not cover missing slots for " + tf, At: now.Unix(),
			})
			continue
		}
		limit := s.PerMinLimit
		/*
			the published per-minute window runs on the wall clock, not on the
			fill's start time. A fill that paginates for over a minute would
			otherwise stamp its later requests in the past, and the next fill
			would not see them at all.
		*/
		used, uerr := taoRequestsUsedSince(db, s.Source, time.Now().Add(-time.Minute))
		if uerr != nil {
			/* a failed read is not a spent budget: the source stays out of
			   this run and the database fault is reported on its own */
			if rankErr == nil {
				rankErr = fmt.Errorf("tao request log not readable: %w", uerr)
			}
			skipped = append(skipped, taoSourceAttempt{
				Source: s.Source, Endpoint: s.Endpoint, Kind: s.Kind,
				Granularity: taoAttemptGranularity(s, tf),
				Outcome:     "skipped", Reason: "request log not readable", At: now.Unix(),
			})
			continue
		}
		rem := limit - used
		headroom := 1.0
		if limit > 0 {
			if rem <= 0 {
				skipped = append(skipped, taoSourceAttempt{
					Source: s.Source, Endpoint: s.Endpoint, Kind: s.Kind,
					Granularity: taoAttemptGranularity(s, tf),
					Outcome:     "skipped", Reason: fmt.Sprintf("published rate limit reached (%d/min)", limit), At: now.Unix(),
				})
				continue
			}
			headroom = float64(rem) / float64(limit)
		}
		var latMs int64
		var hasLat bool
		if s.TelemetryID != "" {
			if rec, ok := sourceTelemetry.get(s.TelemetryID); ok && rec.HasLatency {
				latMs = rec.LatencyMs
				hasLat = true
			}
		}
		ranked = append(ranked, taoRankedCandidate{
			Source:           s,
			CoverageCount:    cov,
			TrueOHLC:         s.TrueOHLC,
			ClosedFinal:      s.ClosedFinal,
			TimestampAligned: s.TimestampAligned,
			FreshnessLag:     s.FreshnessLag,
			HasLatency:       hasLat,
			LatencyMs:        latMs,
			BudgetRemaining:  rem,
			BudgetHeadroom:   headroom,
		})
	}

	sort.SliceStable(ranked, func(i, j int) bool {
		return taoCandidateBetter(ranked[i], ranked[j])
	})
	/* take turns among candidates that are close enough to be interchangeable */
	if len(ranked) > 1 {
		n := 1
		for n < len(ranked) && taoNearEqual(ranked[n], ranked[0]) {
			n++
		}
		if n > 1 {
			rot := loadTaoRotation(db)
			band := ranked[:n]
			sort.SliceStable(band, func(i, j int) bool {
				return taoRotationBefore(band[i], band[j], rot)
			})
		}
	}
	return ranked, skipped, rankErr
}

func taoCoinGeckoDays(tf string, missing []int64, now time.Time) int {
	switch tf {
	case "30m":
		return 1
	case "4h":
		if len(missing) > 0 && now.Unix()-missing[0] <= 7*86400 {
			return 7
		}
		return 30
	case "4d":
		return 365
	default:
		return 1
	}
}

func taoCoinGeckoGet(client *http.Client, rawURL, apiKey, what string, now time.Time) ([]byte, time.Duration, error) {
	host := restHost(rawURL)
	if until, blocked := restCooldowns.blocked(host, now); blocked {
		return nil, 0, &restRateLimitedError{Host: host, Until: until}
	}
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	if strings.TrimSpace(apiKey) != "" {
		req.Header.Set("x-cg-demo-api-key", strings.TrimSpace(apiKey))
	}
	start := time.Now()
	resp, err := client.Do(req)
	dur := time.Since(start)
	/* the cooldown starts when the answer arrived: a 429 that took 40 seconds
	   to land must not spend 40 of its own Retry-After seconds on the wire */
	recv := time.Now()
	if err != nil {
		terr := fmt.Errorf("%s: transport failed", what)
		sourceTelemetry.record("rest:coingecko", sanitizeHost(rawURL), "api", dur, terr, now)
		return nil, dur, terr
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		sourceTelemetry.record("rest:coingecko", sanitizeHost(rawURL), "api", dur, err, now)
		return nil, dur, err
	}
	if resp.StatusCode != http.StatusOK || bodyHasErrorKey(raw) {
		if limited, cool := restRateLimit(resp.StatusCode, resp.Header, raw, recv); limited {
			until := recv.Add(cool)
			restCooldowns.set(host, until)
			rerr := &restRateLimitedError{Host: host, Until: until, Fresh: true}
			sourceTelemetry.record("rest:coingecko", sanitizeHost(rawURL), "api", dur, rerr, now)
			return nil, dur, rerr
		}
	}
	if resp.StatusCode != http.StatusOK {
		fe := &sourceFetchError{Source: sourceCoinGecko, Status: resp.StatusCode}
		switch {
		case resp.StatusCode == http.StatusForbidden && strings.Contains(string(raw), "1010"):
			fe.Blocked = true
			fe.Detail = fmt.Sprintf("%s: HTTP %d, Cloudflare 1010", what, resp.StatusCode)
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			fe.Blocked = true
			fe.Detail = fmt.Sprintf("%s: HTTP %d (access refused)", what, resp.StatusCode)
		default:
			fe.Detail = fmt.Sprintf("%s: HTTP %d", what, resp.StatusCode)
		}
		sourceTelemetry.record("rest:coingecko", sanitizeHost(rawURL), "api", dur, fe, now)
		return nil, dur, fe
	}
	sourceTelemetry.record("rest:coingecko", sanitizeHost(rawURL), "api", dur, nil, now)
	return raw, dur, nil
}

/*
taostatsPage is a paged Taostats read kept between fills. One bucket can span
more pages than the shared minute budget pays for, and a fill that restarted at
page 1 every time would never reach the end of the bucket, so it would never
store anything. The window is pinned with the page number so the pages keep
meaning the same rows. gen is the version of the saved place: a save only
applies while the version the fill started from is still the newest.
*/
type taostatsPage struct {
	from, to int64
	page     int
	rows     []taostatsPriceRow
	gen      uint64
}

/*
taostatsClaim is what one fill holds while it reads a window: the token that
owns the window's place, and the version of the place it started from. A save
applies only while both still match, so a fill that fetched fewer pages cannot
move the cursor back. A read that reaches the window's end invalidates the
token, so a slower fill cannot save a cursor after the window completed.
*/
type taostatsClaim struct {
	token uint64
	gen   uint64
}

/* the most windows of one timeframe whose saved place is kept */
const taostatsPageKeep = 3

/* the most window tokens of one timeframe kept, saved places included */
const taostatsTokenKeep = taostatsPageKeep * 2

/*
taostatsWindowTokenLocked returns the token that owns a window's place and
hands out a fresh one when the window has none: two fills that start the same
window share one token, so either reaching the window's end invalidates the
other's save. A window that ends without storing a place leaves only its token
behind, so the oldest token without a place goes first when the kept set is
full; that keeps the state bounded and never orphans a saved place.
*/
func taostatsWindowTokenLocked(tf string, from int64) uint64 {
	if taostatsPages.tokens == nil {
		taostatsPages.tokens = map[string]map[int64]uint64{}
	}
	if taostatsPages.tokens[tf] == nil {
		taostatsPages.tokens[tf] = map[int64]uint64{}
	}
	if tok, ok := taostatsPages.tokens[tf][from]; ok {
		return tok
	}
	taostatsPages.next++
	tok := taostatsPages.next
	taostatsPages.tokens[tf][from] = tok
	for len(taostatsPages.tokens[tf]) > taostatsTokenKeep {
		oldest, oldestTok, found := int64(0), uint64(0), false
		for w, t := range taostatsPages.tokens[tf] {
			if _, has := taostatsPages.byTF[tf][w]; has {
				continue
			}
			if !found || t < oldestTok {
				oldest, oldestTok, found = w, t, true
			}
		}
		if !found {
			break
		}
		delete(taostatsPages.tokens[tf], oldest)
	}
	return tok
}

/*
taostatsPages holds the saved place of each window of a timeframe, the token
that owns each window's place, and a counter that hands out tokens. The warmer
and the gap filler can read the same place before either writes it; without a
claim a fill that is behind could save an earlier page over a newer one, or
clear another fill's place, and the next fill would pay again for pages already
fetched.

The token and the place are kept per window: two fills reading different
windows of one timeframe each own their own place, so a fill that finishes
window B cannot clear the cursor window A is still filling. They are kept per
timeframe too, so a save of one timeframe must not invalidate another
timeframe's place. A token is never handed out twice: a fill that started
before a window completed or its place was replaced can neither save over the
place a later fill starts nor clear it.
*/
var taostatsPages = struct {
	mu     sync.Mutex
	tokens map[string]map[int64]uint64
	byTF   map[string]map[int64]*taostatsPage
	saved  uint64 /* the version of the last saved place */
	next   uint64 /* the last token handed out: never reused */
}{tokens: map[string]map[int64]uint64{}, byTF: map[string]map[int64]*taostatsPage{}}

/*
taostatsResume returns the page to ask and the rows already fetched for a
window that has a place; otherwise it starts at page 1. A saved place only
means the same rows under the bounds it was saved for, so it is resumed while
its window still covers the first missing slot: a fill that stored some of the
window's buckets starts where the saved read stopped instead of paying again
for the pages that produced them. The claim identifies the place this read
started from: a save or a clear only applies while it still matches, and it is
per window so one window's fills never touch another window's place.
*/
func taostatsResume(tf string, from, to int64) (int, []taostatsPriceRow, int64, int64, taostatsClaim) {
	taostatsPages.mu.Lock()
	defer taostatsPages.mu.Unlock()
	var best *taostatsPage
	for _, p := range taostatsPages.byTF[tf] {
		if from < p.from || from > p.to {
			continue
		}
		/* the most recently advanced place wins when more than one still
		   covers the slot */
		if best == nil || p.gen > best.gen {
			best = p
		}
	}
	if best != nil {
		claim := taostatsClaim{token: taostatsPages.tokens[tf][best.from], gen: best.gen}
		if claim.token == 0 {
			/* a place is always saved with its token; repair one written
			   before the token was kept */
			claim.token = taostatsWindowTokenLocked(tf, best.from)
		}
		return best.page, append([]taostatsPriceRow(nil), best.rows...), best.from, best.to, claim
	}
	return 1, nil, from, to, taostatsClaim{token: taostatsWindowTokenLocked(tf, from)}
}

/*
taostatsSavePage keeps the place this fill advanced from, while the window is
still owned by the same token and the place is still the version this fill
started from. It reports whether the save applied.
*/
func taostatsSavePage(tf string, claim taostatsClaim, p taostatsPage) bool {
	p.rows = append([]taostatsPriceRow(nil), p.rows...)
	taostatsPages.mu.Lock()
	defer taostatsPages.mu.Unlock()
	if claim.token == 0 || claim.token != taostatsPages.tokens[tf][p.from] {
		/* another fill replaced or cleared this window's place, or the
		   window completed: this page is behind, and this fill must not
		   move the cursor back */
		return false
	}
	var saved uint64
	if cur := taostatsPages.byTF[tf][p.from]; cur != nil {
		saved = cur.gen
	}
	if claim.gen != saved {
		/* another fill advanced this window's place after this one read it:
		   this fill fetched fewer pages and must not move the cursor back */
		return false
	}
	if taostatsPages.byTF == nil {
		taostatsPages.byTF = map[string]map[int64]*taostatsPage{}
	}
	if taostatsPages.byTF[tf] == nil {
		taostatsPages.byTF[tf] = map[int64]*taostatsPage{}
	}
	taostatsPages.saved++
	p.gen = taostatsPages.saved
	taostatsPages.byTF[tf][p.from] = &p
	/* a stalled window keeps its place, so the kept set must not grow with every
	   window ever tried: the oldest place goes first */
	for len(taostatsPages.byTF[tf]) > taostatsPageKeep {
		oldest, oldestGen := int64(0), uint64(0)
		first := true
		for w, q := range taostatsPages.byTF[tf] {
			if first || q.gen < oldestGen {
				oldest, oldestGen, first = w, q.gen, false
			}
		}
		delete(taostatsPages.byTF[tf], oldest)
		delete(taostatsPages.tokens[tf], oldest)
	}
	return true
}

/*
taostatsForgetPage clears every saved place of a timeframe regardless of who
owns it: a reset, used by tests and by a read that covers its window from the
first page.
*/
func taostatsForgetPage(tf string) {
	taostatsPages.mu.Lock()
	delete(taostatsPages.byTF, tf)
	delete(taostatsPages.tokens, tf)
	taostatsPages.mu.Unlock()
}

/*
taostatsForgetPageGen clears one window's place when the read that reached the
window's end still owns it. The token is the claim, not the saved version: a
read that completes the window finishes it for every fill that started it, so
the place and the token go together and a slower fill's save can no longer
apply.
*/
func taostatsForgetPageGen(tf string, from int64, claim taostatsClaim) {
	taostatsPages.mu.Lock()
	if claim.token != 0 && claim.token == taostatsPages.tokens[tf][from] {
		delete(taostatsPages.byTF[tf], from)
		delete(taostatsPages.tokens[tf], from)
	}
	taostatsPages.mu.Unlock()
}

/*
fetchTaostatsTaoWindow reads the missing TAO/USD price history window. A page

	that fills the published limit is continued with the provider's pagination
	metadata, so a bucket cut from the end of one page is stored only once the
	rows reach the end of the window; a short page still ends the read. Each page
	is admitted on its own; when the minute budget runs out or a later page fails,
	the buckets the fetched pages already completed are returned with the
	outcome, and the page and rows are kept so the next fill picks up there.
*/
func fetchTaostatsTaoWindow(client *http.Client, key, tf string, step int64, missing []int64, now time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
	if len(missing) == 0 {
		return nil, 0, nil
	}
	host := restHost(taostatsPriceURL)
	if until, blocked := restCooldowns.blocked(host, now); blocked {
		return nil, 0, &restRateLimitedError{Host: host, Until: until}
	}
	start := time.Now()
	from, to := missing[0], missing[len(missing)-1]+step-1
	page, rows, from, to, claim := taostatsResume(tf, from, to)
	complete := false
	for fetched := 0; fetched < taostatsMaxHistoryPages; fetched++ {
		q := url.Values{}
		q.Set("asset", "TAO")
		q.Set("timestamp_start", strconv.FormatInt(from, 10))
		q.Set("timestamp_end", strconv.FormatInt(to, 10))
		q.Set("order_dir", "asc")
		q.Set("limit", strconv.Itoa(taostatsLimit))
		q.Set("page", strconv.Itoa(page))
		raw, err := taostatsGet(client, key, taostatsPriceURL, q, "tao price history", admit, now)
		if err != nil {
			/* the pages already paid for are not lost: their complete buckets
			   are returned with the outcome, and the place is kept for the
			   next fill. A full page ended before this one can still hold a
			   bucket cut mid-slot, so the newest bucket stays out. */
			if len(rows) > 0 {
				taostatsSavePage(tf, claim, taostatsPage{from: from, to: to, page: page, rows: rows})
			}
			candles := taostatsPriceCandles(rows, tf, step, now, false)
			if errors.Is(err, errTaoBudgetExhausted) && len(rows) > 0 {
				/* budget spent: not the source's failure, and the buckets of
				   the fetched pages still count */
				return candles, time.Since(start), nil
			}
			return candles, time.Since(start), err
		}
		var body struct {
			Data       []taostatsPriceRow `json:"data"`
			Pagination *struct {
				NextPage *int `json:"next_page"`
			} `json:"pagination"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(raw), &body); err != nil {
			if len(rows) > 0 {
				/* keep the pages already paid for: the same page is asked
				   again by the next fill */
				taostatsSavePage(tf, claim, taostatsPage{from: from, to: to, page: page, rows: rows})
			}
			return taostatsPriceCandles(rows, tf, step, now, false), time.Since(start), fmt.Errorf("taostats tao price history: %w", err)
		}
		rows = append(rows, body.Data...)
		/* an advertised continuation is validated before the short-page rule:
		   a short page that still says another page follows is not the end of
		   the window, and a continuation that does not advance its cursor
		   cannot be read further, so this page may be cut mid-slot */
		var next *int
		if body.Pagination != nil {
			next = body.Pagination.NextPage
		}
		if next != nil && *next <= page {
			/* a page that repeats its own number cannot be read further, and
			   this page may be cut: treating it as terminal would store a
			   bucket cut at it as a closed price. Only the pages before it
			   are trusted: they are kept with the place, and the cut bucket
			   stays out so a later fill can retry it. */
			kept := rows[:len(rows)-len(body.Data)]
			taostatsSavePage(tf, claim, taostatsPage{from: from, to: to, page: page, rows: kept})
			return taostatsPriceCandles(kept, tf, step, now, false), time.Since(start),
				fmt.Errorf("taostats tao price history: page %d does not advance past next_page %d", page, *next)
		}
		if next == nil {
			if body.Pagination == nil && len(body.Data) >= taostatsLimit {
				/* a full page with no pagination metadata may be cut mid-slot:
				   only an explicit terminal page ends the read. The page was
				   full, so the next fill asks the page after it. */
				page++
				break
			}
			/* a short page, or an explicit terminal page, reaches the end of
			   the window */
			complete = true
			break
		}
		page = *next
	}
	if complete {
		/* this read reached the window end: only its own window's place is
		   cleared, not the place another window of this timeframe holds */
		taostatsForgetPageGen(tf, from, claim)
		return taostatsPriceCandles(rows, tf, step, now, true), time.Since(start), nil
	}
	/* stopped before the window end: keep the place and the rows. The newest
	   bucket is out of the archive until a later fill sees the end of it. */
	if len(rows) > 0 {
		taostatsSavePage(tf, claim, taostatsPage{from: from, to: to, page: page, rows: rows})
	}
	return taostatsPriceCandles(rows, tf, step, now, false), time.Since(start), nil
}

/*
defaultTaoHistorySources builds the verified TAO/USD history candidates from
this install's environment. Only verified TAO/USD history endpoints are
registered; metadata endpoints and SN25 alpha endpoints are never added.
*/
func defaultTaoHistorySources(getenv func(string) string) []taoHistorySource {
	if getenv == nil {
		getenv = os.Getenv
	}
	cgKey := strings.TrimSpace(getenv("COINGECKO_API_KEY"))
	tsKey := strings.TrimSpace(getenv("TAOSTATS_API_KEY"))
	cgRefresh := getenv("COINGECKO_REFRESH") == "1"
	tsRefresh := getenv("TAOSTATS_REFRESH") == "1"

	all := []taoHistorySource{
		{
			ID:               "coingecko:ohlc",
			Source:           sourceCoinGecko,
			Endpoint:         taoEndpointCoinGeckoOHLC,
			TelemetryID:      "rest:coingecko",
			Kind:             taoKindOHLC,
			Verified:         isVerifiedTaoHistorySource(sourceCoinGecko, taoEndpointCoinGeckoOHLC),
			TrueOHLC:         true,
			ClosedFinal:      true,
			TimestampAligned: true,
			FreshnessLag:     30 * time.Minute,
			MaxHistorySpan:   365 * 24 * time.Hour,
			MaxSlotsPerCall:  180,
			PerMinLimit:      taoCoinGeckoPerMinLimit,
			Key:              cgKey,
			Refresh:          cgRefresh,
			Host:             func() string { return restHost(taoOHLCBaseURL) },
			SupportsTF:       func(tf string) bool { _, ok := taoCandleSteps[tf]; return ok },
			Fetch: func(client *http.Client, tf string, step int64, missing []int64, now time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
				if err := admitTaoRequest(admit); err != nil {
					return nil, 0, err
				}
				days := taoCoinGeckoDays(tf, missing, now)
				rawURL := taoOHLCBaseURL + "?vs_currency=usd&days=" + strconv.Itoa(days)
				/* the observation is when this request goes out, not when the
				   fill started: a fill that failed over to CoinGecko later
				   observed later than one that reached it first */
				obs := time.Now()
				raw, dur, err := taoCoinGeckoGet(client, rawURL, cgKey, "coingecko tao ohlc", now)
				if err != nil {
					return nil, dur, err
				}
				candles, err := parseCoinGeckoTaoOHLC(raw, tf, step, now)
				if err != nil {
					sourceTelemetry.record("rest:coingecko", sanitizeHost(rawURL), "api", dur, err, now)
					return nil, dur, err
				}
				stampTaoCandles(candles, obs)
				return candles, dur, nil
			},
		},
		{
			ID:               "coingecko:market_chart",
			Source:           sourceCoinGecko,
			Endpoint:         taoEndpointCoinGeckoMarketChart,
			TelemetryID:      "rest:coingecko",
			Kind:             taoKindPriceSample,
			Verified:         isVerifiedTaoHistorySource(sourceCoinGecko, taoEndpointCoinGeckoMarketChart),
			TrueOHLC:         false,
			ClosedFinal:      true,
			TimestampAligned: false,
			FreshnessLag:     30 * time.Minute,
			MaxHistorySpan:   365 * 24 * time.Hour,
			MaxSlotsPerCall:  180,
			PerMinLimit:      taoCoinGeckoPerMinLimit,
			Key:              cgKey,
			Refresh:          cgRefresh,
			Host:             func() string { return restHost(taoMarketChartBaseURL) },
			SupportsTF:       func(tf string) bool { _, ok := taoCandleSteps[tf]; return ok },
			Fetch: func(client *http.Client, tf string, step int64, missing []int64, now time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
				if err := admitTaoRequest(admit); err != nil {
					return nil, 0, err
				}
				days := taoCoinGeckoDays(tf, missing, now)
				rawURL := taoMarketChartBaseURL + "?vs_currency=usd&days=" + strconv.Itoa(days)
				obs := time.Now()
				raw, dur, err := taoCoinGeckoGet(client, rawURL, cgKey, "coingecko tao market_chart", now)
				if err != nil {
					return nil, dur, err
				}
				candles, err := parseCoinGeckoTaoMarketChart(raw, tf, step, now)
				if err != nil {
					sourceTelemetry.record("rest:coingecko", sanitizeHost(rawURL), "api", dur, err, now)
					return nil, dur, err
				}
				stampTaoCandles(candles, obs)
				return candles, dur, nil
			},
		},
		{
			ID:               "taostats:price_history",
			Source:           sourceTaostats,
			Endpoint:         taoEndpointTaostatsPriceHistory,
			TelemetryID:      "rest:taostats",
			Kind:             taoKindPriceSample,
			Verified:         isVerifiedTaoHistorySource(sourceTaostats, taoEndpointTaostatsPriceHistory),
			TrueOHLC:         false,
			ClosedFinal:      true,
			TimestampAligned: false,
			FreshnessLag:     15 * time.Minute,
			MaxHistorySpan:   0, /* unbounded historical lookup */
			MaxSlotsPerCall:  taostatsLimit,
			PerMinLimit:      taoTaostatsPerMinLimit,
			NeedsKey:         true,
			KeyEnv:           "TAOSTATS_API_KEY",
			Key:              tsKey,
			Refresh:          tsRefresh,
			Host:             func() string { return restHost(taostatsPriceURL) },
			SupportsTF:       func(tf string) bool { _, ok := taoCandleSteps[tf]; return ok },
			Fetch: func(client *http.Client, tf string, step int64, missing []int64, now time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
				return fetchTaostatsTaoWindow(client, tsKey, tf, step, missing, now, admit)
			},
		},
		{
			ID:               "coinbase:candles",
			Source:           sourceCoinbase,
			Endpoint:         taoEndpointCoinbaseCandles,
			TelemetryID:      "rest:coinbase",
			Kind:             taoKindOHLC,
			Verified:         isVerifiedTaoHistorySource(sourceCoinbase, taoEndpointCoinbaseCandles),
			TrueOHLC:         true,
			ClosedFinal:      true,
			TimestampAligned: true,
			/* the exchange caches the candle answer for five minutes */
			FreshnessLag:   6 * time.Minute,
			MaxHistorySpan: 0, /* paged into the past, no invented horizon */
			Paginated:      true,
			PerMinLimit:    taoCoinbasePerMinLimit,
			Host:           func() string { return restHost(taoCoinbaseBaseURL) },
			SupportsTF:     func(tf string) bool { return taoSourceGranularity(sourceCoinbase, tf) > 0 },
			Fetch: func(client *http.Client, tf string, step int64, missing []int64, now time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
				return fetchCoinbaseTaoWindow(client, tf, step, missing, now, admit)
			},
		},
		{
			ID:               "kraken:ohlc",
			Source:           sourceKraken,
			Endpoint:         taoEndpointKrakenOHLC,
			TelemetryID:      "rest:kraken",
			Kind:             taoKindOHLC,
			Verified:         isVerifiedTaoHistorySource(sourceKraken, taoEndpointKrakenOHLC),
			TrueOHLC:         true,
			ClosedFinal:      true,
			TimestampAligned: true,
			FreshnessLag:     time.Minute,
			/* Kraken serves the newest 720 rows and nothing older, whatever since
			   says; the last row is the open candle, so 719 closed ones count */
			MaxRows:     taoKrakenMaxRows,
			Paginated:   false,
			PerMinLimit: taoKrakenPerMinLimit,
			Host:        func() string { return restHost(taoKrakenBaseURL) },
			SupportsTF:  func(tf string) bool { return taoSourceGranularity(sourceKraken, tf) > 0 },
			Fetch: func(client *http.Client, tf string, step int64, missing []int64, now time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
				return fetchKrakenTaoWindow(client, tf, step, missing, now, admit)
			},
		},
	}
	return all
}

/*
taoHistRecord is what the last fill of one timeframe did, kept per timeframe

	so a 4h error is not shown on the 30m chart
*/
type taoHistRecord struct {
	At       time.Time
	Fail     string
	Attempts []taoSourceAttempt
}

type taoHistStatus struct {
	mu      sync.Mutex
	records map[string]taoHistRecord
}

var taoHistState = taoHistStatus{records: map[string]taoHistRecord{}}

func (s *taoHistStatus) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = map[string]taoHistRecord{}
}

func (s *taoHistStatus) setOutcome(tf string, at time.Time, attempts []taoSourceAttempt, fail string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records == nil {
		s.records = map[string]taoHistRecord{}
	}
	s.records[tf] = taoHistRecord{
		At:       at,
		Fail:     fail,
		Attempts: append([]taoSourceAttempt(nil), attempts...),
	}
}

func (s *taoHistStatus) getAttempts(tf string) ([]taoSourceAttempt, int64, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.records[tf]
	var at int64
	if !rec.At.IsZero() {
		at = rec.At.Unix()
	}
	return append([]taoSourceAttempt(nil), rec.Attempts...), at, rec.Fail
}

/*
noteTaoSourceError stores what a failed call means; now is when its answer
arrived.

	Every state written here goes through the guarded upsert: a live refusal of
	the key this request used always stands. A 401 and a 429 can arrive from
	overlapping requests with the same key, and the shorter rate-limit wait must
	not replace the six-hour refusal and let ranking retry that key; the host
	cooldown is recorded separately by the caller. A non-blocking 4xx or a
	generic failure must not replace it either. An expired refusal, a refusal
	for a different key, or an explicit refresh still lets the new state land.
*/
func noteTaoSourceError(db *sql.DB, source, key string, err error, now time.Time) string {
	/* the answer time is kept down to the nanosecond: a refusal must order
	   against a success stamped earlier in the same second */
	stampAt, stampNS := now.Unix(), now.UnixNano()
	var rl *restRateLimitedError
	if errors.As(err, &rl) {
		setTaoSourceStateUnlessRefused(db, sourceState{
			Source: source, State: stateRateLimited, Detail: rl.Error(),
			Until: rl.Until.Unix(), UpdatedAt: stampAt, UpdatedNS: stampNS,
		}, key, now)
		return "rate limited (cooldown until " + rl.Until.UTC().Format(time.RFC3339) + ")"
	}
	var fe *sourceFetchError
	if errors.As(err, &fe) {
		switch {
		case fe.RetryAfter > 0 || fe.Status == http.StatusTooManyRequests:
			until := now.Add(fe.RetryAfter)
			setTaoSourceStateUnlessRefused(db, sourceState{
				Source: source, State: stateRateLimited, Detail: fe.Detail,
				Until: until.Unix(), UpdatedAt: stampAt, UpdatedNS: stampNS,
			}, key, now)
			return fe.Detail
		case fe.Blocked:
			/* a keyed block lifts after taoBlockedCooldown or when the key changes */
			detail := fe.Detail + " [key " + keyFingerprint(key) + "]"
			setTaoSourceState(db, sourceState{
				Source: source, State: stateUnavailable, Detail: detail,
				Until: now.Add(taoBlockedCooldown).Unix(), UpdatedAt: stampAt, UpdatedNS: stampNS,
			})
			return fe.Detail
		default:
			/* a non-blocking 4xx must not replace an active refusal for the
			   same key: the other request in flight may have been refused */
			setTaoSourceStateUnlessRefused(db, sourceState{
				Source: source, State: stateError, Detail: fe.Detail,
				UpdatedAt: stampAt, UpdatedNS: stampNS,
			}, key, now)
			return fe.Detail
		}
	}
	cls, limited, until := classifyErrorForStatus(err, now)
	if limited {
		if until.IsZero() {
			until = now.Add(restRateLimitCooldown)
		}
		setTaoSourceStateUnlessRefused(db, sourceState{
			Source: source, State: stateRateLimited, Detail: cls,
			Until: until.Unix(), UpdatedAt: stampAt, UpdatedNS: stampNS,
		}, key, now)
		return "rate limited"
	}
	setTaoSourceStateUnlessRefused(db, sourceState{
		Source: source, State: stateError, Detail: cls,
		UpdatedAt: stampAt, UpdatedNS: stampNS,
	}, key, now)
	return cls
}

/*
taoFailureCooldown turns a failed call into a host cooldown, so the shared
registry skips the endpoint at once on the next run. now is the moment the
answer arrived, so a Retry-After is a wait from that moment rather than from
the start of the fill that asked. A 429 uses its
Retry-After, and a 5xx or transport failure parks the host briefly. A block
is not host-wide: it is stored per source with the key fingerprint, so a
changed key or the block expiry can recover the same host. A 4xx that is not
a refusal is a caller bug, not a host condition, and does not park the host.
*/
func taoFailureCooldown(err error, now time.Time) (time.Time, bool) {
	var rl *restRateLimitedError
	if errors.As(err, &rl) {
		if !rl.Until.IsZero() {
			return rl.Until, true
		}
		return now.Add(restRateLimitCooldown), true
	}
	var fe *sourceFetchError
	if errors.As(err, &fe) {
		switch {
		case fe.RetryAfter > 0:
			return now.Add(fe.RetryAfter), true
		case fe.Status >= 500:
			return now.Add(taoTransientCooldown), true
		}
		return time.Time{}, false
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline") ||
		strings.Contains(msg, "transport") || strings.Contains(msg, "connection") {
		return now.Add(taoTransientCooldown), true
	}
	return time.Time{}, false
}

type taoFillReport struct {
	Timeframe string
	Stored    int
	Requests  int
	Attempted []taoSourceAttempt
}

/*
fillTaoTimeframe satisfies missing already-closed historical slots for one
timeframe by starting from cached rows as the coverage map, ranking eligible
verified TAO/USD sources dynamically, and promoting the next best candidate
immediately (zero sleep) on any failure, 429/403/Cloudflare 1010 or cooldown.
*/
func fillTaoTimeframe(db *sql.DB, client *http.Client, sources []taoHistorySource, tf string, now time.Time) (taoFillReport, error) {
	step, ok := taoCandleSteps[tf]
	if !ok {
		return taoFillReport{Timeframe: tf}, fmt.Errorf("unknown tao timeframe %q", tf)
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	missing, err := findTaoMissingSlots(db, tf, now)
	if err != nil {
		return taoFillReport{Timeframe: tf}, err
	}
	rep := taoFillReport{Timeframe: tf}
	if len(missing) == 0 {
		/* All already-closed slots are satisfied by verified cached rows: no
		   gap leads to a request. A provisional CoinGecko close is coverage
		   too, but the provider may still revise it, so the last fetch that
		   can still return the slot is made before its range moves past it. */
		out, rerr := refreshTaoProvisional(db, client, sources, tf, now, rep)
		failMsg := ""
		if rerr != nil {
			failMsg = rerr.Error()
		}
		taoHistState.setOutcome(tf, now, out.Attempted, failMsg)
		return out, rerr
	}

	tried := map[string]bool{}
	seenSkip := map[string]bool{}
	var lastErr, covErr, localErr error

	for len(missing) > 0 {
		remaining := make([]taoHistorySource, 0, len(sources))
		for _, s := range sources {
			if !tried[s.ID] {
				remaining = append(remaining, s)
			}
		}
		if len(remaining) == 0 {
			break
		}
		/* the budget check and the record are one step: two fills that both saw
		   one request left would go over the published limit */
		taoBudgetMu.Lock()
		ranked, skipped, rerr := rankTaoCandidates(db, remaining, tf, step, missing, now)
		for _, sk := range skipped {
			k := sk.Source + "|" + sk.Endpoint
			if !seenSkip[k] {
				seenSkip[k] = true
				rep.Attempted = append(rep.Attempted, sk)
			}
		}
		if rerr != nil {
			/* the request log could not be read, so no request may be sent:
			   the run must not read as a clean finish with no requests */
			localErr = rerr
			taoBudgetMu.Unlock()
			break
		}
		if len(ranked) == 0 {
			taoBudgetMu.Unlock()
			break
		}
		best := ranked[0].Source
		tried[best.ID] = true
		/* the attempt is what rotates: a source that fails still counts as used */
		recordTaoRotation(db, best.ID, now)
		taoBudgetMu.Unlock()
		/* each HTTP request is reserved as it is made, so a paged source spends
		   the published minute budget it really uses, not one unit per fill.
		   The reservation instant is when this request goes out: the fill's
		   start can be minutes earlier after pagination, and a request stamped
		   that far back is invisible to the next fill's window. */
		admit := func() error {
			taoBudgetMu.Lock()
			defer taoBudgetMu.Unlock()
			at := time.Now()
			if best.PerMinLimit > 0 {
				used, uerr := taoRequestsUsedSince(db, best.Source, at.Add(-time.Minute))
				if uerr != nil {
					/* the log cannot be read, so the budget cannot be
					   honoured: the request is not sent and the fault is
					   the log's, never a spent provider quota */
					return fmt.Errorf("%w: %w", errTaoReserveFailed, uerr)
				}
				if used >= best.PerMinLimit {
					return errTaoBudgetExhausted
				}
			}
			if err := recordTaoSourceRequest(db, best.Source, at); err != nil {
				/* the request is not sent: the reservation failed, so its
				   budget must not be spent and the failure is the log's */
				return fmt.Errorf("%w: %w", errTaoReserveFailed, err)
			}
			rep.Requests++
			return nil
		}
		candles, dur, ferr := best.Fetch(client, tf, step, missing, now, admit)
		var latPtr *int64
		if dur > 0 {
			ms := dur.Milliseconds()
			if ms == 0 {
				ms = 1
			}
			latPtr = int64Ptr(ms)
		}
		/* a paged source can fail part way through a window: the buckets its
		   fetched pages already completed are real rows and are stored even
		   though the attempt failed */
		storeFetched := func() (int, bool) {
			if len(candles) == 0 {
				return 0, true
			}
			added, serr := storeTaoCandles(db, tf, step, candles, now)
			if serr != nil {
				/* a local write: kept apart from the provider failures, so the
				   partial report this fill returns still carries it even though
				   an earlier page was stored */
				lastErr, localErr = serr, serr
				return 0, false
			}
			rep.Stored += added
			return added, true
		}
		if errors.Is(ferr, errTaoBudgetExhausted) {
			/* the shared budget ran out before a request: not the source's failure.
			   A paged source can return the buckets its fetched pages completed
			   with that outcome, so they are stored here like a failed page's:
			   the next candidate is never asked for starts this call has. */
			lastErr = ferr
			rep.Attempted = append(rep.Attempted, taoSourceAttempt{
				Source: best.Source, Endpoint: best.Endpoint, Kind: best.Kind,
				Granularity: taoAttemptGranularity(best, tf),
				Outcome:     "skipped", Reason: "published rate limit reached", LatencyMs: latPtr, At: now.Unix(),
			})
			if _, stored := storeFetched(); !stored {
				break
			}
			if len(candles) > 0 {
				nextMissing, merr := findTaoMissingSlots(db, tf, now)
				if merr != nil {
					covErr = merr
					break
				}
				missing = nextMissing
			}
			continue
		}
		if errors.Is(ferr, errTaoReserveFailed) {
			/* the local request log refused the reservation: a database
			   failure, not the provider's quota and not its answer. The
			   buckets the fetched pages completed are kept, and no provider
			   cooldown is applied for a local write. The failure is returned
			   with the partial report even when those buckets were stored. */
			lastErr, localErr = ferr, ferr
			storeFetched()
			rep.Attempted = append(rep.Attempted, taoSourceAttempt{
				Source: best.Source, Endpoint: best.Endpoint, Kind: best.Kind,
				Granularity: taoAttemptGranularity(best, tf),
				Outcome:     "failed", Reason: "request log not usable", LatencyMs: latPtr, At: now.Unix(),
			})
			break
		}
		if ferr != nil {
			lastErr = ferr
			/* the buckets of the pages that did arrive are stored before the
			   failure is recorded: the next fill keeps the rest pending */
			storeFetched()
			/* the error is classified on the clock of the answer that carried
			   it: a Retry-After is a wait from now, not from the fill's start */
			at := time.Now()
			reason := noteTaoSourceError(db, best.Source, best.Key, ferr, at)
			/* the host-level cooldown stops the next run before it dials this
			   endpoint again, and the next candidate is tried with no sleep */
			if until, ok := taoFailureCooldown(ferr, at); ok && best.Host != nil {
				if h := best.Host(); h != "" {
					restCooldowns.set(h, until)
				}
			}
			rep.Attempted = append(rep.Attempted, taoSourceAttempt{
				Source: best.Source, Endpoint: best.Endpoint, Kind: best.Kind,
				Granularity: taoAttemptGranularity(best, tf),
				Outcome:     "failed", Reason: reason, LatencyMs: latPtr, At: now.Unix(),
			})
			/* the stored rows may have shrunk the gap: re-read it so the next
			   candidate is not asked for starts this call already stored */
			nextMissing, merr := findTaoMissingSlots(db, tf, now)
			if merr != nil {
				covErr = merr
				break
			}
			missing = nextMissing
			/* Immediate promotion of next best candidate: zero sleep before failover. */
			continue
		}
		if len(candles) == 0 {
			lastErr = fmt.Errorf("%s (%s): returned 0 closed rows", best.Source, best.Endpoint)
			rep.Attempted = append(rep.Attempted, taoSourceAttempt{
				Source: best.Source, Endpoint: best.Endpoint, Kind: best.Kind,
				Granularity: taoAttemptGranularity(best, tf),
				Outcome:     "failed", Reason: "returned 0 closed rows", LatencyMs: latPtr, At: now.Unix(),
			})
			continue
		}
		added, stored := storeFetched()
		if !stored {
			rep.Attempted = append(rep.Attempted, taoSourceAttempt{
				Source: best.Source, Endpoint: best.Endpoint, Kind: best.Kind,
				Granularity: taoAttemptGranularity(best, tf),
				Outcome:     "failed", Reason: "storage error", LatencyMs: latPtr, At: now.Unix(),
			})
			continue
		}
		/* the success carries the fill's start, never later than the request
		   that carried it, down to the nanosecond, so it orders against a
		   refusal stamped in the same second rather than tying with it */
		setTaoSourceStateIfNotOlder(db, sourceState{Source: best.Source, State: stateOK,
			UpdatedAt: now.Unix(), UpdatedNS: now.UnixNano()})
		rep.Attempted = append(rep.Attempted, taoSourceAttempt{
			Source: best.Source, Endpoint: best.Endpoint, Kind: best.Kind,
			Granularity: taoAttemptGranularity(best, tf),
			Outcome:     "ok", Reason: fmt.Sprintf("stored %d rows", added), LatencyMs: latPtr, At: now.Unix(),
		})
		/* Recompute remaining missing slots from cache. */
		nextMissing, merr := findTaoMissingSlots(db, tf, now)
		if merr != nil {
			covErr = merr
			break
		}
		missing = nextMissing
	}

	/* a provisional close is coverage, so the missing loop never asks for it.
	   A fetch this fill made has already replaced every close its answer
	   covered, so the due set is recomputed from the stored rows: a request
	   that could not return a close near the provider's range boundary still
	   gets its final fetch, and one that did cover it is not asked twice. The
	   refresh's failure is reported apart from the missing slots' */
	out, rerr := refreshTaoProvisional(db, client, sources, tf, now, rep)
	rep = out
	if rerr != nil {
		if errors.Is(rerr, errTaoReserveFailed) || errors.Is(rerr, errTaoStoreFailed) {
			/* a local read or write failed: the provider did not answer
			   this, so the fill reports it even with rows stored. A gap
			   write may already have failed this fill, and the refresh
			   fault joins it rather than hiding which one came first */
			localErr = errors.Join(localErr, rerr)
		} else {
			lastErr = rerr
		}
	}

	failMsg := ""
	if rep.Stored == 0 && lastErr != nil {
		failMsg = lastErr.Error()
	}
	if localErr != nil {
		/* a local write failed even though earlier pages were stored: the
		   status and the warmer log must say so instead of reading the
		   partial report as a clean finish */
		failMsg = localErr.Error()
	}
	if covErr != nil {
		/* the stored rows are real, but the recheck failed and the fill stopped:
		   the status and the warmer log must say why, not look finished */
		failMsg = covErr.Error()
	}
	taoHistState.setOutcome(tf, now, rep.Attempted, failMsg)
	if covErr != nil {
		return rep, covErr
	}
	if localErr != nil {
		return rep, localErr
	}
	if rep.Stored == 0 && lastErr != nil {
		return rep, lastErr
	}
	return rep, nil
}

/*
refreshTaoProvisional makes the final fetch for the slots whose served close is
a provisional CoinGecko close about to leave the provider's range. The slots
keep their cached rows: they are coverage, not gaps, and this is one bounded
attempt per fill, so a failed refresh waits for the next fill instead of
looping. It returns the report with the attempt and its error.
*/
func refreshTaoProvisional(db *sql.DB, client *http.Client, sources []taoHistorySource, tf string, now time.Time, rep taoFillReport) (taoFillReport, error) {
	due, err := findTaoProvisionalSlots(db, tf, now)
	if err != nil || len(due) == 0 {
		return rep, err
	}
	var cg *taoHistorySource
	for i := range sources {
		s := &sources[i]
		if s.Verified && s.Source == sourceCoinGecko && s.Endpoint == taoEndpointCoinGeckoOHLC {
			cg = s
			break
		}
	}
	if cg == nil || cg.Fetch == nil {
		return rep, nil
	}
	/* the same eligibility ranking applies to a fetch for a gap: the stored
	   block is per source and per key, so the host cooldown does not stand in
	   for it, and this path must not spend a request on a refused key */
	if why := taoSourceSkipReason(db, *cg, tf, now); why != "" {
		rep.Attempted = append(rep.Attempted, taoSourceAttempt{
			Source: cg.Source, Endpoint: cg.Endpoint, Kind: cg.Kind,
			Granularity: taoAttemptGranularity(*cg, tf),
			Outcome:     "skipped", Reason: why, At: now.Unix(),
		})
		return rep, nil
	}
	step := taoCandleSteps[tf]
	admit := func() error {
		taoBudgetMu.Lock()
		defer taoBudgetMu.Unlock()
		at := time.Now()
		if cg.PerMinLimit > 0 {
			used, uerr := taoRequestsUsedSince(db, cg.Source, at.Add(-time.Minute))
			if uerr != nil {
				return fmt.Errorf("%w: %w", errTaoReserveFailed, uerr)
			}
			if used >= cg.PerMinLimit {
				return errTaoBudgetExhausted
			}
		}
		if err := recordTaoSourceRequest(db, cg.Source, at); err != nil {
			return fmt.Errorf("%w: %w", errTaoReserveFailed, err)
		}
		rep.Requests++
		return nil
	}
	candles, dur, ferr := cg.Fetch(client, tf, step, due, now, admit)
	var latPtr *int64
	if dur > 0 {
		ms := dur.Milliseconds()
		if ms == 0 {
			ms = 1
		}
		latPtr = int64Ptr(ms)
	}
	attempt := taoSourceAttempt{
		Source: cg.Source, Endpoint: cg.Endpoint, Kind: cg.Kind,
		Granularity: taoAttemptGranularity(*cg, tf), LatencyMs: latPtr, At: now.Unix(),
	}
	if ferr != nil {
		if errors.Is(ferr, errTaoBudgetExhausted) {
			attempt.Outcome, attempt.Reason = "skipped", "published rate limit reached"
			rep.Attempted = append(rep.Attempted, attempt)
			return rep, nil
		}
		at := time.Now()
		reason := noteTaoSourceError(db, cg.Source, cg.Key, ferr, at)
		if until, ok := taoFailureCooldown(ferr, at); ok && cg.Host != nil {
			if h := cg.Host(); h != "" {
				restCooldowns.set(h, until)
			}
		}
		attempt.Outcome, attempt.Reason = "failed", reason
		rep.Attempted = append(rep.Attempted, attempt)
		return rep, ferr
	}
	if len(candles) == 0 {
		attempt.Outcome, attempt.Reason = "failed", "returned 0 closed rows"
		rep.Attempted = append(rep.Attempted, attempt)
		return rep, fmt.Errorf("%s (%s): returned 0 closed rows", cg.Source, cg.Endpoint)
	}
	added, serr := storeTaoCandles(db, tf, step, candles, now)
	if serr != nil {
		attempt.Outcome, attempt.Reason = "failed", "storage error"
		rep.Attempted = append(rep.Attempted, attempt)
		/* a local write, not the provider's answer: the fill carries it
		   apart from the provider errors, so the rows the gap fill stored
		   do not hide it */
		return rep, fmt.Errorf("%w: %w", errTaoStoreFailed, serr)
	}
	rep.Stored += added
	setTaoSourceStateIfNotOlder(db, sourceState{Source: cg.Source, State: stateOK,
		UpdatedAt: now.Unix(), UpdatedNS: now.UnixNano()})
	attempt.Outcome, attempt.Reason = "ok", fmt.Sprintf("stored %d rows", added)
	rep.Attempted = append(rep.Attempted, attempt)
	return rep, nil
}

/*
fetchTaoOHLC fetches CoinGecko TAO/USD OHLC directly for one timeframe (kept
for direct test and helper compatibility).
*/
func fetchTaoOHLC(db *sql.DB, days int, tf string, now time.Time) (int, error) {
	step, ok := taoCandleSteps[tf]
	if !ok {
		return 0, fmt.Errorf("unknown tao timeframe %q", tf)
	}
	rawURL := taoOHLCBaseURL + "?vs_currency=usd&days=" + strconv.Itoa(days)
	client := &http.Client{Timeout: 15 * time.Second}
	obs := time.Now()
	raw, dur, err := taoCoinGeckoGet(client, rawURL, os.Getenv("COINGECKO_API_KEY"), "coingecko tao ohlc", now)
	var latPtr *int64
	if dur > 0 {
		ms := dur.Milliseconds()
		if ms == 0 {
			ms = 1
		}
		latPtr = int64Ptr(ms)
	}
	if err != nil {
		reason := noteTaoSourceError(db, sourceCoinGecko, os.Getenv("COINGECKO_API_KEY"), err, now)
		taoHistState.setOutcome(tf, now, []taoSourceAttempt{{
			Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC, Kind: taoKindOHLC,
			Outcome: "failed", Reason: reason, LatencyMs: latPtr, At: now.Unix(),
		}}, err.Error())
		return 0, err
	}
	candles, err := parseCoinGeckoTaoOHLC(raw, tf, step, now)
	if err != nil {
		sourceTelemetry.record("rest:coingecko", sanitizeHost(rawURL), "api", dur, err, now)
		taoHistState.setOutcome(tf, now, []taoSourceAttempt{{
			Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC, Kind: taoKindOHLC,
			Outcome: "failed", Reason: "parse_error", LatencyMs: latPtr, At: now.Unix(),
		}}, err.Error())
		return 0, err
	}
	stampTaoCandles(candles, obs)
	added, err := storeTaoCandles(db, tf, step, candles, now)
	if err != nil {
		taoHistState.setOutcome(tf, now, []taoSourceAttempt{{
			Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC, Kind: taoKindOHLC,
			Outcome: "failed", Reason: "storage error", LatencyMs: latPtr, At: now.Unix(),
		}}, err.Error())
		return 0, err
	}
	taoHistState.setOutcome(tf, now, []taoSourceAttempt{{
		Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC, Kind: taoKindOHLC,
		Outcome: "ok", Reason: fmt.Sprintf("stored %d rows", added), LatencyMs: latPtr, At: now.Unix(),
	}}, "")
	return added, nil
}

/* ---------- On-demand background filler & periodic warmer ----------------- */

type taoGapFiller struct {
	mu      sync.Mutex
	running map[string]bool
	last    map[string]time.Time
	fill    func(tf string)
}

func newTaoGapFiller(db *sql.DB, getenv func(string) string) *taoGapFiller {
	client := &http.Client{Timeout: 15 * time.Second}
	return &taoGapFiller{
		running: map[string]bool{},
		last:    map[string]time.Time{},
		fill: func(tf string) {
			sources := defaultTaoHistorySources(getenv)
			if rep, err := fillTaoTimeframe(db, client, sources, tf, time.Now()); err != nil {
				fmt.Printf("[tao-price] %s fill failed (%d req): %v\n", tf, rep.Requests, err)
			}
		},
	}
}

func (f *taoGapFiller) kick(tf string, now time.Time, force bool) bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	if f.running == nil {
		f.running = map[string]bool{}
	}
	if f.last == nil {
		f.last = map[string]time.Time{}
	}
	if f.running[tf] || (!force && now.Sub(f.last[tf]) < taoFillMinInterval) {
		f.mu.Unlock()
		return false
	}
	f.running[tf] = true
	f.last[tf] = now
	f.mu.Unlock()
	go func() {
		defer func() {
			f.mu.Lock()
			f.running[tf] = false
			f.mu.Unlock()
		}()
		defer logPanic("tao price fill")
		f.fill(tf)
	}()
	return true
}

/*
startTaoPriceWarmer fills missing TAO/USD 30m (1H/24H), 4h (7D/30D) and 4d (ALL)
slots in the background using the capability-ranked source orchestrator.
Already-covered closed slots make zero REST calls; failover has zero sleep.
*/
func startTaoPriceWarmer(db *sql.DB) {
	go keepRunning("tao price", func() {
		client := &http.Client{Timeout: 15 * time.Second}
		for {
			sources := defaultTaoHistorySources(os.Getenv)
			for _, tf := range taoWarmOrder {
				if rep, err := fillTaoTimeframe(db, client, sources, tf, time.Now()); err != nil {
					fmt.Printf("[tao-price] %s warm failed (%d req): %v\n", tf, rep.Requests, err)
				}
			}
			time.Sleep(5 * time.Minute)
		}
	})
}

/* ---------- TAO in-memory live tail --------------------------------------- */

type taoTailPoint struct {
	T        int64   `json:"t"`
	Close    float64 `json:"close"`
	Source   string  `json:"source"`
	Endpoint string  `json:"endpoint,omitempty"`
	Kind     string  `json:"kind,omitempty"`
}

type taoTailStore struct {
	mu          sync.Mutex
	points      []taoTailPoint
	lastChecked int64
}

var taoLiveTail = &taoTailStore{}

func taoSourceFromDoc(doc priceDoc) string {
	if s := strings.TrimSpace(doc.TAOUSDSource); s != "" {
		return s
	}
	if s := strings.TrimSpace(doc.Source); s != "" {
		return s
	}
	return sourceCoinGecko
}

/* taoTelemetryIDForSource maps a TAO/USD label to its measured-call record */
func taoTelemetryIDForSource(src string) string {
	switch low := strings.ToLower(strings.TrimSpace(src)); {
	case low == sourceCoinGecko:
		return "rest:coingecko"
	case strings.Contains(low, "geckoterminal"):
		return "rest:geckoterminal"
	case low == sourceCoinbase:
		return "rest:coinbase"
	case low == sourceKraken:
		return "rest:kraken"
	}
	return ""
}

func taoLiveEndpointForSource(src string) string {
	low := strings.ToLower(strings.TrimSpace(src))
	switch {
	case low == sourceCoinGecko:
		return taoEndpointCoinGeckoSimplePrice
	case strings.Contains(low, "geckoterminal"):
		return taoEndpointGeckoTerminalPool
	case low == sourceCoinbase:
		return taoEndpointCoinbaseCandles
	case low == sourceKraken:
		return taoEndpointKrakenOHLC
	default:
		return ""
	}
}

func (s *taoTailStore) add(doc priceDoc, at time.Time) bool {
	if !(doc.TAOUSD > 0) || !finite(doc.TAOUSD) {
		return false
	}
	src := taoSourceFromDoc(doc)
	p := taoTailPoint{
		T:        at.Unix(),
		Close:    doc.TAOUSD,
		Source:   src,
		Endpoint: taoLiveEndpointForSource(src),
		Kind:     taoKindPriceSample,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.T > s.lastChecked {
		s.lastChecked = p.T
	}
	if n := len(s.points); n > 0 {
		last := s.points[n-1]
		/* an unchanged close and an older quote never append */
		if last.Close == p.Close || last.T > p.T {
			return false
		}
		if last.T == p.T {
			/* a change inside the same second replaces the point, so the chart
			   does not show the old price while the cache already has the new */
			s.points[n-1] = p
			return true
		}
	}
	s.points = append(s.points, p)
	if len(s.points) > liveTailMax {
		s.points = append([]taoTailPoint(nil), s.points[len(s.points)-liveTailMax:]...)
	}
	return true
}

func (s *taoTailStore) since(t int64) []taoTailPoint {
	pts, _, _ := s.sinceSnapshot(t)
	return pts
}

func (s *taoTailStore) sinceSnapshot(t int64) (pts []taoTailPoint, lastChecked, lastChanged int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pts = []taoTailPoint{}
	for _, p := range s.points {
		if p.T >= t {
			pts = append(pts, p)
		}
	}
	lastChecked = s.lastChecked
	if n := len(s.points); n > 0 {
		lastChanged = s.points[n-1].T
	}
	return pts, lastChecked, lastChanged
}

func (s *taoTailStore) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.points = nil
	s.lastChecked = 0
}

/* ---------- HTTP handlers (zero blocking network calls) ------------------- */

type taoArchivePayload struct {
	Asset            string             `json:"asset"`
	Timeframe        string             `json:"timeframe"`
	StepSeconds      int64              `json:"stepSeconds"`
	Count            int                `json:"count"`
	HasStoredHistory bool               `json:"hasStoredHistory"`
	StatusLabel      string             `json:"statusLabel,omitempty"`
	Sources          map[string]int     `json:"sources"`
	Validation       validationSummary  `json:"validation"`
	Attempted        []taoSourceAttempt `json:"attempted,omitempty"`
	Candles          []taoCandle        `json:"candles"`
	LastAttempt      int64              `json:"lastAttempt,omitempty"`
	LastError        string             `json:"lastError,omitempty"`
}

func taoEligibilitySnapshot(db *sql.DB, getenv func(string) string, tf string, step int64, now time.Time) []taoSourceAttempt {
	sources := defaultTaoHistorySources(getenv)
	missing, _ := findTaoMissingSlots(db, tf, now)
	ranked, skipped, _ := rankTaoCandidates(db, sources, tf, step, missing, now)
	out := make([]taoSourceAttempt, 0, len(ranked)+len(skipped))
	for _, r := range ranked {
		out = append(out, taoSourceAttempt{
			Source: r.Source.Source, Endpoint: r.Source.Endpoint, Kind: r.Source.Kind,
			Granularity: taoAttemptGranularity(r.Source, tf),
			Outcome:     "pending", Reason: "no history stored yet", At: now.Unix(),
		})
	}
	out = append(out, skipped...)
	return out
}

func handleTaoArchive(db *sql.DB) http.HandlerFunc {
	return handleTaoArchiveFill(db, os.Getenv, nil, time.Now)
}

func handleTaoArchiveFill(db *sql.DB, getenv func(string) string, filler *taoGapFiller, clock func() time.Time) http.HandlerFunc {
	if clock == nil {
		clock = time.Now
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		tf, step, ok := normalizeTaoTimeframe(r.URL.Query().Get("timeframe"))
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "timeframe must be 30m, 4h or 4d"})
			return
		}
		rawRows, err := readTaoCandles(db, tf)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "tao archive read failed"})
			return
		}
		sources := map[string]int{}
		for _, c := range rawRows {
			sources[c.Source]++
		}
		all, merged, check := validateTaoRows(rawRows)
		served := merged
		if r.URL.Query().Get("view") == "all" {
			served = all
		}
		now := clock()
		if filler != nil && db != nil {
			/* a provisional close is coverage but still needs its final
			   fetch, so it wakes the filler like a gap does */
			if missing, provisional, merr := taoCoverageScan(db, tf, now); merr == nil && (len(missing) > 0 || len(provisional) > 0) {
				filler.kick(tf, now, false)
			}
		}
		attempted, lastAttempt, lastErr := taoHistState.getAttempts(tf)
		p := taoArchivePayload{
			Asset:            "TAO/USD",
			Timeframe:        tf,
			StepSeconds:      step,
			Count:            len(served),
			HasStoredHistory: len(merged) > 0,
			Sources:          sources,
			Validation:       check,
			Attempted:        attempted,
			Candles:          served,
			LastAttempt:      lastAttempt,
			LastError:        lastErr,
		}
		if len(merged) == 0 {
			p.StatusLabel = taoNoHistoryLabel
			if len(p.Attempted) == 0 {
				p.Attempted = taoEligibilitySnapshot(db, getenv, tf, step, now)
			}
		}
		_ = json.NewEncoder(w).Encode(p)
	}
}

func handleTaoLive(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodGet && r.URL.Query().Get("watch") == "1" {
		liveWatch.heartbeat(time.Now())
	}
	now := time.Now()
	pts, lastChecked, lastChanged := taoLiveTail.sinceSnapshot(0)
	var current *taoTailPoint
	var quoteChecked int64
	if doc, _, ok := peekPrice(); ok && doc.TAOUSD > 0 && finite(doc.TAOUSD) {
		at := doc.QuotedAt
		if at.IsZero() {
			at = now
		}
		src := taoSourceFromDoc(doc)
		cp := taoTailPoint{
			T:        at.Unix(),
			Close:    doc.TAOUSD,
			Source:   src,
			Endpoint: taoLiveEndpointForSource(src),
			Kind:     taoKindPriceSample,
		}
		current = &cp
		/* only metadata captured with the quote: the per-source telemetry
		   record belongs to the history request, not to this live read */
		if !doc.FXAt.IsZero() {
			quoteChecked = doc.FXAt.Unix()
		}
	}
	quoteSource := ""
	if current != nil {
		quoteSource = current.Source
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"asset":           "TAO/USD",
		"points":          pts,
		"current":         current,
		"intervalSeconds": int(liveWatch.interval(now) / time.Second),
		"quoteSource":     quoteSource,
		/* the live read's latency is not measured, so it stays null rather than
		   borrowing the history request's record */
		"quoteLatency": nil,
		"quoteChecked": quoteChecked,
		/* legacy aliases kept for older pages; the values are the live quote's */
		"coingeckoLatency": nil,
		"coingeckoChecked": quoteChecked,
		"lastCheckedAt":    lastChecked,
		"lastChangedAt":    lastChanged,
	})
}
