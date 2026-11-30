package main

// Regression test for the PR 50 CodeRabbit finding on the run's asked starts:
// a daily candle and an hourly candle can start at the same midnight, so a
// daily request that left its candle pending must not suppress the hourly
// candle when another fill rebuilds the plan. The same timeframe's start stays
// suppressed, and another source's request never suppresses this source.

import (
	"testing"
	"time"
)

// A start asked for in one timeframe is still work in another one at the same
// timestamp; the same source and timeframe's start is not asked twice.
func TestAskedStartsAreScopedToSourceAndTimeframe(t *testing.T) {
	db := priceArchiveDB(t)
	midnight := slotH(1) /* 2026-11-28 00:00: a start of both timeframes */
	gaps := map[string][]gapRun{
		"1d": {{From: midnight, To: midnight, End: midnight + 86400, Slots: 1}},
		"1h": {{From: midnight, To: midnight, End: midnight + 3600, Slots: 1}},
	}
	src := gapSource{name: sourceBittensorAI, maxSlots: 1,
		timeframes: map[string]bool{"1d": true, "1h": true}}
	run := &gapFillRun{}
	asked := run.askedStarts()
	asked[askedSlot{source: sourceBittensorAI, tf: "1d", ts: midnight}] = true

	/* the daily request leaves its candle missing; the hourly candle at the
	   same midnight was never asked for and is still work */
	work := rankSourceWindows(db, src, gaps, asked)
	if len(work) != 1 || work[0].tf != "1h" || work[0].from != midnight {
		t.Fatalf("work = %+v, want only the hourly start the daily request never asked for", work)
	}

	/* the hourly request for the same start suppresses it: the window this
	   run already spent a request on is not asked again */
	asked[askedSlot{source: sourceBittensorAI, tf: "1h", ts: midnight}] = true
	if work := rankSourceWindows(db, src, gaps, asked); len(work) != 0 {
		t.Fatalf("work = %+v, want the hourly start suppressed once it was asked", work)
	}

	/* another source's request for the same start suppresses nothing here */
	other := &gapFillRun{}
	other.askedStarts()[askedSlot{source: sourceTaostats, tf: "1h", ts: midnight}] = true
	if work := rankSourceWindows(db, src, gaps, other.Asked); len(work) != 2 {
		t.Fatalf("work = %+v, want both timeframes after another source's request", work)
	}
}

// A daily request that leaves its candle pending must not suppress the hourly
// candle at the same midnight after another fill forces a rebuild: the hourly
// start was never asked for, so the run must spend a request on it.
func TestGapFillAsksTheHourlyStartADailyRequestShares(t *testing.T) {
	dailyAndHourlyWindow(t)
	db := priceArchiveDB(t)
	/* 00:45 puts the daily window's last start at the midnight the hourly
	   window starts at, so the two timeframes share that timestamp */
	clock := func() time.Time { return keysNow.Add(45 * time.Minute) }
	nov26 := keysNow.AddDate(0, 0, -3).Unix()
	if _, err := storeCandles(db, "1d", 86400,
		[]priceCandle{{T: nov26, Open: 1, High: 1, Low: 1, Close: 1}}, keysNow); err != nil {
		t.Fatal(err)
	}
	/* the hourly gap is the two starts at the shared midnight */
	var have []int
	for n := 3; n <= 24; n++ {
		have = append(have, n)
	}
	storeHours(t, db, have...)
	var asked []askedSlot
	src := gapSource{name: sourceBittensorAI, refresh: true, maxSlots: 2,
		timeframes: map[string]bool{"1d": true, "1h": true},
		fetch: func(w fillWindow, ask func() error) (fillResult, error) {
			if w.TF == "1h" && w.To > w.From {
				/* the warmer stores the second start while the run waits */
				storeHours(t, db, 2)
			}
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			asked = append(asked, askedSlot{source: sourceBittensorAI, tf: w.TF, ts: w.From})
			if w.TF == "1d" {
				/* the source holds both intervals, but their rows can still change */
				return fillResult{Pending: []int64{w.From, w.To}}, nil
			}
			return fillResult{Candles: []priceCandle{{T: w.From, Open: 2, High: 3, Low: 1, Close: 2}}}, nil
		}}
	run, err := runGapFill(db, []gapSource{src}, clock, noSleep)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	nov27 := keysNow.AddDate(0, 0, -2).Unix()
	if len(asked) != 2 ||
		asked[0] != (askedSlot{source: sourceBittensorAI, tf: "1d", ts: nov27}) ||
		asked[1] != (askedSlot{source: sourceBittensorAI, tf: "1h", ts: slotH(1)}) {
		t.Fatalf("asked %+v with %d requests, want the hourly start %d after the daily one",
			asked, run.Requests, slotH(1))
	}
	if !run.Asked[askedSlot{source: sourceBittensorAI, tf: "1h", ts: slotH(1)}] {
		t.Fatal("the hourly request was not recorded as asked for its timeframe")
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM price_candles WHERE timeframe = '1h' AND ts = ?`,
		slotH(1)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("the hourly start holds %d rows, want the one the run asked for", n)
	}
	/* a pending daily start is not a "no row" answer: it stays missing and
	   askable, so only the seeded daily row is stored */
	if err := db.QueryRow(`SELECT count(*) FROM price_candles WHERE timeframe = '1d'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("the archive holds %d daily rows, want only the seeded one", n)
	}
}
