package main

// Regression tests for the PR 50 CodeRabbit finding on the archive read: the
// 5-minute archive grows to about 105,000 rows per source per year, so an
// interactive request must read a bounded window of intervals instead of the
// whole timeframe. before= pages the older starts, so the full history stays
// reachable without one unbounded read.

import (
	"strconv"
	"testing"
	"time"
)

func TestPriceArchiveReadIsBounded(t *testing.T) {
	/* every served timeframe needs a cap, or a new one would silently read
	   nothing (or everything) */
	for tf := range candleSteps {
		if priceArchiveReadSlots[tf] <= 0 {
			t.Fatalf("%s has no archive read cap", tf)
		}
	}
	db := priceArchiveDB(t)
	now := time.Unix(2_000_000_000, 0)
	day := int64(86400)
	slots := priceArchiveReadSlots["1d"]
	total := slots + 105
	base := now.Unix() - int64(total)*day
	candles := make([]priceCandle, 0, total)
	for i := 0; i < total; i++ {
		candles = append(candles, priceCandle{T: base + int64(i)*day, Close: 1 + float64(i)/10000})
	}
	if n, err := storeCandles(db, "1d", day, candles, now); err != nil || n != total {
		t.Fatalf("store: n=%d err=%v, want %d rows", n, err, total)
	}
	/* the newest start also holds a second source, which the bound must keep */
	if _, err := storeSourceCandles(db, sourceBittensorAI, "1d", day,
		[]priceCandle{{T: base + int64(total-1)*day, Close: 1.5}}, now); err != nil {
		t.Fatal(err)
	}

	code, _, p := getArchive(t, db, "?timeframe=1d")
	if code != 200 || p.Count != slots || len(p.Candles) != slots {
		t.Fatalf("default read: code=%d count=%d candles=%d, want the newest %d starts",
			code, p.Count, len(p.Candles), slots)
	}
	wantFirst := base + int64(total-slots)*day
	if p.Candles[0].T != wantFirst {
		t.Fatalf("oldest served start = %d, want %d", p.Candles[0].T, wantFirst)
	}
	if last := p.Candles[len(p.Candles)-1]; last.T != base+int64(total-1)*day {
		t.Fatalf("newest served start = %d, want the newest stored start", last.T)
	}

	/* the older starts are still reachable by paging */
	code, _, older := getArchive(t, db, "?timeframe=1d&before="+strconv.FormatInt(wantFirst, 10))
	if code != 200 || older.Count != total-slots || older.Candles[0].T != base {
		t.Fatalf("paged read: code=%d count=%d first=%d, want the %d starts before %d",
			code, older.Count, older.Candles[0].T, total-slots, wantFirst)
	}

	/* a caller may ask for fewer starts */
	if _, _, few := getArchive(t, db, "?timeframe=1d&limit=10"); few.Count != 10 ||
		few.Candles[0].T != base+int64(total-10)*day {
		t.Fatalf("limit=10: %+v", few)
	}

	/* view=all keeps every source row of the served starts */
	_, _, all := getArchive(t, db, "?timeframe=1d&view=all&limit=1")
	if all.Count != 2 || len(all.Candles) != 2 {
		t.Fatalf("view=all limit=1: %d rows, want both sources of the newest start", all.Count)
	}

	/* a bad bound is a client error, not an unbounded read */
	if code, _, _ := getArchive(t, db, "?timeframe=1d&limit=0"); code != 400 {
		t.Fatalf("limit=0: code=%d, want 400", code)
	}
	if code, _, _ := getArchive(t, db, "?timeframe=1d&before=later"); code != 400 {
		t.Fatalf("before=later: code=%d, want 400", code)
	}
}
