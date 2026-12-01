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

/* the candle sizes to look in; a tie on close time prefers the coarser one */
var reportedPriceTimeframes = []string{"5m", "1h", "4h", "1d"}

/* the oldest close that still counts as the newest completed interval */
const reportedPriceMaxAge = 2 * time.Hour

type reportedPrice struct {
	Close     float64
	Timeframe string
	CandleTs  int64 // candle open time, unix seconds
	FetchedAt int64 // when the archive stored the candle, unix seconds
}

type queryRower interface {
	QueryRow(query string, args ...any) *sql.Row
	Query(query string, args ...any) (*sql.Rows, error)
}

/*
newestClosedCandle returns the newest candle that had closed by now, across the

	candle sizes above. A candle fetched after now is not used: the warmer can
	commit one while an epoch transaction waits for the write lock, and a
	stored epoch price is never revisited. A zero close is not used either. A
	close older than reportedPriceMaxAge no longer is the newest completed
	interval and is skipped, so the price stays unknown instead of hours out of
	date. Two closes at the same instant prefer the coarser interval. The rows
	of the winning interval go through the archive's own cross-source check, so
	an outlier never becomes the price an epoch is recorded at for good; an
	interval the check refuses to serve is skipped. ok is false when the archive
	holds no such candle (or no archive table exists yet): the price then stays
	unknown.
*/
func newestClosedCandle(q queryRower, now time.Time) (reportedPrice, bool) {
	cutoff := now.Add(-reportedPriceMaxAge).Unix()
	var best reportedPrice
	var bestClose int64
	found := false
	for _, tf := range reportedPriceTimeframes {
		step := candleSteps[tf]
		var ts int64
		err := q.QueryRow(`SELECT COALESCE(MAX(ts), 0) FROM price_candles
			WHERE timeframe = ? AND ts + ? <= ? AND carried = 0 AND close > 0 AND fetched_at <= ?`,
			tf, step, now.Unix(), now.Unix()).Scan(&ts)
		if err != nil {
			/* a read failure must not block the epoch itself from being stored */
			log.Printf("epoch price: read %s candle: %v", tf, err)
			return reportedPrice{}, false
		}
		if ts <= 0 {
			continue
		}
		rows, err := candleRowsAt(q, tf, ts, now)
		if err != nil {
			log.Printf("epoch price: read %s interval %d: %v", tf, ts, err)
			return reportedPrice{}, false
		}
		/* the served row is the best-ranked one the archive will actually
		   show: a stale, carried or outlier row is never this epoch's price */
		_, chosen, ok := validateSlot(rows, tf, now)
		if !ok || chosen < 0 || chosen >= len(rows) {
			continue
		}
		p := reportedPrice{Close: rows[chosen].Close, Timeframe: tf, CandleTs: ts,
			FetchedAt: rows[chosen].FetchedAt}
		closed := p.CandleTs + step
		if closed < cutoff {
			continue
		}
		if !found || closed > bestClose ||
			(closed == bestClose && candleSteps[tf] > candleSteps[best.Timeframe]) {
			best, bestClose, found = p, closed, true
		}
	}
	return best, found
}

/*
candleRowsAt reads every usable row of one closed interval, in source order.

	A carried row and a zero close are left out, so the cell can only be served
	from a real traded close.
*/
func candleRowsAt(q queryRower, tf string, ts int64, now time.Time) ([]priceCandle, error) {
	rows, err := q.Query(`SELECT source, close, fetched_at FROM price_candles
		WHERE timeframe = ? AND ts = ? AND carried = 0 AND close > 0 AND fetched_at <= ?
		ORDER BY source ASC`, tf, ts, now.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []priceCandle{}
	for rows.Next() {
		c := priceCandle{Timeframe: tf, T: ts}
		if err := rows.Scan(&c.Source, &c.Close, &c.FetchedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

/*
alphaWasUnreported tells whether an epoch row exists with no alpha yet. It is

	the narrow case: the poller saw the epoch before its amount was reported.
	A first-seen epoch is judged in storeEpochs, which knows whether the table
	already held epochs before this poll.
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
