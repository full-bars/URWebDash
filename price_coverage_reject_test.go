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
