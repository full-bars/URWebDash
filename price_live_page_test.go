package main

import (
	"encoding/json"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"
)

/*
the live tail on the chart: drawn after the last stored interval, joined to

	it, named with its endpoint in the readout and the CSV, and never counted
	as a stored interval
*/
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
/* closed 5m candles up to 11:50, the 11:55 interval is still open */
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
const v = mkView('1h', now);
const live = v.rows.filter(r => r.live);
assert(v.source === 'archive' && v.live === 3 && live.length === 3, 'live rows: ' + v.live + ' ' + v.source);
assert(v.rows[v.rows.length - 1].close === 1.04, 'the line must end on the newest quote');
assert(live.every(r => r.open == null && r.high == null && r.low == null && r.volume == null), 'a live point is not a candle');
assert(mkRuns(v).length === 1, 'the tail must join the last closed interval, runs ' + mkRuns(v).length);
assert(!v.gaps.some(g => g[0] >= now - 600), 'no shaded gap between the last interval and the tail: ' + JSON.stringify(v.gaps));
const d = mkDetail(v, live[2]);
assert(d.endpoint.includes('openTensor archive') && d.endpoint.includes('block #10') && d.endpoint.includes('no warm standby'), 'readout endpoint: ' + d.endpoint);
assert(d.candle.startsWith('live quote') && srcState(live[0]).startsWith('live tail point'), 'readout kind: ' + d.candle);
const src = mkSourceText(v);
assert(src.includes('Live tail: 3 quotes after the last stored interval') && src.includes('Polling every 30 s') && src.includes('RPC active OnFinality, warm standby openTensor archive'), 'source text: ' + src);
assert(!src.split('. Each interval')[0].includes('bittensor-rpc'), 'live points must not count as stored intervals: ' + src);
const csv = mkCsv(v).trim().split('\r\n');
const tailRows = csv.filter(l => l.startsWith('live-tail,'));
assert(tailRows.length === 3 && tailRows[2].includes('openTensor archive') && tailRows[0].includes(',OnFinality,'), 'csv: ' + tailRows.join(' | '));
assert(!csv.some(l => l.startsWith('live-quote,')), 'a tail already ends with the live quote');
/* a degraded pool is labelled as a single endpoint */
MK.pool = {active: 'OnFinality', standby: '', degraded: true};
assert(mkSourceText(v).includes('single RPC endpoint OnFinality, no warm standby'), 'degraded: ' + mkSourceText(v));
/* the quote tooltip names the pool */
assert(mkQuoteSource({source: 'bittensor-rpc (OnFinality)', sourceFamily: 'bittensor-rpc', poolState: 'single endpoint OnFinality, no warm standby'}).includes('RPC pool: single endpoint OnFinality'), 'quote tip');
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
