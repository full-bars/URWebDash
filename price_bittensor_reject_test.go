package main

// Regression tests for the PR 50 CodeRabbit finding on bittensor.ai rejected
// rows: a final, closed candle whose price is unusable is not a "no row"
// answer, so its interval must stay eligible for a later retry.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A final closed row with a non-finite price is rejected, not pending: the row
// cannot be stored now, but the source may correct it, so the start must stay
// askable instead of being recorded as a durable "no row".
func TestParseBittensorAIRejectedRowStaysAskable(t *testing.T) {
	at := time.Unix(hourTs(4), 0).UTC().Format(time.RFC3339)
	raw := []byte(fmt.Sprintf(`{"data":[%s,%s]}`,
		btcRow(at, `"0.7"`, `"0.8"`, `"0.6"`, `"NaN"`, `"1"`),
		btcRow(time.Unix(hourTs(5), 0).UTC().Format(time.RFC3339), `"0.7"`, `"0.8"`, `"0.6"`, `"0.75"`, `"1"`)))
	p, err := parseBittensorAICandles(raw, 3600, srcNow)
	if err != nil {
		t.Fatalf("one unusable row must not fail the payload: %v", err)
	}
	if len(p.Candles) != 1 || p.Candles[0].T != hourTs(5) {
		t.Fatalf("candles = %+v, want only the usable row", p.Candles)
	}
	if len(p.Rejected) != 1 || p.Rejected[0] != hourTs(4) {
		t.Fatalf("rejected = %v, want the unusable start %d", p.Rejected, hourTs(4))
	}
	if len(p.Pending) != 0 {
		t.Fatalf("pending = %v, want the rejected row not reported as still movable", p.Pending)
	}
}

// A non-numeric field is an unusable value, not a broken answer: only the row
// that carries it is dropped, so the usable rows of the same window are stored
// and the bad start stays askable instead of the whole response being lost.
func TestParseBittensorAIUnusableNumericFieldKeepsTheWindow(t *testing.T) {
	badClose := time.Unix(hourTs(4), 0).UTC().Format(time.RFC3339)
	badVolume := time.Unix(hourTs(5), 0).UTC().Format(time.RFC3339)
	raw := []byte(fmt.Sprintf(`{"data":[%s,%s]}`,
		btcRow(badClose, `"0.7"`, `"0.8"`, `"0.6"`, `"N/A"`, `"1"`),
		btcRow(badVolume, `"0.7"`, `"0.8"`, `"0.6"`, `"0.75"`, `"N/A"`)))
	p, err := parseBittensorAICandles(raw, 3600, srcNow)
	if err != nil {
		t.Fatalf("one unusable field must not fail the payload: %v", err)
	}
	if len(p.Candles) != 1 || p.Candles[0].T != hourTs(5) || p.Candles[0].Close != 0.75 {
		t.Fatalf("candles = %+v, want the usable row of the window kept", p.Candles)
	}
	if p.Candles[0].Volume != 0 || p.Candles[0].Trades == nil {
		t.Fatalf("row with an unusable volume = %+v, want the volume unset and the rest kept", p.Candles[0])
	}
	if len(p.Rejected) != 1 || p.Rejected[0] != hourTs(4) {
		t.Fatalf("rejected = %v, want the bad-price start %d", p.Rejected, hourTs(4))
	}
	if len(p.Pending) != 0 {
		t.Fatalf("pending = %v, want the bad-price row rejected, not pending", p.Pending)
	}
	/* a broken envelope and a row without an interval start are still failed
	   reads: the row classifier only handles field values */
	if _, err := parseBittensorAICandles([]byte(`{"data":"nope"}`), 3600, srcNow); err == nil {
		t.Error("a broken envelope must be an error")
	}
	if _, err := parseBittensorAICandles([]byte(`{"data":[{"close_price_usd":"N/A"}]}`), 3600, srcNow); err == nil {
		t.Error("a row with no interval start must be an error")
	}
}

// The window fetch carries the rejected starts out with the result, so the gap
// filler can tell them apart from starts the source did not mention at all.
func TestFetchBittensorAIWindowReportsRejectedStarts(t *testing.T) {
	ts := hourTs(4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"data":[%s]}`, btcRow(time.Unix(ts, 0).UTC().Format(time.RFC3339),
			`"0.7"`, `"0.8"`, `"0.6"`, `"NaN"`, `"1"`))
	}))
	defer srv.Close()
	old := bittensorAIBaseURL
	bittensorAIBaseURL = srv.URL
	t.Cleanup(func() { bittensorAIBaseURL = old })

	w := fillWindow{TF: "1h", Step: 3600, From: ts, To: ts}
	res, err := fetchBittensorAIWindow(srv.Client(), "k", w, func() error { return nil }, srcNow)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(res.Candles) != 0 {
		t.Fatalf("candles = %+v, want none", res.Candles)
	}
	if len(res.Rejected) != 1 || res.Rejected[0] != ts {
		t.Fatalf("rejected = %v, want %d", res.Rejected, ts)
	}
}

// A rejected start is neither coverage nor a "no row" answer: no durable check
// is recorded for it, so the next run asks bittensor.ai again after a fix.
func TestGapFillDoesNotRecordARejectedBittensorStartAsNoRow(t *testing.T) {
	db := priceArchiveDB(t)
	now := func() time.Time { return keysNow }
	w := fillWindow{TF: "1h", Step: 3600, From: slotH(8), To: slotH(8)}
	src := gapSource{name: sourceBittensorAI, refresh: true, maxSlots: 10,
		timeframes: map[string]bool{"1h": true},
		fetch: func(fw fillWindow, ask func() error) (fillResult, error) {
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			/* the source answered this start with a row it will not store */
			return fillResult{Rejected: []int64{fw.From}}, nil
		}}
	run := &gapFillRun{Stored: map[string]int{}, Disabled: map[string]string{}, Requests: 1}
	got, err := fillOne(db, src, w, now, func(time.Duration) {}, run)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("a rejected row counted as coverage: %v", got)
	}
	var checks int
	if err := db.QueryRow(`SELECT count(*) FROM price_slot_checks WHERE timeframe = '1h' AND ts = ? AND source = ?`,
		w.From, sourceBittensorAI).Scan(&checks); err != nil {
		t.Fatal(err)
	}
	if checks != 0 {
		t.Fatal("a rejected start was recorded as a durable no-row answer")
	}

	/* the same start is still askable: a later run fills it */
	again := gapSource{name: sourceBittensorAI, refresh: true, maxSlots: 10,
		timeframes: map[string]bool{"1h": true},
		fetch: func(fw fillWindow, ask func() error) (fillResult, error) {
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			return fillResult{Candles: []priceCandle{{T: fw.From, Open: 2, High: 3, Low: 1, Close: 2}}}, nil
		}}
	got, err = fillOne(db, again, w, now, func(time.Duration) {}, run)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[w.From] {
		t.Fatalf("the rejected start was not askable again: %v", got)
	}
}
