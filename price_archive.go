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
	"strings"
	"time"
)

type priceCandle struct {
	T         int64   `json:"t"`
	Timeframe string  `json:"timeframe"`
	Open      float64 `json:"open"`
	High      float64 `json:"high"`
	Low       float64 `json:"low"`
	Close     float64 `json:"close"`
	Volume    float64 `json:"volume"`
	FetchedAt int64   `json:"fetchedAt"`
}

/* archive timeframes and their candle length in seconds */
var candleSteps = map[string]int64{"5m": 300, "1h": 3600, "1d": 86400}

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

func ensurePriceArchiveSchema(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS price_candles (
		timeframe TEXT NOT NULL,
		ts INTEGER NOT NULL,
		open REAL NOT NULL,
		high REAL NOT NULL,
		low REAL NOT NULL,
		close REAL NOT NULL,
		volume REAL NOT NULL,
		fetched_at INTEGER NOT NULL,
		PRIMARY KEY (timeframe, ts)
	)`); err != nil {
		return fmt.Errorf("price archive schema: %w", err)
	}
	return nil
}

/*
storeCandles keeps every closed candle once. The newest candle of a fetch is

	usually still open and its close moves until the period ends, so it is left
	out: with INSERT OR IGNORE a partial value would never be corrected.
*/
func storeCandles(db *sql.DB, timeframe string, step int64, candles []priceCandle, now time.Time) (int, error) {
	if db == nil || timeframe == "" || step <= 0 || len(candles) == 0 {
		return 0, nil
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT OR IGNORE INTO price_candles
		(timeframe, ts, open, high, low, close, volume, fetched_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	added := 0
	for _, c := range candles {
		if c.T <= 0 || c.T+step > now.Unix() {
			continue
		}
		res, err := stmt.Exec(timeframe, c.T, c.Open, c.High, c.Low, c.Close, c.Volume, now.Unix())
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			added++
		}
	}
	return added, tx.Commit()
}

/* readCandles returns one timeframe, oldest first */
func readCandles(db *sql.DB, timeframe string) ([]priceCandle, error) {
	out := []priceCandle{}
	if db == nil {
		return out, nil
	}
	rows, err := db.Query(`SELECT ts, open, high, low, close, volume, fetched_at
		FROM price_candles WHERE timeframe = ? ORDER BY ts ASC`, timeframe)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		c := priceCandle{Timeframe: timeframe}
		if err := rows.Scan(&c.T, &c.Open, &c.High, &c.Low, &c.Close, &c.Volume, &c.FetchedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

type priceArchivePayload struct {
	Timeframe   string        `json:"timeframe"`
	StepSeconds int64         `json:"stepSeconds"`
	Count       int           `json:"count"`
	Candles     []priceCandle `json:"candles"`
}

/*
handlePriceArchive serves the stored candles of one timeframe (daily by

	default). An empty archive is count 0 and an empty list, never null.
*/
func handlePriceArchive(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		tf := strings.TrimSpace(r.URL.Query().Get("timeframe"))
		if tf == "" {
			tf = "1d"
		}
		step, ok := candleSteps[tf]
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "timeframe must be 5m, 1h or 1d"})
			return
		}
		candles, err := readCandles(db, tf)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "price archive read failed"})
			return
		}
		_ = json.NewEncoder(w).Encode(priceArchivePayload{
			Timeframe: tf, StepSeconds: step, Count: len(candles), Candles: candles,
		})
	}
}
