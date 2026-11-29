package main

import (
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
	liveTail.add(priceDoc{AlphaUSD: 0.9, Source: "bittensor-rpc (A)", SourceEndpoint: "A", Block: 3, PoolState: "active A, warm standby B"}, time.Now())
	rec := httptest.NewRecorder()
	handlePriceLive(rec, httptest.NewRequest("GET", "/api/price-live", nil))
	var got struct {
		Points   []liveTailPoint `json:"points"`
		Interval int             `json:"intervalSeconds"`
		Pool     rpcPoolStatus   `json:"pool"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Points) != 1 || got.Points[0].Endpoint != "A" || got.Interval != 30 {
		t.Fatalf("payload = %s", strings.TrimSpace(rec.Body.String()))
	}
}
