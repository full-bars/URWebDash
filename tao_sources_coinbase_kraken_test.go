package main

// Coinbase and Kraken TAO/USD adapters, equal-terms ranking, persisted
// round-robin rotation, shared cooldown feed, overlap checks and the label
// path used by hover, legend and CSV.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func taoTestNow() time.Time { return time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC) }

func taoWindowSlots(t *testing.T, tf string, now time.Time) []int64 {
	t.Helper()
	first, last, ok := taoExpectedWindow(tf, now)
	if !ok {
		t.Fatalf("no expected window for %s", tf)
	}
	step := taoCandleSteps[tf]
	var out []int64
	for ts := first; ts <= last; ts += step {
		out = append(out, ts)
	}
	return out
}

func taoResetGlobals(t *testing.T) {
	t.Helper()
	sourceTelemetry.reset()
	restCooldowns.reset()
	taoHistState.reset()
	t.Cleanup(func() {
		sourceTelemetry.reset()
		restCooldowns.reset()
		taoHistState.reset()
	})
}

// Coinbase row order is [time, low, high, open, close, volume], the timestamp
// is the interval start, and the newest row is the still-open candle.
func TestParseCoinbaseTaoCandles(t *testing.T) {
	now := taoTestNow()
	gran := int64(3600)
	closed := now.Unix() - gran
	body, err := json.Marshal([][]float64{
		{float64(now.Unix()), 99.0, 102.0, 100.0, 101.0, 5},    /* open: dropped */
		{float64(closed), 98.5, 101.5, 99.0, 101.0, 34},        /* closed: kept */
		{float64(closed - 900), 98.5, 101.5, 99.0, 101.0, 1},   /* not aligned: dropped */
		{float64(closed - gran), 105.0, 95.0, 100.0, 101.0, 1}, /* high below low: dropped */
		{float64(closed - 2*gran), 0, 101.5, 99.0, 101.0, 1},   /* zero low: dropped */
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseCoinbaseTaoCandles(body, "4h", 14400, gran, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("parsed %d rows, want 1: %+v", len(got), got)
	}
	c := got[0]
	if c.T != closed || c.Open != 99.0 || c.High != 101.5 || c.Low != 98.5 || c.Close != 101.0 {
		t.Fatalf("row values: %+v", c)
	}
	if c.Source != sourceCoinbase || c.Endpoint != taoEndpointCoinbaseCandles || c.Kind != taoKindOHLC {
		t.Fatalf("row labels: %+v", c)
	}
	if c.Granularity != gran {
		t.Fatalf("granularity = %d, want %d", c.Granularity, gran)
	}
}

// Kraken rows are [time, open, high, low, close, vwap, volume, count] as
// strings, oldest first; the pair key is not assumed. The current, not-yet
// committed frame is always the last element and is dropped by position, so a
// local clock behind the exchange cannot read it as closed.
func TestParseKrakenTaoOHLC(t *testing.T) {
	now := taoTestNow()
	gran := int64(1800)
	closed := now.Unix() - gran
	old := closed - gran
	body := fmt.Sprintf(`{"error":[],"result":{"TAOUSD":[
		[%d,"0","0","0","0","0","0",0],
		[%d,"99.0","101.0","98.0","100.5","99.8","9.5",31],
		[%d,"98.0","103.0","97.0","999.0","100.9","1.0",3]
	],"last":%d}}`, old, closed, now.Unix(), now.Unix())
	got, err := parseKrakenTaoOHLC([]byte(body), "30m", 1800, gran, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("parsed %d rows, want 1: %+v", len(got), got)
	}
	c := got[0]
	if c.T != closed || c.Open != 99.0 || c.High != 101.0 || c.Low != 98.0 || c.Close != 100.5 {
		t.Fatalf("row values: %+v", c)
	}
	if c.Source != sourceKraken || c.Endpoint != taoEndpointKrakenOHLC || c.Kind != taoKindOHLC {
		t.Fatalf("row labels: %+v", c)
	}
	if c.Granularity != gran {
		t.Fatalf("granularity = %d, want %d", c.Granularity, gran)
	}

	/* a local clock one full frame ahead of the exchange: the open frame's end
	   looks reached, so the clock check alone would keep it and only the
	   positional drop takes its moving close out of the archive */
	ahead := now.Add(time.Duration(gran) * time.Second)
	skewed := fmt.Sprintf(`{"error":[],"result":{"TAOUSD":[
		[%d,"99.0","101.0","98.0","100.5","99.8","9.5",31],
		[%d,"98.0","103.0","97.0","999.0","100.9","1.0",3]
	],"last":%d}}`, closed, now.Unix(), now.Unix())
	got, err = parseKrakenTaoOHLC([]byte(skewed), "30m", 1800, gran, ahead)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Close != 100.5 {
		t.Fatalf("the open frame was stored under a leading clock: %+v", got)
	}

	/* a rate-limit answer carries Retry-After even with HTTP 200 */
	_, err = parseKrakenTaoOHLC([]byte(`{"error":["EAPI:Rate limit exceeded"],"result":{}}`), "30m", 1800, gran, now)
	var fe *sourceFetchError
	if !errors.As(err, &fe) || fe.RetryAfter <= 0 {
		t.Fatalf("rate-limit body = %v, want a sourceFetchError with RetryAfter", err)
	}
}

// A bucket is built only from every expected source row; a partial bucket is
// a gap, never a candle made from fewer trades, and values are real OHLC.
func TestAggregateTaoCandles(t *testing.T) {
	base := int64(1795939200) /* 08:00 UTC: aligned to both 30m and 4h */
	now := time.Unix(base+4*3600, 0)
	var rows []taoCandle
	for i := int64(0); i < 4; i++ {
		rows = append(rows, taoCandle{
			T: base + i*3600, Timeframe: "4h", Source: sourceCoinbase,
			Endpoint: taoEndpointCoinbaseCandles, Kind: taoKindOHLC, Granularity: 3600,
			Open: 100 + float64(i), High: 102 + float64(i), Low: 99 - float64(i), Close: 101 + float64(i),
			FetchedAt: now.Unix(),
		})
	}
	/* shuffled input still folds into one interval */
	shuffled := []taoCandle{rows[2], rows[0], rows[3], rows[1]}
	got := aggregateTaoCandles(shuffled, "4h", 14400, now)
	if len(got) != 1 {
		t.Fatalf("aggregated %d candles, want 1: %+v", len(got), got)
	}
	c := got[0]
	if c.T != base || c.Open != 100 || c.High != 105 || c.Low != 96 || c.Close != 104 {
		t.Fatalf("aggregated OHLC = %+v", c)
	}
	if c.Granularity != 3600 || c.Kind != taoKindOHLC || c.Source != sourceCoinbase {
		t.Fatalf("aggregated labels = %+v", c)
	}

	/* one source row missing: the bucket stays open, no partial candle */
	got = aggregateTaoCandles(rows[:3], "4h", 14400, now)
	if len(got) != 0 {
		t.Fatalf("a partial bucket produced %+v", got)
	}

	/* 5m rows fold into a 30m candle the same way */
	base30 := int64(1795939200)
	var five []taoCandle
	for i := int64(0); i < 6; i++ {
		five = append(five, taoCandle{
			T: base30 + i*300, Timeframe: "30m", Source: sourceCoinbase,
			Endpoint: taoEndpointCoinbaseCandles, Kind: taoKindOHLC, Granularity: 300,
			Open: 50, High: 51 + float64(i), Low: 49, Close: 50.5, FetchedAt: now.Unix(),
		})
	}
	got30 := aggregateTaoCandles(five, "30m", 1800, now)
	if len(got30) != 1 || got30[0].High != 56 || got30[0].Close != 50.5 || got30[0].Granularity != 300 {
		t.Fatalf("30m aggregation = %+v", got30)
	}
}

// Coinbase's published page is 300 candles, so a 30-day 4h window takes more
// than one request and still folds into complete 4h candles.
func TestFetchCoinbaseTaoWindowPaginates(t *testing.T) {
	taoResetGlobals(t)
	now := taoTestNow()
	var pages atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages.Add(1)
		q := r.URL.Query()
		gran, err := strconv.ParseInt(q.Get("granularity"), 10, 64)
		if err != nil || gran <= 0 {
			http.Error(w, "granularity", http.StatusBadRequest)
			return
		}
		start, err1 := time.Parse(time.RFC3339, q.Get("start"))
		end, err2 := time.Parse(time.RFC3339, q.Get("end"))
		if err1 != nil || err2 != nil {
			http.Error(w, "range", http.StatusBadRequest)
			return
		}
		var rows [][]float64
		for ts := start.Unix(); ts <= end.Unix(); ts += gran {
			rows = append(rows, []float64{float64(ts), 99.5, 100.5, 100, 100.2, 3})
		}
		for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
			rows[i], rows[j] = rows[j], rows[i]
		}
		_ = json.NewEncoder(w).Encode(rows)
	}))
	defer srv.Close()
	old := taoCoinbaseBaseURL
	taoCoinbaseBaseURL = srv.URL + taoEndpointCoinbaseCandles
	t.Cleanup(func() { taoCoinbaseBaseURL = old })

	missing := taoWindowSlots(t, "4h", now)
	var admitted atomic.Int32
	got, dur, err := fetchCoinbaseTaoWindow(srv.Client(), "4h", 14400, missing, now, func() error {
		admitted.Add(1)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if pages.Load() < 3 {
		t.Fatalf("made %d Coinbase requests for %d hourly rows, want at least 3 pages", pages.Load(), len(missing)*4)
	}
	/* the published minute budget is spent per page, not once per fill */
	if admitted.Load() != pages.Load() {
		t.Fatalf("reserved %d requests for %d pages", admitted.Load(), pages.Load())
	}
	if len(got) != len(missing) {
		t.Fatalf("aggregated %d candles, want %d", len(got), len(missing))
	}
	if got[0].T != missing[0] || got[len(got)-1].T != missing[len(missing)-1] {
		t.Fatalf("window = %d..%d, want %d..%d", got[0].T, got[len(got)-1].T, missing[0], missing[len(missing)-1])
	}
	for _, c := range got {
		if c.Granularity != 3600 || c.Kind != taoKindOHLC || c.Source != sourceCoinbase || c.Open != 100 || c.Close != 100.2 {
			t.Fatalf("candle = %+v", c)
		}
	}
	if dur <= 0 {
		t.Fatalf("measured duration = %v", dur)
	}
}

// A page that fails after earlier pages completed buckets must not discard
// them: they come back with the error so the fill stores them and the next
// fill asks only for the remaining gap.
func TestFetchCoinbaseTaoWindowKeepsCompletedBucketsOnPageFailure(t *testing.T) {
	taoResetGlobals(t)
	now := taoTestNow()
	var pages atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if pages.Add(1) > 1 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		q := r.URL.Query()
		gran, err := strconv.ParseInt(q.Get("granularity"), 10, 64)
		if err != nil || gran <= 0 {
			http.Error(w, "granularity", http.StatusBadRequest)
			return
		}
		start, err1 := time.Parse(time.RFC3339, q.Get("start"))
		end, err2 := time.Parse(time.RFC3339, q.Get("end"))
		if err1 != nil || err2 != nil {
			http.Error(w, "range", http.StatusBadRequest)
			return
		}
		var rows [][]float64
		for ts := start.Unix(); ts <= end.Unix(); ts += gran {
			rows = append(rows, []float64{float64(ts), 99.5, 100.5, 100, 100.2, 3})
		}
		_ = json.NewEncoder(w).Encode(rows)
	}))
	defer srv.Close()
	old := taoCoinbaseBaseURL
	taoCoinbaseBaseURL = srv.URL + taoEndpointCoinbaseCandles
	t.Cleanup(func() { taoCoinbaseBaseURL = old })

	missing := taoWindowSlots(t, "4h", now)
	got, _, err := fetchCoinbaseTaoWindow(srv.Client(), "4h", 14400, missing, now, func() error { return nil })
	if err == nil {
		t.Fatal("a failed page returned no error")
	}
	if pages.Load() != 2 {
		t.Fatalf("made %d requests, want 2 with the second page failing", pages.Load())
	}
	/* one full page is the published 300 hourly rows from an aligned start:
	 * 75 complete 4h buckets, and no bucket cut by the next page */
	want := taoCoinbaseMaxCandles / 4
	if len(got) != want {
		t.Fatalf("kept %d completed buckets, want %d", len(got), want)
	}
	for i, c := range got {
		if c.T != missing[0]+int64(i)*14400 {
			t.Fatalf("bucket %d starts at %d, want %d", i, c.T, missing[0]+int64(i)*14400)
		}
		if c.Granularity != 3600 || c.Kind != taoKindOHLC || c.Close != 100.2 {
			t.Fatalf("bucket %d = %+v", i, c)
		}
	}
	/* the page ended one bucket short of the window: that gap stays missing */
	if cut := missing[0] + int64(want)*14400; got[len(got)-1].T >= cut {
		t.Fatalf("kept a bucket at or past the page cut %d", cut)
	}
}

// A failed reservation is the attempt's outcome, not a provider quota skip and
// not success: a local request-log failure must surface as itself, a real quota
// stop must surface as the quota, and the buckets the fetched pages completed
// come back with either error so the fill stores them.
func TestFetchCoinbaseTaoWindowReturnsReservationOutcome(t *testing.T) {
	taoResetGlobals(t)
	now := taoTestNow()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		gran, err := strconv.ParseInt(q.Get("granularity"), 10, 64)
		if err != nil || gran <= 0 {
			http.Error(w, "granularity", http.StatusBadRequest)
			return
		}
		start, err1 := time.Parse(time.RFC3339, q.Get("start"))
		end, err2 := time.Parse(time.RFC3339, q.Get("end"))
		if err1 != nil || err2 != nil {
			http.Error(w, "range", http.StatusBadRequest)
			return
		}
		var rows [][]float64
		for ts := start.Unix(); ts <= end.Unix(); ts += gran {
			rows = append(rows, []float64{float64(ts), 99.5, 100.5, 100, 100.2, 3})
		}
		_ = json.NewEncoder(w).Encode(rows)
	}))
	defer srv.Close()
	old := taoCoinbaseBaseURL
	taoCoinbaseBaseURL = srv.URL + taoEndpointCoinbaseCandles
	t.Cleanup(func() { taoCoinbaseBaseURL = old })

	missing := taoWindowSlots(t, "4h", now)
	cases := []struct {
		name    string
		fail    error
		allow   int /* admissions before the failure */
		wantErr error
	}{
		{"first page reservation failed", errTaoReserveFailed, 0, errTaoReserveFailed},
		{"first page budget spent", errTaoBudgetExhausted, 0, errTaoBudgetExhausted},
		{"later page reservation failed", errTaoReserveFailed, 1, errTaoReserveFailed},
		{"later page budget spent", errTaoBudgetExhausted, 1, errTaoBudgetExhausted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			admitted := 0
			rerr := fmt.Errorf("%w: disk I/O error", tc.fail)
			got, _, err := fetchCoinbaseTaoWindow(srv.Client(), "4h", 14400, missing, now, func() error {
				if admitted >= tc.allow {
					return rerr
				}
				admitted++
				return nil
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("err = %v, want %v", err, tc.wantErr)
			}
			if tc.allow == 0 {
				if len(got) != 0 {
					t.Fatalf("returned %d buckets with no page fetched", len(got))
				}
				return
			}
			/* one full page is the published 300 hourly rows: 75 complete 4h
			   buckets, and the bucket cut by the next page stays out */
			if want := taoCoinbaseMaxCandles / 4; len(got) != want {
				t.Fatalf("kept %d completed buckets, want %d", len(got), want)
			}
		})
	}
}

// Kraken serves only the newest 720 rows, whatever since says: one request is
// all it makes, recent slots are filled, and slots older than that rolling
// window stay missing for another source. The test lowers the published row cap
// to 10 so the window is small enough to check.
func TestFetchKrakenTaoWindowKeepsNewestRowsWithinWindow(t *testing.T) {
	taoResetGlobals(t)
	now := taoTestNow()
	oldMax := taoKrakenMaxRows
	taoKrakenMaxRows = 10
	old := taoKrakenBaseURL
	t.Cleanup(func() {
		taoKrakenMaxRows = oldMax
		taoKrakenBaseURL = old
	})

	_, last, ok := taoExpectedWindow("4d", now)
	if !ok {
		t.Fatal("no 4d window")
	}
	step := taoCandleSteps["4d"]
	const days = 12
	hist := make([]int64, 0, days)
	for i := 0; i < days; i++ {
		hist = append(hist, last-int64(days-1-i)*86400)
	}
	open := now.Unix()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		q := r.URL.Query()
		since, _ := strconv.ParseInt(q.Get("since"), 10, 64)
		if q.Get("pair") != "TAOUSD" || q.Get("interval") != "1440" {
			http.Error(w, "pair/interval", http.StatusBadRequest)
			return
		}
		/* the newest taoKrakenMaxRows rows, whichever since was asked for: an
		   older since cannot reach further back */
		rows := make([]any, 0, taoKrakenMaxRows)
		for _, ts := range hist[len(hist)-(taoKrakenMaxRows-1):] {
			if ts >= since {
				rows = append(rows, []any{ts, "100", "101", "99", "100.5", "100.2", "5", 9})
			}
		}
		/* the current, not-yet-committed frame is always last */
		rows = append(rows, []any{open, "100", "102", "99", "101", "100.5", "1", 2})
		res := map[string]any{"TAOUSD": rows, "last": open}
		_ = json.NewEncoder(w).Encode(map[string]any{"error": []string{}, "result": res})
	}))
	defer srv.Close()
	taoKrakenBaseURL = srv.URL + taoEndpointKrakenOHLC

	var admitted atomic.Int32
	got, _, err := fetchKrakenTaoWindow(srv.Client(), "4d", step, hist, now, func() error {
		admitted.Add(1)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 1 || admitted.Load() != 1 {
		t.Fatalf("made %d Kraken requests / %d reservations, want 1 and 1", requests.Load(), admitted.Load())
	}
	/* the newest 4-day buckets fold from the rows Kraken still serves */
	if len(got) != 2 {
		t.Fatalf("aggregated %d candles, want 2: %+v", len(got), got)
	}
	for i, c := range got {
		want := last - int64(days-4-i*4)*86400
		if c.T != want || c.Granularity != 86400 || c.Source != sourceKraken {
			t.Fatalf("candle %d = %+v, want start %d", i, c, want)
		}
	}
	/* the oldest requested slot is outside the rolling window: still missing */
	for _, c := range got {
		if c.T == hist[0] {
			t.Fatalf("a slot older than the rolling window was filled: %+v", c)
		}
	}
}

// Source labels, kinds, real published limits and source-width granularity.
func TestTaoCoinbaseKrakenSourceLabels(t *testing.T) {
	sources := defaultTaoHistorySources(func(string) string { return "" })
	byID := map[string]taoHistorySource{}
	for _, s := range sources {
		byID[s.ID] = s
	}
	cb, ok := byID["coinbase:candles"]
	if !ok || cb.Source != sourceCoinbase || cb.Endpoint != taoEndpointCoinbaseCandles || cb.Kind != taoKindOHLC {
		t.Fatalf("coinbase source = %+v", cb)
	}
	kr, ok := byID["kraken:ohlc"]
	if !ok || kr.Source != sourceKraken || kr.Endpoint != taoEndpointKrakenOHLC || kr.Kind != taoKindOHLC {
		t.Fatalf("kraken source = %+v", kr)
	}
	if !cb.Verified || !kr.Verified || !cb.TrueOHLC || !kr.TrueOHLC {
		t.Fatalf("keyless OHLC sources must be verified true OHLC: cb=%+v kr=%+v", cb, kr)
	}
	if cb.PerMinLimit != 600 || kr.PerMinLimit != 60 {
		t.Fatalf("published per-minute limits = %d, %d; want 600, 60", cb.PerMinLimit, kr.PerMinLimit)
	}
	if !cb.Paginated || kr.Paginated {
		t.Fatalf("Coinbase pages into the past; Kraken serves one rolling window: cb=%v kr=%v", cb.Paginated, kr.Paginated)
	}
	if kr.MaxRows != taoKrakenMaxRows {
		t.Fatalf("kraken row cap = %d, want %d", kr.MaxRows, taoKrakenMaxRows)
	}
	/* a slot older than the 719 closed rows Kraken keeps is not coverable */
	krakenNow := taoTestNow()
	aligned := (krakenNow.Unix() / 1800) * 1800
	recent, older := aligned-1800, aligned-720*1800
	if n := kr.coverableCount("30m", 1800, []int64{older, recent}, krakenNow); n != 1 {
		t.Fatalf("kraken coverable count = %d, want the recent slot only", n)
	}
	cases := []struct {
		source string
		tf     string
		want   int64
	}{
		{sourceCoinbase, "30m", 300}, {sourceCoinbase, "4h", 3600}, {sourceCoinbase, "4d", 86400},
		{sourceKraken, "30m", 1800}, {sourceKraken, "4h", 14400}, {sourceKraken, "4d", 86400},
	}
	for _, c := range cases {
		if got := taoSourceGranularity(c.source, c.tf); got != c.want {
			t.Errorf("%s %s granularity = %d, want %d", c.source, c.tf, got, c.want)
		}
	}
	for _, s := range []string{"5m", "1d"} {
		if got := taoSourceGranularity(sourceCoinbase, s); got != 0 {
			t.Errorf("coinbase %s granularity = %d, want 0", s, got)
		}
	}
}

// Near-equal candidates take turns, the rotation survives a restart, and no
// source is picked twice in a row.
func TestTaoRoundRobinFairnessPersists(t *testing.T) {
	db := taoTestDB(t)
	taoResetGlobals(t)
	now := taoTestNow()

	mk := func(id string) taoHistorySource {
		return taoHistorySource{
			ID: id, Source: id, Endpoint: "/" + id, TelemetryID: "rest:" + id,
			Kind: taoKindOHLC, Verified: true, TrueOHLC: true, ClosedFinal: true,
			TimestampAligned: true, FreshnessLag: time.Minute, PerMinLimit: 10000,
			SupportsTF: func(string) bool { return true },
			Fetch: func(client *http.Client, tf string, step int64, missing []int64, at time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
				if err := admit(); err != nil {
					return nil, 0, err
				}
				if len(missing) == 0 {
					return nil, 0, nil
				}
				ts := missing[0]
				return []taoCandle{{
					T: ts, Timeframe: tf, Source: id, Endpoint: "/" + id, Kind: taoKindOHLC,
					Granularity: step, Open: 100, High: 101, Low: 99, Close: 100.5, FetchedAt: at.Unix(),
				}}, time.Millisecond, nil
			},
		}
	}
	sources := []taoHistorySource{mk("a"), mk("b"), mk("c")}

	var picks []string
	for run := 0; run < 3; run++ {
		rep, err := fillTaoTimeframe(db, nil, sources, "30m", now)
		if err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		for _, a := range rep.Attempted {
			if a.Outcome == "ok" {
				picks = append(picks, a.Source)
			}
		}
	}
	if len(picks) != 9 {
		t.Fatalf("picks = %v, want 9 attempts", picks)
	}
	counts := map[string]int{}
	for i, p := range picks {
		counts[p]++
		if i > 0 && picks[i-1] == p {
			t.Fatalf("source %s was chosen twice in a row: %v", p, picks)
		}
	}
	for _, id := range []string{"a", "b", "c"} {
		if counts[id] != 3 {
			t.Fatalf("%s chosen %d times in %v, want 3 each", id, counts[id], picks)
		}
	}

	/* the persisted state survives a restart: a fresh ranking resumes the cycle */
	missing, err := findTaoMissingSlots(db, "30m", now)
	if err != nil || len(missing) == 0 {
		t.Fatalf("missing slots = %d, err = %v", len(missing), err)
	}
	ranked, _, _ := rankTaoCandidates(db, sources, "30m", 1800, missing[:1], now)
	if len(ranked) != 3 {
		t.Fatalf("ranked %d candidates", len(ranked))
	}
	if ranked[0].Source.ID != picks[len(picks)-3] {
		t.Fatalf("rotation after restart picked %s, want %s (cycle %v)", ranked[0].Source.ID, picks[len(picks)-3], picks)
	}
}

// A cooling host is skipped before any call, and a real failure feeds the
// shared registry with the same cooldown the source state reports.
func TestTaoCooldownSkipsAndFeedsRegistry(t *testing.T) {
	db := taoTestDB(t)
	taoResetGlobals(t)
	now := taoTestNow()

	const host = "synthetic.example"
	var calls atomic.Int32
	src := taoHistorySource{
		ID: "synth:ohlc", Source: "synth", Endpoint: "/synth", TelemetryID: "rest:synth",
		Kind: taoKindOHLC, Verified: true, TrueOHLC: true, ClosedFinal: true,
		TimestampAligned: true, FreshnessLag: time.Minute, PerMinLimit: 100,
		Host:       func() string { return host },
		SupportsTF: func(string) bool { return true },
		Fetch: func(client *http.Client, tf string, step int64, missing []int64, at time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
			if err := admit(); err != nil {
				return nil, 0, err
			}
			calls.Add(1)
			return nil, 5 * time.Millisecond, &sourceFetchError{
				Source: "synth", Status: http.StatusTooManyRequests,
				Detail: "HTTP 429, rate limited, retry after 30s", RetryAfter: 30 * time.Second,
			}
		},
	}
	missing := taoWindowSlots(t, "30m", now)[:1]

	restCooldowns.set(host, now.Add(5*time.Minute))
	ranked, skipped, _ := rankTaoCandidates(db, []taoHistorySource{src}, "30m", 1800, missing, now)
	if len(ranked) != 0 || calls.Load() != 0 {
		t.Fatalf("a cooling source was ranked or called: ranked=%d calls=%d", len(ranked), calls.Load())
	}
	if len(skipped) != 1 || !strings.Contains(skipped[0].Reason, "cooldown") {
		t.Fatalf("skip reason = %+v", skipped)
	}

	restCooldowns.reset()
	rep, err := fillTaoTimeframe(db, nil, []taoHistorySource{src}, "30m", now)
	if err == nil {
		t.Fatal("a 429 must fail the fill")
	}
	if calls.Load() != 1 || rep.Requests != 1 {
		t.Fatalf("calls=%d requests=%d, want 1 and 1", calls.Load(), rep.Requests)
	}
	/* the cooldown starts at the moment the answer arrived, not at the fill's
	   start: a slow 429 must not spend its own Retry-After on the wire */
	at := time.Now()
	until, blocked := restCooldowns.blocked(host, at)
	if !blocked || until.Before(at.Add(29*time.Second)) || until.After(at.Add(31*time.Second)) {
		t.Fatalf("shared cooldown = %v blocked=%v, want 30s from the answer", until, blocked)
	}

	/* the next run skips the cooling source without a second call or a sleep */
	rep2, err := fillTaoTimeframe(db, nil, []taoHistorySource{src}, "30m", now)
	if err != nil {
		t.Fatalf("cooling source must be a clean skip: %v", err)
	}
	if calls.Load() != 1 || rep2.Requests != 0 {
		t.Fatalf("cooling source called again: calls=%d requests=%d", calls.Load(), rep2.Requests)
	}
	if len(rep2.Attempted) != 1 || !strings.Contains(rep2.Attempted[0].Reason, "cooldown") {
		t.Fatalf("attempted = %+v", rep2.Attempted)
	}
}

// Two cached sources compare directly at 10%; three use the median outlier;
// rows are never averaged; the 4-day phase difference between sources still
// compares the same interval.
func TestTaoOverlapValidationWithNewSources(t *testing.T) {
	now := taoTestNow()
	t1 := (now.Unix() / 14400) * 14400
	t2 := t1 - 14400
	t3 := t2 - 14400
	rows := []taoCandle{
		/* two sources within 10%: agree, serve one real row */
		{T: t1, Timeframe: "4h", Source: sourceCoinbase, Endpoint: taoEndpointCoinbaseCandles, Kind: taoKindOHLC, Open: 279, High: 286, Low: 278, Close: 280, FetchedAt: 100},
		{T: t1, Timeframe: "4h", Source: sourceKraken, Endpoint: taoEndpointKrakenOHLC, Kind: taoKindOHLC, Open: 284, High: 286, Low: 283, Close: 285, FetchedAt: 100},

		/* more than 10% apart: disputed, no average */
		{T: t2, Timeframe: "4h", Source: sourceCoinbase, Endpoint: taoEndpointCoinbaseCandles, Kind: taoKindOHLC, Open: 279, High: 281, Low: 278, Close: 280, FetchedAt: 100},
		{T: t2, Timeframe: "4h", Source: sourceKraken, Endpoint: taoEndpointKrakenOHLC, Kind: taoKindOHLC, Open: 330, High: 331, Low: 329, Close: 330, FetchedAt: 100},

		/* three: median 284, 400 is the outlier and is excluded */
		{T: t3, Timeframe: "4h", Source: sourceCoinbase, Endpoint: taoEndpointCoinbaseCandles, Kind: taoKindOHLC, Open: 279, High: 282, Low: 278, Close: 280, FetchedAt: 100},
		{T: t3, Timeframe: "4h", Source: sourceKraken, Endpoint: taoEndpointKrakenOHLC, Kind: taoKindOHLC, Open: 283, High: 285, Low: 282, Close: 284, FetchedAt: 100},
		{T: t3, Timeframe: "4h", Source: sourceTaostats, Endpoint: taoEndpointTaostatsPriceHistory, Kind: taoKindPriceSample, Open: 400, High: 400, Low: 400, Close: 400, FetchedAt: 200},
	}
	_, merged, sum := validateTaoRows(rows)
	if len(merged) != 3 {
		t.Fatalf("merged %d rows, want 3: %+v", len(merged), merged)
	}
	if merged[0].Disputed || merged[0].Close != 280 || merged[0].Source != sourceCoinbase || merged[0].Compared != 2 || merged[0].Agreed != 2 {
		t.Fatalf("two-source agreement = %+v", merged[0])
	}
	if !merged[1].Disputed || (merged[1].Close != 280 && merged[1].Close != 330) {
		t.Fatalf("two-source dispute = %+v", merged[1])
	}
	if merged[2].Disputed || merged[2].Close != 280 || merged[2].Source != sourceCoinbase {
		t.Fatalf("median outlier selection = %+v", merged[2])
	}
	if sum.Outliers != 1 || sum.BySource[sourceTaostats].Outliers != 1 {
		t.Fatalf("outlier summary = %+v", sum)
	}

	/* both sources report the same 4-day interval start, and the merge compares
	   them as one interval */
	slot := (now.Unix() / 345600) * 345600
	phase := []taoCandle{
		{T: slot, Timeframe: "4d", Source: sourceCoinbase, Endpoint: taoEndpointCoinbaseCandles, Kind: taoKindOHLC, Open: 280, High: 282, Low: 279, Close: 281, FetchedAt: 100},
		{T: slot, Timeframe: "4d", Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC, Kind: taoKindOHLC, Open: 279, High: 282, Low: 278, Close: 280, FetchedAt: 100},
	}
	_, merged4d, _ := validateTaoRows(phase)
	if len(merged4d) != 1 || merged4d[0].Compared != 2 || merged4d[0].Agreed != 2 || merged4d[0].Disputed {
		t.Fatalf("4-day interval grouping = %+v", merged4d)
	}
}

func TestTaoNearEqualFreshnessBand(t *testing.T) {
	mk := func(lag time.Duration) taoRankedCandidate {
		return taoRankedCandidate{
			CoverageCount: 1, TrueOHLC: true, ClosedFinal: true,
			TimestampAligned: true, FreshnessLag: lag, BudgetHeadroom: 1,
		}
	}
	if !taoNearEqual(mk(time.Minute), mk(30*time.Minute)) {
		t.Fatal("publication lags within half an hour must stay in the rotation band")
	}
	if taoNearEqual(mk(time.Minute), mk(2*time.Hour)) {
		t.Fatal("a source two hours behind must rank below a fresh one")
	}
}

// The keyless OHLC sources and CoinGecko's OHLC candle are near-equal on a
// recent slot, so three consecutive ranks pick three different providers.
func TestTaoKeylessSourcesRotate(t *testing.T) {
	db := taoTestDB(t)
	taoResetGlobals(t)
	now := taoTestNow()
	missing := []int64{(taoExpectedWindowOrFail(t, "4d", now))}
	sources := defaultTaoHistorySources(func(string) string { return "" })

	var picks []string
	for i := 0; i < 3; i++ {
		ranked, _, _ := rankTaoCandidates(db, sources, "4d", 345600, missing, now)
		if len(ranked) == 0 {
			t.Fatal("no ranked candidates")
		}
		picks = append(picks, ranked[0].Source.ID)
		recordTaoRotation(db, ranked[0].Source.ID, now)
	}
	seen := map[string]bool{}
	for _, p := range picks {
		seen[p] = true
	}
	if len(seen) != 3 {
		t.Fatalf("three ranks picked %v, want three different sources", picks)
	}
	for _, p := range picks {
		if p != "coinbase:candles" && p != "kraken:ohlc" && p != "coingecko:ohlc" {
			t.Fatalf("expected true OHLC sources to rotate, got %v", picks)
		}
	}
}

func taoExpectedWindowOrFail(t *testing.T, tf string, now time.Time) int64 {
	t.Helper()
	_, last, ok := taoExpectedWindow(tf, now)
	if !ok {
		t.Fatalf("no expected window for %s", tf)
	}
	return last
}

// The old archive layout gains the granularity column in place.
func TestTaoSchemaAddsGranularity(t *testing.T) {
	db, err := sql.Open("sqlite", t.TempDir()+"/legacy.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE tao_price_candles (
		timeframe TEXT NOT NULL, ts INTEGER NOT NULL, source TEXT NOT NULL DEFAULT 'coingecko',
		endpoint TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL DEFAULT 'OHLC candle',
		open REAL NOT NULL, high REAL NOT NULL, low REAL NOT NULL, close REAL NOT NULL,
		fetched_at INTEGER NOT NULL, carried INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (timeframe, ts, source))`); err != nil {
		t.Fatal(err)
	}
	if err := ensureTaoPriceSchema(db); err != nil {
		t.Fatal(err)
	}
	has, err := tableHasColumn(db, "tao_price_candles", "granularity")
	if err != nil || !has {
		t.Fatalf("granularity column: has=%v err=%v", has, err)
	}
	has, err = tableHasColumn(db, "tao_source_rotation", "last_used")
	if err != nil || !has {
		t.Fatalf("rotation table: has=%v err=%v", has, err)
	}
}

// Hover/focus, the legend and CSV carry source, endpoint, kind and the source
// candle width for every datum.
func TestTaoSourceLabelsFrontend(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	code := priceSourcesJS(t) +
		sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */") +
		sliceBetween(t, indexHTML, "/* ---- tao markets ---- */", "/* ---- end tao markets ---- */")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")

	runNode(t, node, escFn+`
const assert = require('node:assert/strict');
const TZ = 'UTC';
const document = { hidden: false, getElementById(){ return null; }, querySelectorAll(){ return []; } };
const localStorage = { getItem(){ return null; }, setItem(){} };
const window = { matchMedia(){ return { matches: false }; } };
let D = {price: {}};
`+csvField+code+`

const t = 1795939200;
const row = {t, timeframe:'4h', source:'coinbase', endpoint:'/products/TAO-USD/candles', kind:'OHLC candle',
  granularity:3600, open:99, high:101, low:98, close:100.5, fetchedAt:t};
const rowNative = {t: t + 14400, timeframe:'4h', source:'kraken', endpoint:'/0/public/OHLC', kind:'OHLC candle',
  granularity:14400, open:100, high:102, low:99, close:101, fetchedAt:t};
const view = {rows:[row,rowNative], step:14400, tf:'4h', mode:'close', source:'archive', gaps:[], maxVol:null,
  attempted:[], lastError:'', statusLabel:'', range:'30d', effectiveLive:false};
TAO.idx = -1;

const csv = taoCsv(view).trim().split('\r\n');
assert.equal(csv.length, 3);
assert.ok(csv[0].endsWith(',granularity_seconds'), 'CSV header names the source width: ' + csv[0]);
assert.ok(csv[1].includes(',coinbase,'), 'CSV row names the source');
assert.ok(csv[1].includes(',/products/TAO-USD/candles,'), 'CSV row names the endpoint');
assert.ok(csv[1].includes(',OHLC candle,'), 'CSV row names the kind');
assert.ok(csv[1].endsWith(',3600'), 'CSV row names the source candle width: ' + csv[1]);
assert.ok(csv[2].endsWith(',14400'));

const fields = taoReadFields(view,row,0,false);
const width = fields.find(f => f[0] === 'Interval width');
assert.ok(width, 'hover readout has an interval width row');
assert.equal(width[1], '1h source candles aggregated to 4-hour (4h)');
const nativeWidth = taoReadFields(view,rowNative,1,false).find(f => f[0] === 'Interval width');
assert.equal(nativeWidth[1], '4-hour (4h)', 'native-width rows label their real width');

const tip = taoTipContent(view,row,false);
assert.ok(tip.includes('Interval width: 1h source candles aggregated to 4-hour (4h)'), 'tooltip labels the width');

const metas = taoSourcesMeta([row,rowNative,{...row,t:row.t+86400}]);
assert.equal(metas.length, 2, 'one legend entry per distinct source/endpoint/kind/width');
const legend = mkLegend({...view, legendSources:metas});
assert.ok(legend.includes('coinbase') && legend.includes('/products/TAO-USD/candles') && legend.includes('OHLC candle'));
assert.ok(legend.includes('kraken') && legend.includes('/0/public/OHLC'));
assert.ok(legend.includes('1h candles') && legend.includes('4h candles'));

console.log('ok');
`)
}

// One provider can hold two rows in one archive bucket: a CoinGecko 4-day OHLC
// candle on the offset grid and a market_chart sample on the epoch grid group
// together. The agreement check counts the provider once per interval, so a
// CoinGecko price against a single Kraken price on the same interval is a
// two-source dispute, not a three-row vote that labels Kraken an outlier.
func TestTaoValidationCountsEachProviderOncePerInterval(t *testing.T) {
	now := taoTestNow()
	slot := (now.Unix() / 345600) * 345600
	rows := []taoCandle{
		/* both CoinGecko rows observe the epoch interval */
		{T: slot - 345600, Timeframe: "4d", Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
			Kind: taoKindOHLC, Open: 300, High: 305, Low: 295, Close: 300, FetchedAt: 100},
		{T: slot - 345600, Timeframe: "4d", Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoMarketChart,
			Kind: taoKindPriceSample, Open: 300, High: 300, Low: 300, Close: 300, FetchedAt: 100},
		{T: slot - 345600, Timeframe: "4d", Source: sourceKraken, Endpoint: taoEndpointKrakenOHLC,
			Kind: taoKindOHLC, Open: 250, High: 252, Low: 249, Close: 250, FetchedAt: 100},
	}
	all, merged, sum := validateTaoRows(rows)
	if len(all) != 3 {
		t.Fatalf("the raw view dropped rows: %+v", all)
	}
	if len(merged) != 1 {
		t.Fatalf("merged %d rows, want the one bucket: %+v", len(merged), merged)
	}
	got := merged[0]
	if got.Compared != 2 {
		t.Fatalf("compared %d rows, want one per provider: %+v", got.Compared, got)
	}
	if !got.Disputed {
		t.Fatalf("two providers 18%% apart are not disputed: %+v", got)
	}
	if sum.Outliers != 0 || sum.BySource[sourceKraken].Outliers != 0 {
		t.Fatalf("a provider was called an outlier on its own second row: %+v", sum)
	}
	if len(sum.Disputed) != 1 {
		t.Fatalf("disputed slots = %v, want the one bucket", sum.Disputed)
	}
}

// A CoinGecko 4-day candle sits one day off the epoch grid. It shares the
// display bucket with an epoch-grid candle, but its close observes a different
// four days, so the two must not be compared: a price that moved in the extra
// day would otherwise dispute two correct candles.
func TestTaoValidationDoesNotCompareDifferentIntervals(t *testing.T) {
	now := taoTestNow()
	slot := (now.Unix() / 345600) * 345600
	rows := []taoCandle{
		{T: slot, Timeframe: "4d", Source: sourceCoinbase, Endpoint: taoEndpointCoinbaseCandles,
			Kind: taoKindOHLC, Open: 100, High: 100, Low: 100, Close: 100, FetchedAt: 100},
		{T: slot + coingecko4dOffset, Timeframe: "4d", Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
			Kind: taoKindOHLC, Open: 120, High: 120, Low: 120, Close: 120, FetchedAt: 100},
	}
	all, merged, sum := validateTaoRows(rows)
	if len(all) != 2 || len(merged) != 1 {
		t.Fatalf("raw %d rows, merged %d rows; want both raw rows and one bucket", len(all), len(merged))
	}
	if merged[0].Disputed || all[0].Disputed || all[1].Disputed {
		t.Fatalf("closes of different intervals disputed: merged=%+v sum=%+v", merged[0], sum)
	}
	if len(sum.Disputed) != 0 || sum.Outliers != 0 {
		t.Fatalf("summary = %+v, want no dispute between different intervals", sum)
	}
	if merged[0].Compared != 1 || merged[0].Agreed != 1 {
		t.Fatalf("the served row compared %d of %d: each interval holds one provider",
			merged[0].Agreed, merged[0].Compared)
	}

	/* the same two closes on one interval are still a dispute */
	same := []taoCandle{
		{T: slot, Timeframe: "4d", Source: sourceCoinbase, Endpoint: taoEndpointCoinbaseCandles,
			Kind: taoKindOHLC, Open: 100, High: 100, Low: 100, Close: 100, FetchedAt: 100},
		{T: slot, Timeframe: "4d", Source: sourceKraken, Endpoint: taoEndpointKrakenOHLC,
			Kind: taoKindOHLC, Open: 120, High: 120, Low: 120, Close: 120, FetchedAt: 100},
	}
	_, mergedSame, sumSame := validateTaoRows(same)
	if len(mergedSame) != 1 || !mergedSame[0].Disputed || len(sumSame.Disputed) != 1 {
		t.Fatalf("rows of one interval must still dispute: %+v %+v", mergedSame, sumSame)
	}
}
