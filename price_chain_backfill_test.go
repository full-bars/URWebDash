package main

import (
	"database/sql"
	"testing"
	"time"
)

/*
seedChainBackfill lays down the block map, a TAO series and one existing

	chain row so a plan has something to work against
*/
func seedChainBackfill(t *testing.T, now time.Time) *sql.DB {
	t.Helper()
	db := testDB(t)
	if err := ensureServedSchema(db); err != nil {
		t.Fatalf("served schema: %v", err)
	}
	if err := ensurePriceArchiveSchema(db); err != nil {
		t.Fatalf("price schema: %v", err)
	}
	if err := ensureTaoPriceSchema(db); err != nil {
		t.Fatalf("tao schema: %v", err)
	}
	// one hour of blocks at 12s each, ending now
	oldMs := now.Add(-time.Hour).UnixMilli()
	newMs := now.UnixMilli()
	for _, s := range []struct {
		ms    int64
		block int64
	}{{oldMs, 1_000_000}, {newMs, 1_000_300}} {
		if _, err := db.Exec(`INSERT INTO block_samples
			(as_of_millis, block_number, block_bytes, fetched_at) VALUES (?, ?, 0, '')`,
			s.ms, s.block); err != nil {
			t.Fatalf("block sample: %v", err)
		}
	}
	// a TAO/USD candle every 30 minutes across the same hour
	for i := 0; i < 4; i++ {
		ts := now.Add(-time.Duration(i) * 30 * time.Minute).Unix()
		if _, err := db.Exec(`INSERT INTO tao_price_candles
			(timeframe, ts, source, endpoint, kind, open, high, low, close, fetched_at, carried, granularity)
			VALUES ('30m', ?, 'coingecko', '', 'OHLC candle', 185, 186, 184, 185.5, ?, 0, 1800)`,
			ts-ts%1800, now.Unix()); err != nil {
			t.Fatalf("tao candle: %v", err)
		}
	}
	return db
}

// The planner lists closed slots with no chain row, each with a block inside the
// measured map and the TAO rate stored for that slot.
func TestPlanChainBackfillListsMissingSlots(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	db := seedChainBackfill(t, now)
	// the newest slot already has a chain row
	slot := now.Unix() - now.Unix()%300 - 300
	if err := storeChainBackfill(db, slot, 0.72, now); err != nil {
		t.Fatalf("seed row: %v", err)
	}

	points, err := planChainBackfill(db, now, 12, 300)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(points) != 11 {
		t.Fatalf("planned %d slots, want 11 (12 minus the one already stored)", len(points))
	}
	for _, p := range points {
		if p.Slot >= slot {
			t.Fatalf("slot %d should already be stored", p.Slot)
		}
		if p.Block <= 0 || p.Block > 1_000_300 {
			t.Fatalf("block %d outside the measured map", p.Block)
		}
		if p.TAOUSD <= 0 {
			t.Fatalf("slot %d has no TAO rate", p.Slot)
		}
	}
	// oldest first, so a partial run fills the oldest hole first
	if !(points[0].Slot < points[len(points)-1].Slot) {
		t.Fatal("plan should be ordered oldest first")
	}
}

// A slot with no stored TAO rate is left out rather than filled at a guessed rate.
func TestPlanChainBackfillSkipsSlotsWithoutARate(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	db := seedChainBackfill(t, now)
	if _, err := db.Exec(`DELETE FROM tao_price_candles`); err != nil {
		t.Fatalf("clear rates: %v", err)
	}
	points, err := planChainBackfill(db, now, 12, 300)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(points) != 0 {
		t.Fatalf("planned %d slots with no TAO rate stored", len(points))
	}
}

// Without two block samples there is no measured map, and nothing is planned.
func TestPlanChainBackfillNeedsABlockMap(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	db := seedChainBackfill(t, now)
	if _, err := db.Exec(`DELETE FROM block_samples`); err != nil {
		t.Fatalf("clear map: %v", err)
	}
	points, err := planChainBackfill(db, now, 12, 300)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if len(points) != 0 {
		t.Fatalf("planned %d slots without a block map", len(points))
	}
}

// A backfilled row is a settled single-observation candle and never overwrites
// a row the sampler wrote.
func TestStoreChainBackfillWritesOnce(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	db := seedChainBackfill(t, now)
	slot := now.Unix() - now.Unix()%300 - 300
	if err := storeChainBackfill(db, slot, 0.71, now); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := storeChainBackfill(db, slot, 0.99, now); err != nil {
		t.Fatalf("second write: %v", err)
	}
	c, ok := chainCandle(t, db, "5m", slot)
	if !ok {
		t.Fatal("no row written")
	}
	if c.Open != 0.71 || c.High != 0.71 || c.Low != 0.71 || c.Close != 0.71 {
		t.Fatalf("candle = %+v, want a single-observation candle at 0.71", c)
	}
	if c.Provisional {
		t.Fatal("a backfilled slot is closed, so it must not be provisional")
	}
}

// Slots older than the measured block map are not planned: the projection would
// be extrapolation, not a measurement.
func TestPlanChainBackfillRejectsSlotsOlderThanTheMap(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	db := seedChainBackfill(t, now)                    // the map spans one hour
	points, err := planChainBackfill(db, now, 48, 300) // four hours requested
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	oldestSample := now.Add(-time.Hour).Unix()
	for _, p := range points {
		if p.Slot+300 < oldestSample {
			t.Fatalf("slot %d closes before the measured map (%d)", p.Slot, oldestSample)
		}
	}
}

// A TAO candle that closes after the slot describes a later market and must not
// price it.
func TestTaoUSDAtNeedsACandleThatClosed(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	db := seedChainBackfill(t, now)
	if _, err := db.Exec(`DELETE FROM tao_price_candles`); err != nil {
		t.Fatalf("clear: %v", err)
	}
	// a 30m candle that opens 10 minutes before the slot and closes 20 after it
	open := now.Unix() - 600
	if _, err := db.Exec(`INSERT INTO tao_price_candles
		(timeframe, ts, source, endpoint, kind, open, high, low, close, fetched_at, carried, granularity)
		VALUES ('30m', ?, 'coingecko', '', 'OHLC candle', 185, 186, 184, 185.5, ?, 0, 1800)`,
		open, now.Unix()); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, ok, err := taoUSDAt(db, now.UnixMilli()); err != nil || ok {
		t.Fatalf("rate for a slot inside an open candle: ok=%v err=%v", ok, err)
	}
	// the same candle prices a slot that starts after it closed
	if rate, ok, err := taoUSDAt(db, (open+1800+300)*1000); err != nil || !ok || rate != 185.5 {
		t.Fatalf("rate after the close: %v %v %v", rate, ok, err)
	}
}

// A broken block map read is an error, not an empty plan: a silent nil would
// hide a database problem behind "nothing to do".
func TestPlanChainBackfillReturnsReadErrors(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	db := seedChainBackfill(t, now)
	if _, err := db.Exec(`DROP TABLE block_samples`); err != nil {
		t.Fatalf("drop: %v", err)
	}
	if _, err := planChainBackfill(db, now, 12, 300); err == nil {
		t.Fatal("a missing block_samples table was reported as an empty plan")
	}
}
