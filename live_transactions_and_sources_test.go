package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPoolTradesParsingAndExtrinsicLinks(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "pool_trades.json"))
	if err != nil {
		t.Fatalf("read pool_trades.json: %v", err)
	}
	trades, err := parsePoolTrades(raw)
	if err != nil {
		t.Fatalf("parsePoolTrades: %v", err)
	}
	if len(trades) != 12 {
		t.Fatalf("got %d trades, want 12", len(trades))
	}
	var sawBuy, sawSell bool
	for _, tr := range trades {
		if tr.Direction == "buy" {
			sawBuy = true
		} else if tr.Direction == "sell" {
			sawSell = true
		}
		if tr.AlphaAmount == nil || tr.TaoAmount == nil || tr.VolumeUSD == nil {
			t.Errorf("trade %s missing amounts: alpha=%v tao=%v usd=%v", tr.ID, tr.AlphaAmount, tr.TaoAmount, tr.VolumeUSD)
		}
		if tr.Source != tradeFlowTradesSource || tr.Pool != tradeFlowPoolLabel {
			t.Errorf("trade %s source=%q pool=%q", tr.ID, tr.Source, tr.Pool)
		}
		wantURL := "https://taostats.io/extrinsic/" + tr.TxID
		if tr.ExplorerURL != wantURL {
			t.Errorf("trade %s explorerUrl=%q want %q", tr.ID, tr.ExplorerURL, wantURL)
		}
	}
	if !sawBuy || !sawSell {
		t.Fatalf("fixture must contain both buy and sell trades (buy=%v sell=%v)", sawBuy, sawSell)
	}

	/* A raw hex hash or mismatched block prefix must NEVER produce a guessed Taostats URL. */
	rawHash := `{"data":[{"id":"t1","attributes":{"block_number":9609053,"block_timestamp":"2026-11-29T00:38:24Z",
		"tx_hash":"0xabcdef1234567890","tx_from_address":"5D7vcG1MYzJ2rddrtBQad2XsGng2BSCNBfftn2bw2noEPZED",
		"kind":"buy","from_token_address":"0","to_token_address":"25","from_token_amount":"1.5","to_token_amount":"300.0","volume_in_usd":"270.0"}},
		{"id":"t2","attributes":{"block_number":9609053,"block_timestamp":"2026-11-29T00:38:12Z",
		"tx_hash":"9999999-0001","kind":"sell","from_token_address":"25","to_token_address":"0","from_token_amount":"10","to_token_amount":"0.04","volume_in_usd":"7.2"}}]}`
	got, err := parsePoolTrades([]byte(rawHash))
	if err != nil || len(got) != 2 {
		t.Fatalf("parse hash fallback: len=%d err=%v", len(got), err)
	}
	for _, tr := range got {
		if tr.ExplorerURL != "" {
			t.Errorf("unexpected guessed explorerUrl %q for txId %q", tr.ExplorerURL, tr.TxID)
		}
	}
}

// A 200 error envelope must not read as an empty trade list that replaces the
// cached swaps, while an honest empty data array still reads as empty.
func TestParsePoolTradesRejectsMissingDataArray(t *testing.T) {
	if _, err := parsePoolTrades([]byte(`{"errors":[{"status":"429","title":"rate limited"}]}`)); err == nil ||
		!strings.Contains(err.Error(), "no data array") {
		t.Fatalf("error envelope err = %v", err)
	}
	got, err := parsePoolTrades([]byte(`{"data":[]}`))
	if err != nil || len(got) != 0 {
		t.Fatalf("empty data array: len=%d err=%v", len(got), err)
	}

	/* the fetch must keep the retained swaps and record the failure */
	oldURL := tradeFlowTradesURL
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"errors":[{"status":"429","title":"rate limited"}]}`))
	}))
	t.Cleanup(srv.Close)
	tradeFlowTradesURL = srv.URL
	restCooldowns.reset()
	livePoolTrades.reset()
	t.Cleanup(func() {
		tradeFlowTradesURL = oldURL
		restCooldowns.reset()
		livePoolTrades.reset()
	})
	at := time.Unix(1_700_200_000, 0)
	kept := livePoolTrade{ID: "t1", T: at.Unix() - 60, Direction: "buy"}
	livePoolTrades.set([]livePoolTrade{kept}, at.Add(-time.Minute))
	if err := fetchPoolTrades(at); err == nil {
		t.Fatal("an error envelope was accepted as a trade list")
	}
	got, asOf, fail := livePoolTrades.snapshot()
	if len(got) != 1 || got[0].ID != "t1" || asOf != at.Add(-time.Minute).Unix() {
		t.Fatalf("cached swaps were replaced: %+v asOf %d", got, asOf)
	}
	if fail == "" {
		t.Fatal("the failed refresh was not recorded")
	}
}

func TestLiveActivityNeverMutatesArchivedCandles(t *testing.T) {
	db := priceArchiveDB(t)
	if err := ensureTradeFlowSchema(db); err != nil {
		t.Fatal(err)
	}
	if err := ensureTaoPriceSchema(db); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)
	origCandle := priceCandle{T: now.Unix() - 7200, Timeframe: "1h", Source: sourceBittensorAI, Open: 0.71, High: 0.75, Low: 0.70, Close: 0.74, Volume: 1234}
	if n, err := storeSourceCandles(db, sourceBittensorAI, "1h", 3600, []priceCandle{origCandle}, now); err != nil || n != 1 {
		t.Fatalf("seed archive: n=%d err=%v", n, err)
	}

	/* Run local fixture fetches for trade flow, pool trades, live tail, and TAO archive. */
	rawFlow := tradeFlowFixture(t)
	rawTrades, err := os.ReadFile(filepath.Join("testdata", "pool_trades.json"))
	if err != nil {
		t.Fatal(err)
	}
	rawTaoOHLC, err := os.ReadFile(filepath.Join("testdata", "coingecko_tao_ohlc_1d.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/trades"):
			_, _ = w.Write(rawTrades)
		case strings.Contains(r.URL.Path, "/pools/0-25"):
			_, _ = w.Write(rawFlow)
		case strings.Contains(r.URL.Path, "/ohlc"):
			_, _ = w.Write(rawTaoOHLC)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	oldFlow, oldTrades, oldTao := tradeFlowURL, tradeFlowTradesURL, taoOHLCBaseURL
	tradeFlowURL = srv.URL + "/pools/0-25?include=base_token,quote_token"
	tradeFlowTradesURL = srv.URL + "/pools/0-25/trades"
	taoOHLCBaseURL = srv.URL + "/ohlc"
	livePoolTrades.reset()
	liveTail.reset()
	taoLiveTail.reset()
	restCooldowns.reset()
	t.Cleanup(func() {
		tradeFlowURL, tradeFlowTradesURL, taoOHLCBaseURL = oldFlow, oldTrades, oldTao
		livePoolTrades.reset()
		liveTail.reset()
		taoLiveTail.reset()
		restCooldowns.reset()
	})

	if _, err := fetchTradeFlow(db, now); err != nil {
		t.Fatalf("fetchTradeFlow: %v", err)
	}
	if err := fetchPoolTrades(now); err != nil {
		t.Fatalf("fetchPoolTrades: %v", err)
	}
	liveTail.add(priceDoc{AlphaUSD: 0.99, TAOUSD: 185.0, Source: "bittensor-rpc (OnFinality)", SourceEndpoint: "OnFinality", TAOUSDSource: "coingecko"}, now)
	taoLiveTail.add(priceDoc{AlphaUSD: 0.99, TAOUSD: 185.0, Source: "bittensor-rpc (OnFinality)", TAOUSDSource: "coingecko"}, now)
	if added, err := fetchTaoOHLC(db, 1, "30m", now.Add(24*time.Hour)); err != nil || added == 0 {
		t.Fatalf("fetchTaoOHLC: added=%d err=%v", added, err)
	}

	/* price_candles MUST contain only the single original archived candle, completely untouched. */
	rows, err := readCandles(db, "1h")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Close != origCandle.Close || rows[0].T != origCandle.T || rows[0].Source != sourceBittensorAI {
		t.Fatalf("archived price_candles mutated: %+v", rows)
	}
	var totalCandles int
	if err := db.QueryRow(`SELECT count(*) FROM price_candles`).Scan(&totalCandles); err != nil || totalCandles != 1 {
		t.Fatalf("price_candles total = %d (err %v), want 1", totalCandles, err)
	}

	/* Verify /api/tao-archive serves real stored CoinGecko TAO candles with volume null. */
	rec := httptest.NewRecorder()
	handleTaoArchive(db)(rec, httptest.NewRequest("GET", "/api/tao-archive?timeframe=30m", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("tao-archive HTTP %d", rec.Code)
	}
	var tp taoArchivePayload
	if err := json.Unmarshal(rec.Body.Bytes(), &tp); err != nil {
		t.Fatal(err)
	}
	if !tp.HasStoredHistory || tp.Count == 0 || tp.Candles[0].Source != sourceCoinGecko || tp.Candles[0].Volume != nil {
		t.Fatalf("unexpected tao-archive payload: count=%d has=%v first=%+v", tp.Count, tp.HasStoredHistory, tp.Candles)
	}

	/* Empty timeframe (4h) returns honest "current quote only; no stored TAO history". */
	rec4h := httptest.NewRecorder()
	handleTaoArchive(db)(rec4h, httptest.NewRequest("GET", "/api/tao-archive?timeframe=4h", nil))
	var tp4 taoArchivePayload
	if err := json.Unmarshal(rec4h.Body.Bytes(), &tp4); err != nil {
		t.Fatal(err)
	}
	if tp4.HasStoredHistory || tp4.Count != 0 || tp4.StatusLabel != taoNoHistoryLabel {
		t.Fatalf("empty 4h tao-archive: %+v", tp4)
	}
}

func TestSourcesStatusReadsStoredStateWithoutProbing(t *testing.T) {
	var externalCalls atomic.Int32
	guard := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		externalCalls.Add(1)
		http.Error(w, "status page must never probe", http.StatusTeapot)
	}))
	defer guard.Close()

	oldPool, oldFX, oldBT, oldTPools, oldCoord := geckoPoolURL, geckoFXURL, bittensorAIBaseURL, taostatsPoolsURL, coordBaseURL
	geckoPoolURL = "https://api.geckoterminal.com/api/v2/networks/bittensor/pools/0-25?secret_token=SHOULD_NOT_APPEAR"
	geckoFXURL = "https://api.coingecko.com/api/v3/simple/price?ids=bittensor"
	bittensorAIBaseURL = "https://api.bittensor.ai/api/v2/subnets/25/candles"
	taostatsPoolsURL = "https://api.taostats.io/v1/subnets/pools/history"
	coordBaseURL = "https://api.bringyour.com"
	sourceTelemetry.reset()
	restCooldowns.reset()
	oldSel, oldPoolObj := rpcSel, rpcLivePool
	rpcSel = &rpcSelector{}
	rpcLivePool = newRPCPool()
	t.Cleanup(func() {
		geckoPoolURL, geckoFXURL, bittensorAIBaseURL, taostatsPoolsURL, coordBaseURL = oldPool, oldFX, oldBT, oldTPools, oldCoord
		sourceTelemetry.reset()
		restCooldowns.reset()
		rpcSel, rpcLivePool = oldSel, oldPoolObj
	})

	db := priceArchiveDB(t)
	if err := ensureEpochSchema(db); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 29, 2, 0, 0, 0, time.UTC)

	/* Seed realistic stored state from prior real checks (never probes):
	   - WS endpoint 0 healthy with real RTT
	   - WS endpoint 1 in non-rate-limit cooldown
	   - WS endpoint 2 rate-limited
	   - GeckoTerminal healthy with 84 ms latency
	   - URNetwork healthy with 112 ms latency
	   - CoinGecko never checked (latencyMs must be nil -> "never measured")
	   - bittensor.ai has key set, never checked yet -> "never checked", latency nil
	   - Taostats has NO key -> "unavailable", error class "no_key", latency nil */
	eps := shippedRPCEndpoints
	if len(eps) < 6 {
		t.Fatalf("expected 6 shipped RPC endpoints, got %d", len(eps))
	}
	rpcSel.noteProbe(eps[0].URL, 42*time.Millisecond, now.Add(-10*time.Second))
	rpcSel.noteSuccess(eps[0], now.Add(-5*time.Second))
	rpcSel.noteFailure(eps[1], errors.New("dial timeout"), now.Add(-10*time.Second))
	rpcSel.noteFailure(eps[2], &rpcHandshakeError{Status: 429, RetryAfter: "90"}, now.Add(-10*time.Second))

	sourceTelemetry.record("rest:geckoterminal", "api.geckoterminal.com", "api", 84*time.Millisecond, nil, now.Add(-15*time.Second))
	sourceTelemetry.record("rest:urnetwork", "api.bringyour.com", "api", 112*time.Millisecond, nil, now.Add(-20*time.Second))

	env := func(k string) string {
		if k == "BITTENSOR_AI_API_KEY" {
			return "SUPER_SECRET_KEY_VALUE_12345"
		}
		return ""
	}

	rec := httptest.NewRecorder()
	handleSourcesStatus(db, env, func() time.Time { return now })(rec, httptest.NewRequest("GET", "/api/sources-status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
	}
	if externalCalls.Load() != 0 {
		t.Fatalf("sources status made %d external probe calls, want 0", externalCalls.Load())
	}
	raw := rec.Body.String()
	for _, secret := range []string{"SUPER_SECRET_KEY_VALUE_12345", "SHOULD_NOT_APPEAR", "secret_token", "Bearer"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("secret or query leaked into /api/sources-status: %s", secret)
		}
	}

	var p sourcesStatusPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(p.CooldownMeaning, "per-endpoint reuse ban, never a failover delay") {
		t.Fatalf("cooldown meaning mismatch: %q", p.CooldownMeaning)
	}
	byID := map[string]sourceStatusRow{}
	for _, s := range p.Sources {
		byID[s.ID] = s
	}
	/* Verify all 6 WebSocket endpoints + 5 REST providers = 11 rows */
	if len(p.Sources) != 11 {
		t.Fatalf("got %d sources, want 11: %+v", len(p.Sources), p.Sources)
	}
	for _, ep := range eps {
		if _, ok := byID["ws:"+ep.Label]; !ok {
			t.Errorf("missing WS endpoint %q", ep.Label)
		}
	}
	if r := byID["ws:"+eps[0].Label]; r.State != "healthy" || r.LatencyMs == nil || *r.LatencyMs != 42 || r.Capability != "live / archive" {
		t.Errorf("ws[0]: %+v", r)
	}
	if r := byID["ws:"+eps[1].Label]; r.State != "cooldown" || r.CooldownUntil <= now.Unix() || r.LastErrorClass != "timeout" {
		t.Errorf("ws[1]: %+v", r)
	}
	if r := byID["ws:"+eps[2].Label]; r.State != "rate-limited" || r.LastErrorClass != "rate_limited" {
		t.Errorf("ws[2]: %+v", r)
	}
	if r := byID["ws:"+eps[5].Label]; r.State != "never checked" || r.LatencyMs != nil {
		t.Errorf("ws[5] unmeasured must stay nil latency: %+v", r)
	}
	if r := byID["rest:bittensor.ai"]; r.State != "never checked" || r.LatencyMs != nil {
		t.Errorf("bittensor.ai never called must stay never checked with nil latency: %+v", r)
	}
	if r := byID["rest:taostats"]; r.State != "unavailable" || r.LastErrorClass != "no_key" || r.LatencyMs != nil {
		t.Errorf("taostats no key: %+v", r)
	}
	if r := byID["rest:geckoterminal"]; r.State != "healthy" || r.LatencyMs == nil || *r.LatencyMs != 84 || r.Host != "api.geckoterminal.com" {
		t.Errorf("geckoterminal: %+v", r)
	}
	if r := byID["rest:coingecko"]; r.State != "never checked" || r.LatencyMs != nil {
		t.Errorf("coingecko never called must have nil latency: %+v", r)
	}
	if r := byID["rest:urnetwork"]; r.State != "healthy" || r.LatencyMs == nil || *r.LatencyMs != 112 {
		t.Errorf("urnetwork: %+v", r)
	}
}

// End-to-end JS verification using local fixtures and mocked responses:
//   - Live activity panel (rolling windows, as-of time, overlap/no-sum warning,
//     verified Taostats extrinsic link, copyable hash fallback, unavailable state, hover/focus readout)
//   - Data source labels everywhere (quote strip, volume, Trade mix, live activity, Bittensor strip)
//   - Animated Live Quotes graph (bold connected path, area, moving head beacon, fading trail,
//     price flash on newly stored real points only, watched/idle cadence & visibilitychange, prefers-reduced-motion)
//   - First-class TAO/USD tracking (no-history label, stored CoinGecko OHLC views, hover/focus, status row, CSV)
//   - Sources status page (stored state only without probing, cooldown semantics, never measured, hover/focus)
func TestLiveActivityTaoAnimationAndSourcesUI(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}

	/* Verify nav & HTML wiring for Sources page and cooldown wording */
	for _, want := range []string{
		`<a href="#" data-section="sources" onclick="return go('sources')">&#128225; Sources</a>`,
		`<div id="section-sources" class="section">`,
		`A cooldown is a per-endpoint reuse ban, never a failover delay.`,
		`id="la-card"`,
		`id="tao-price-card"`,
		`id="mk-live-bar"`,
		`@media (prefers-reduced-motion: reduce)`,
		`@media (max-width:960px)`,
	} {
		if !strings.Contains(indexHTML, want) {
			t.Errorf("index.html missing %q", want)
		}
	}

	/* Build real payloads from local fixtures */
	db := tradeFlowDB(t)
	var status, calls int32 = 200, 0
	tradeFlowServer(t, &status, &calls)
	now := time.Date(2026, 11, 29, 0, 40, 0, 0, time.UTC)
	if _, err := fetchTradeFlow(db, now); err != nil {
		t.Fatal(err)
	}
	rawTrades, err := os.ReadFile(filepath.Join("testdata", "pool_trades.json"))
	if err != nil {
		t.Fatal(err)
	}
	parsedTrades, err := parsePoolTrades(rawTrades)
	if err != nil {
		t.Fatal(err)
	}
	livePoolTrades.set(parsedTrades, now)
	t.Cleanup(livePoolTrades.reset)
	_, flowJSON := tradeFlowGet(t, db, now.Add(time.Minute), "?window=h1")

	rawTaoOHLC, err := os.ReadFile(filepath.Join("testdata", "coingecko_tao_ohlc_1d.json"))
	if err != nil {
		t.Fatal(err)
	}
	taoDB, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "tao.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { taoDB.Close() })
	if err := ensureTaoPriceSchema(taoDB); err != nil {
		t.Fatal(err)
	}
	taoCandles, err := parseCoinGeckoTaoOHLC(rawTaoOHLC, "30m", 1800, now.Add(48*time.Hour))
	if err != nil || len(taoCandles) == 0 {
		t.Fatalf("parse tao ohlc: len=%d err=%v", len(taoCandles), err)
	}
	if _, err := storeTaoCandles(taoDB, "30m", 1800, taoCandles, now.Add(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	recTao := httptest.NewRecorder()
	handleTaoArchive(taoDB)(recTao, httptest.NewRequest("GET", "/api/tao-archive?timeframe=30m", nil))
	taoArchJSON := strings.TrimSpace(recTao.Body.String())

	srcPayload := buildSourcesStatus(nil, func(string) string { return "" }, now)
	srcJSONBytes, _ := json.Marshal(srcPayload)

	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	srcJS := priceSourcesJS(t)
	marketsJS := sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */")
	tradeMixJS := sliceBetween(t, indexHTML, "/* ---- trade mix ---- */", "/* ---- end trade mix ---- */")
	liveActJS := sliceBetween(t, indexHTML, "/* ---- live activity ---- */", "/* ---- end live activity ---- */")
	taoJS := sliceBetween(t, indexHTML, "/* ---- tao markets ---- */", "/* ---- end tao markets ---- */")
	sourcesJS := sliceBetween(t, indexHTML, "/* ---- sources status ---- */", "/* ---- end sources status ---- */")

	runNodeAsync(t, node, escFn+`
const assert = require('node:assert/strict');
const TZ = 'UTC';
const els = {};
const mkEl = id => ({id, textContent: '', innerHTML: '', className: '', hidden: false, disabled: false, style: {},
  attrs: {}, dataset: {}, offsetWidth: 100, tagName: 'DIV',
  setAttribute(k, v){ this.attrs[k] = v; }, querySelector(){ return null; },
  getBoundingClientRect(){ return {left: 0, width: 1000}; },
  classList: {set: new Set(),
    add(...cs){ cs.forEach(c => this.set.add(c)); },
    remove(...cs){ cs.forEach(c => this.set.delete(c)); },
    contains(c){ return this.set.has(c); },
    toggle(c, on){ on ? this.set.add(c) : this.set.delete(c); }}});
const document = {activeElement: null, hidden: false,
  getElementById(id){ return els[id] || (els[id] = mkEl(id)); },
  querySelectorAll(){ return []; }};
const localStorage = {getItem(){ return null; }, setItem(){}};
let reducedMotion = false;
const window = {matchMedia(q){ return {matches: q.includes('prefers-reduced-motion') && reducedMotion}; }};
let D = {price: {
  alphaUsd: 0.7295, taoUsd: 181.12, change24h: null,
  source: 'bittensor-rpc (OnFinality)', sourceFamily: 'bittensor-rpc', sourceEndpoint: 'OnFinality',
  taoUsdSource: 'coingecko', block: 9609053, alphaTao: 0.0040277,
  fetchedAt: '2026-11-29T00:38:24Z', poolState: 'active OnFinality, warm standby openTensor archive'
}};
let fetchRoutes = {}, fetchLog = [];
const fetch = async url => {
  fetchLog.push(url);
  const r = fetchRoutes[url];
  if (r === undefined) throw new Error('unexpected fetch ' + url);
  return {ok: true, status: 200, json: async () => JSON.parse(JSON.stringify(r))};
};
`+csvField+srcJS+marketsJS+tradeMixJS+liveActJS+taoJS+sourcesJS+`

const FLOW = `+flowJSON+`;
const TAO_ARCH = `+taoArchJSON+`;
const SRC_DATA = `+string(srcJSONBytes)+`;

(async () => {
  /* 1. Data source labels everywhere in quote strip + Trade mix */
  mkStrip();
  assert.ok(els['mk-last-src'].textContent.includes('bittensor-rpc (OnFinality)'), 'alpha quote source');
  assert.ok(els['mk-chg-src'].textContent.includes('not reported by chain RPC'), '24h change RPC honesty');
  assert.ok(els['mk-tao-src'].textContent.includes('coingecko'), 'TAO/USD source');
  assert.ok(els['mk-fx-src'].textContent.includes('coingecko'), 'TAO/USD + FX conversion source');

  /* 2. Live activity panel: rolling windows, as-of time, verified Taostats links, copyable hash fallback, unavailable state, hover/focus readout */
  TF.data = FLOW;
  tfRender();
  assert.ok(els['tf-source'].textContent.includes('geckoterminal pool 0-25'), 'Trade mix names source');
  assert.ok(els['la-asof'].textContent.includes(mkIso(FLOW.latest.fetchedAt)), 'live activity shows as-of time');
  assert.ok(els['la-source'].textContent.includes('geckoterminal pool 0-25'), 'live activity names source');
  assert.equal((els['la-windows'].innerHTML.match(/class="la-win-tile"/g) || []).length, 6, 'all 6 rolling windows rendered');
  assert.ok(els['la-tx-wrap'].innerHTML.includes('https://taostats.io/extrinsic/'), 'verified Taostats extrinsic link rendered');
  assert.ok(els['la-tx-wrap'].innerHTML.includes('▲ BUY') && els['la-tx-wrap'].innerHTML.includes('▼ SELL'), 'direction uses text+shape, not color alone');

  /* Hover/focus on rolling window shows exact values + overlap/no-sum meaning + source */
  laPickWin('h24');
  assert.ok(els['la-readout'].innerHTML.includes('do not sum'), 'window meaning warns no-sum');
  assert.ok(els['la-readout'].innerHTML.includes('geckoterminal pool 0-25'), 'window readout includes source');
  assert.ok(els['la-readout'].innerHTML.includes('Last 24 hours'), 'window readout includes window name');

  /* Hover/focus on individual swap row shows exact fields + source */
  laPickTx(laTxKey(FLOW.trades[0]));
  assert.ok(els['la-readout'].innerHTML.includes('verified Taostats extrinsic'), 'swap readout notes verified extrinsic');
  assert.ok(els['la-readout'].innerHTML.includes('geckoterminal pool 0-25/trades'), 'swap readout names trades source');

  /* Raw hash without verified extrinsic pattern shows selectable hash + unavailable link notice */
  TF.data = {...FLOW, trades: [{id:'h1', t: FLOW.latest.t, timeIso: mkIso(FLOW.latest.t), direction:'buy', alphaAmount: 10, taoAmount: 0.04, volumeUsd: 7.2, trader:'5Abc', pool:'SN25 / TAO (0-25)', txId:'0xdeadbeef1234', explorerUrl:'', source:'geckoterminal pool 0-25/trades'}]};
  renderLiveActivity();
  assert.ok(els['la-tx-wrap'].innerHTML.includes('0xdeadbeef1234') && els['la-tx-wrap'].innerHTML.includes('verified explorer link unavailable'), 'raw hash fallback');
  assert.ok(!els['la-tx-wrap'].innerHTML.includes('https://taostats.io/extrinsic/0xdeadbeef'), 'must never guess hash explorer URL');

  /* When no individual transactions exist, say so plainly and never fabricate rows */
  TF.data = {...FLOW, trades: []};
  renderLiveActivity();
  assert.ok(els['la-tx-wrap'].innerHTML.includes('Individual transactions unavailable from this source'), 'unavailable message');
  assert.ok(!els['la-tx-wrap'].innerHTML.includes('la-tx-row'), 'no fabricated trade rows');

  /* 3. Animated Live Quotes graph: connected path, area, moving head beacon, new-point trail/burst/flash, cadence & visibilitychange, prefers-reduced-motion */
  const tBase = 1795913000;
  MK.now = tBase + 25;
  MK_MODE = 'live'; MK_RANGE = '1h';
  document.getElementById('section-markets').classList.add('active');
  fetchRoutes['/api/price-live?watch=1'] = {
    points: [
      {t: tBase, close: 0.720, source: 'bittensor-rpc (OnFinality)', endpoint: 'OnFinality', taoUsdSource: 'coingecko', block: 100},
      {t: tBase + 5, close: 0.725, source: 'bittensor-rpc (OnFinality)', endpoint: 'OnFinality', taoUsdSource: 'coingecko', block: 101}
    ],
    /* the poller reports its own clock: the newest quote is also the newest
       check, so the head is live and no maintained (held) extension appears */
    lastCheckedAt: tBase + 5, lastChangedAt: tBase + 5,
    intervalSeconds: 5,
    pool: {active: 'OnFinality', standby: 'openTensor archive'}
  };
  await mkLoadLive();
  assert.ok(els['mk-chart'].innerHTML.includes('class="mk-live-path"'), 'connected live path');
  assert.ok(els['mk-chart'].innerHTML.includes('class="mk-live-area"'), 'gradient live area');
  assert.ok(els['mk-chart'].innerHTML.includes('class="mk-live-ref"'), 'current-value reference line');
  assert.ok(els['mk-chart'].innerHTML.includes('class="mk-live-head-pulse"'), 'substantial head pulse');
  assert.ok(els['mk-chart'].innerHTML.includes('class="mk-live-head-core"'), 'head core');
  assert.equal(els['mk-live-badge'].hidden, false, 'current-value badge visible');
  assert.ok(!els['mk-chart'].innerHTML.includes('class="mk-live-trail"'), 'initial load does not fake new-point trail');
  assert.ok(els['mk-live-bar'].innerHTML.includes('Watched (5 s cadence)'), 'watched cadence shown');

  /* Newly stored real point triggers fading trail, head burst, and price flash */
  fetchRoutes['/api/price-live?watch=1'] = {
    points: [
      {t: tBase, close: 0.720, source: 'bittensor-rpc (OnFinality)', endpoint: 'OnFinality', taoUsdSource: 'coingecko', block: 100},
      {t: tBase + 5, close: 0.725, source: 'bittensor-rpc (OnFinality)', endpoint: 'OnFinality', taoUsdSource: 'coingecko', block: 101},
      {t: tBase + 10, close: 0.732, source: 'bittensor-rpc (openTensor archive)', endpoint: 'openTensor archive', taoUsdSource: 'coingecko', block: 102}
    ],
    lastCheckedAt: tBase + 10, lastChangedAt: tBase + 10,
    intervalSeconds: 5,
    pool: {active: 'openTensor archive', standby: 'OnFinality'}
  };
  await mkLoadLive();
  assert.ok(els['mk-chart'].innerHTML.includes('class="mk-live-trail"'), 'new real quote draws fading trail');
  assert.ok(els['mk-chart'].innerHTML.includes('class="mk-live-head-burst"'), 'new real quote draws head burst');
  assert.ok(els['mk-range-last'].classList.contains('mk-flash-up'), 'price flash up on increase');

  /* Reduced motion replaces movement with immediate update + clear text status */
  reducedMotion = true;
  fetchRoutes['/api/price-live?watch=1'] = {
    points: [
      ...fetchRoutes['/api/price-live?watch=1'].points,
      {t: tBase + 15, close: 0.735, source: 'bittensor-rpc (OnFinality)', endpoint: 'OnFinality', taoUsdSource: 'coingecko', block: 103}
    ],
    lastCheckedAt: tBase + 15, lastChangedAt: tBase + 15,
    intervalSeconds: 5,
    pool: {active: 'OnFinality', standby: 'openTensor archive'}
  };
  await mkLoadLive();
  assert.ok(!els['mk-chart'].innerHTML.includes('class="mk-live-trail"'), 'reduced motion skips trail animation');
  assert.ok(!els['mk-chart'].innerHTML.includes('class="mk-live-head-pulse"'), 'reduced motion skips head pulse');
  assert.ok(els['mk-live-bar'].innerHTML.includes('Reduced motion: updated immediately'), 'reduced motion text status');
  reducedMotion = false;

  /* Visibilitychange immediately slows watched mode to idle when hidden */
  document.hidden = true;
  mkLiveTick();
  assert.ok(els['mk-live-bar'].innerHTML.includes('Idle (30 s cadence, tab hidden)'), 'hidden tab switches immediately to idle');
  document.hidden = false;

  /* 4. First-class TAO/USD tracking: explicit empty state when archive is missing AND stored CoinGecko OHLC views + CSV */
  TAO.now = TAO_ARCH.candles[TAO_ARCH.candles.length - 1].t + 1800;
  TAO.arch = {'30m': {asset: 'TAO/USD', timeframe: '30m', stepSeconds: 1800, hasStoredHistory: false,
    statusLabel: 'no source returned TAO history for this range',
    attempted: [{source: 'coingecko', endpoint: '/api/v3/coins/bittensor/ohlc', kind: 'OHLC candle', outcome: 'failed', reason: 'rate limited'}],
    candles: []}};
  TAO.live = [{t: TAO.now - 10, close: 181.12, source: 'coingecko'}];
  TAO.cgLatency = 95; TAO.cgChecked = TAO.now - 5;
  taoRender();
  assert.equal(TAO.view.rows.length, 0, 'missing 24H archive must not reuse live tail');
  assert.ok(els['tao-grain'].textContent.includes('no source returned TAO history for this range'), 'no-history grain label');
  assert.ok(els['tao-window-note'].textContent.includes('no source returned TAO history for this range'), 'no-history window note');
  assert.ok(els['tao-window-note'].textContent.includes('coingecko') && els['tao-window-note'].textContent.includes('rate limited'), 'no-history note names attempted source and reason');
  assert.ok(els['tao-status'].textContent.includes('95 ms'), 'TAO status shows measured CoinGecko latency');

  /* Stored CoinGecko OHLC history renders full Close, Range, Tape, Live views + CSV */
  TAO.arch['30m'] = TAO_ARCH;
  TAO_RANGE = '24h'; TAO_MODE = 'range';
  taoRender();
  assert.equal(els['tao-price-card'].attrs['data-view'], 'range');
  assert.ok(els['tao-chart'].innerHTML.includes('class="mk-wick"'), 'TAO range renders OHLC wicks');
  assert.ok(els['tao-source'].textContent.includes('coingecko'), 'TAO source names coingecko');
  taoFocusIn();
  assert.ok(els['tao-readout'].innerHTML.includes('TAO/USD') && els['tao-readout'].innerHTML.includes('coingecko'), 'TAO readout');
  const tcsv = taoCsv(TAO.raw).trim().split('\r\n');
  assert.equal(tcsv[0], TAO_FIELDS.join(','), 'TAO CSV header');
  assert.ok(tcsv[1].includes('TAO/USD,tao-archive,30m,') && tcsv[1].includes(',coingecko,'), 'TAO CSV row names source: ' + tcsv[1]);

  /* 5. Sources status page: reads stored state without probing, shows cooldown meaning, never measured, hover/focus */
  fetchLog = [];
  fetchRoutes['/api/sources-status'] = SRC_DATA;
  await srcStatusOpen();
  assert.deepEqual(fetchLog, ['/api/sources-status'], 'status page only calls /api/sources-status');
  assert.ok(els['src-cooldown-note'].innerHTML.includes('per-endpoint reuse ban, never a failover delay'), 'cooldown semantics on page');
  assert.ok(els['src-list'].innerHTML.includes('never measured'), 'uncalled services show never measured');
  assert.ok(els['src-list'].innerHTML.includes('openTensor archive') && els['src-list'].innerHTML.includes('URNetwork API'), 'all providers listed');
  srcStatusPick(0);
  assert.ok(els['src-readout'].innerHTML.includes('bittensor-rpc') && els['src-readout'].innerHTML.includes('live / archive'), 'hover/focus readout works');
  console.log('__node_done__');
})().catch(e => { console.error('FAIL', e); process.exitCode = 1; });
`)
}
