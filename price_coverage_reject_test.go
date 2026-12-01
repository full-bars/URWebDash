package main

// Regression tests for the PR 50 CodeRabbit findings on the price archive's
// coverage scans and the gap filler: a row the read path cannot serve is not
// coverage, a malformed row is not an empty answer, and a rejected row is not
// recorded as "no row".

import (
	"math"
	"testing"
	"time"
)

// A null or timestamp-less Gecko row is a malformed answer, not an empty one:
// decoding it as empty would record every requested start as checked.
func TestDecodeGeckoOHLCVRejectsRowWithoutInterval(t *testing.T) {
	for _, body := range []string{
		`{"data":{"attributes":{"ohlcv_list":[null]}}}`,
		`{"data":{"attributes":{"ohlcv_list":[[]]}}}`,
		`{"data":{"attributes":{"ohlcv_list":[[0,1,1,1,1,1]]}}}`,
	} {
		if _, err := decodeGeckoOHLCV([]byte(body)); err == nil {
			t.Fatalf("%s decoded as an empty answer", body)
		}
	}
	list, err := decodeGeckoOHLCV([]byte(`{"data":{"attributes":{"ohlcv_list":[]}}}`))
	if err != nil || len(list) != 0 {
		t.Fatalf("an explicit empty list = %v, %v; want a valid empty answer", list, err)
	}
}

// A legacy row the read path drops must not count as coverage: the chart would
// have no candle and the filler would never ask for a replacement. A valid
// carried candle still counts.
func TestCoverageScansRejectUnservableCandle(t *testing.T) {
	hourlyWindow(t)
	db := priceArchiveDB(t)
	storeHours(t, db, allButHours(4, 5)...)
	if _, err := db.Exec(`INSERT INTO price_candles (timeframe, ts, source, open, high, low, close, volume, fetched_at)
		VALUES ('1h', ?, 'geckoterminal', 1, ?, 1, 1, 1, ?)`, slotH(4), math.Inf(1), keysNow.Unix()); err != nil {
		t.Fatal(err)
	}
	/* the read path really drops it, so the scans must not call it coverage */
	candles, err := readCandles(db, "1h")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range candles {
		if c.T == slotH(4) {
			t.Fatal("the read path kept the row the scans must reject")
		}
	}
	gaps, err := findGaps(db, "1h", keysNow)
	if err != nil {
		t.Fatal(err)
	}
	open := false
	for _, g := range gaps {
		if g.From <= slotH(4) && slotH(4) <= g.To {
			open = true
		}
	}
	if !open {
		t.Fatalf("a row the read path drops was counted as coverage: %+v", gaps)
	}
	w := fillWindow{TF: "1h", Step: 3600, From: slotH(4), To: slotH(4)}
	missing, err := missingInWindow(db, w)
	if err != nil {
		t.Fatal(err)
	}
	if !missing[slotH(4)] {
		t.Fatal("missingInWindow called an unservable row coverage")
	}
	/* a valid carried candle is still an answer */
	if _, err := storeSourceCandles(db, sourceBittensorAI, "1h", 3600,
		[]priceCandle{{T: slotH(5), Open: 1, High: 1, Low: 1, Close: 1, Carried: true}}, keysNow); err != nil {
		t.Fatal(err)
	}
	missing, err = missingInWindow(db, fillWindow{TF: "1h", Step: 3600, From: slotH(5), To: slotH(5)})
	if err != nil {
		t.Fatal(err)
	}
	if missing[slotH(5)] {
		t.Fatal("a valid carried candle was not coverage")
	}
}

// A start bittensor.ai rejected stays askable, but it must not spend the
// source's small daily allowance ahead of a later start the source has never
// answered for: once the allowance renews, the untried gap is asked first.
func TestGapFillAsksUntriedStartsBeforeRejectedOnes(t *testing.T) {
	setDailyCap(t, sourceBittensorAI, 4)
	hourlyWindow(t)
	db := priceArchiveDB(t)
	/* four older one-hour gaps the source rejects, and one it can fill */
	storeHours(t, db, allButHours(0, 2, 4, 6, 23)...)
	var asked []int64
	src := gapSource{name: sourceBittensorAI, refresh: true, maxSlots: 10,
		timeframes: map[string]bool{"1h": true},
		fetch: func(w fillWindow, ask func() error) (fillResult, error) {
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			asked = append(asked, w.From)
			if w.From == slotH(23) {
				return fillResult{Candles: []priceCandle{{T: w.From, Open: 2, High: 3, Low: 1, Close: 2}}}, nil
			}
			return fillResult{Rejected: []int64{w.From}}, nil
		}}
	now := func() time.Time { return keysNow }
	run, err := runGapFill(db, []gapSource{src}, now, noSleep)
	if err != nil {
		t.Fatalf("first run: %v", err)
	}
	/* the four older rejected gaps spend the whole daily allowance, so the
	   fillable gap is never asked in this run */
	if len(asked) != 4 || run.Requests != 4 {
		t.Fatalf("first run asked %v (%d requests), want the four older gaps", asked, run.Requests)
	}
	for _, ts := range asked {
		if ts == slotH(23) {
			t.Fatal("the fillable gap was asked inside the spent allowance")
		}
	}
	/* the rolling window renews */
	if _, err := db.Exec(`DELETE FROM price_source_requests`); err != nil {
		t.Fatal(err)
	}
	asked = nil
	if _, err := runGapFill(db, []gapSource{src}, now, noSleep); err != nil {
		t.Fatalf("second run: %v", err)
	}
	/* the start the source never answered for comes before the rejected ones */
	if len(asked) == 0 || asked[0] != slotH(23) {
		t.Fatalf("second run asked %v, want the untried start first", asked)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM price_candles WHERE timeframe = '1h' AND ts = ?`, slotH(23)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("the untried start was not stored: %d rows", n)
	}
	/* a rejected start is still not a durable "no row" answer */
	var checks int
	if err := db.QueryRow(`SELECT count(*) FROM price_slot_checks WHERE timeframe = '1h' AND source = ?`, sourceBittensorAI).Scan(&checks); err != nil {
		t.Fatal(err)
	}
	if checks != 0 {
		t.Fatalf("%d rejected starts were recorded as no-row answers", checks)
	}
}

// The gap order follows the rejection record: a gap holding a start the source
// never rejected comes first, then the gaps it rejected longest ago.
func TestGapOrderPutsUntriedAndOldestRejectionsFirst(t *testing.T) {
	db := priceArchiveDB(t)
	gaps := []gapRun{
		{From: 100, To: 100, End: 200, Slots: 1},
		{From: 200, To: 200, End: 300, Slots: 1},
		{From: 300, To: 300, End: 400, Slots: 1},
	}
	noteSlotRejections(db, sourceBittensorAI, "1h", []int64{100}, keysNow)
	noteSlotRejections(db, sourceBittensorAI, "1h", []int64{200}, keysNow.Add(-time.Hour))
	src := gapSource{name: sourceBittensorAI, timeframes: map[string]bool{"1h": true}}
	got := rankSourceWindows(db, src, map[string][]gapRun{"1h": gaps}, nil)
	/* 300 was never rejected, then the older rejection at 200, then 100 */
	if len(got) != 3 || got[0].from != 300 || got[1].from != 200 || got[2].from != 100 {
		t.Fatalf("order = %+v, want the untried gap then the oldest rejection", got)
	}
	/* another source's rejections do not move these gaps */
	other := gapSource{name: sourceTaostats, timeframes: map[string]bool{"1h": true}}
	got = rankSourceWindows(db, other, map[string][]gapRun{"1h": gaps}, nil)
	if got[0].from != 100 {
		t.Fatalf("another source's order = %+v, want the scan order kept", got)
	}
}

// A source's allowance is ranked across its timeframes: a fine gap it has
// never answered for comes before the coarse gaps it already rejected, so a
// few rejected daily gaps cannot spend the whole daily allowance before an
// untried hourly gap is reached.
func TestGapFillRanksRejectedWorkAcrossTimeframes(t *testing.T) {
	setDailyCap(t, sourceBittensorAI, 4)
	os, oo := coverageSlots, coverageOrder
	coverageSlots = map[string]int{"1d": 7, "1h": 24}
	coverageOrder = []string{"1d", "1h"}
	t.Cleanup(func() { coverageSlots, coverageOrder = os, oo })
	db := priceArchiveDB(t)
	first, _, ok := coverageWindow("1d", keysNow)
	if !ok {
		t.Fatal("no 1d window")
	}
	slotD := func(n int) int64 { return first + int64(n)*86400 }
	/* the daily window keeps its odd slots, so the even ones are four
	   separate gaps; the hourly window misses only 03:00 */
	var days []priceCandle
	for _, n := range []int{1, 3, 5} {
		days = append(days, priceCandle{T: slotD(n), Open: 1, High: 1, Low: 1, Close: 1})
	}
	if _, err := storeCandles(db, "1d", 86400, days, keysNow); err != nil {
		t.Fatal(err)
	}
	storeHours(t, db, allButHours(3)...)
	/* four requests a day is the allowance this scenario reasons about */
	setDailyCap(t, sourceBittensorAI, 4)
	/* the source rejected all four daily gaps, the lowest slot longest ago */
	for n := 0; n < 4; n++ {
		noteSlotRejections(db, sourceBittensorAI, "1d", []int64{slotD(2 * n)},
			keysNow.Add(-time.Duration(4-n)*time.Hour))
	}
	var asked []int64
	src := gapSource{name: sourceBittensorAI, refresh: true, maxSlots: 10,
		timeframes: map[string]bool{"1d": true, "1h": true},
		fetch: func(w fillWindow, ask func() error) (fillResult, error) {
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			asked = append(asked, w.From)
			if w.TF == "1h" {
				return fillResult{Candles: []priceCandle{{T: w.From, Open: 2, High: 3, Low: 1, Close: 2}}}, nil
			}
			return fillResult{Rejected: []int64{w.From}}, nil
		}}
	run, err := runGapFill(db, []gapSource{src}, func() time.Time { return keysNow }, noSleep)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if run.Requests != sourceDailyCap(sourceBittensorAI) {
		t.Fatalf("requests = %d, want the whole daily allowance spent", run.Requests)
	}
	/* the untried hourly gap is asked first, whatever the coarse timeframe
	   holds, and the rest of the allowance goes to the oldest rejections */
	if len(asked) != sourceDailyCap(sourceBittensorAI) || asked[0] != slotH(3) {
		t.Fatalf("asked %v, want the untried hourly gap first", asked)
	}
	want := map[int64]bool{slotH(3): true, slotD(0): true, slotD(2): true, slotD(4): true}
	for _, ts := range asked {
		if !want[ts] {
			t.Fatalf("asked %v, want only %v", asked, want)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM price_candles WHERE timeframe = '1h' AND ts = ?`, slotH(3)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("the untried hourly gap stored %d rows, want 1", n)
	}
}

// A row the store refuses is neither coverage nor a "no row" answer: the start
// stays missing so another source may fill it, and it is never recorded as
// checked for the source that returned it.
func TestGapFillDoesNotTreatARejectedRowAsCoverage(t *testing.T) {
	db := priceArchiveDB(t)
	now := func() time.Time { return keysNow }
	w := fillWindow{TF: "1h", Step: 3600, From: slotH(8), To: slotH(8)}
	rejected := gapSource{name: sourceGecko, refresh: true, maxSlots: 10,
		timeframes: map[string]bool{"1h": true},
		fetch: func(w fillWindow, ask func() error) (fillResult, error) {
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			/* a positive close, but the high is below the low */
			return fillResult{Candles: []priceCandle{{T: w.From, Open: 2, High: 1, Low: 3, Close: 2}}}, nil
		}}
	run := &gapFillRun{Stored: map[string]int{}, Disabled: map[string]string{}, Requests: 1}
	got, err := fillOne(db, rejected, w, now, func(time.Duration) {}, run)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("a rejected row counted as coverage: %v", got)
	}
	if n := countCandles(t, db, "1h"); n != 0 {
		t.Fatalf("the archive holds %d rows, want the rejected one skipped", n)
	}
	var checks int
	if err := db.QueryRow(`SELECT count(*) FROM price_slot_checks WHERE timeframe = '1h' AND ts = ? AND source = ?`,
		slotH(8), sourceGecko).Scan(&checks); err != nil {
		t.Fatal(err)
	}
	if checks != 0 {
		t.Fatal("a returned row was recorded as an explicit no-row answer")
	}

	/* the same start is still askable: another source fills it */
	valid := gapSource{name: sourceBittensorAI, refresh: true, maxSlots: 10,
		timeframes: map[string]bool{"1h": true},
		fetch: func(w fillWindow, ask func() error) (fillResult, error) {
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			return fillResult{Candles: []priceCandle{{T: w.From, Open: 2, High: 3, Low: 1, Close: 2}}}, nil
		}}
	got, err = fillOne(db, valid, w, now, func(time.Duration) {}, run)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[slotH(8)] {
		t.Fatalf("the rejected start was not offered to the next source: %v", got)
	}
	if n := countCandles(t, db, "1h"); n != 1 {
		t.Fatalf("the archive holds %d rows, want the valid one", n)
	}
}
