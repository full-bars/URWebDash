package main

// Alpha price when an epoch's payout amount is first reported.
//
// The exact price at which the chain paid an epoch cannot be rebuilt later.
// What the dashboard can do is note the newest closed candle from the price
// archive at the moment the coordinator first reports the epoch's alpha. That
// is stored once per epoch and never changed, so it is labelled "price when
// reported" and never "payout price".

import (
	"database/sql"
	"errors"
	"log"
	"time"
)

const epochReportedPriceSchema = `CREATE TABLE IF NOT EXISTS epoch_reported_price (
	epoch INTEGER PRIMARY KEY,
	close REAL NOT NULL,
	timeframe TEXT NOT NULL,
	candle_ts INTEGER NOT NULL,
	fetched_at INTEGER NOT NULL,
	recorded_at INTEGER NOT NULL
)`

/* the candle sizes to look in, finest useful one first */
var reportedPriceTimeframes = []string{"1h", "5m", "1d"}

type reportedPrice struct {
	Close     float64
	Timeframe string
	CandleTs  int64 // candle open time, unix seconds
	FetchedAt int64 // when the archive stored the candle, unix seconds
}

type queryRower interface {
	QueryRow(query string, args ...any) *sql.Row
}

/*
newestClosedCandle returns the newest candle that had closed by now, from the

	first timeframe that has one. A candle fetched after now is not used: the
	warmer can commit one while an epoch transaction waits for the write lock,
	and a stored epoch price is never revisited. A zero close is not used
	either. ok is false when the archive holds no such candle (or no archive
	table exists yet): the price then stays unknown.
*/
func newestClosedCandle(q queryRower, now time.Time) (reportedPrice, bool) {
	for _, tf := range reportedPriceTimeframes {
		p := reportedPrice{Timeframe: tf}
		err := q.QueryRow(`SELECT close, ts, fetched_at FROM price_candles
			WHERE timeframe = ? AND ts + ? <= ? AND carried = 0 AND close > 0 AND fetched_at <= ?
			ORDER BY ts DESC, CASE source WHEN 'bittensor.ai' THEN 0 WHEN 'taostats' THEN 1 ELSE 2 END LIMIT 1`,
			tf, candleSteps[tf], now.Unix(), now.Unix()).Scan(&p.Close, &p.CandleTs, &p.FetchedAt)
		if err == nil {
			return p, true
		}
		if !errors.Is(err, sql.ErrNoRows) {
			/* a read failure must not block the epoch itself from being stored */
			log.Printf("epoch price: read %s candle: %v", tf, err)
			return reportedPrice{}, false
		}
	}
	return reportedPrice{}, false
}

/*
alphaWasUnreported tells whether an epoch row exists with no alpha yet. An

	epoch seen for the first time with its alpha already set is history from
	before this dashboard watched it, so it is not a transition.
*/
func alphaWasUnreported(q queryRower, epoch int64) (bool, error) {
	var alpha sql.NullInt64
	err := q.QueryRow(`SELECT alpha_rao FROM epoch_stats WHERE epoch = ?`, epoch).Scan(&alpha)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return !alpha.Valid, nil
}

type txExecer interface {
	queryRower
	Exec(query string, args ...any) (sql.Result, error)
}

/* recordReportedPrice keeps the first observation only */
func recordReportedPrice(tx txExecer, epoch int64, now time.Time) error {
	p, ok := newestClosedCandle(tx, now)
	if !ok {
		return nil
	}
	_, err := tx.Exec(`INSERT OR IGNORE INTO epoch_reported_price
		(epoch, close, timeframe, candle_ts, fetched_at, recorded_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		epoch, p.Close, p.Timeframe, p.CandleTs, p.FetchedAt, now.Unix())
	return err
}
