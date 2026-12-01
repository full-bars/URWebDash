package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
)

// The candles API answers only windows whose ends sit on its own buckets: an
// hour for the 5m and 1h intervals. A 5m gap asked as itself is refused with
// INVALID_WINDOW, so it has to be padded to the hour around it.
func TestBittensorAskWindowPadsToTheAPIBuckets(t *testing.T) {
	hour := int64(1796086800) // 2026-12-01T01:00:00Z
	for _, tc := range []struct {
		name             string
		tf               string
		from, to         int64
		wantFrom, wantTo int64
	}{
		{"5m inside one hour pads to it", "5m", hour + 20*60, hour + 40*60, hour, hour + 3600 - 300},
		{"5m crossing the hour pads both sides", "5m", hour + 50*60, hour + 70*60, hour, hour + 7200 - 300},
		{"1h on the hour stays", "1h", hour, hour + 3600, hour, hour + 3600},
		{"4h on its bucket stays", "4h", hour + 10800, hour + 10800, hour + 10800, hour + 10800},
		{"1d on midnight stays", "1d", hour - 3600, hour - 3600, hour - 3600, hour - 3600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := fillWindow{TF: tc.tf, Step: candleSteps[tc.tf], From: tc.from, To: tc.to}
			got := bittensorAskWindow(w)
			if got.From != tc.wantFrom || got.To != tc.wantTo {
				t.Fatalf("ask window = %d..%d, want %d..%d", got.From, got.To, tc.wantFrom, tc.wantTo)
			}
			// the padded request must end on a bucket boundary
			if (got.To+got.Step)%bittensorBucket(tc.tf) != 0 {
				t.Fatalf("to_time %d is not on a %ds bucket boundary", got.To+got.Step, bittensorBucket(tc.tf))
			}
		})
	}
}

// A padded request returns the whole hour; the caller's window decides what
// counts as an answer, so the padding rows are dropped and no off-grid row
// reaches the store.
func TestBittensorFiveMinuteFetchKeepsOnlyTheAskedWindow(t *testing.T) {
	hour := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	var gotFrom, gotTo string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotFrom = r.URL.Query().Get("from_time")
		gotTo = r.URL.Query().Get("to_time")
		rows := make([]map[string]any, 0, 12)
		for i := 0; i < 12; i++ {
			at := hour.Add(time.Duration(i) * 5 * time.Minute)
			rows = append(rows, map[string]any{
				"open_at":        at.Format(time.RFC3339),
				"open_price_usd": 1.0, "high_price_usd": 1.1, "low_price_usd": 0.9,
				"close_price_usd": 1.0, "closed": true, "final": true,
			})
		}
		/* one row stamped a second off the grid inside the asked window: it has
		   to reach offGridRow as a malformed answer, not vanish in the cut */
		rows = append(rows, map[string]any{
			"open_at":        hour.Add(30*time.Minute + time.Second).Format(time.RFC3339),
			"open_price_usd": 1.0, "high_price_usd": 1.1, "low_price_usd": 0.9,
			"close_price_usd": 1.0, "closed": true, "final": true,
		})
		_ = json.NewEncoder(w).Encode(map[string]any{"data": rows})
	}))
	defer srv.Close()
	old := bittensorAIBaseURL
	bittensorAIBaseURL = srv.URL
	t.Cleanup(func() { bittensorAIBaseURL = old })

	w := fillWindow{TF: "5m", Step: 300, From: hour.Add(20 * time.Minute).Unix(), To: hour.Add(30 * time.Minute).Unix()}
	noAsk := func() error { return nil }
	res, err := fetchBittensorAIWindow(srv.Client(), "k", w, noAsk, hour.Add(24*time.Hour))
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	q, _ := url.ParseQuery("from_time=" + gotFrom + "&to_time=" + gotTo)
	if q.Get("from_time") != hour.Format(time.RFC3339) || q.Get("to_time") != hour.Add(time.Hour).Format(time.RFC3339) {
		t.Fatalf("asked %s..%s, want the hour around the gap", gotFrom, gotTo)
	}
	/* the three slots asked for, plus the off-grid row the span keeps so the
	   caller can reject the answer instead of recording a no-row check */
	if len(res.Candles) != 4 {
		t.Fatalf("candles = %d, want the three slots plus the off-grid row", len(res.Candles))
	}
	offGrid := false
	for _, c := range res.Candles {
		if c.T == w.To+1 {
			offGrid = true
			continue
		}
		if c.T < w.From || c.T >= w.To+w.Step {
			t.Fatalf("candle at %d is outside the asked span %d..%d", c.T, w.From, w.To+w.Step)
		}
	}
	if !offGrid {
		t.Fatal("the off-grid row inside the window was dropped: the fill would record a no-row check")
	}
	/* the padding after the last start is still cut away */
	for _, c := range res.Candles {
		if c.T > w.To && c.T != w.To+1 {
			t.Fatalf("candle at %d survived from the padding", c.T)
		}
	}
}

// Four requests a day closed the source and left the 5m view with nothing.
// That allowance is per source now and far above four, so the fifth request is
// still made.
func TestGapFillDoesNotCloseASourceAtFourRequestsADay(t *testing.T) {
	hourlyWindow(t)
	db := priceArchiveDB(t)
	for i := 0; i < 4; i++ {
		if err := recordSourceRequest(db, sourceBittensorAI, keysNow.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	var asked int
	src := gapSource{name: sourceBittensorAI, refresh: true, key: "k", maxSlots: 1,
		timeframes: map[string]bool{"1h": true},
		fetch: func(w fillWindow, ask func() error) (fillResult, error) {
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			asked++
			return fillResult{Candles: []priceCandle{{T: w.From, Open: 2, High: 3, Low: 1, Close: 2}}}, nil
		}}
	storeHours(t, db, allButHours(3)...)
	run, err := runGapFill(db, []gapSource{src}, func() time.Time { return keysNow }, noSleep)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if asked == 0 || run.Requests == 0 {
		t.Fatalf("asked %d (%+v): the source was closed by a four-request allowance", asked, run)
	}
	if _, closed := run.Disabled[sourceBittensorAI]; closed {
		t.Fatalf("source disabled: %v", run.Disabled)
	}
}

var _ = sql.ErrNoRows
