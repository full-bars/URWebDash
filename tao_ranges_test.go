package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func taoTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "tao_ranges.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := ensureTaoPriceSchema(db); err != nil {
		t.Fatal(err)
	}
	/* the TAO path shares the Taostats per-minute budget with the SN25 archive
	   path, so it reads that path's request log too */
	if err := ensureSourceStateSchema(db); err != nil {
		t.Fatal(err)
	}
	return db
}

// Only verified TAO/USD history endpoints are eligible. Metadata-only endpoints
// (Taostats /v1/coingecko/asset and /v1/coingecko/pair), SN25 alpha USD
// (bittensor.ai, GeckoTerminal pool OHLCV) and chain-only WebSocket RPCs are
// explicitly rejected.
func TestTaoHistoryVerifiedSourcesAndExclusions(t *testing.T) {
	accepted := [][2]string{
		{sourceCoinGecko, taoEndpointCoinGeckoOHLC},
		{sourceCoinGecko, taoEndpointCoinGeckoMarketChart},
		{sourceCoinbase, taoEndpointCoinbaseCandles},
		{sourceKraken, taoEndpointKrakenOHLC},
		{sourceTaostats, taoEndpointTaostatsPriceHistory},
	}
	for _, tc := range accepted {
		if !isVerifiedTaoHistorySource(tc[0], tc[1]) {
			t.Errorf("expected verified TAO history source %q %q to be accepted", tc[0], tc[1])
		}
	}

	rejected := [][2]string{
		{sourceTaostats, "/v1/coingecko/asset"},
		{sourceTaostats, "/v1/coingecko/pair"},
		{sourceBittensorAI, "/api/v2/subnets/25/candles"},
		{sourceGecko, "/api/v2/networks/bittensor/pools/0-25/ohlcv/hour"},
		{sourceBittensorRPC, "wss://archive.chain.opentensor.ai:443"},
		{taostatsRPCLabel, "wss://openrpc.taostats.io:443"},
	}
	for _, tc := range rejected {
		if isVerifiedTaoHistorySource(tc[0], tc[1]) {
			t.Errorf("non-history or non-TAO source %q %q must be rejected", tc[0], tc[1])
		}
	}

	sources := defaultTaoHistorySources(func(k string) string {
		if k == "TAOSTATS_API_KEY" {
			return "test-key"
		}
		return ""
	})
	if len(sources) != 5 {
		t.Fatalf("got %d default sources, want 5", len(sources))
	}
	for _, s := range sources {
		if !s.Verified || !isVerifiedTaoHistorySource(s.Source, s.Endpoint) {
			t.Errorf("unverified source registered: %+v", s)
		}
		if strings.Contains(s.Endpoint, "coingecko/asset") || strings.Contains(s.Endpoint, "coingecko/pair") {
			t.Errorf("metadata endpoint leaked into candidates: %s", s.Endpoint)
		}
		if s.Source == sourceBittensorAI || s.Source == sourceGecko {
			t.Errorf("SN25 alpha source leaked into TAO candidates: %s", s.Source)
		}
	}
}

// Candidate ranking uses capability, coverage, fidelity, finality, alignment,
// freshness, measured latency and remaining published budget headroom — never a
// fixed provider priority list or invented smaller daily caps.
func TestTaoCandidateRankingNoFixedPriority(t *testing.T) {
	db := taoTestDB(t)
	sourceTelemetry.reset()
	restCooldowns.reset()
	t.Cleanup(func() {
		sourceTelemetry.reset()
		restCooldowns.reset()
	})

	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	step := taoCandleSteps["4d"]

	/* 1. Coverage beats fidelity: a source that reaches the 400-day-old slot
	   outranks one that stops at its own published history limit. Coinbase
	   and Kraken page into the past, so they cover it too; CoinGecko's OHLC
	   and market_chart stop at 365 days. */
	oldSlot := now.Add(-400 * 24 * time.Hour).Unix()
	recentSlot := now.Add(-20 * 24 * time.Hour).Unix()
	missing := []int64{oldSlot, recentSlot}
	sources := defaultTaoHistorySources(func(k string) string {
		if k == "TAOSTATS_API_KEY" {
			return "k"
		}
		return ""
	})
	ranked, _, _ := rankTaoCandidates(db, sources, "4d", step, missing, now)
	if len(ranked) != 5 {
		t.Fatalf("got %d ranked candidates, want 5", len(ranked))
	}
	if ranked[0].CoverageCount != 2 {
		t.Fatalf("expected the top candidate to cover both slots, got %s (cov=%d)", ranked[0].Source.ID, ranked[0].CoverageCount)
	}
	if ranked[0].Source.Source != sourceCoinbase && ranked[0].Source.Source != sourceKraken && ranked[0].Source.Source != sourceTaostats {
		t.Fatalf("expected a source with full history coverage first, got %s", ranked[0].Source.ID)
	}
	var cgOHLC, tsIdx, cbIdx, krIdx int
	for i, r := range ranked {
		switch r.Source.ID {
		case "coingecko:ohlc":
			cgOHLC = i
			if r.CoverageCount != 1 {
				t.Fatalf("coingecko:ohlc should cover only the recent slot, got %d", r.CoverageCount)
			}
		case "taostats:price_history":
			tsIdx = i
		case "coinbase:candles":
			cbIdx = i
		case "kraken:ohlc":
			krIdx = i
		}
	}
	if !(tsIdx < cgOHLC) {
		t.Fatalf("taostats (2 slots, price sample) must rank above coingecko:ohlc (1 slot) — ts=%d cg=%d", tsIdx, cgOHLC)
	}
	if !(cbIdx < cgOHLC && krIdx < cgOHLC) {
		t.Fatalf("Coinbase/Kraken cover the old slot and must rank above the capped CoinGecko entries — cb=%d kr=%d cg=%d", cbIdx, krIdx, cgOHLC)
	}

	/* 2. Equal coverage: true OHLC candles beat price samples. */
	recentOnly := []int64{recentSlot}
	ranked2, _, _ := rankTaoCandidates(db, sources, "4d", step, recentOnly, now)
	if len(ranked2) != 5 {
		t.Fatalf("got %d ranked candidates, want 5", len(ranked2))
	}
	if !ranked2[0].TrueOHLC {
		t.Fatalf("expected a true OHLC candidate first on equal coverage, got %s", ranked2[0].Source.ID)
	}
	firstSample := -1
	for i, r := range ranked2 {
		if !r.TrueOHLC {
			firstSample = i
			break
		}
	}
	if firstSample < 0 {
		t.Fatal("expected price sample candidates in the ranking")
	}
	for _, r := range ranked2[firstSample:] {
		if r.TrueOHLC {
			t.Fatalf("OHLC %s ranked below a price sample", r.Source.ID)
		}
	}

	/* 3. Synthetic tie-breakers: finality > alignment > freshness > measured latency > budget headroom. */
	mkCand := func(id, src string, ohlc, closed, aligned bool, lag time.Duration, limit int) taoHistorySource {
		return taoHistorySource{
			ID: id, Source: src, Endpoint: "/" + id, TelemetryID: "rest:" + src,
			Kind: taoKindOHLC, Verified: true, TrueOHLC: ohlc, ClosedFinal: closed,
			TimestampAligned: aligned, FreshnessLag: lag, PerMinLimit: limit,
			SupportsTF: func(string) bool { return true },
		}
	}
	/* Measured latency breaks ties when coverage/fidelity/finality/alignment/freshness match. */
	sourceTelemetry.record("rest:fast", "fast.example", "api", 35*time.Millisecond, nil, now)
	sourceTelemetry.record("rest:slow", "slow.example", "api", 240*time.Millisecond, nil, now)
	latRanked, _, _ := rankTaoCandidates(db, []taoHistorySource{
		mkCand("a-slow", "slow", true, true, true, time.Minute, 30),
		mkCand("z-fast", "fast", true, true, true, time.Minute, 30),
	}, "30m", 1800, []int64{now.Unix() - 3600}, now)
	if latRanked[0].Source.ID != "z-fast" {
		t.Fatalf("lower measured latency should win, got %s", latRanked[0].Source.ID)
	}

	/* Remaining published headroom breaks ties when latency matches. The
	   reservation log lives on the wall clock: a request made ten seconds ago
	   is inside the minute window whatever the fill's own start time is. */
	sourceTelemetry.record("rest:tight", "tight.example", "api", 50*time.Millisecond, nil, now)
	sourceTelemetry.record("rest:roomy", "roomy.example", "api", 50*time.Millisecond, nil, now)
	for i := 0; i < 4; i++ {
		recordTaoSourceRequest(db, "tight", time.Now().Add(-10*time.Second))
	}
	headRanked, _, _ := rankTaoCandidates(db, []taoHistorySource{
		mkCand("a-tight", "tight", true, true, true, time.Minute, 5),
		mkCand("z-roomy", "roomy", true, true, true, time.Minute, 5),
	}, "30m", 1800, []int64{now.Unix() - 3600}, now)
	if headRanked[0].Source.ID != "z-roomy" {
		t.Fatalf("higher remaining headroom should win, got %s", headRanked[0].Source.ID)
	}

	/* No invented 4/day cap: 10 requests over the past 2 hours (outside the rolling minute)
	   must NOT block Taostats (published ceiling is 5/min). */
	for i := 0; i < 10; i++ {
		recordTaoSourceRequest(db, sourceTaostats, now.Add(-10*time.Minute))
	}
	tsOnly, _, _ := rankTaoCandidates(db, sources, "30m", 1800, []int64{now.Unix() - 3600}, now)
	foundTS := false
	for _, r := range tsOnly {
		if r.Source.Source == sourceTaostats {
			foundTS = true
		}
	}
	if !foundTS {
		t.Fatal("taostats should remain eligible with 10 earlier requests outside the 1-minute published ceiling")
	}
}

// On 429/403/Cloudflare 1010 or failure, the orchestrator immediately promotes
// the next best candidate with zero sleep, records real call latency, and when
// every eligible source fails reports explicit empty state naming attempted sources.
func TestTaoImmediateFailoverCooldownAndLatency(t *testing.T) {
	db := taoTestDB(t)
	sourceTelemetry.reset()
	restCooldowns.reset()
	taoHistState.reset()
	t.Cleanup(func() {
		sourceTelemetry.reset()
		restCooldowns.reset()
		taoHistState.reset()
	})

	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	slot1 := now.Add(-2 * time.Hour).Unix()
	slot2 := now.Add(-1 * time.Hour).Unix()

	var cgHits, cgMarketHits, tsHits atomic.Int32
	var tsMode atomic.Int32 /* 0 = ok, 1 = cloudflare 1010 */
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/ohlc"):
			cgHits.Add(1)
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"status":{"error_code":429,"error_message":"rate limit"}}`))
		case strings.Contains(r.URL.Path, "/market_chart"):
			cgMarketHits.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"prices":[]}`))
		case strings.Contains(r.URL.Path, "/v1/price/history"):
			tsHits.Add(1)
			if tsMode.Load() == 1 {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`error code: 1010`))
				return
			}
			body := fmt.Sprintf(`{"data":[{"created_at":%q,"price":"281.50"},{"created_at":%q,"price":"283.25"}]}`,
				time.Unix(slot1+300, 0).UTC().Format(time.RFC3339),
				time.Unix(slot2+300, 0).UTC().Format(time.RFC3339))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(body))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	oldOHLC, oldMC, oldTS := taoOHLCBaseURL, taoMarketChartBaseURL, taostatsPriceURL
	oldCB, oldKR := taoCoinbaseBaseURL, taoKrakenBaseURL
	/* Distinct host aliases so CoinGecko host cooldown does not block Taostats test server. */
	taoOHLCBaseURL = srv.URL + "/ohlc"
	taoMarketChartBaseURL = srv.URL + "/market_chart"
	taostatsPriceURL = strings.Replace(srv.URL, "127.0.0.1", "localhost", 1) + "/v1/price/history"
	taoCoinbaseBaseURL = srv.URL + "/products/TAO-USD/candles"
	taoKrakenBaseURL = srv.URL + "/0/public/OHLC"
	t.Cleanup(func() {
		taoOHLCBaseURL, taoMarketChartBaseURL, taostatsPriceURL = oldOHLC, oldMC, oldTS
		taoCoinbaseBaseURL, taoKrakenBaseURL = oldCB, oldKR
	})

	env := func(k string) string {
		if k == "TAOSTATS_API_KEY" {
			return "SECRET_TS_KEY_NEVER_LOG"
		}
		return ""
	}
	sources := defaultTaoHistorySources(env)
	start := time.Now()
	rep, err := fillTaoTimeframe(db, srv.Client(), sources, "30m", now)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("failover to taostats should succeed: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("failover took %v; must happen immediately with zero sleep", elapsed)
	}
	if cgHits.Load() != 1 || cgMarketHits.Load() != 0 || tsHits.Load() != 1 {
		t.Fatalf("hits cgOHLC=%d cgMC=%d ts=%d; want 1, 0 (skipped via host cooldown), 1",
			cgHits.Load(), cgMarketHits.Load(), tsHits.Load())
	}
	if rep.Stored != 2 {
		t.Fatalf("stored %d rows from taostats failover, want 2", rep.Stored)
	}

	/* Verify real call latency recorded for both CoinGecko and Taostats. */
	if rec, ok := sourceTelemetry.get("rest:coingecko"); !ok || !rec.HasLatency || !rec.RateLimited {
		t.Fatalf("coingecko telemetry missing latency or rate-limit flag: ok=%v %+v", ok, rec)
	}
	if rec, ok := sourceTelemetry.get("rest:taostats"); !ok || !rec.HasLatency || !rec.OK {
		t.Fatalf("taostats telemetry missing real latency: ok=%v %+v", ok, rec)
	}

	/* Verify stored rows carry exact source, endpoint and kind ("price sample"). */
	rows, err := readTaoCandles(db, "30m")
	if err != nil || len(rows) != 2 {
		t.Fatalf("readTaoCandles: len=%d err=%v", len(rows), err)
	}
	for _, r := range rows {
		if r.Source != sourceTaostats || r.Endpoint != taoEndpointTaostatsPriceHistory || r.Kind != taoKindPriceSample {
			t.Errorf("row labels wrong: %+v", r)
		}
	}

	/* Now test total failure on 4h: CoinGecko still in cooldown, Taostats returns Cloudflare 1010. */
	tsMode.Store(1)
	_, err = fillTaoTimeframe(db, srv.Client(), defaultTaoHistorySources(env), "4h", now)
	if err == nil {
		t.Fatal("expected error when every eligible source fails")
	}
	rec := httptest.NewRecorder()
	handleTaoArchiveFill(db, env, nil, func() time.Time { return now })(rec, httptest.NewRequest("GET", "/api/tao-archive?timeframe=4h", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "SECRET_TS_KEY_NEVER_LOG") {
		t.Fatal("API key leaked into /api/tao-archive response")
	}
	var payload taoArchivePayload
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if payload.HasStoredHistory || payload.Count != 0 || payload.StatusLabel != taoNoHistoryLabel {
		t.Fatalf("unexpected empty payload: %+v", payload)
	}
	if len(payload.Attempted) < 2 {
		t.Fatalf("expected attempted sources listed with reasons, got %+v", payload.Attempted)
	}
	joined := fmt.Sprintf("%+v", payload.Attempted)
	if !strings.Contains(joined, "coingecko") || !strings.Contains(joined, "taostats") || !strings.Contains(joined, "1010") {
		t.Fatalf("attempted list must name attempted sources and why: %s", joined)
	}
}

// Verified cached rows satisfy already-closed historical slots and avoid REST
// calls, while live quotes remain independent and fresh. Also verifies in-place
// migration of older tao_price_candles schemas.
func TestTaoCacheCoverageSkipsPaidRESTButLiveTailStaysFresh(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy_tao.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	/* Create old schema without endpoint, kind, carried columns. */
	_, err = db.Exec(`CREATE TABLE tao_price_candles (
		timeframe TEXT NOT NULL, ts INTEGER NOT NULL, source TEXT NOT NULL DEFAULT 'coingecko',
		open REAL NOT NULL, high REAL NOT NULL, low REAL NOT NULL, close REAL NOT NULL,
		fetched_at INTEGER NOT NULL, PRIMARY KEY (timeframe, ts, source))`)
	if err != nil {
		t.Fatal(err)
	}
	if err := ensureTaoPriceSchema(db); err != nil {
		t.Fatalf("schema migration failed: %v", err)
	}

	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	first, last, ok := taoExpectedWindow("4d", now)
	if !ok {
		t.Fatal("expected valid 4d window")
	}
	step := taoCandleSteps["4d"]
	/* Seed every closed 4d slot with offset timestamps (e.g. +86400s day alignment like CoinGecko 4d). */
	var seed []taoCandle
	for ts := first; ts <= last; ts += step {
		seed = append(seed, taoCandle{
			T: ts + 86400, Timeframe: "4d", Source: sourceCoinGecko,
			Endpoint: taoEndpointCoinGeckoOHLC, Kind: taoKindOHLC,
			Open: 270, High: 285, Low: 265, Close: 280, FetchedAt: now.Unix(),
		})
	}
	if _, err := storeTaoCandles(db, "4d", step, seed, now); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "should not be called when closed slots are cached", http.StatusTeapot)
	}))
	defer srv.Close()
	oldOHLC, oldMC, oldTS := taoOHLCBaseURL, taoMarketChartBaseURL, taostatsPriceURL
	oldCB, oldKR := taoCoinbaseBaseURL, taoKrakenBaseURL
	taoOHLCBaseURL = srv.URL + "/ohlc"
	taoMarketChartBaseURL = srv.URL + "/mc"
	taostatsPriceURL = srv.URL + "/ts"
	taoCoinbaseBaseURL = srv.URL + "/cb"
	taoKrakenBaseURL = srv.URL + "/kr"
	t.Cleanup(func() {
		taoOHLCBaseURL, taoMarketChartBaseURL, taostatsPriceURL = oldOHLC, oldMC, oldTS
		taoCoinbaseBaseURL, taoKrakenBaseURL = oldCB, oldKR
	})

	sources := defaultTaoHistorySources(func(k string) string {
		if k == "TAOSTATS_API_KEY" {
			return "paid-key"
		}
		return ""
	})
	rep, err := fillTaoTimeframe(db, srv.Client(), sources, "4d", now)
	if err != nil {
		t.Fatalf("fillTaoTimeframe cached: %v", err)
	}
	if rep.Requests != 0 || calls.Load() != 0 {
		t.Fatalf("expected 0 REST calls for fully cached closed slots, got rep=%d http=%d", rep.Requests, calls.Load())
	}

	/* Cached historical rows never block fresh live tail updates. */
	taoLiveTail.reset()
	t.Cleanup(taoLiveTail.reset)
	if !taoLiveTail.add(priceDoc{TAOUSD: 291.75, TAOUSDSource: sourceCoinGecko}, now.Add(10*time.Second)) {
		t.Fatal("fresh live TAO quote must append independently of cached archive")
	}
	pts, checked, changed := taoLiveTail.sinceSnapshot(0)
	if len(pts) != 1 || pts[0].Close != 291.75 || pts[0].Kind != taoKindPriceSample || pts[0].Endpoint != taoEndpointCoinGeckoSimplePrice {
		t.Fatalf("live tail point mismatch: %+v", pts)
	}
	if checked != now.Add(10*time.Second).Unix() || changed != checked {
		t.Fatalf("live timestamps mismatch: checked=%d changed=%d", checked, changed)
	}
}

// Overlap validation runs strictly on cached rows (zero network calls):
//   - 2 sources compare directly with a 10% dispute threshold;
//   - 3+ sources use median outlier;
//   - rows are never averaged or blended.
func TestTaoOverlapValidationCacheOnly(t *testing.T) {
	t1 := int64(1795831200)
	t2 := t1 + 1800
	t3 := t2 + 1800
	t4 := t3 + 1800

	rows := []taoCandle{
		/* t1: 2 sources within 10% (280 vs 290 = 3.5%) -> agrees, OHLC chosen untouched (not averaged to 285). */
		{T: t1, Timeframe: "30m", Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC, Kind: taoKindOHLC, Open: 279, High: 282, Low: 278, Close: 280, FetchedAt: 100},
		{T: t1, Timeframe: "30m", Source: sourceTaostats, Endpoint: taoEndpointTaostatsPriceHistory, Kind: taoKindPriceSample, Open: 290, High: 290, Low: 290, Close: 290, FetchedAt: 200},

		/* t2: 2 sources >10% apart (280 vs 330 = 16.4%) -> disputed, exact OHLC value kept untouched. */
		{T: t2, Timeframe: "30m", Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC, Kind: taoKindOHLC, Open: 279, High: 281, Low: 278, Close: 280, FetchedAt: 100},
		{T: t2, Timeframe: "30m", Source: sourceTaostats, Endpoint: taoEndpointTaostatsPriceHistory, Kind: taoKindPriceSample, Open: 330, High: 330, Low: 330, Close: 330, FetchedAt: 100},

		/* t3: 3 sources -> median 284; 400 is >10% outlier and excluded; exact non-outlier row kept. */
		{T: t3, Timeframe: "30m", Source: "src-outlier", Endpoint: "/ohlc", Kind: taoKindOHLC, Open: 395, High: 405, Low: 390, Close: 400, FetchedAt: 500},
		{T: t3, Timeframe: "30m", Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC, Kind: taoKindOHLC, Open: 279, High: 282, Low: 278, Close: 280, FetchedAt: 100},
		{T: t3, Timeframe: "30m", Source: sourceTaostats, Endpoint: taoEndpointTaostatsPriceHistory, Kind: taoKindPriceSample, Open: 284, High: 284, Low: 284, Close: 284, FetchedAt: 100},

		/* t4: 3 sources all >10% apart -> no majority, disputed, none flagged outlier. */
		{T: t4, Timeframe: "30m", Source: "s1", Endpoint: "/a", Kind: taoKindOHLC, Open: 100, High: 100, Low: 100, Close: 100, FetchedAt: 100},
		{T: t4, Timeframe: "30m", Source: "s2", Endpoint: "/b", Kind: taoKindPriceSample, Open: 200, High: 200, Low: 200, Close: 200, FetchedAt: 100},
		{T: t4, Timeframe: "30m", Source: "s3", Endpoint: "/c", Kind: taoKindPriceSample, Open: 350, High: 350, Low: 350, Close: 350, FetchedAt: 100},
	}

	_, merged, sum := validateTaoRows(rows)
	if sum.OutlierLimitPct != 10 {
		t.Fatalf("OutlierLimitPct = %d, want 10", sum.OutlierLimitPct)
	}
	if len(merged) != 4 {
		t.Fatalf("got %d merged rows, want 4", len(merged))
	}

	/* t1: agreed, OHLC preferred, never averaged */
	if merged[0].Disputed || merged[0].Close != 280 || merged[0].Kind != taoKindOHLC || merged[0].Agreed != 2 || merged[0].Compared != 2 {
		t.Errorf("t1 mismatch: %+v", merged[0])
	}
	/* t2: disputed (>10%), never averaged */
	if !merged[1].Disputed || merged[1].Close != 280 || merged[1].Agreed != 1 || merged[1].Compared != 2 {
		t.Errorf("t2 mismatch: %+v", merged[1])
	}
	/* t3: 3-source median outlier excluded even though outlier had OHLC + newer FetchedAt */
	if merged[2].Disputed || merged[2].Close != 280 || merged[2].Source != sourceCoinGecko || len(merged[2].Excluded) != 1 {
		t.Errorf("t3 outlier exclusion mismatch: %+v", merged[2])
	}
	if sum.Outliers != 1 || sum.BySource["src-outlier"].Outliers != 1 {
		t.Errorf("outlier summary mismatch: %+v", sum)
	}
	/* t4: no majority -> disputed */
	if !merged[3].Disputed || len(sum.Disputed) != 2 {
		t.Errorf("t4 no-majority mismatch: row=%+v sum=%+v", merged[3], sum)
	}
}

// Verify /api/tao-archive accepts canonical timeframes (30m/4h/4d) and range
// aliases (1h/24h/7d/30d/ALL) and rejects unknown timeframes with HTTP 400.
func TestTaoArchiveRangesAndAliases(t *testing.T) {
	db := taoTestDB(t)
	h := handleTaoArchive(db)

	cases := map[string]string{
		"30m": "30m",
		"1h":  "30m",
		"24h": "30m",
		"4h":  "4h",
		"7d":  "4h",
		"30d": "4h",
		"4d":  "4d",
		"ALL": "4d",
	}
	for in, want := range cases {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest("GET", "/api/tao-archive?timeframe="+in, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("timeframe=%s HTTP %d", in, rec.Code)
		}
		var p taoArchivePayload
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
			t.Fatal(err)
		}
		if p.Timeframe != want || p.StepSeconds != taoCandleSteps[want] {
			t.Errorf("timeframe=%s got tf=%q step=%d, want %q %d", in, p.Timeframe, p.StepSeconds, want, taoCandleSteps[want])
		}
	}

	recBad := httptest.NewRecorder()
	h(recBad, httptest.NewRequest("GET", "/api/tao-archive?timeframe=bogus", nil))
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("invalid timeframe got HTTP %d, want 400", recBad.Code)
	}
}

// End-to-end JS verification of TAO range controls:
//   - switching each TAO range (1H/24H/7D/30D/ALL) fetches and selects its real
//     archive timeframe (/api/tao-archive?timeframe=30m|4h|4d) and renders real
//     CoinGecko OHLC candles;
//   - wider ranges (24H/7D/30D/ALL) do NOT reuse the 2-point live tail even when
//     starting in Live Quotes or when archive history is empty;
//   - missing history shows explicit "no source returned TAO history for this range"
//     naming attempted sources and why;
//   - price sample rows (e.g. Taostats) never draw fake OHLC wicks and label source,
//     endpoint and kind;
//   - held-current-quote overlay stays visual only in Live Quotes (1H), never in CSV
//     or quote-time strip, with distinct Last checked and Last price change lines;
//   - hover/focus readout and tooltip display source, endpoint and kind.
func TestTaoRangesFrontendJS(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	code := priceSourcesJS(t) +
		sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */") +
		sliceBetween(t, indexHTML, "/* ---- trade mix ---- */", "/* ---- end trade mix ---- */") +
		sliceBetween(t, indexHTML, "/* ---- tao markets ---- */", "/* ---- end tao markets ---- */")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")

	runNodeAsync(t, node, escFn+`
const assert = require('node:assert/strict');
const TZ = 'UTC';
const els = {};
const mkEl = id => ({
  id, textContent: '', innerHTML: '', className: '', hidden: false, disabled: false, style: {},
  attrs: {}, dataset: {}, offsetWidth: 100, children: [],
  get clientWidth(){ return (id === 'tao-xl' || id === 'tao-chart') ? 800 : 0; },
  setAttribute(k, v){ this.attrs[k] = v; },
  querySelector(){ return null; },
  getBoundingClientRect(){
    if (id === 'tao-chart') return {left: 0, top: 10, width: 1000, height: 240, bottom: 250};
    if (id === 'tao-vol') return {left: 0, top: 260, width: 1000, height: 34, bottom: 294};
    return {left: 0, top: 0, width: 1000, height: 300, bottom: 300};
  },
  classList: {
    set: new Set(),
    add(...cs){ cs.forEach(c => this.set.add(c)); },
    remove(...cs){ cs.forEach(c => this.set.delete(c)); },
    contains(c){ return this.set.has(c); },
    toggle(c, on){ on ? this.set.add(c) : this.set.delete(c); }
  }
});
const taoRangeBtns = ['1h','24h','7d','30d','ALL'].map(r => { const b = mkEl('btn-r-' + r); b.dataset.r = r; return b; });
const taoModeBtns = ['close','range','tape','live'].map(v => { const b = mkEl('btn-m-' + v); b.dataset.view = v; return b; });
const document = {
  activeElement: null, hidden: false,
  getElementById(id){ return els[id] || (els[id] = mkEl(id)); },
  querySelectorAll(sel){
    if (sel === '#tao-ranges button') return taoRangeBtns;
    if (sel === '#tao-modes button') return taoModeBtns;
    return [];
  }
};
const localStorage = {getItem(){ return null; }, setItem(){}};
const window = {matchMedia(){ return {matches: false}; }};
let D = {price: {}};

const now = Date.UTC(2030, 8, 15, 12, 15, 0) / 1000;
const mkCandles = (step, n, startPx, src, ep, kind) => {
  const lastClose = Math.floor(now / step) * step - step;
  const out = [];
  for (let i = n - 1; i >= 0; i--) {
    const t = lastClose - i * step;
    const base = startPx + (n - i) * 0.5;
    out.push({
      t, timeframe: step === 1800 ? '30m' : step === 14400 ? '4h' : '4d',
      source: src, endpoint: ep, kind,
      open: kind === 'OHLC candle' ? base - 0.8 : base,
      high: kind === 'OHLC candle' ? base + 1.4 : base,
      low: kind === 'OHLC candle' ? base - 1.3 : base,
      close: base, volume: null, fetchedAt: now - 30
    });
  }
  return out;
};

let archiveRoutes = {
  '30m': {asset: 'TAO/USD', timeframe: '30m', stepSeconds: 1800, hasStoredHistory: true,
    candles: mkCandles(1800, 48, 250, 'coingecko', '/api/v3/coins/bittensor/ohlc', 'OHLC candle')},
  '4h': {asset: 'TAO/USD', timeframe: '4h', stepSeconds: 14400, hasStoredHistory: true,
    candles: mkCandles(14400, 180, 210, 'coingecko', '/api/v3/coins/bittensor/ohlc', 'OHLC candle')},
  '4d': {asset: 'TAO/USD', timeframe: '4d', stepSeconds: 345600, hasStoredHistory: true,
    candles: mkCandles(345600, 90, 140, 'coingecko', '/api/v3/coins/bittensor/ohlc', 'OHLC candle')},
};
const livePayload = {
  asset: 'TAO/USD',
  points: [
    {t: now - 300, close: 274.10, source: 'coingecko', endpoint: '/api/v3/simple/price', kind: 'price sample'},
    {t: now - 120, close: 274.60, source: 'coingecko', endpoint: '/api/v3/simple/price', kind: 'price sample'},
  ],
  current: {t: now, close: 274.60, source: 'coingecko', endpoint: '/api/v3/simple/price', kind: 'price sample'},
  intervalSeconds: 5, coingeckoLatency: 68, coingeckoChecked: now,
  lastCheckedAt: now, lastChangedAt: now - 120
};
const fetchLog = [];
const fetch = async url => {
  fetchLog.push(url);
  if (url === '/api/tao-live?watch=1') return {ok: true, status: 200, json: async () => JSON.parse(JSON.stringify(livePayload))};
  if (url.startsWith('/api/tao-archive?timeframe=')) {
    const tf = url.split('timeframe=')[1];
    return {ok: true, status: 200, json: async () => JSON.parse(JSON.stringify(archiveRoutes[tf]))};
  }
  throw new Error('unexpected fetch: ' + url);
};
`+csvField+code+`

const count = (id, cls) => (els[id].innerHTML.match(new RegExp('class="' + cls + '"', 'g')) || []).length;

(async () => {
  document.getElementById('section-markets').classList.add('active');
  TAO.now = now;
  TAO_MODE = 'live';
  TAO_RANGE = '1h';
  await taoLoadLive();

  /* 1. Live Quotes (1H): shows 2-point live tail + visual-only held-quote overlay. */
  assert.equal(TAO.view.effectiveLive, true);
  assert.equal(TAO.view.rows.length, 2, '1H live tail has 2 real quotes');
  assert.equal(count('tao-chart', 'mk-quote'), 2);
  assert.equal(count('tao-chart', 'mk-live-held'), 1, 'held overlay visible in Live Quotes');
  assert.equal(count('tao-vol', 'mk-time-mark'), 2, 'held overlay absent from quote-time strip');
  assert.ok(els['tao-live-bar'].innerHTML.includes('Last checked:'), 'Last checked status line');
  assert.ok(els['tao-live-bar'].innerHTML.includes('Last price change: unchanged since'), 'Last price change / unchanged since status line');
  const liveCsv = taoCsv(TAO.view).trim().split('\r\n');
  assert.equal(liveCsv.length, 3, 'header + 2 real quotes only; held quote not in CSV');
  assert.ok(!liveCsv.some(l => l.includes(mkIso(now))), 'held check timestamp excluded from CSV');

  /* 2. Switching from Live Quotes across 24H, 7D, 30D, ALL fetches real archive timeframes
        and renders actual CoinGecko OHLC datasets (never reusing the 2-point live tail). */
  fetchLog.length = 0;

  await taoSelect('24h');
  assert.equal(fetchLog[fetchLog.length - 1], '/api/tao-archive?timeframe=30m');
  assert.equal(TAO_MODE, 'close');
  assert.equal(TAO.view.effectiveLive, false);
  assert.equal(TAO.view.source, 'archive');
  assert.equal(TAO.view.rows.length, 48, '24H renders 48 real 30m CoinGecko OHLC candles');
  assert.equal(count('tao-chart', 'mk-quote'), 0, '24H does not reuse live-tail quote dots');
  assert.equal(count('tao-chart', 'mk-live-held'), 0, '24H does not render held overlay');
  assert.equal(els['tao-live-bar'].hidden, true);

  await taoSelect('7d');
  assert.equal(fetchLog[fetchLog.length - 1], '/api/tao-archive?timeframe=4h');
  assert.equal(TAO.view.source, 'archive');
  assert.equal(TAO.view.rows.length, 42, '7D slices 4h archive to 42 candles');

  await taoSelect('30d');
  assert.equal(fetchLog[fetchLog.length - 1], '/api/tao-archive?timeframe=4h');
  assert.equal(TAO.view.source, 'archive');
  assert.equal(TAO.view.rows.length, 180, '30D renders 180 4h candles');

  await taoSelect('ALL');
  assert.equal(fetchLog[fetchLog.length - 1], '/api/tao-archive?timeframe=4d');
  assert.equal(TAO.view.source, 'archive');
  assert.equal(TAO.view.tf, '4d');
  assert.equal(TAO.view.rows.length, 90, 'ALL renders 90 4-day CoinGecko OHLC candles');

  /* 1H in archive mode (Close/Range) fetches /api/tao-archive?timeframe=30m and renders real 30m candles. */
  await taoSelect('1h');
  assert.equal(fetchLog[fetchLog.length - 1], '/api/tao-archive?timeframe=30m');
  assert.equal(TAO.view.effectiveLive, false);
  assert.equal(TAO.view.source, 'archive');
  assert.equal(TAO.view.rows.length, 2, '1H archive selects 2 30m candles overlapping last hour');

  /* Price Range view renders true OHLC wicks for CoinGecko OHLC candles and hover/focus shows source, endpoint and kind. */
  taoSelectView('range');
  await taoSelect('24h');
  assert.ok(els['tao-chart'].innerHTML.includes('class="mk-wick"'), 'OHLC candles draw wicks in Price Range');
  taoFocusIn();
  assert.ok(els['tao-readout'].innerHTML.includes('coingecko'), 'readout shows source');
  assert.ok(els['tao-readout'].innerHTML.includes('/api/v3/coins/bittensor/ohlc'), 'readout shows endpoint');
  assert.ok(els['tao-readout'].innerHTML.includes('OHLC candle'), 'readout shows kind OHLC candle');
  assert.ok(els['tao-tip'].innerHTML.includes('coingecko') && els['tao-tip'].innerHTML.includes('OHLC candle'), 'tooltip shows source & kind');

  /* 3. Price sample rows (Taostats /v1/price/history) never synthesize OHLC wicks and label kind "price sample". */
  archiveRoutes['4h'] = {
    asset: 'TAO/USD', timeframe: '4h', stepSeconds: 14400, hasStoredHistory: true,
    candles: mkCandles(14400, 12, 260, 'taostats', '/v1/price/history', 'price sample')
  };
  await taoSelect('7d');
  assert.equal(count('tao-chart', 'mk-wick'), 0, 'price sample rows must not draw fake OHLC wicks');
  assert.ok(count('tao-chart', 'mk-sample') === 12, 'price sample rows render as sample marks');
  taoFocusIn();
  assert.ok(els['tao-readout'].innerHTML.includes('taostats') &&
    els['tao-readout'].innerHTML.includes('/v1/price/history') &&
    els['tao-readout'].innerHTML.includes('price sample'), 'price sample readout labels source, endpoint and kind');

  /* 4. Missing history on wider ranges shows explicit empty state naming attempted sources and why —
        NEVER silently reuses the 2-point live tail! */
  archiveRoutes['4d'] = {
    asset: 'TAO/USD', timeframe: '4d', stepSeconds: 345600, hasStoredHistory: false,
    statusLabel: 'no source returned TAO history for this range',
    attempted: [
      {source: 'coingecko', endpoint: '/api/v3/coins/bittensor/ohlc', kind: 'OHLC candle', outcome: 'failed', reason: 'rate limited (HTTP 429)'},
      {source: 'taostats', endpoint: '/v1/price/history', kind: 'price sample', outcome: 'skipped', reason: 'not configured (TAOSTATS_API_KEY not set)'}
    ],
    candles: []
  };
  await taoSelect('ALL');
  assert.equal(TAO.view.effectiveLive, false, 'empty ALL must not fall back to Live Quotes');
  assert.equal(TAO.view.rows.length, 0, 'empty ALL must not reuse the 2-point live tail');
  assert.equal(count('tao-chart', 'mk-quote'), 0, 'zero live dots drawn on empty ALL');
  assert.equal(els['tao-no-price'].hidden, false, 'explicit empty box visible');
  assert.ok(els['tao-no-price'].innerHTML.includes('no source returned TAO history for this range'), 'explicit empty headline');
  assert.ok(els['tao-no-price'].innerHTML.includes('coingecko') && els['tao-no-price'].innerHTML.includes('HTTP 429'), 'names CoinGecko failure');
  assert.ok(els['tao-no-price'].innerHTML.includes('taostats') && els['tao-no-price'].innerHTML.includes('TAOSTATS_API_KEY'), 'names Taostats skip reason');
  assert.equal(els['tao-csv'].disabled, true, 'CSV disabled when range has no history');

  /* Even if TAO_MODE is forced to "live" on a wider range (e.g. 30D), wider range never reuses the live tail. */
  TAO_MODE = 'live';
  TAO_RANGE = 'ALL';
  taoRender();
  assert.equal(TAO.view.effectiveLive, false, 'wider range ALL never reuses live tail even if TAO_MODE=live');
  assert.equal(TAO.view.rows.length, 0);
  console.log('__node_done__');
})().catch(e => { console.error(e); process.exitCode = 1; });
`)
}
