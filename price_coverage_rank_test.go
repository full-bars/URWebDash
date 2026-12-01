package main

// Regression tests for the PR 50 CodeRabbit findings on the price archive's
// gap filler: a row the window cannot place is a malformed answer, not a "no
// row" answer, and the grid check runs to the end of the last interval; the
// retry priority belongs to the request window the source will actually ask,
// not to the whole gap; the plan is rebuilt from the live gaps when another
// fill changes a window under it, and a window a request was already sent for
// is not asked again in the same run.

import (
	"testing"
	"time"
)

/* dailyAndHourlyWindow limits the expected windows to three days and the capture's 24 hours */
func dailyAndHourlyWindow(t *testing.T) {
	t.Helper()
	os, oo := coverageSlots, coverageOrder
	coverageSlots, coverageOrder = map[string]int{"1d": 3, "1h": 24}, []string{"1d", "1h"}
	t.Cleanup(func() { coverageSlots, coverageOrder = os, oo })
}

/* firstDaily is the first expected daily start of the three-day test window */
func firstDaily(t *testing.T) int64 {
	t.Helper()
	first, _, ok := coverageWindow("1d", keysNow)
	if !ok {
		t.Fatal("no 1d coverage window")
	}
	return first
}

// A row inside the requested window that cannot be assigned to one of its
// starts is a malformed answer, not an empty one: no start of that answer is
// recorded as a durable "no row", so a source that corrects the timestamp is
// asked again. An explicit empty list stays a real answer, and a row outside
// the window is not an answer for it at all.
func TestGapFillDoesNotRecordAnOffGridAnswerAsNoRow(t *testing.T) {
	db := priceArchiveDB(t)
	now := func() time.Time { return keysNow }
	w := fillWindow{TF: "1h", Step: 3600, From: slotH(8), To: slotH(9)}
	run := &gapFillRun{Stored: map[string]int{}, Disabled: map[string]string{}}
	src := gapSource{name: sourceBittensorAI, refresh: true, maxSlots: 10,
		timeframes: map[string]bool{"1h": true},
		fetch: func(w fillWindow, ask func() error) (fillResult, error) {
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			/* the second hourly row sits 30 minutes past its slot, still
			   inside the requested window but off the interval grid */
			return fillResult{Candles: []priceCandle{
				{T: w.From, Open: 2, High: 3, Low: 1, Close: 2},
				{T: w.From + w.Step/2, Open: 2, High: 3, Low: 1, Close: 2},
			}}, nil
		}}
	if _, err := fillOne(db, src, w, now, noSleep, run); err == nil {
		t.Fatal("an off-grid row inside the window was accepted")
	}
	if n := countCandles(t, db, "1h"); n != 0 {
		t.Fatalf("the archive holds %d rows from a malformed answer, want none", n)
	}
	var checks int
	if err := db.QueryRow(`SELECT count(*) FROM price_slot_checks WHERE timeframe = '1h' AND source = ?`,
		sourceBittensorAI).Scan(&checks); err != nil {
		t.Fatal(err)
	}
	if checks != 0 {
		t.Fatalf("%d starts of a malformed answer were recorded as no-row answers", checks)
	}
	/* the answer takes the failed-request path, so the source is named as the
	   one that sent it */
	if st := stateOf(t, db, sourceBittensorAI); st.State != stateError {
		t.Fatalf("source state = %q, want the malformed answer recorded as an error", st.State)
	}

	/* a pending start the window cannot place is the same malformed answer: a
	   partial row at 10:00:01 must not leave 10:00:00 recorded as "no row" */
	pending := gapSource{name: sourceTaostats, refresh: true, maxSlots: 10,
		timeframes: map[string]bool{"1h": true},
		fetch: func(w fillWindow, ask func() error) (fillResult, error) {
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			return fillResult{Pending: []int64{w.From + w.Step/2}}, nil
		}}
	if _, err := fillOne(db, pending, w, now, noSleep, run); err == nil {
		t.Fatal("an off-grid pending start was accepted")
	}
	if err := db.QueryRow(`SELECT count(*) FROM price_slot_checks WHERE timeframe = '1h' AND source = ?`,
		sourceTaostats).Scan(&checks); err != nil {
		t.Fatal(err)
	}
	if checks != 0 {
		t.Fatal("an off-grid pending start was recorded as a no-row answer")
	}

	/* an off-grid row outside the window is not an answer for it: it is
	   dropped and the two requested starts are stored */
	outside := gapSource{name: sourceGecko, refresh: true, maxSlots: 10,
		timeframes: map[string]bool{"1h": true},
		fetch: func(w fillWindow, ask func() error) (fillResult, error) {
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			return fillResult{Candles: []priceCandle{
				{T: w.From, Open: 2, High: 3, Low: 1, Close: 2},
				{T: w.To, Open: 2, High: 3, Low: 1, Close: 2},
				{T: w.To + w.Step + w.Step/2, Open: 2, High: 3, Low: 1, Close: 2},
			}}, nil
		}}
	got, err := fillOne(db, outside, w, now, noSleep, run)
	if err != nil {
		t.Fatalf("a row outside the window was read as a malformed answer: %v", err)
	}
	if len(got) != 2 || !got[slotH(8)] || !got[slotH(9)] {
		t.Fatalf("stored %v, want both requested starts", got)
	}

	/* an explicit empty list stays a real answer: the start is recorded as
	   asked, so a source that has no row for it is not asked again */
	empty := gapSource{name: sourceBittensorAI, refresh: true, maxSlots: 10,
		timeframes: map[string]bool{"1h": true},
		fetch: func(w fillWindow, ask func() error) (fillResult, error) {
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			return fillResult{}, nil
		}}
	if _, err := fillOne(db, empty, fillWindow{TF: "1h", Step: 3600, From: slotH(10), To: slotH(10)}, now, noSleep, run); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM price_slot_checks WHERE timeframe = '1h' AND ts = ? AND source = ?`,
		slotH(10), sourceBittensorAI).Scan(&checks); err != nil {
		t.Fatal(err)
	}
	if checks != 1 {
		t.Fatal("an explicit empty answer was not recorded as a no-row answer")
	}
}

// The retry priority belongs to the request window, not to the whole gap: with
// one request left, a daily gap whose first window holds only a rejected start
// must not outrank the untried start in its second window.
func TestGapFillRanksTheCappedWindowNotTheWholeGap(t *testing.T) {
	setDailyCap(t, sourceBittensorAI, 4)
	dailyAndHourlyWindow(t)
	db := priceArchiveDB(t)
	first := firstDaily(t)
	slotD := func(n int) int64 { return first + int64(n)*86400 }
	/* the daily window keeps only its last start, so the first two form one
	   gap; the hourly window misses only 03:00 */
	if _, err := storeCandles(db, "1d", 86400,
		[]priceCandle{{T: slotD(2), Open: 1, High: 1, Low: 1, Close: 1}}, keysNow); err != nil {
		t.Fatal(err)
	}
	storeHours(t, db, allButHours(3)...)
	/* the older daily start was rejected, the newer one was never answered for */
	noteSlotRejections(db, sourceBittensorAI, "1d", []int64{slotD(0)}, keysNow.Add(-time.Hour))
	/* one request is left in the allowance */
	for i := 0; i < sourceDailyCap(sourceBittensorAI)-1; i++ {
		if _, err := db.Exec(`INSERT INTO price_source_requests (source, at) VALUES (?, ?)`,
			sourceBittensorAI, keysNow.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	var asked []int64
	src := gapSource{name: sourceBittensorAI, refresh: true, maxSlots: 1,
		timeframes: map[string]bool{"1d": true, "1h": true},
		fetch: func(w fillWindow, ask func() error) (fillResult, error) {
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			asked = append(asked, w.From)
			return fillResult{Candles: []priceCandle{{T: w.From, Open: 2, High: 3, Low: 1, Close: 2}}}, nil
		}}
	run, err := runGapFill(db, []gapSource{src}, func() time.Time { return keysNow }, noSleep)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if run.Requests != 1 || len(asked) != 1 {
		t.Fatalf("requests = %d, asked %v; want the one remaining request spent once", run.Requests, asked)
	}
	if asked[0] != slotD(1) {
		t.Fatalf("asked %d, want the untried daily start %d", asked[0], slotD(1))
	}
}

// The plan is built from the live gaps, so a start another source filled after
// the scan is not work: the next source must not rank the original gap as
// untried and spend its last request on the start it already rejected.
func TestGapFillReranksAfterAnotherSourceChangesTheGap(t *testing.T) {
	setDailyCap(t, sourceBittensorAI, 4)
	dailyAndHourlyWindow(t)
	db := priceArchiveDB(t)
	first := firstDaily(t)
	slotD := func(n int) int64 { return first + int64(n)*86400 }
	if _, err := storeCandles(db, "1d", 86400,
		[]priceCandle{{T: slotD(2), Open: 1, High: 1, Low: 1, Close: 1}}, keysNow); err != nil {
		t.Fatal(err)
	}
	storeHours(t, db, allButHours(3)...)
	/* this source already rejected the older daily start; the newer one is
	   untried for it */
	noteSlotRejections(db, sourceBittensorAI, "1d", []int64{slotD(0)}, keysNow.Add(-time.Hour))
	/* one request is left for the source under test */
	for i := 0; i < sourceDailyCap(sourceBittensorAI)-1; i++ {
		if _, err := db.Exec(`INSERT INTO price_source_requests (source, at) VALUES (?, ?)`,
			sourceBittensorAI, keysNow.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	/* the first source fills the daily start the second source never saw */
	firstSrc := gapSource{name: sourceGecko, refresh: true, maxSlots: 10,
		timeframes: map[string]bool{"1d": true},
		fetch: func(w fillWindow, ask func() error) (fillResult, error) {
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			if w.From == slotD(0) && w.To == slotD(1) {
				return fillResult{Candles: []priceCandle{{T: slotD(1), Open: 2, High: 3, Low: 1, Close: 2}}}, nil
			}
			return fillResult{Rejected: []int64{w.From}}, nil
		}}
	var asked []int64
	next := gapSource{name: sourceBittensorAI, refresh: true, maxSlots: 1,
		timeframes: map[string]bool{"1d": true, "1h": true},
		fetch: func(w fillWindow, ask func() error) (fillResult, error) {
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			asked = append(asked, w.From)
			return fillResult{Candles: []priceCandle{{T: w.From, Open: 2, High: 3, Low: 1, Close: 2}}}, nil
		}}
	if _, err := runGapFill(db, []gapSource{firstSrc, next}, func() time.Time { return keysNow }, noSleep); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(asked) != 1 || asked[0] != slotH(3) {
		t.Fatalf("asked %v, want only the untried hourly start %d", asked, slotH(3))
	}
	if n := countCandles(t, db, "1d"); n != 2 {
		t.Fatalf("the daily window holds %d rows, want the seeded one and the filled one", n)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM price_candles WHERE timeframe = '1d' AND ts = ?`, slotD(0)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatal("the daily start the source rejected was asked again inside the remaining allowance")
	}
}

// The request covers the whole last interval, so a row a second past the last
// start is still inside it: the answer is malformed, and the start is not
// recorded as a durable "no row" answer. A row at or past the end of that
// interval is outside the request and dropped.
func TestGapFillChecksTheGridToTheEndOfTheLastInterval(t *testing.T) {
	db := priceArchiveDB(t)
	now := func() time.Time { return keysNow }
	/* a one-slot request from 10:00 up to 11:00 */
	w := fillWindow{TF: "1h", Step: 3600, From: slotH(8), To: slotH(8)}
	run := &gapFillRun{Stored: map[string]int{}, Disabled: map[string]string{}}
	late := gapSource{name: sourceBittensorAI, refresh: true, maxSlots: 10,
		timeframes: map[string]bool{"1h": true},
		fetch: func(w fillWindow, ask func() error) (fillResult, error) {
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			return fillResult{Candles: []priceCandle{{T: w.From + 1, Open: 2, High: 3, Low: 1, Close: 2}}}, nil
		}}
	if _, err := fillOne(db, late, w, now, noSleep, run); err == nil {
		t.Fatal("a row one second past the last start was read as an answer for it")
	}
	if n := countCandles(t, db, "1h"); n != 0 {
		t.Fatalf("the archive holds %d rows from the off-grid answer, want none", n)
	}
	var checks int
	if err := db.QueryRow(`SELECT count(*) FROM price_slot_checks WHERE timeframe = '1h' AND ts = ? AND source = ?`,
		slotH(8), sourceBittensorAI).Scan(&checks); err != nil {
		t.Fatal(err)
	}
	if checks != 0 {
		t.Fatal("the off-grid answer was recorded as a durable no-row answer")
	}

	/* a row at the end of the last interval is outside the request */
	beyond := gapSource{name: sourceGecko, refresh: true, maxSlots: 10,
		timeframes: map[string]bool{"1h": true},
		fetch: func(w fillWindow, ask func() error) (fillResult, error) {
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			return fillResult{Candles: []priceCandle{
				{T: w.From, Open: 2, High: 3, Low: 1, Close: 2},
				{T: w.To + w.Step, Open: 2, High: 3, Low: 1, Close: 2},
			}}, nil
		}}
	got, err := fillOne(db, beyond, w, now, noSleep, run)
	if err != nil {
		t.Fatalf("a row at the end of the last interval was read as a malformed answer: %v", err)
	}
	if len(got) != 1 || !got[slotH(8)] {
		t.Fatalf("stored %v, want the requested start", got)
	}
}

// A start a request was already sent for is not asked again in the same run:
// when another fill changes the next window and the plan is rebuilt, the rest
// of the allowance must reach the window this run has not tried yet.
func TestGapFillDoesNotAskARequestedWindowTwiceInOneRun(t *testing.T) {
	setDailyCap(t, sourceBittensorAI, 4)
	hourlyWindow(t)
	db := priceArchiveDB(t)
	storeHours(t, db, allButHours(5, 7, 9)...)
	/* two requests are left in the allowance */
	for i := 0; i < sourceDailyCap(sourceBittensorAI)-2; i++ {
		logRequests(t, db, sourceBittensorAI, keysNow, 1)
	}
	var asked []int64
	src := gapSource{name: sourceBittensorAI, refresh: true, maxSlots: 1,
		timeframes: map[string]bool{"1h": true},
		fetch: func(w fillWindow, ask func() error) (fillResult, error) {
			if w.From == slotH(7) {
				/* the warmer stores this window while the run waits */
				storeHours(t, db, 7)
			}
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			asked = append(asked, w.From)
			if w.From == slotH(5) {
				/* the source holds the interval but its row can still change */
				return fillResult{Pending: []int64{w.From}}, nil
			}
			return fillResult{Candles: []priceCandle{{T: w.From, Open: 2, High: 3, Low: 1, Close: 2}}}, nil
		}}
	run, err := runGapFill(db, []gapSource{src}, func() time.Time { return keysNow }, noSleep)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(asked) != 2 || asked[0] != slotH(5) || asked[1] != slotH(9) {
		t.Fatalf("asked %v, want the untried window %d after the pending one", asked, slotH(9))
	}
	if run.Requests != 2 {
		t.Fatalf("requests = %d, want the two the allowance holds", run.Requests)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM price_candles WHERE timeframe = '1h' AND ts = ?`, slotH(9)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("the untried window stored %d rows, want 1", n)
	}
}
