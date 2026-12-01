package main

// Backfilling chain-sampled candles.
//
// The live sampler only writes while the process runs, so every restart and
// every upgrade leaves a hole in the 5m series. The chain can be read at a past
// block, and the dashboard already stores a keyless TAO/USD series, so a past
// alpha price in USD is two real observations multiplied:
//
//	alpha_usd(t) = SwapRuntimeApi_current_alpha_price(netuid) at block(t) * tao_usd(t)
//
// Nothing here is interpolated in price, and a slot whose TAO/USD rate is not
// stored is left alone rather than filled with today's rate.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"time"
)

/* how many closed 5m slots one backfill pass may fill */
const chainBackfillSlots = 288

/* the pause between two chain reads, so a backfill never looks like a burst */
const chainBackfillPause = 250 * time.Millisecond

/* how often the backfill looks for holes while the process runs */
const chainBackfillEvery = 10 * time.Minute

/* one slot to read from the chain */
type chainBackfillPoint struct {
	Slot   int64
	Block  int64
	TAOUSD float64
}

/*
planChainBackfill lists the closed 5m slots that have no chain row, with the
block that covers each one and the TAO/USD rate stored for it.

	The block map is measured, not assumed: two served-bytes samples give block
	numbers with their own timestamps, and the rate between them places any slot
	in between. The TAO/USD rate is the newest stored candle at or before the
	slot's close, and a slot with no rate within six hours is left out.
*/
func planChainBackfill(db *sql.DB, now time.Time, slots int, step int64) ([]chainBackfillPoint, error) {
	if db == nil || slots <= 0 || step <= 0 {
		return nil, nil
	}
	var bOld, tOld, bNew, tNew int64
	if err := db.QueryRow(`SELECT block_number, as_of_millis FROM block_samples
		WHERE as_of_millis >= ? ORDER BY as_of_millis ASC LIMIT 1`,
		now.Add(-48*time.Hour).UnixMilli()).Scan(&bOld, &tOld); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil /* no measured block map: nothing to plan against */
		}
		return nil, fmt.Errorf("chain backfill block map: %w", err)
	}
	if err := db.QueryRow(`SELECT block_number, as_of_millis FROM block_samples
		ORDER BY as_of_millis DESC LIMIT 1`).Scan(&bNew, &tNew); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("chain backfill block map: %w", err)
	}
	spanBlocks, spanMillis := bNew-bOld, tNew-tOld
	if spanBlocks <= 0 || spanMillis <= 0 {
		return nil, nil
	}
	blocksPerMilli := float64(spanBlocks) / float64(spanMillis)

	last := now.Unix() - now.Unix()%step - step
	first := last - int64(slots-1)*step
	have := map[int64]bool{}
	rows, err := db.Query(`SELECT ts FROM price_candles WHERE timeframe = '5m' AND source = ? AND ts >= ?`,
		sourceChain, first)
	if err != nil {
		return nil, fmt.Errorf("chain backfill plan: %w", err)
	}
	for rows.Next() {
		var ts int64
		if err := rows.Scan(&ts); err != nil {
			rows.Close()
			return nil, fmt.Errorf("chain backfill plan: %w", err)
		}
		have[ts] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("chain backfill plan: %w", err)
	}

	out := make([]chainBackfillPoint, 0, len(have)/2)
	for ts := first; ts <= last; ts += step {
		if have[ts] {
			continue
		}
		/* the block whose timestamp is nearest the slot's close. A slot older
		   than the measured interval is left alone: extrapolating the block
		   map backwards past its own samples is a guess, not a measurement */
		closeMs := (ts + step) * 1000
		if closeMs < tOld {
			continue
		}
		block := bNew - int64(math.Round(float64(tNew-closeMs)*blocksPerMilli))
		if block <= 0 || block > bNew {
			continue
		}
		rate, ok, err := taoUSDAt(db, closeMs)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		out = append(out, chainBackfillPoint{Slot: ts, Block: block, TAOUSD: rate})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slot < out[j].Slot })
	return out, nil
}

/*
taoUSDAt is the newest stored TAO/USD candle at or before millis, within six

	hours: an older rate would be a different market, not this slot's
*/
func taoUSDAt(db *sql.DB, millis int64) (float64, bool, error) {
	const window = int64(6 * time.Hour / time.Millisecond)
	/* the candle must have CLOSED at or before the slot: a 30m candle that
	   opened before it and closes after it describes a later market */
	var rate float64
	err := db.QueryRow(`SELECT close FROM tao_price_candles
		WHERE ts + CASE WHEN granularity > 0 THEN granularity ELSE 1800 END <= ?
		  AND ts + CASE WHEN granularity > 0 THEN granularity ELSE 1800 END >= ?
		  AND close > 0 AND carried = 0
		ORDER BY ts + CASE WHEN granularity > 0 THEN granularity ELSE 1800 END DESC, ts DESC LIMIT 1`,
		millis/1000, (millis-window)/1000).Scan(&rate)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("chain backfill rate: %w", err)
	}
	if !finite(rate) || rate <= 0 {
		return 0, false, nil
	}
	return rate, true, nil
}

/*
storeChainBackfill writes one closed candle from a single observation: open,
high, low and close are the same price, the volume stays unreported, and an
existing row is never overwritten.
*/
func storeChainBackfill(db *sql.DB, slot int64, usd float64, now time.Time) error {
	if db == nil || usd <= 0 || !finite(usd) {
		return nil
	}
	_, err := db.Exec(`INSERT INTO price_candles
		(timeframe, ts, source, open, high, low, close, volume, fetched_at, trades, carried, provisional)
		VALUES ('5m', ?, ?, ?, ?, ?, ?, 0, ?, NULL, 0, 0)
		ON CONFLICT(timeframe, ts, source) DO NOTHING`,
		slot, sourceChain, usd, usd, usd, usd, now.Unix())
	if err != nil {
		return fmt.Errorf("chain backfill write: %w", err)
	}
	return nil
}

/* archiveEndpoint is the endpoint that keeps past state, which a backfill needs */
func archiveEndpoint() (rpcEndpoint, bool) {
	for _, ep := range rpcEndpoints {
		if ep.Archive {
			return ep, true
		}
	}
	return rpcEndpoint{}, false
}

/*
runChainBackfill fills the closed slots the sampler missed. It stops after three
consecutive failures rather than walking a pruned range, and it never touches a
slot that already has a chain row.
*/
func runChainBackfill(db *sql.DB, now func() time.Time) (int, error) {
	ep, ok := archiveEndpoint()
	if !ok {
		return 0, nil
	}
	points, err := planChainBackfill(db, now(), chainBackfillSlots, 300)
	if err != nil || len(points) == 0 {
		return 0, err
	}
	written, fails := 0, 0
	for _, p := range points {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		alphaTAO, aerr := alphaAtBlock(ctx, ep, p.Block)
		cancel()
		if aerr != nil {
			fails++
			if fails >= 3 {
				return written, fmt.Errorf("chain backfill stopped after three failures: %w", aerr)
			}
			continue
		}
		fails = 0
		if err := storeChainBackfill(db, p.Slot, alphaTAO*p.TAOUSD, now()); err != nil {
			return written, err
		}
		written++
		time.Sleep(chainBackfillPause)
	}
	return written, nil
}

/*
alphaAtBlock reads the pool price at one past block over a short-lived
connection. The block hash is requested explicitly: an endpoint that has pruned
the state answers a call without a hash with head state, which would quietly
backfill today's price into a past slot.
*/
func alphaAtBlock(ctx context.Context, ep rpcEndpoint, block int64) (float64, error) {
	conn, err := wsDial(ctx, ep.URL, 15*time.Second)
	if err != nil {
		return 0, fmt.Errorf("dial %s: %w", ep.Label, err)
	}
	defer conn.close()

	var hash string
	if err := conn.call(ctx, "chain_getBlockHash", []any{block}, &hash); err != nil {
		return 0, fmt.Errorf("chain_getBlockHash %d: %w", block, err)
	}
	if !blockHashRe.MatchString(hash) {
		return 0, fmt.Errorf("block %d has no hash: state pruned or not found", block)
	}
	var res string
	if err := conn.call(ctx, "state_call",
		[]any{"SwapRuntimeApi_current_alpha_price", scaleU16(snNetuid), hash}, &res); err != nil {
		return 0, fmt.Errorf("state_call at %d: %w", block, err)
	}
	return decodeAlphaPrice(res)
}

/*
runChainBackfillLoop keeps filling while the process runs. A slot skipped for
want of a stored TAO rate becomes fillable once that rate arrives, and a long
uptime can still lose slots to a dead sampler; one startup pass would leave both
cases empty until the next restart.
*/
func runChainBackfillLoop(db *sql.DB, now func() time.Time, logf func(string, ...any)) {
	first := true
	for {
		n, err := runChainBackfill(db, now)
		switch {
		case err != nil:
			logf("[price] chain backfill: %v\n", err)
		case n > 0:
			logf("[price] chain backfill: %d five-minute candles\n", n)
		}
		first = false
		_ = first
		time.Sleep(chainBackfillEvery)
	}
}
