package main

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Live Quotes shows observations independently of candles, while the raw CSV
// still includes the live tail after the last stored interval timestamp.
func TestMarketsLiveTailPage(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	code := priceSourcesJS(t) + sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")
	runNode(t, node, escFn+`
const TZ='UTC';
const mkEl = id => ({id, textContent: '', innerHTML: '', className: '', hidden: false, disabled: false, style: {},
  attrs: {}, dataset: {}, setAttribute(k, v){ this.attrs[k] = v; }, classList: {set: new Set(), contains(c){ return this.set.has(c); }}});
const els = {};
const document = {getElementById(id){ return els[id] || (els[id] = mkEl(id)); }, querySelectorAll(){ return []; }};
let D = {price: {}};
`+csvField+code+`
const assert = (ok, msg) => { if (!ok) throw Error(msg); };
const now = 1764331200; /* 2025-11-28 12:00 UTC, a five-minute boundary */
MK.now = now;
/* The 11:55–12:00 bucket is closed but has no stored candle. */
const candles = [];
for (let t = now - 3600; t <= now - 600; t += 300)
  candles.push({t, timeframe: '5m', source: 'geckoterminal', open: 1, high: 1.1, low: 0.9, close: 1, volume: 5});
MK.arch['5m'] = {timeframe: '5m', stepSeconds: 300, candles};
MK.arch['1h'] = {timeframe: '1h', stepSeconds: 3600, candles: []};
MK.pool = {active: 'OnFinality', standby: 'openTensor archive', degraded: false};
MK.live = [
  {t: now - 600, close: 1.5, source: 'bittensor-rpc (OnFinality)', endpoint: 'OnFinality', block: 7}, /* same time as a candle: dropped */
  {t: now - 290, close: 1.02, source: 'bittensor-rpc (OnFinality)', endpoint: 'OnFinality', block: 8, pool: 'active OnFinality, warm standby openTensor archive'},
  {t: now - 260, close: 1.03, source: 'bittensor-rpc (OnFinality)', endpoint: 'OnFinality', block: 9},
  {t: now - 230, close: 1.04, source: 'bittensor-rpc (openTensor archive)', endpoint: 'openTensor archive', block: 10, pool: 'single endpoint openTensor archive, no warm standby'},
];
MK.interval = 30;
const raw = mkView('1h', now), v = mkPresent(raw, 'live'), historic = mkPresent(raw, 'close');
assert(raw.source === 'archive' && raw.live === 3 && raw.rows[raw.rows.length - 1].close === 1.04, 'unchanged raw tail');
assert(v.rows.length === 4 && v.rows.every(r => r.live && r.open == null && r.high == null && r.low == null && r.volume == null), 'live-only view');
assert(historic.rows.length === candles.length && historic.rows.every(r => !r.live), 'live points do not join the history');
assert(historic.gaps.length === 1 && historic.gaps[0][0] === now - 300 && historic.gaps[0][1] === now, 'one missing completed bucket despite live points');
const d = mkDetail(v, v.rows[3]);
assert(d.endpoint.includes('openTensor archive') && d.endpoint.includes('block #10') && d.endpoint.includes('no warm standby'), 'readout endpoint: ' + d.endpoint);
assert(d.candle.startsWith('live quote') && srcState(v.rows[0]).startsWith('live tail point'), 'readout kind: ' + d.candle);
const src = mkSourceText(v);
assert(src.includes('/api/price-live') && src.includes('RPC endpoint'), 'source text: ' + src);
assert(mkLiveStatus() === 'Poll interval now: 30 s · Active RPC: OnFinality · Warm standby: openTensor archive.', mkLiveStatus());
assert(!mkSourceText(historic).includes('bittensor-rpc'), 'only historical sources are counted in historical views');
const csv = mkCsv(raw).trim().split('\r\n');
const tailRows = csv.filter(l => l.startsWith('live-tail,'));
assert(tailRows.length === 3 && tailRows[2].includes('openTensor archive') && tailRows[0].includes(',OnFinality,'), 'csv: ' + tailRows.join(' | '));
assert(!csv.some(l => l.startsWith('live-quote,')), 'a tail already ends with the live quote');
MK.pool = {active: 'OnFinality', standby: '', degraded: true};
assert(mkLiveStatus().includes('Active RPC: OnFinality · No warm standby'), 'degraded: ' + mkLiveStatus());
const tip = mkQuoteSource({source: 'bittensor-rpc (OnFinality)', sourceEndpoint: 'OnFinality', sourceFamily: 'bittensor-rpc', poolState: 'single endpoint OnFinality, no warm standby'});
assert(tip.includes('Endpoint: OnFinality') && tip.includes('RPC pool: single endpoint OnFinality'), 'quote tip: ' + tip);
/* a tail far after the archive is shaded as a gap, not joined */
MK.live = [{t: now + 3 * 3600, close: 2, source: 'x', endpoint: 'y'}];
const w = mkView('24h', now + 3 * 3600);
assert(w.rows.length === 1 && w.source === 'live', '24h with tail only: ' + w.source + ' ' + w.rows.length);
let requests = [];
globalThis.fetch = url => { requests.push(url); return Promise.resolve({ok:true,json:()=>Promise.resolve({points:[],intervalSeconds:5})}); };
document.hidden = false;
mkLiveTick();
assert(requests.length === 0, 'inactive Markets must not heartbeat');
els['section-markets'].classList.set.add('active');
document.hidden = true;
mkLiveTick();
assert(requests.length === 0, 'hidden page must not heartbeat');
document.hidden = false;
mkLiveTick();
assert(requests.length === 1 && requests[0] === '/api/price-live?watch=1', 'visible Markets heartbeat');
`)
}

func TestLivePollScheduleSwitchesCadence(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	var watch liveWatchState
	s := livePollSchedule{last: now, watch: &watch}
	if s.due(now.Add(25*time.Second)) || !s.due(now.Add(30*time.Second)) {
		t.Fatal("idle poll must run at 30 seconds")
	}
	watch.heartbeat(now.Add(31 * time.Second))
	if s.due(now.Add(34*time.Second)) || !s.due(now.Add(35*time.Second)) || !s.due(now.Add(40*time.Second)) {
		t.Fatal("visible poll must run every 5 seconds")
	}
	if s.due(now.Add(46*time.Second)) || s.due(now.Add(65*time.Second)) || !s.due(now.Add(70*time.Second)) {
		t.Fatal("expired heartbeat must return to 30 seconds")
	}
}

func TestLiveWatchCadenceAndHeartbeat(t *testing.T) {
	var watch liveWatchState
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	if got := watch.interval(now); got != 30*time.Second {
		t.Fatalf("idle interval = %s", got)
	}
	watch.heartbeat(now)
	if got := watch.interval(now.Add(14 * time.Second)); got != 5*time.Second {
		t.Fatalf("watched interval = %s", got)
	}
	watch.heartbeat(now.Add(10 * time.Second))
	if got := watch.interval(now.Add(24 * time.Second)); got != 5*time.Second {
		t.Fatalf("renewed interval = %s", got)
	}
	if got := watch.interval(now.Add(25 * time.Second)); got != 30*time.Second {
		t.Fatalf("expired interval = %s", got)
	}

	liveWatch.mu.Lock()
	liveWatch.last = time.Time{}
	liveWatch.mu.Unlock()
	t.Cleanup(func() { liveWatch.mu.Lock(); liveWatch.last = time.Time{}; liveWatch.mu.Unlock() })
	rec := httptest.NewRecorder()
	handlePriceLive(rec, httptest.NewRequest("GET", "/api/price-live?watch=1", nil))
	var got struct {
		Interval int `json:"intervalSeconds"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.Interval != 5 {
		t.Fatalf("heartbeat response interval = %d, error %v", got.Interval, err)
	}
}

/* /api/price-live serves the stored tail and the pool, and starts no fetch */
func TestHandlePriceLive(t *testing.T) {
	liveTail.reset()
	t.Cleanup(liveTail.reset)
	/* another test may have marked the dashboard as watched */
	liveWatch.mu.Lock()
	liveWatch.last = time.Time{}
	liveWatch.mu.Unlock()
	t.Cleanup(func() { liveWatch.mu.Lock(); liveWatch.last = time.Time{}; liveWatch.mu.Unlock() })
	at := time.Now().UTC().Truncate(time.Second)
	liveTail.add(priceDoc{AlphaUSD: 0.9, Source: "bittensor-rpc (A)", SourceEndpoint: "A", Block: 3, PoolState: "active A, warm standby B"}, at)
	rec := httptest.NewRecorder()
	handlePriceLive(rec, httptest.NewRequest("GET", "/api/price-live", nil))
	var got struct {
		Points        []liveTailPoint `json:"points"`
		MaxPoints     int             `json:"maxPoints"`
		Interval      int             `json:"intervalSeconds"`
		Pool          rpcPoolStatus   `json:"pool"`
		LastCheckedAt int64           `json:"lastCheckedAt"`
		LastChangedAt int64           `json:"lastChangedAt"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Points) != 1 || got.Points[0].Endpoint != "A" || got.Interval != 30 || got.MaxPoints != liveTailMax ||
		got.LastCheckedAt != at.Unix() || got.LastChangedAt != at.Unix() {
		t.Fatalf("payload = %s", strings.TrimSpace(rec.Body.String()))
	}
}

/*
Verify change-only live-tail append semantics in Go:
  - first successful quote appends;
  - identical consecutive quotes advance lastCheckedAt without appending;
  - warm RPC pool failover returning an identical decoded price does not append;
  - one real price change appends exactly one point with its real timestamp,
    source, endpoint and responding block;
  - TAO live tail follows the same change-only rule.
*/
func TestLiveTailChangeOnlyAndFailover(t *testing.T) {
	liveTail.reset()
	taoLiveTail.reset()
	t.Cleanup(func() {
		liveTail.reset()
		taoLiveTail.reset()
	})

	h := newPoolHarness(t, "OnFinality", "openTensor archive")
	fx := geckoFX{Bittensor: map[string]float64{"usd": 200.0}}

	// Scale u64 prices (little-endian): 0.0036 TAO/alpha => $0.720, 0.00365 TAO/alpha => $0.730.
	priceA := "0x80ee360000000000" // 3,600,000 => 0.0036 TAO => $0.72
	priceB := "0xd0b1370000000000" // 3,650,000 => 0.00365 TAO => $0.73
	if got, err := decodeAlphaPrice(priceA); err != nil || got != 0.0036 {
		t.Fatalf("decode priceA = %v, %v", got, err)
	}
	if got, err := decodeAlphaPrice(priceB); err != nil || got != 0.00365 {
		t.Fatalf("decode priceB = %v, %v", got, err)
	}

	r1 := healthyReplies()
	r1["chain_getHeader"] = rpcReply{result: map[string]any{"number": "0x64"}} // block 100
	r1["state_call"] = rpcReply{result: priceA}
	r2 := healthyReplies()
	r2["chain_getHeader"] = rpcReply{result: map[string]any{"number": "0x65"}} // block 101
	r2["state_call"] = rpcReply{result: priceA}

	h.net.replies[h.eps[0].URL] = func() map[string]rpcReply { return r1 }
	h.net.replies[h.eps[1].URL] = func() map[string]rpcReply { return r2 }

	t0 := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	// 1. First successful quote appends.
	q1, err := h.pool.quote(context.Background())
	if err != nil {
		t.Fatalf("quote 1: %v", err)
	}
	h.runBG()
	doc1 := rpcPriceDoc(q1, fx, t0, t0)
	doc1.PoolState = h.pool.status().text()
	if !liveTail.add(doc1, t0) {
		t.Fatal("first quote must append")
	}
	if !taoLiveTail.add(doc1, t0) {
		t.Fatal("first TAO quote must append")
	}

	// 2. Consecutive poll with identical price does not append, advances heartbeat.
	t1 := t0.Add(5 * time.Second)
	q2, err := h.pool.quote(context.Background())
	if err != nil {
		t.Fatalf("quote 2: %v", err)
	}
	doc2 := rpcPriceDoc(q2, fx, t1, t1)
	doc2.PoolState = h.pool.status().text()
	if liveTail.add(doc2, t1) {
		t.Fatal("identical consecutive quote must not append")
	}
	if taoLiveTail.add(doc2, t1) {
		t.Fatal("identical consecutive TAO quote must not append")
	}

	// 3. Endpoint failover returning the exact same price must not append a duplicate point.
	t2 := t0.Add(10 * time.Second)
	c0 := h.net.last(h.eps[0].URL)
	c0.mu.Lock()
	c0.replies["state_call"] = rpcReply{err: &rpcError{Code: -32000, Message: "node down"}}
	c0.mu.Unlock()
	q3, err := h.pool.quote(context.Background())
	if err != nil {
		t.Fatalf("failover quote 3: %v", err)
	}
	if q3.Endpoint.Label != "openTensor archive" {
		t.Fatalf("expected failover to openTensor archive, got %s", q3.Endpoint.Label)
	}
	doc3 := rpcPriceDoc(q3, fx, t2, t2)
	doc3.PoolState = h.pool.status().text()
	if liveTail.add(doc3, t2) {
		t.Fatal("failover with identical price must not append")
	}

	rec := httptest.NewRecorder()
	handlePriceLive(rec, httptest.NewRequest("GET", "/api/price-live", nil))
	var snap struct {
		Points        []liveTailPoint `json:"points"`
		LastCheckedAt int64           `json:"lastCheckedAt"`
		LastChangedAt int64           `json:"lastChangedAt"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Points) != 1 {
		t.Fatalf("after identical + failover polls got %d points, want 1: %+v", len(snap.Points), snap.Points)
	}
	if snap.LastCheckedAt != t2.Unix() || snap.LastChangedAt != t0.Unix() {
		t.Fatalf("heartbeat/change mismatch: checked=%d changed=%d, want checked=%d changed=%d",
			snap.LastCheckedAt, snap.LastChangedAt, t2.Unix(), t0.Unix())
	}

	// 4. One real price change appends exactly one point with real timestamp, source, endpoint, block.
	t3 := t0.Add(15 * time.Second)
	c1 := h.net.last(h.eps[1].URL)
	c1.mu.Lock()
	c1.replies["chain_getHeader"] = rpcReply{result: map[string]any{"number": "0x66"}} // block 102
	c1.replies["state_call"] = rpcReply{result: priceB}
	c1.mu.Unlock()
	q4, err := h.pool.quote(context.Background())
	if err != nil {
		t.Fatalf("changed quote 4: %v", err)
	}
	doc4 := rpcPriceDoc(q4, fx, t3, t3)
	doc4.PoolState = h.pool.status().text()
	if !liveTail.add(doc4, t3) {
		t.Fatal("real price change must append")
	}
	// Repeating the new price must not append a 3rd point.
	t4 := t0.Add(20 * time.Second)
	if liveTail.add(doc4, t4) {
		t.Fatal("repeat after real change must not append")
	}

	rec2 := httptest.NewRecorder()
	handlePriceLive(rec2, httptest.NewRequest("GET", "/api/price-live", nil))
	if err := json.Unmarshal(rec2.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Points) != 2 {
		t.Fatalf("after one real change got %d points, want 2: %+v", len(snap.Points), snap.Points)
	}
	p1 := snap.Points[1]
	if p1.T != t3.Unix() || p1.Close != 0.73 || p1.Source != "bittensor-rpc (openTensor archive)" || p1.Endpoint != "openTensor archive" || p1.Block != 102 {
		t.Fatalf("changed point metadata mismatch: %+v", p1)
	}
	if snap.LastCheckedAt != t4.Unix() || snap.LastChangedAt != t3.Unix() {
		t.Fatalf("after change+repeat: checked=%d changed=%d, want checked=%d changed=%d",
			snap.LastCheckedAt, snap.LastChangedAt, t4.Unix(), t3.Unix())
	}

	// TAO live endpoint also keeps only 1 point and reports distinct lastCheckedAt and lastChangedAt.
	if got := taoLiveTail.since(0); len(got) != 1 || got[0].Close != 200.0 || got[0].T != t0.Unix() {
		t.Fatalf("tao live tail = %+v, want 1 point at t0", got)
	}
	tRec := httptest.NewRecorder()
	handleTaoLive(tRec, httptest.NewRequest("GET", "/api/tao-live", nil))
	var taoSnap struct {
		Points        []taoTailPoint `json:"points"`
		LastCheckedAt int64          `json:"lastCheckedAt"`
		LastChangedAt int64          `json:"lastChangedAt"`
	}
	if err := json.Unmarshal(tRec.Body.Bytes(), &taoSnap); err != nil {
		t.Fatal(err)
	}
	if taoSnap.LastCheckedAt != t1.Unix() || taoSnap.LastChangedAt != t0.Unix() {
		t.Fatalf("tao checked=%d changed=%d, want checked=%d changed=%d", taoSnap.LastCheckedAt, taoSnap.LastChangedAt, t1.Unix(), t0.Unix())
	}
}

/* /api/price-live serves all retained points in the in-memory ring (even >6h old) so 24H/7D/ALL work honestly */
func TestHandlePriceLiveReturnsFullRetainedTail(t *testing.T) {
	liveTail.reset()
	t.Cleanup(liveTail.reset)
	now := time.Now().UTC().Truncate(time.Second)
	doc := priceDoc{AlphaUSD: 0.88, Source: "bittensor-rpc (OnFinality)", SourceEndpoint: "OnFinality", Block: 42}
	liveTail.add(doc, now.Add(-10*time.Hour))
	liveTail.add(priceDoc{AlphaUSD: 0.90, Source: doc.Source, SourceEndpoint: doc.SourceEndpoint, Block: 43}, now.Add(-2*time.Hour))
	liveTail.add(priceDoc{AlphaUSD: 0.92, Source: doc.Source, SourceEndpoint: doc.SourceEndpoint, Block: 44}, now.Add(-10*time.Minute))

	rec := httptest.NewRecorder()
	handlePriceLive(rec, httptest.NewRequest("GET", "/api/price-live", nil))
	var got struct {
		Points    []liveTailPoint `json:"points"`
		MaxPoints int             `json:"maxPoints"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Points) != 3 || got.Points[0].T != now.Add(-10*time.Hour).Unix() || got.MaxPoints != liveTailMax {
		t.Fatalf("got %d points (max=%d), want 3 starting 10h ago: %+v", len(got.Points), got.MaxPoints, got.Points)
	}
}

// Verify Live Quotes range filtering (1H/24H/7D/30D/90D/ALL), honest short-retention
// labelling, zero redraw/animation on identical payloads (and during dashboard refresh),
// visible append + redraw for genuinely new points (including slight clock skew and
// incremental/out-of-order responses), and inert hover on gaps.
func TestMarketsLiveQuotesRangesAndUpdates(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	code := priceSourcesJS(t) + sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")

	runNodeAsync(t, node, escFn+`
const assert = require('node:assert/strict');
const TZ = 'UTC';
let chartWrites = 0;
const els = {};
const mkEl = id => {
  let _html = '';
  const el = {
    id, textContent: '', className: '', hidden: false, disabled: false, style: {},
    attrs: {}, dataset: {}, offsetWidth: 100,
    get innerHTML(){ return _html; },
    set innerHTML(v){
      if (id === 'mk-chart') chartWrites++;
      _html = v;
    },
    setAttribute(k, v){ this.attrs[k] = v; },
    querySelector(){ return null; },
    getBoundingClientRect(){
      if (id === 'mk-chart') return {left: 0, top: 10, width: 1000, height: 240, bottom: 250};
      if (id === 'mk-vol') return {left: 0, top: 260, width: 1000, height: 58, bottom: 318};
      return {left: 0, top: 0, width: 1000, height: 300, bottom: 300};
    },
    classList: {
      set: new Set(),
      add(...cs){ cs.forEach(c => this.set.add(c)); },
      remove(...cs){ cs.forEach(c => this.set.delete(c)); },
      contains(c){ return this.set.has(c); },
      toggle(c, on){ on ? this.set.add(c) : this.set.delete(c); }
    }
  };
  return el;
};
const rangeButtons = ['1h','24h','7d','30d','90d','ALL'].map(r => {
  const b = mkEl('btn-' + r); b.dataset.r = r; return b;
});
const document = {
  activeElement: null, hidden: false,
  getElementById(id){ return els[id] || (els[id] = mkEl(id)); },
  querySelectorAll(sel){ return sel === '#mk-ranges button' ? rangeButtons : []; }
};
const localStorage = {getItem(){ return null; }, setItem(){}};
const window = {matchMedia(){ return {matches: false}; }};
let D = {price: {}};
let liveResponder = null;
const fetch = url => {
  if (url === '/api/price-live?watch=1') return liveResponder();
  /* Archive/history background calls from mkSelect return empty without touching Live Quotes */
  if (url.startsWith('/api/price-archive')) {
    const tf = url.split('timeframe=')[1];
    return Promise.resolve({ok: true, status: 200, json: async () => ({timeframe: tf, stepSeconds: 3600, candles: []})});
  }
  if (url.startsWith('/api/price-history')) {
    return Promise.resolve({ok: true, status: 200, json: async () => []});
  }
  return Promise.reject(new Error('unexpected fetch: ' + url));
};
`+csvField+code+`

const count = (id, cls) => (els[id].innerHTML.match(new RegExp('class="' + cls + '"', 'g')) || []).length;
const q = (t, c, b = 100) => ({t, close: c, source: 'bittensor-rpc (OnFinality)', endpoint: 'OnFinality', block: b, taoUsdSource: 'coingecko'});

(async () => {
  const now = Date.UTC(2030, 6, 10, 12, 0, 0) / 1000;
  MK.now = now;
  MK_MODE = 'live';
  document.getElementById('section-markets').classList.add('active');

  /* 1. Range selection filters retained live-tail points (36h retained tail across 1H/24H/7D/30D/90D/ALL). */
  const tail36h = [
    q(now - 36 * 3600, 0.700, 1),
    q(now - 30 * 3600, 0.705, 2),
    q(now - 18 * 3600, 0.710, 3),
    q(now - 6 * 3600,  0.715, 4),
    q(now - 2400,      0.720, 5),
    q(now - 1200,      0.724, 6),
    q(now - 30,        0.728, 7),
    q(now - 15,        0.729, 8),
    q(now,             0.730, 9),
  ];
  liveResponder = () => Promise.resolve({ok: true, status: 200, json: async () => ({
    points: JSON.parse(JSON.stringify(tail36h)),
    intervalSeconds: 5,
    pool: {active: 'OnFinality', standby: 'openTensor archive'}
  })});
  await mkLoadLive();

  /* 1H filters to only the 5 points inside the last hour; full 1H covered so no short-retention warning. */
  await mkSelect('1h');
  assert.equal(MK.view.rows.length, 5, '1H keeps only quotes in last hour');
  assert.equal(count('mk-chart', 'mk-quote'), 5, '1H renders 5 quote marks');
  assert.equal(els['mk-window-note'].hidden, true, '1H covered by 36h tail needs no short-retention note');
  assert.equal(rangeButtons.find(b => b.dataset.r === '1h').attrs['aria-pressed'], 'true');
  assert.ok(els['mk-readout'].innerHTML.includes('1H (5 of 9 retained)'), '1H readout names filtered count: ' + els['mk-readout'].innerHTML);
  assert.ok(els['mk-info'].textContent.includes('5 of 9 retained live quotes in 1H range'), '1H footer: ' + els['mk-info'].textContent);

  /* 24H filters to the 7 points inside the last 24h; full 24H covered. */
  await mkSelect('24h');
  assert.equal(MK.view.rows.length, 7, '24H keeps 7 quotes in last 24 hours');
  assert.equal(count('mk-chart', 'mk-quote'), 7, '24H renders 7 quote marks');
  assert.equal(els['mk-window-note'].hidden, true, '24H covered by 36h tail needs no short-retention note');
  assert.ok(els['mk-readout'].innerHTML.includes('24H (7 of 9 retained)'), '24H readout: ' + els['mk-readout'].innerHTML);
  assert.ok(els['mk-info'].textContent.includes('7 of 9 retained live quotes in 24H range'), '24H footer: ' + els['mk-info'].textContent);

  /* 7D, 30D, 90D exceed 36h retention: show all 9 retained points AND label honestly in banner, grain, readout, footer. */
  for (const r of ['7d', '30d', '90d']) {
    await mkSelect(r);
    const R = r.toUpperCase();
    assert.equal(MK.view.rows.length, 9, R + ' shows all 9 retained quotes');
    assert.equal(count('mk-chart', 'mk-quote'), 9, R + ' renders 9 quote marks');
    assert.equal(MK.view.liveShort, true, R + ' flags shorter retention');
    assert.equal(els['mk-window-note'].hidden, false, R + ' shows honest short-retention banner');
    assert.ok(els['mk-window-note'].textContent.includes(R + ' selected') && els['mk-window-note'].textContent.includes('1d 12h'),
      R + ' banner text: ' + els['mk-window-note'].textContent);
    assert.ok(els['mk-grain'].textContent.includes('1d 12h retained (< ' + R + ')'), R + ' grain: ' + els['mk-grain'].textContent);
    assert.ok(els['mk-readout'].innerHTML.includes(R + ' (only 1d 12h retained in memory)'), R + ' readout: ' + els['mk-readout'].innerHTML);
    assert.ok(els['mk-info'].textContent.includes('shorter than ' + R), R + ' footer: ' + els['mk-info'].textContent);
  }

  /* ALL shows all 9 retained quotes without a short-retention warning, labelled ALL retained. */
  await mkSelect('ALL');
  assert.equal(MK.view.rows.length, 9);
  assert.equal(MK.view.liveShort, false);
  assert.equal(els['mk-window-note'].hidden, true, 'ALL has no short-retention warning');
  assert.ok(els['mk-grain'].textContent.includes('ALL retained (1d 12h)'), 'ALL grain: ' + els['mk-grain'].textContent);
  assert.ok(els['mk-readout'].innerHTML.includes('ALL retained (1d 12h in memory)'), 'ALL readout: ' + els['mk-readout'].innerHTML);
  assert.ok(els['mk-info'].textContent.includes('ALL retained range'), 'ALL footer: ' + els['mk-info'].textContent);

  /* 2. Short 15-minute tail: even 1H and 24H honestly report shorter retention instead of silently showing identical UI. */
  const shortTail = [q(now - 900, 0.720, 20), q(now - 450, 0.722, 21), q(now - 10, 0.725, 22), q(now, 0.726, 23)];
  liveResponder = () => Promise.resolve({ok: true, status: 200, json: async () => ({
    points: [], intervalSeconds: 5, pool: {active: 'OnFinality', standby: 'openTensor archive'}
  })});
  await mkLoadLive(); /* simulate server restart reset */
  liveResponder = () => Promise.resolve({ok: true, status: 200, json: async () => ({
    points: JSON.parse(JSON.stringify(shortTail)), intervalSeconds: 5, pool: {active: 'OnFinality', standby: 'openTensor archive'}
  })});
  await mkLoadLive();
  await mkSelect('1h');
  const note1h = els['mk-window-note'].textContent, info1h = els['mk-info'].textContent, ro1h = els['mk-readout'].innerHTML;
  assert.equal(els['mk-window-note'].hidden, false);
  assert.ok(note1h.includes('1H selected') && note1h.includes('15m'));
  await mkSelect('24h');
  assert.ok(els['mk-window-note'].textContent.includes('24H selected') && els['mk-window-note'].textContent !== note1h);
  assert.notEqual(els['mk-info'].textContent, info1h, '24H footer visibly updates from 1H');
  assert.notEqual(els['mk-readout'].innerHTML, ro1h, '24H readout visibly updates from 1H');

  /* 3. Identical payload causes ZERO chart redraw, ZERO animation, and keeps hover state completely stable. */
  await mkSelect('1h');
  mkFocus(1); /* user inspecting quote #2 */
  assert.equal(MK.idx, 1);
  assert.equal(MK.hover, true);
  assert.equal(els['mk-tip'].hidden, false);
  for (const id of ['mk-range-last', 'mk-last', 'mk-live-badge']) {
    els[id].classList.remove('mk-flash-up', 'mk-flash-down', 'mk-flash-flat');
  }
  const writesBeforeIdentical = chartWrites;
  MK.now = now + 5; /* wall clock advances 5s while payload is identical */
  await mkLoadLive();
  MK.now = now + 10;
  await mkLoadLive();
  assert.equal(chartWrites, writesBeforeIdentical, 'identical /api/price-live payloads must not redraw #mk-chart');
  for (const id of ['mk-range-last', 'mk-last', 'mk-live-badge']) {
    assert.equal(els[id].classList.contains('mk-flash-up') || els[id].classList.contains('mk-flash-down') || els[id].classList.contains('mk-flash-flat'),
      false, id + ' must not flash on identical payload');
  }
  assert.equal(MK.idx, 1, 'identical poll preserves selected quote index');
  assert.equal(MK.hover, true, 'identical poll preserves hover state');
  assert.equal(els['mk-tip'].hidden, false, 'identical poll keeps tooltip open');

  /* 4. Genuinely new point appends to in-memory tail, recomputes view, and visibly updates the plot
        (even when server timestamp is slightly ahead of client clock, or only the new point arrives). */
  const newPoint = q(MK.now + 3, 0.734, 24); /* 3s ahead of browser clock */
  liveResponder = () => Promise.resolve({ok: true, status: 200, json: async () => ({
    points: [newPoint], /* incremental payload: must append to in-memory tail, not drop prior 4 points */
    intervalSeconds: 5,
    pool: {active: 'OnFinality', standby: 'openTensor archive'}
  })});
  const writesBeforeNew = chartWrites;
  await mkLoadLive();
  assert.equal(MK.live.length, 5, 'new point appended to existing 4-point in-memory tail');
  assert.equal(MK.view.rows.length, 5, 'new point is NOT dropped by client clock skew and appears in view');
  assert.equal(MK.view.rows[4].close, 0.734);
  assert.equal(chartWrites, writesBeforeNew + 1, 'genuinely new point triggers exactly one chart redraw');
  assert.equal(count('mk-chart', 'mk-quote'), 5, 'plot visibly renders 5th quote mark');
  assert.equal(count('mk-chart', 'mk-live-extend'), 1, 'new real point animates segment extension');
  assert.equal(count('mk-chart', 'mk-live-trail'), 1, 'new real point animates fading trail');
  assert.equal(count('mk-chart', 'mk-live-head-burst'), 1, 'new real point animates head burst');
  assert.equal(els['mk-live-badge'].textContent, mkUsd(0.734), 'live badge updates to new price');
  assert.equal(els['mk-range-last'].textContent, mkUsd(0.734), 'header price updates to new price');
  assert.ok(els['mk-live-badge'].classList.contains('mk-flash-up'), 'live badge flashes up');
  /* Hovering quote #2 stayed stable across the append */
  assert.equal(MK.idx, 1, 'appending new point keeps hovered earlier quote stable');
  assert.equal(MK.hover, true);

  /* Background dashboard refresh (renderMarkets) during in-flight animation must NOT rebuild #mk-chart */
  const writesAfterNew = chartWrites;
  renderMarkets();
  assert.equal(chartWrites, writesAfterNew, 'renderMarkets must not rebuild #mk-chart while data is unchanged');

  /* Another poll with the same new point causes ZERO redraw and ZERO flash */
  els['mk-live-badge'].classList.remove('mk-flash-up');
  await mkLoadLive();
  assert.equal(chartWrites, writesAfterNew, 'repeated payload after new point causes zero redraw');
  assert.equal(els['mk-live-badge'].classList.contains('mk-flash-up'), false, 'no repeat flash on identical payload');

  /* Out-of-order (stale) async response must never clobber a newer live point.
     A read that stalls past the deadline is released so the next poll can run;
     its late answer is ignored. */
  LIVE_READ_DEADLINE = 25;
  let resolveStale;
  liveResponder = () => new Promise(res => { resolveStale = res; });
  const staleReq = mkLoadLive();
  await new Promise(r => setTimeout(r, 60));
  assert.equal(MK.liveLoading, false, 'a stalled live read must release its loading slot');
  assert.equal(MK.liveErr, true, 'a stalled live read must report the failed refresh');
  const newerPoint = q(newPoint.t + 5, 0.739, 25);
  liveResponder = () => Promise.resolve({ok: true, status: 200, json: async () => ({
    points: [...shortTail, newPoint, newerPoint], intervalSeconds: 5, pool: {active: 'OnFinality', standby: 'openTensor archive'}
  })});
  await mkLoadLive();
  assert.equal(MK.view.rows.length, 6);
  assert.equal(MK.view.rows[5].close, 0.739);
  assert.equal(MK.liveErr, false, 'the read after the deadline recovers');
  resolveStale({ok: true, status: 200, json: async () => ({
    points: shortTail, intervalSeconds: 5, pool: {active: 'OnFinality'}
  })});
  await staleReq;
  assert.equal(MK.view.rows.length, 6, 'stale response must not overwrite newer points');
  assert.equal(MK.view.rows[5].close, 0.739);
  LIVE_READ_DEADLINE = 15000;

  /* 5. Hover on interior and trailing gaps stays inert in Live Quotes */
  MK.now = newerPoint.t + 120; /* opens trailing gap (> 60s) */
  MK.idx = -1; MK.hover = false;
  mkRender();
  assert.ok(MK.view.gaps.length >= 2, 'interior gap(s) + trailing gap present');
  const xOf = t => (t - MK.view.x0) / (MK.view.x1 - MK.view.x0) * 1000;
  const initRo = els['mk-readout'].innerHTML;
  /* Hover interior gap between shortTail[0] (now-900) and shortTail[1] (now-450) */
  mkPointer({clientX: xOf(now - 675), clientY: 120, pointerType: 'mouse'});
  assert.equal(MK.idx, -1, 'interior live gap hover does not select a point');
  assert.equal(els['mk-tip'].hidden, true, 'interior live gap produces no tooltip');
  assert.equal(els['mk-over'].innerHTML, '', 'interior live gap produces no crosshair');
  assert.equal(els['mk-plot'].classList.contains('is-hit'), false, 'interior live gap has no hit cursor');
  assert.equal(els['mk-readout'].innerHTML, initRo, 'interior live gap leaves readout unchanged');
  /* Hover trailing blank space after newerPoint */
  mkPointer({clientX: xOf(newerPoint.t + 80), clientY: 120, pointerType: 'mouse'});
  assert.equal(MK.idx, -1, 'trailing live gap hover does not select a point');
  assert.equal(els['mk-tip'].hidden, true, 'trailing live gap produces no tooltip');
  assert.equal(els['mk-over'].innerHTML, '', 'trailing live gap produces no crosshair');
  assert.equal(els['mk-readout'].innerHTML, initRo, 'trailing live gap leaves readout unchanged');
  /* Hover real contiguous live segment hits and shows tooltip/readout */
  mkPointer({clientX: xOf(newerPoint.t), clientY: 120, pointerType: 'mouse'});
  assert.equal(MK.idx, 5, 'hovering real live quote selects it');
  assert.equal(els['mk-tip'].hidden, false);
  assert.ok(els['mk-readout'].innerHTML.includes('$0.739'));
  console.log('__node_done__');
})().catch(e => { console.error(e); process.exitCode = 1; });
`)
}

// Verify frontend change-only live quote behavior:
//   - first quote appends;
//   - identical consecutive quotes do not append, redraw, or animate;
//   - failover returning identical price does not append, redraw, or animate;
//   - heartbeat ("Last checked") updates on every poll while "Last price change"
//     stays fixed and reports "unchanged since <time>" after 30s;
//   - one real change appends exactly one point with real metadata, redraws once,
//     animates, and resets "unchanged since";
//   - duplicate payload after change produces zero redraw and zero animation.
func TestMarketsLiveChangeOnlyBehavior(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	code := priceSourcesJS(t) + sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")

	runNodeAsync(t, node, escFn+`
const assert = require('node:assert/strict');
const TZ = 'UTC';
let chartWrites = 0, barHtmlWrites = 0;
const els = {};
const mkEl = id => {
  let _html = '';
  const el = {
    id, textContent: '', className: '', hidden: false, disabled: false, style: {},
    attrs: {}, dataset: {}, offsetWidth: 100,
    get innerHTML(){ return _html; },
    set innerHTML(v){
      if (id === 'mk-chart') chartWrites++;
      if (id === 'mk-live-bar') barHtmlWrites++;
      _html = v;
    },
    setAttribute(k, v){ this.attrs[k] = v; },
    querySelector(){ return null; },
    getBoundingClientRect(){ return {left: 0, top: 10, width: 1000, height: 240, bottom: 250}; },
    classList: {
      set: new Set(),
      add(...cs){ cs.forEach(c => this.set.add(c)); },
      remove(...cs){ cs.forEach(c => this.set.delete(c)); },
      contains(c){ return this.set.has(c); },
      toggle(c, on){ on ? this.set.add(c) : this.set.delete(c); }
    }
  };
  return el;
};
const document = {
  activeElement: null, hidden: false,
  getElementById(id){ return els[id] || (els[id] = mkEl(id)); },
  querySelectorAll(){ return []; }
};
const localStorage = {getItem(){ return null; }, setItem(){}};
const window = {matchMedia(){ return {matches: false}; }};
let D = {price: {}};
let payload = null;
const fetch = url => {
  if (url === '/api/price-live?watch=1') {
    return Promise.resolve({ok: true, status: 200, json: async () => JSON.parse(JSON.stringify(payload))});
  }
  return Promise.reject(new Error('unexpected fetch: ' + url));
};
`+csvField+code+`

const count = (id, cls) => (els[id].innerHTML.match(new RegExp('class="' + cls + '"', 'g')) || []).length;
const barSpan = cls => {
  const m = els['mk-live-bar'].innerHTML.match(new RegExp('<span class="' + cls + '">([^<]*)</span>'));
  return m ? m[1] : '';
};
const clearFlash = () => {
  for (const id of ['mk-range-last', 'mk-last', 'mk-live-badge']) {
    els[id].classList.remove('mk-flash-up', 'mk-flash-down', 'mk-flash-flat');
  }
};
const anyFlash = () => ['mk-range-last', 'mk-last', 'mk-live-badge'].some(id =>
  els[id].classList.contains('mk-flash-up') || els[id].classList.contains('mk-flash-down') || els[id].classList.contains('mk-flash-flat'));

(async () => {
  const t0 = Date.UTC(2030, 6, 10, 12, 0, 0) / 1000;
  MK.now = t0;
  MK_MODE = 'live';
  MK_RANGE = '1h';
  document.getElementById('section-markets').classList.add('active');

  /* 0. Empty startup: waiting state, no points. */
  payload = {points: [], intervalSeconds: 5, pool: {active: 'OnFinality', standby: 'openTensor archive'}, lastCheckedAt: 0, lastChangedAt: 0};
  await mkLoadLive();
  assert.equal(MK.live.length, 0);
  assert.equal(barSpan('mk-live-checked'), 'Last checked: waiting for quotes');
  assert.equal(barSpan('mk-live-changed'), 'Last price change: waiting for quotes');

  /* 1. First successful quote appends and renders. */
  const p0 = {t: t0, close: 0.720, source: 'bittensor-rpc (OnFinality)', endpoint: 'OnFinality', block: 50, taoUsdSource: 'coingecko'};
  const writes0 = chartWrites;
  payload = {points: [p0], intervalSeconds: 5, pool: {active: 'OnFinality', standby: 'openTensor archive'}, lastCheckedAt: t0, lastChangedAt: t0};
  await mkLoadLive();
  assert.equal(MK.live.length, 1, 'first quote appends');
  assert.equal(MK.view.rows.length, 1);
  assert.equal(count('mk-chart', 'mk-quote'), 1);
  assert.equal(chartWrites, writes0 + 1, 'first quote draws chart once');
  assert.ok(barSpan('mk-live-checked').includes(mkIso(t0)), 'heartbeat shows first check time');
  assert.ok(barSpan('mk-live-changed').includes(mkIso(t0)), 'price change shows first quote time');
  assert.ok(!barSpan('mk-live-changed').includes('unchanged since'), 'not unchanged immediately');

  /* 2. Identical consecutive quote (same price, newer timestamp) does not append, redraw, or animate;
        heartbeat time updates while price-change time stays fixed. */
  clearFlash();
  const writesAfterFirst = chartWrites;
  MK.now = t0 + 5;
  payload = {
    points: [p0, {t: t0 + 5, close: 0.720, source: 'bittensor-rpc (OnFinality)', endpoint: 'OnFinality', block: 51, taoUsdSource: 'coingecko'}],
    intervalSeconds: 5,
    pool: {active: 'OnFinality', standby: 'openTensor archive'},
    lastCheckedAt: t0 + 5,
    lastChangedAt: t0
  };
  await mkLoadLive();
  assert.equal(MK.live.length, 1, 'identical consecutive quote must not append');
  assert.equal(MK.view.rows.length, 1);
  assert.equal(chartWrites, writesAfterFirst, 'identical consecutive quote must not redraw chart');
  assert.equal(anyFlash(), false, 'identical consecutive quote must not flash');
  assert.ok(barSpan('mk-live-checked').includes(mkIso(t0 + 5)), 'heartbeat updates on poll: ' + barSpan('mk-live-checked'));
  assert.ok(barSpan('mk-live-changed').includes(mkIso(t0)) && !barSpan('mk-live-changed').includes(mkIso(t0 + 5)),
    'price change stays at original timestamp: ' + barSpan('mk-live-changed'));

  /* 3. Endpoint failover returning identical price must not append, redraw, or animate. */
  clearFlash();
  MK.now = t0 + 10;
  payload = {
    points: [p0, {t: t0 + 10, close: 0.720, source: 'bittensor-rpc (openTensor archive)', endpoint: 'openTensor archive', block: 52, taoUsdSource: 'coingecko'}],
    intervalSeconds: 5,
    pool: {active: 'openTensor archive', standby: 'BlockMachine'},
    lastCheckedAt: t0 + 10,
    lastChangedAt: t0
  };
  await mkLoadLive();
  assert.equal(MK.live.length, 1, 'failover with identical price must not append');
  assert.equal(MK.live[0].endpoint, 'OnFinality', 'original stored point metadata stays intact');
  assert.equal(chartWrites, writesAfterFirst, 'failover with identical price must not redraw chart');
  assert.equal(anyFlash(), false, 'failover with identical price must not flash');
  assert.ok(els['mk-info'].textContent.includes('Active RPC: openTensor archive'), 'pool status updates without chart redraw');
  assert.ok(barSpan('mk-live-checked').includes(mkIso(t0 + 10)), 'heartbeat updates on failover poll');
  assert.ok(barSpan('mk-live-changed').includes(mkIso(t0)), 'price change stays unchanged on failover');

  /* 4. Unchanged for a while (>= 30s) displays "unchanged since <time>" without redrawing chart. */
  MK.now = t0 + 35;
  payload = {
    points: [p0],
    intervalSeconds: 5,
    pool: {active: 'openTensor archive', standby: 'BlockMachine'},
    lastCheckedAt: t0 + 35,
    lastChangedAt: t0
  };
  await mkLoadLive();
  assert.equal(chartWrites, writesAfterFirst, 'unchanged poll at +35s must not redraw chart');
  assert.ok(barSpan('mk-live-checked').includes(mkIso(t0 + 35)), 'heartbeat advances to +35s');
  assert.ok(barSpan('mk-live-changed').includes('unchanged since ' + mkIso(t0)),
    'unchanged label missing: ' + barSpan('mk-live-changed'));

  /* 5. One real price change appends exactly one point with real metadata, redraws once, animates, and clears "unchanged since". */
  clearFlash();
  MK.now = t0 + 40;
  const p1 = {t: t0 + 40, close: 0.726, source: 'bittensor-rpc (openTensor archive)', endpoint: 'openTensor archive', block: 55, taoUsdSource: 'coingecko'};
  payload = {
    points: [p0, p1],
    intervalSeconds: 5,
    pool: {active: 'openTensor archive', standby: 'BlockMachine'},
    lastCheckedAt: t0 + 40,
    lastChangedAt: t0 + 40
  };
  await mkLoadLive();
  assert.equal(MK.live.length, 2, 'one real change appends exactly one point');
  assert.equal(MK.view.rows.length, 2);
  assert.deepEqual({t: MK.view.rows[1].t, close: MK.view.rows[1].close, source: MK.view.rows[1].source, endpoint: MK.view.rows[1].endpoint, block: MK.view.rows[1].block},
    {t: t0 + 40, close: 0.726, source: 'bittensor-rpc (openTensor archive)', endpoint: 'openTensor archive', block: 55});
  assert.equal(chartWrites, writesAfterFirst + 1, 'real price change redraws chart exactly once');
  assert.equal(count('mk-chart', 'mk-quote'), 2);
  assert.equal(count('mk-chart', 'mk-live-extend'), 1, 'real price change animates extension');
  assert.equal(count('mk-chart', 'mk-live-trail'), 1, 'real price change animates trail');
  assert.equal(count('mk-chart', 'mk-live-head-burst'), 1, 'real price change animates head burst');
  assert.ok(els['mk-live-badge'].classList.contains('mk-flash-up'), 'badge flashes up on real rise');
  assert.ok(barSpan('mk-live-checked').includes(mkIso(t0 + 40)));
  assert.ok(barSpan('mk-live-changed').includes(mkIso(t0 + 40)) && !barSpan('mk-live-changed').includes('unchanged since'),
    'real change updates price-change timestamp and clears unchanged wording');

  /* 6. Duplicate payload after real change causes zero redraw, zero flash, and distinct heartbeat vs price-change time. */
  clearFlash();
  const writesAfterChange = chartWrites;
  MK.now = t0 + 45;
  payload = {
    points: [p0, p1],
    intervalSeconds: 5,
    pool: {active: 'openTensor archive', standby: 'BlockMachine'},
    lastCheckedAt: t0 + 45,
    lastChangedAt: t0 + 40
  };
  await mkLoadLive();
  assert.equal(chartWrites, writesAfterChange, 'duplicate payload after change causes zero redraw');
  assert.equal(anyFlash(), false, 'duplicate payload after change causes zero flash');
  assert.ok(barSpan('mk-live-checked').includes(mkIso(t0 + 45)), 'heartbeat updates to +45s');
  assert.ok(barSpan('mk-live-changed').includes(mkIso(t0 + 40)), 'price change stays at +40s');

  /* 7. In-place live bar update updates text nodes without rewriting #mk-live-bar innerHTML. */
  const pillNode = {className: ''}, cadNode = {textContent: ''}, chkNode = {textContent: ''}, chgNode = {textContent: ''};
  els['mk-live-bar'].querySelector = sel => ({'.mk-watch-pill': pillNode, '.mk-watch-cad': cadNode, '.mk-live-checked': chkNode, '.mk-live-changed': chgNode}[sel] || null);
  const barWritesBefore = barHtmlWrites;
  MK.now = t0 + 50;
  payload.lastCheckedAt = t0 + 50;
  await mkLoadLive();
  assert.equal(barHtmlWrites, barWritesBefore, 'in-place update must not rewrite #mk-live-bar innerHTML');
  assert.equal(chartWrites, writesAfterChange, 'in-place heartbeat update must not redraw chart');
  assert.ok(chkNode.textContent.includes(mkIso(t0 + 50)), 'in-place heartbeat updated: ' + chkNode.textContent);
  assert.ok(chgNode.textContent.includes(mkIso(t0 + 40)), 'in-place change time preserved: ' + chgNode.textContent);
  console.log('__node_done__');
})().catch(e => { console.error(e); process.exitCode = 1; });
`)
}

// A price change inside the same second replaces the last point instead of
// being dropped: the chart must not show the old price while the cache has the
// new one. An older quote and an unchanged close are still dropped.
func TestLiveTailSameSecondChangeReplacesPoint(t *testing.T) {
	liveTail.reset()
	t.Cleanup(liveTail.reset)
	at := time.Unix(1_700_200_000, 0)
	if !liveTail.add(priceDoc{AlphaUSD: 0.90}, at) {
		t.Fatal("first quote")
	}
	if !liveTail.add(priceDoc{AlphaUSD: 0.91}, at) {
		t.Fatal("a same-second change must replace the point")
	}
	pts, _, changed := liveTail.snapshot()
	if len(pts) != 1 || pts[0].Close != 0.91 || changed != at.Unix() {
		t.Fatalf("same-second change: %+v", pts)
	}
	if liveTail.add(priceDoc{AlphaUSD: 0.91}, at) {
		t.Fatal("an unchanged close appended")
	}
	if liveTail.add(priceDoc{AlphaUSD: 0.95}, at.Add(-time.Second)) {
		t.Fatal("an older quote appended")
	}
}

// The TAO tail follows the same rule.
func TestTaoTailSameSecondChangeReplacesPoint(t *testing.T) {
	taoLiveTail.reset()
	t.Cleanup(taoLiveTail.reset)
	at := time.Unix(1_700_200_000, 0)
	if !taoLiveTail.add(priceDoc{TAOUSD: 280.0, TAOUSDSource: sourceCoinGecko}, at) {
		t.Fatal("first TAO quote")
	}
	if !taoLiveTail.add(priceDoc{TAOUSD: 280.5, TAOUSDSource: sourceCoinGecko}, at) {
		t.Fatal("a same-second TAO change must replace the point")
	}
	if got := taoLiveTail.since(0); len(got) != 1 || got[0].Close != 280.5 {
		t.Fatalf("same-second TAO change: %+v", got)
	}
}

// Two handlers can sample the time before either takes the lock: the older
// stamp must not move the watch window back.
func TestLiveWatchKeepsTheNewestHeartbeat(t *testing.T) {
	var w liveWatchState
	now := time.Now()
	w.heartbeat(now)
	w.heartbeat(now.Add(-time.Second))
	w.mu.Lock()
	got := w.last
	w.mu.Unlock()
	if !got.Equal(now) {
		t.Fatalf("heartbeat moved back to %v, want %v", got, now)
	}
}
