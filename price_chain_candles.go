package main

// Chain-sourced candles: the live quote is also a candle sample.
//
// The pool price exists only on the Bittensor chain, so no exchange or websocket
// feed can fill it, and the keyed candle APIs are the only other dense source.
// The dashboard already reads the pool every few seconds for the live quote
// (price_live.go), so those reads are folded into the archive here: each sample
// extends the open 5m candle, a slot is finalized when the next one starts, and
// the closed 5m rows roll up into 1h, 4h and 1d. The rows carry
// sourceChain and the provisional flag while their interval is open, so a chart
// can tell an observed-so-far candle from a settled one.
//
// What this does not give: volume. The chain reports a price, not a traded
// amount, so these rows carry no volume and the volume lane keeps showing only
// what a candle source reported.

import (
	"database/sql"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

/* the archive name of the chain-sampled rows */
const sourceChain = "bittensor-rpc"

/* the interval chain samples are folded into */
const chainBaseStep = 300

/*
the fraction of an interval that must be covered before its candle is

	presented as settled rather than provisional
*/
const chainSettledCoverage = 0.9

var chainRollupMu sync.Mutex
var chainLastSlot int64
var chainLastPrice float64

/* set once at startup from the handle main opens */
var chainDB *sql.DB

/* chainSamplingEnabled reports whether live quotes should feed the archive */
func chainSamplingEnabled(db *sql.DB) bool {
	if db == nil {
		return false
	}
	return !strings.EqualFold(strings.TrimSpace(os.Getenv("PRICE_RPC")), "off")
}

/*
archiveLiveQuote decides whether one live quote is a sample of the interval that
is open now and, when it is, records it. A failed refresh serves the cached
quote with a stale age and no error, so the age is what keeps an old observation
out of the current candle.
*/
func archiveLiveQuote(db *sql.DB, now time.Time, doc priceDoc, age time.Duration) error {
	if doc.AlphaUSD <= 0 || age > liveSampleMaxAge {
		return nil
	}
	return recordChainSample(db, now, doc.AlphaUSD)
}

/*
recordChainSample folds one observed pool price into the archive.

	The current 5m candle is created or extended (open stays the first sample,
	high and low widen, close follows the newest sample) and stays provisional
	while its interval is open. Slots that have closed are finalized, and once
	per closed slot the 5m rows are rolled up into the coarser timeframes.
*/
func recordChainSample(db *sql.DB, now time.Time, price float64) error {
	if !chainSamplingEnabled(db) || price <= 0 || !finite(price) {
		return nil
	}
	slot := now.Unix() - now.Unix()%chainBaseStep
	/* the poll runs every few seconds and most quotes repeat: a repeated price
	   inside the same interval changes neither the candle nor the rollup */
	if slot == chainLastSlot && price == chainLastPrice {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec(`INSERT INTO price_candles
		(timeframe, ts, source, open, high, low, close, volume, fetched_at, trades, carried, provisional)
		VALUES ('5m', ?, ?, ?, ?, ?, ?, 0, ?, NULL, 0, 1)
		ON CONFLICT(timeframe, ts, source) DO UPDATE SET
			high = MAX(price_candles.high, excluded.high),
			low = MIN(price_candles.low, excluded.low),
			close = excluded.close,
			fetched_at = excluded.fetched_at,
			provisional = 1`,
		slot, sourceChain, price, price, price, price, now.Unix()); err != nil {
		return fmt.Errorf("chain candle: %w", err)
	}
	/* every slot older than the open one has closed */
	if _, err := tx.Exec(`UPDATE price_candles SET provisional = 0
		WHERE timeframe = '5m' AND source = ? AND provisional = 1 AND ts + ? <= ?`,
		sourceChain, chainBaseStep, now.Unix()); err != nil {
		return fmt.Errorf("chain candle finalize: %w", err)
	}

	chainRollupMu.Lock()
	rollup := slot != chainLastSlot
	chainRollupMu.Unlock()
	if rollup {
		if err := rollupChainBuckets(tx, now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	/* only a committed write may move the cursors: a failed one leaves the
	   slot to be rolled up by the next sample */
	chainRollupMu.Lock()
	chainLastSlot, chainLastPrice = slot, price
	chainRollupMu.Unlock()
	return nil
}

/*
rollupChainBuckets writes the coarser candles from the stored 5m rows.

	Only buckets that have ended are written, and a bucket whose 5m rows cover
	less than chainSettledCoverage of its length is stored provisional: the gap
	is honest rather than hidden.
*/
func rollupChainBuckets(tx *sql.Tx, now time.Time) error {
	for _, b := range []struct {
		tf   string
		step int64
	}{{"1h", 3600}, {"4h", 14400}, {"1d", 86400}} {
		current := now.Unix() - now.Unix()%b.step
		first := current - b.step*48
		rows, err := tx.Query(`SELECT ts, open, high, low, close FROM price_candles
			WHERE timeframe = '5m' AND source = ? AND ts >= ? AND ts < ? ORDER BY ts ASC`,
			sourceChain, first, current)
		if err != nil {
			return fmt.Errorf("chain rollup: %w", err)
		}
		type agg struct {
			open, high, low, close float64
			n                      int64
		}
		buckets := map[int64]*agg{}
		for rows.Next() {
			var ts int64
			var o, h, l, c float64
			if err := rows.Scan(&ts, &o, &h, &l, &c); err != nil {
				rows.Close()
				return fmt.Errorf("chain rollup: %w", err)
			}
			key := ts - ts%b.step
			a := buckets[key]
			if a == nil {
				buckets[key] = &agg{open: o, high: h, low: l, close: c, n: 1}
				continue
			}
			if o > a.high {
				a.high = o
			}
			if h > a.high {
				a.high = h
			}
			if l < a.low {
				a.low = l
			}
			if c < a.low {
				a.low = c
			}
			a.close = c
			a.n++
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("chain rollup: %w", err)
		}
		for ts, a := range buckets {
			if ts+b.step > now.Unix() {
				continue /* still open: the 5m rows carry it until it ends */
			}
			provisional := 0
			if float64(a.n)*float64(chainBaseStep) < chainSettledCoverage*float64(b.step) {
				provisional = 1
			}
			if _, err := tx.Exec(`INSERT INTO price_candles
				(timeframe, ts, source, open, high, low, close, volume, fetched_at, trades, carried, provisional)
				VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?, NULL, 0, ?)
				ON CONFLICT(timeframe, ts, source) DO UPDATE SET
					open = excluded.open, high = excluded.high, low = excluded.low,
					close = excluded.close, fetched_at = excluded.fetched_at,
					provisional = excluded.provisional`,
				b.tf, ts, sourceChain, a.open, a.high, a.low, a.close, now.Unix(), provisional); err != nil {
				return fmt.Errorf("chain rollup: %w", err)
			}
		}
	}
	return nil
}
