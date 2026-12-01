package main

import (
	"database/sql"
	"testing"
	"time"
)

/* a slot boundary to build the samples on */
var chainT0 = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

func chainCandle(t *testing.T, db *sql.DB, tf string, ts int64) (priceCandle, bool) {
	t.Helper()
	row := db.QueryRow(`SELECT open, high, low, close, provisional FROM price_candles
		WHERE timeframe = ? AND ts = ? AND source = ?`, tf, ts, sourceChain)
	var c priceCandle
	var prov int64
	if err := row.Scan(&c.Open, &c.High, &c.Low, &c.Close, &prov); err != nil {
		return c, false
	}
	c.Provisional = prov != 0
	return c, true
}

// One open candle takes every sample in its interval: the open stays the first
// sample, the wick widens, the close follows, and the row stays provisional
// until the next interval starts.
func TestChainSamplesBuildOneOpenCandle(t *testing.T) {
	t.Setenv("PRICE_RPC", "")
	chainLastSlot, chainLastPrice = 0, 0
	db := priceArchiveDB(t)

	for i, p := range []float64{1.00, 1.20, 0.90} {
		if err := recordChainSample(db, chainT0.Add(time.Duration(i)*60*time.Second), p); err != nil {
			t.Fatalf("sample %d: %v", i, err)
		}
	}
	c, ok := chainCandle(t, db, "5m", chainT0.Unix())
	if !ok {
		t.Fatal("no 5m row written")
	}
	if c.Open != 1.00 || c.High != 1.20 || c.Low != 0.90 || c.Close != 0.90 {
		t.Fatalf("candle = %+v, want open 1.00 high 1.20 low 0.90 close 0.90", c)
	}
	if !c.Provisional {
		t.Fatal("the open interval's candle must stay provisional")
	}

	/* the next interval closes the first one */
	if err := recordChainSample(db, chainT0.Add(5*time.Minute+5*time.Second), 1.10); err != nil {
		t.Fatalf("next slot: %v", err)
	}
	if c, ok := chainCandle(t, db, "5m", chainT0.Unix()); !ok || c.Provisional {
		t.Fatalf("closed slot = %+v ok=%v, want it settled", c, ok)
	}
	if c, ok := chainCandle(t, db, "5m", chainT0.Add(5*time.Minute).Unix()); !ok || !c.Provisional || c.Open != 1.10 {
		t.Fatalf("new slot = %+v ok=%v, want an open candle at 1.10", c, ok)
	}
}

// The 5m rows roll up into the coarser intervals once those end, and a bucket
// that only part of the samples cover is stored provisional rather than passed
// off as a settled candle.
func TestChainRollupWritesSettledAndPartialBuckets(t *testing.T) {
	t.Setenv("PRICE_RPC", "")
	chainLastSlot, chainLastPrice = 0, 0
	db := priceArchiveDB(t)

	hour := chainT0
	/* a full hour of samples, one per slot, then one in the next hour */
	for i := 0; i < 12; i++ {
		if err := recordChainSample(db, hour.Add(time.Duration(i)*5*time.Minute+time.Second), float64(100+i)); err != nil {
			t.Fatalf("sample %d: %v", i, err)
		}
	}
	if err := recordChainSample(db, hour.Add(time.Hour+time.Second), 200); err != nil {
		t.Fatalf("next hour: %v", err)
	}
	c, ok := chainCandle(t, db, "1h", hour.Unix())
	if !ok {
		t.Fatal("no 1h row rolled up")
	}
	if c.Provisional {
		t.Fatalf("1h row = %+v, want settled after a full hour of samples", c)
	}
	if c.Open != 100 || c.Close != 111 || c.High != 111 || c.Low != 100 {
		t.Fatalf("1h candle = %+v, want open 100 close 111", c)
	}

	/* three slots of another hour: the bucket exists but is not settled */
	chainLastSlot, chainLastPrice = 0, 0
	late := hour.Add(4 * time.Hour)
	for i := 0; i < 3; i++ {
		if err := recordChainSample(db, late.Add(time.Duration(i)*5*time.Minute+time.Second), float64(300+i)); err != nil {
			t.Fatalf("late sample %d: %v", i, err)
		}
	}
	if err := recordChainSample(db, late.Add(time.Hour+time.Second), 400); err != nil {
		t.Fatalf("late next hour: %v", err)
	}
	pc, ok := chainCandle(t, db, "1h", late.Unix())
	if !ok {
		t.Fatal("no 1h row for the partial hour")
	}
	if !pc.Provisional {
		t.Fatalf("partial 1h row = %+v, want it provisional", pc)
	}
}

// The switch that turns the RPC path off stops the archive growing from it.
func TestChainSamplingHonoursTheOffSwitch(t *testing.T) {
	chainLastSlot, chainLastPrice = 0, 0
	db := priceArchiveDB(t)
	t.Setenv("PRICE_RPC", "off")
	if err := recordChainSample(db, chainT0, 1.0); err != nil {
		t.Fatalf("off switch: %v", err)
	}
	if _, ok := chainCandle(t, db, "5m", chainT0.Unix()); ok {
		t.Fatal("a row was written with PRICE_RPC=off")
	}
}

// A provisional row reaches the archive read with its flag set, so the chart
// can tell it from a settled candle.
func TestArchiveReadKeepsProvisional(t *testing.T) {
	t.Setenv("PRICE_RPC", "")
	chainLastSlot, chainLastPrice = 0, 0
	db := priceArchiveDB(t)
	if err := recordChainSample(db, chainT0.Add(time.Second), 1.25); err != nil {
		t.Fatalf("sample: %v", err)
	}
	rows, err := readCandles(db, "5m")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	found := false
	for _, c := range rows {
		if c.Source == sourceChain && c.T == chainT0.Unix() {
			found = true
			if !c.Provisional {
				t.Fatalf("row = %+v, want provisional=true after the read", c)
			}
		}
	}
	if !found {
		t.Fatal("the chain row was not read back")
	}
}

// A refresh that fails serves the cached quote with its age and no error: that
// old observation is not a sample of the interval open now.
func TestArchiveLiveQuoteSkipsAStaleQuote(t *testing.T) {
	t.Setenv("PRICE_RPC", "")
	chainLastSlot, chainLastPrice = 0, 0
	db := priceArchiveDB(t)
	doc := priceDoc{AlphaUSD: 1.25}
	if err := archiveLiveQuote(db, chainT0, doc, liveSampleMaxAge+time.Second); err != nil {
		t.Fatalf("stale quote: %v", err)
	}
	if _, ok := chainCandle(t, db, "5m", chainT0.Unix()); ok {
		t.Fatal("a stale quote was archived as a fresh sample")
	}
	if err := archiveLiveQuote(db, chainT0, doc, time.Second); err != nil {
		t.Fatalf("fresh quote: %v", err)
	}
	if _, ok := chainCandle(t, db, "5m", chainT0.Unix()); !ok {
		t.Fatal("a fresh quote was not archived")
	}
}
