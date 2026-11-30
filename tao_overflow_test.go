package main

// Regression tests for the PR 50 overflow findings on the TAO/USD history path.

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// A full Taostats page means the window was cut off, so the newest row can sit
// mid-slot. That slot is dropped instead of being stored as a closed price.
func TestParseTaostatsTaoHistoryDropsCutOffNewestSlot(t *testing.T) {
	const step = int64(1800)
	now := time.Unix(1_700_100_000, 0).UTC() /* exactly a 30m boundary */
	slot0 := now.Unix() - 3600
	slot1 := now.Unix() - 1800

	build := func(n int) []byte {
		rows := make([]map[string]string, 0, n)
		for i := 0; i < n; i++ {
			rows = append(rows, map[string]string{
				"created_at": time.Unix(slot0+int64(i), 0).UTC().Format(time.RFC3339),
				"price":      "1.25",
			})
		}
		/* the last row is mid-slot: the page stopped before that slot closed */
		rows = append(rows, map[string]string{
			"created_at": time.Unix(slot1+60, 0).UTC().Format(time.RFC3339),
			"price":      "1.30",
		})
		raw, err := json.Marshal(map[string]any{"data": rows})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	candles, err := parseTaostatsTaoHistory(build(taostatsLimit-2), "30m", step, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(candles) != 2 {
		t.Fatalf("a short page must keep both slots, got %+v", candles)
	}
	if candles[1].T != slot1 || candles[1].Close != 1.30 {
		t.Fatalf("mid-slot sample lost from a short page: %+v", candles)
	}

	candles, err = parseTaostatsTaoHistory(build(taostatsLimit-1), "30m", step, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(candles) != 1 || candles[0].T != slot0 {
		t.Fatalf("a full page must drop the cut-off newest slot, got %+v", candles)
	}
}

// A full page with no pagination metadata is not a terminal page: the read
// cannot know the window ended, so the newest bucket drops exactly as the
// standalone parser drops it. An explicit terminal page keeps the bucket.
func TestTaostatsFullPageWithoutPaginationIsIncomplete(t *testing.T) {
	restCooldowns.reset()
	t.Cleanup(restCooldowns.reset)
	const step = int64(1800)
	now := time.Unix(1_700_100_000, 0).UTC()
	slot0, slot1 := now.Unix()-3600, now.Unix()-1800
	missing := []int64{slot0, slot1}

	rows := make([]map[string]string, 0, taostatsLimit)
	for i := 0; i < taostatsLimit/2; i++ {
		rows = append(rows, map[string]string{
			"created_at": time.Unix(slot0+int64(i), 0).UTC().Format(time.RFC3339),
			"price":      "1.25",
		})
		rows = append(rows, map[string]string{
			"created_at": time.Unix(slot1+int64(i), 0).UTC().Format(time.RFC3339),
			"price":      "1.30",
		})
	}
	fetch := func(body map[string]any) []taoCandle {
		t.Helper()
		/* each call reads the window from scratch */
		taostatsForgetPage("30m")
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(raw)
		}))
		t.Cleanup(srv.Close)
		old := taostatsPriceURL
		taostatsPriceURL = srv.URL
		t.Cleanup(func() { taostatsPriceURL = old })
		got, _, err := fetchTaostatsTaoWindow(srv.Client(), "synthetic-key", "30m", step, missing, now, func() error { return nil })
		if err != nil {
			t.Fatalf("fetch: %v", err)
		}
		return got
	}

	got := fetch(map[string]any{"data": rows})
	if len(got) != 1 || got[0].T != slot0 {
		t.Fatalf("full page without pagination kept %+v, want only the complete bucket %d", got, slot0)
	}
	got = fetch(map[string]any{"data": rows, "pagination": map[string]any{"next_page": nil}})
	if len(got) != 2 || got[0].T != slot0 || got[1].T != slot1 {
		t.Fatalf("explicit terminal page kept %+v, want both complete buckets", got)
	}
}

// A fill of one timeframe must not publish its error or its attempt time on
// another timeframe's chart.
func TestTaoHistStatusKeepsOutcomesPerTimeframe(t *testing.T) {
	taoHistState.reset()
	t.Cleanup(taoHistState.reset)
	now := time.Unix(1_700_100_000, 0)
	at30 := now.Add(-4 * time.Minute)
	taoHistState.setOutcome("30m", at30, []taoSourceAttempt{{Source: sourceCoinGecko, Outcome: "ok"}}, "")
	taoHistState.setOutcome("4h", now, []taoSourceAttempt{{Source: sourceTaostats, Outcome: "failed", Reason: "HTTP 500"}},
		"taostats tao price history: HTTP 500")

	att, at, errMsg := taoHistState.getAttempts("30m")
	if errMsg != "" {
		t.Fatalf("30m borrowed the 4h error: %q", errMsg)
	}
	if at != at30.Unix() || len(att) != 1 {
		t.Fatalf("30m record = %+v at %d", att, at)
	}
	att, at, errMsg = taoHistState.getAttempts("4h")
	if errMsg == "" || !strings.Contains(errMsg, "HTTP 500") || at != now.Unix() || len(att) != 1 {
		t.Fatalf("4h record = %+v at %d, err %q", att, at, errMsg)
	}
	if _, at, errMsg := taoHistState.getAttempts("4d"); at != 0 || errMsg != "" {
		t.Fatalf("a timeframe never filled has a record: at %d, err %q", at, errMsg)
	}
}

// Taostats is reached by the SN25 archive path and the TAO/USD history path:
// the published per-minute budget is one shared counter, and the SN25 daily
// budget is not spent by TAO fills.
func TestTaostatsMinuteBudgetIsSharedAcrossPaths(t *testing.T) {
	restCooldowns.reset()
	t.Cleanup(restCooldowns.reset)
	db := taoTestDB(t)
	now := time.Unix(1_700_100_000, 0)

	/* the SN25 archive path logged 3 requests, the TAO path 2, both on the
	   wall clock the shared minute window reads */
	for i := 0; i < 3; i++ {
		if err := recordSourceRequest(db, sourceTaostats, time.Now().Add(-10*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		recordTaoSourceRequest(db, sourceTaostats, time.Now().Add(-10*time.Second))
	}
	if got, err := taoRequestsUsedSince(db, sourceTaostats, time.Now().Add(-time.Minute)); err != nil || got != 5 {
		t.Fatalf("shared per-minute count = %d, err %v; want 5", got, err)
	}
	if ok, why := sourceGate(db, sourceTaostats, false, now); ok {
		t.Fatalf("sourceGate allowed a sixth request in the minute: %s", why)
	}
	sources := defaultTaoHistorySources(func(k string) string {
		if k == "TAOSTATS_API_KEY" {
			return "k"
		}
		return ""
	})
	ranked, skipped, _ := rankTaoCandidates(db, sources, "30m", 1800, []int64{now.Add(-time.Hour).Unix()}, now)
	for _, r := range ranked {
		if r.Source.Source == sourceTaostats {
			t.Fatal("taostats ranked with the shared minute budget spent")
		}
	}
	skippedTaostats := false
	for _, s := range skipped {
		if s.Source == sourceTaostats && strings.Contains(s.Reason, "rate limit") {
			skippedTaostats = true
		}
	}
	if !skippedTaostats {
		t.Fatalf("taostats not skipped for the spent budget: %+v", skipped)
	}

	/* four TAO requests must not spend the SN25 archive path's daily budget */
	db2 := taoTestDB(t)
	for i := 0; i < 4; i++ {
		recordTaoSourceRequest(db2, sourceTaostats, now.Add(-time.Hour))
	}
	if ok, why := sourceGate(db2, sourceTaostats, false, now); !ok {
		t.Fatalf("TAO requests spent the SN25 daily budget: %s", why)
	}
}

// The budget check and the request record are one step across concurrent
// fills: a limit of five is never recorded six times.
func TestTaoBudgetCheckAndRecordAreAtomic(t *testing.T) {
	db := taoTestDB(t)
	now := time.Unix(1_700_100_000, 0)
	src := taoHistorySource{
		ID: "test:limited", Source: "limited", Endpoint: "/limited",
		Kind: taoKindOHLC, Verified: true, TrueOHLC: true, ClosedFinal: true,
		TimestampAligned: true, PerMinLimit: 5, MaxSlotsPerCall: 10,
		SupportsTF: func(string) bool { return true },
		Fetch: func(client *http.Client, tf string, step int64, missing []int64, now time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
			if err := admit(); err != nil {
				return nil, 0, err
			}
			time.Sleep(20 * time.Millisecond)
			return nil, 0, errors.New("synthetic failure")
		},
	}
	/* one connection, so a lost INSERT cannot hide the count */
	db.SetMaxOpenConns(1)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fillTaoTimeframe(db, nil, []taoHistorySource{src}, "30m", now)
		}()
	}
	wg.Wait()
	used, cerr := taoSourceRequestsSince(db, "limited", now.Add(-time.Minute))
	if cerr != nil {
		t.Fatalf("request count: %v", cerr)
	}
	if used > 5 {
		t.Fatalf("recorded %d requests against a published limit of 5", used)
	}
	if used != 5 {
		t.Fatalf("recorded %d requests, want 5: the budget was not spent by concurrent fills", used)
	}
}

// The keyless TAO sources start their cooldown when the answer arrives too.
func TestTaoKeylessGetCooldownStartsAtResponse(t *testing.T) {
	restCooldowns.reset()
	t.Cleanup(restCooldowns.reset)
	const delay = 200 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"error":"rate limited"}`))
	}))
	t.Cleanup(srv.Close)
	start := time.Now()
	_, _, err := taoKeylessGet(&http.Client{Timeout: 5 * time.Second}, srv.URL, sourceCoinbase, "coinbase test", start)
	var fe *sourceFetchError
	if !errors.As(err, &fe) || fe.RetryAfter <= 0 {
		t.Fatalf("err = %v, want a rate-limit fetch error", err)
	}
	until, ok := restCooldowns.blocked(restHost(srv.URL), time.Now())
	if !ok {
		t.Fatal("429 did not start a host cooldown")
	}
	if d := until.Sub(start); d < 60*time.Second+delay/2 {
		t.Fatalf("cooldown starts %v after the request, before the %v answer", d, delay)
	}
}

// A coverage recheck error after a store is reported, not swallowed: the rows
// stay, but the status says why the fill stopped.
func TestTaoFillReportsCoverageRecheckError(t *testing.T) {
	db := taoTestDB(t)
	now := time.Unix(1_700_100_000, 0)
	/* poison one row so the recheck's scan fails while the store still commits */
	if _, err := db.Exec(`CREATE TRIGGER poison_candle AFTER INSERT ON tao_price_candles BEGIN
		INSERT OR IGNORE INTO tao_price_candles
			(timeframe, ts, source, endpoint, kind, open, high, low, close, fetched_at, carried, granularity)
		VALUES ('30m', 999999999, 'poison', '', 'price sample', 1, 1, 1, 'not a number', 1, 0, 1);
	END`); err != nil {
		t.Fatal(err)
	}
	src := taoHistorySource{
		ID: "test:fixture", Source: "fixture", Endpoint: "/fixture",
		Kind: taoKindPriceSample, Verified: true, ClosedFinal: true,
		PerMinLimit: 30, MaxSlotsPerCall: 10,
		SupportsTF: func(string) bool { return true },
		Fetch: func(client *http.Client, tf string, step int64, missing []int64, now time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
			if err := admit(); err != nil {
				return nil, 0, err
			}
			return []taoCandle{{
				T: missing[0], Timeframe: tf, Source: "fixture", Endpoint: "/fixture",
				Kind: taoKindPriceSample, Open: 1, High: 1, Low: 1, Close: 1, FetchedAt: now.Unix(),
			}}, 0, nil
		},
	}
	rep, err := fillTaoTimeframe(db, nil, []taoHistorySource{src}, "30m", now)
	if err == nil {
		t.Fatalf("a failed coverage recheck was swallowed: %+v", rep)
	}
	if rep.Stored == 0 {
		t.Fatalf("the stored row is real and must be counted: %+v", rep)
	}
	if !strings.Contains(err.Error(), "Scan error") {
		t.Fatalf("err = %v, want the recheck read error", err)
	}
	_, _, fail := taoHistState.getAttempts("30m")
	if !strings.Contains(fail, "Scan error") {
		t.Fatalf("status does not explain the stopped fill: %q", fail)
	}
}

// The published per-minute window is the physical last minute at the moment of
// the check, not "everything since the fill started": a request older than a
// minute no longer holds a source back just because the fill began later.
func TestTaoBudgetWindowUsesReservationClock(t *testing.T) {
	taoResetGlobals(t)
	db := taoTestDB(t)
	fillStart := time.Now().Add(-10 * time.Minute)
	src := taoHistorySource{
		ID: "one:ohlc", Source: "one", Endpoint: "/one",
		Kind: taoKindOHLC, Verified: true, TrueOHLC: true, ClosedFinal: true,
		TimestampAligned: true, FreshnessLag: time.Minute, PerMinLimit: 1,
		SupportsTF: func(string) bool { return true },
	}
	/* a request over ten minutes old: outside any last-minute window */
	recordTaoSourceRequest(db, "one", fillStart.Add(-30*time.Second))

	ranked, skipped, _ := rankTaoCandidates(db, []taoHistorySource{src}, "30m", 1800,
		[]int64{fillStart.Add(-time.Hour).Unix()}, fillStart)
	if len(ranked) != 1 {
		t.Fatalf("a request older than the minute still spent the budget: skipped %+v", skipped)
	}
	if ranked[0].BudgetRemaining != 1 {
		t.Fatalf("budget remaining = %d, want the full 1", ranked[0].BudgetRemaining)
	}
}

// Each request is reserved at the instant it is sent. A fill that started
// minutes earlier, as a paginated source does, must not stamp its later
// requests in the past where the next fill's window cannot see them.
func TestTaoReservationIsStampedAtRequestTime(t *testing.T) {
	taoResetGlobals(t)
	db := taoTestDB(t)
	fillStart := time.Unix(1_700_100_000, 0)
	src := taoHistorySource{
		ID: "fixture:ohlc", Source: "fixture", Endpoint: "/fixture",
		Kind: taoKindPriceSample, Verified: true, ClosedFinal: true,
		PerMinLimit: 30, MaxSlotsPerCall: 10,
		SupportsTF: func(string) bool { return true },
		Fetch: func(client *http.Client, tf string, step int64, missing []int64, at time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
			if err := admit(); err != nil {
				return nil, 0, err
			}
			return []taoCandle{{
				T: missing[0], Timeframe: tf, Source: "fixture", Endpoint: "/fixture",
				Kind: taoKindPriceSample, Open: 1, High: 1, Low: 1, Close: 1, FetchedAt: at.Unix(),
			}}, 0, nil
		},
	}
	before := time.Now()
	rep, err := fillTaoTimeframe(db, nil, []taoHistorySource{src}, "30m", fillStart)
	if err != nil || rep.Requests != 1 {
		t.Fatalf("fill: requests %d err %v", rep.Requests, err)
	}
	var at int64
	if err := db.QueryRow(`SELECT MAX(at) FROM tao_source_requests WHERE source = ?`, "fixture").Scan(&at); err != nil {
		t.Fatalf("reservation row: %v", err)
	}
	if at < before.Unix() {
		t.Fatalf("reservation stamped at %d, before the request at %d: it carries the fill's start", at, before.Unix())
	}
}

// A failed call's cooldown starts when its answer arrived. On the fill's own
// clock the Retry-After floor could end before the host was told to wait, and
// the next fill re-dials it while it is still limiting.
func TestTaoFailureCooldownStartsAtAnswerArrival(t *testing.T) {
	taoResetGlobals(t)
	db := taoTestDB(t)
	fillStart := time.Unix(1_700_100_000, 0)
	const host = "slow.example"
	const delay = 400 * time.Millisecond
	src := taoHistorySource{
		ID: "slow:ohlc", Source: "slow", Endpoint: "/slow", TelemetryID: "rest:slow",
		Kind: taoKindOHLC, Verified: true, TrueOHLC: true, ClosedFinal: true,
		TimestampAligned: true, FreshnessLag: time.Minute, PerMinLimit: 60,
		Host:       func() string { return host },
		SupportsTF: func(string) bool { return true },
		Fetch: func(client *http.Client, tf string, step int64, missing []int64, at time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
			if err := admit(); err != nil {
				return nil, 0, err
			}
			time.Sleep(delay)
			return nil, delay, &sourceFetchError{Source: "slow", Status: http.StatusTooManyRequests,
				Detail: "HTTP 429", RetryAfter: 45 * time.Second}
		},
	}
	start := time.Now()
	if _, err := fillTaoTimeframe(db, nil, []taoHistorySource{src}, "30m", fillStart); err == nil {
		t.Fatal("a 429 must fail the fill")
	}
	until, blocked := restCooldowns.blocked(host, time.Now())
	if !blocked || until.Sub(start) < 45*time.Second+delay/2 {
		t.Fatalf("shared cooldown %v blocked=%v, want 45s from the %v answer", until, blocked, delay)
	}
	st, ok := getTaoSourceState(db, "slow")
	if !ok || st.Until < start.Add(45*time.Second).Unix() {
		t.Fatalf("source state = %+v, want a wait ending at least 45s after the answer", st)
	}
}

// The CoinGecko TAO fetch starts its host cooldown when the 429 arrived.
func TestTaoCoinGeckoCooldownStartsAtAnswerArrival(t *testing.T) {
	restCooldowns.reset()
	t.Cleanup(restCooldowns.reset)
	const delay = 300 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"rate limited"}`))
	}))
	t.Cleanup(srv.Close)
	start := time.Now()
	_, _, err := taoCoinGeckoGet(&http.Client{Timeout: 5 * time.Second}, srv.URL+"/ohlc", "",
		"coingecko tao ohlc", time.Unix(1_700_100_000, 0))
	var rl *restRateLimitedError
	if !errors.As(err, &rl) || !rl.Fresh {
		t.Fatalf("err = %v, want a fresh rate limit", err)
	}
	if d := rl.Until.Sub(start); d < 60*time.Second+delay/2 {
		t.Fatalf("cooldown starts %v after the request, before the %v answer", d, delay)
	}
	until, blocked := restCooldowns.blocked(restHost(srv.URL+"/ohlc"), time.Now())
	if !blocked || !until.Equal(rl.Until) {
		t.Fatalf("host cooldown = %v %v, want %v", until, blocked, rl.Until)
	}
}
