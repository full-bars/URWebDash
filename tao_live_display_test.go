package main

import (
	"encoding/json"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Verify TAO live-tail change-only append semantics and read-only /api/tao-live payload:
//   - duplicate heartbeat polls do not append and advance lastCheckedAt only;
//   - one real TAO/USD change appends exactly one quote;
//   - /api/tao-live returns the full retained tail (including >6h old points for
//     24H/7D/30D/ALL range filtering) without triggering any CoinGecko HTTP fetch.
func TestTaoLiveTailChangeOnlyAndRetainedRange(t *testing.T) {
	taoLiveTail.reset()
	sourceTelemetry.reset()
	t.Cleanup(func() {
		taoLiveTail.reset()
		sourceTelemetry.reset()
	})

	now := time.Now().UTC().Truncate(time.Second)
	tOld := now.Add(-10 * time.Hour)
	t1 := now.Add(-15 * time.Minute)
	t2 := now.Add(-5 * time.Minute)
	tCheck1 := t2.Add(5 * time.Second)
	tCheck2 := t2.Add(45 * time.Second)
	tCheck3 := t2.Add(180 * time.Second)

	// 1. Old quote (>6h ago) + first recent change both append.
	if !taoLiveTail.add(priceDoc{TAOUSD: 278.50, TAOUSDSource: sourceCoinGecko}, tOld) {
		t.Fatal("initial TAO quote must append")
	}
	if !taoLiveTail.add(priceDoc{TAOUSD: 280.15, TAOUSDSource: sourceCoinGecko}, t1) {
		t.Fatal("first real TAO price change must append")
	}

	// 2. Duplicate heartbeat polls with identical price must NOT append.
	if taoLiveTail.add(priceDoc{TAOUSD: 280.15, TAOUSDSource: sourceCoinGecko}, t1.Add(5*time.Second)) {
		t.Fatal("duplicate TAO heartbeat poll must not append")
	}
	if taoLiveTail.add(priceDoc{TAOUSD: 280.15, TAOUSDSource: sourceCoinGecko}, t1.Add(35*time.Second)) {
		t.Fatal("repeated unchanged TAO heartbeat poll must not append")
	}
	if got := taoLiveTail.since(0); len(got) != 2 {
		t.Fatalf("after duplicate heartbeat polls got %d TAO points, want 2: %+v", len(got), got)
	}

	// 3. One real TAO/USD price change appends exactly one quote.
	if !taoLiveTail.add(priceDoc{TAOUSD: 282.40, TAOUSDSource: sourceCoinGecko}, t2) {
		t.Fatal("real TAO price change must append")
	}

	// 4. Subsequent duplicate heartbeat polls advance lastCheckedAt without appending.
	for _, at := range []time.Time{tCheck1, tCheck2, tCheck3} {
		if taoLiveTail.add(priceDoc{TAOUSD: 282.40, TAOUSDSource: sourceCoinGecko}, at) {
			t.Fatalf("duplicate heartbeat at %s must not append", at)
		}
	}

	/* a plain read: asking with watch=1 here would leave the dashboard marked
	   as watched and change another test's poll interval */
	rec := httptest.NewRecorder()
	handleTaoLive(rec, httptest.NewRequest("GET", "/api/tao-live", nil))
	if rec.Code != 200 {
		t.Fatalf("/api/tao-live HTTP %d", rec.Code)
	}
	var snap struct {
		Asset         string         `json:"asset"`
		Points        []taoTailPoint `json:"points"`
		LastCheckedAt int64          `json:"lastCheckedAt"`
		LastChangedAt int64          `json:"lastChangedAt"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if snap.Asset != "TAO/USD" {
		t.Fatalf("asset = %q, want TAO/USD", snap.Asset)
	}
	if len(snap.Points) != 3 {
		t.Fatalf("got %d points, want 3 (including >6h retained point): %+v", len(snap.Points), snap.Points)
	}
	if snap.Points[0].T != tOld.Unix() || snap.Points[0].Close != 278.50 || snap.Points[0].Source != sourceCoinGecko {
		t.Fatalf("oldest retained point mismatch: %+v", snap.Points[0])
	}
	if snap.Points[2].T != t2.Unix() || snap.Points[2].Close != 282.40 || snap.Points[2].Source != sourceCoinGecko {
		t.Fatalf("latest changed point mismatch: %+v", snap.Points[2])
	}
	if snap.LastCheckedAt != tCheck3.Unix() || snap.LastChangedAt != t2.Unix() {
		t.Fatalf("checked=%d changed=%d, want checked=%d changed=%d",
			snap.LastCheckedAt, snap.LastChangedAt, tCheck3.Unix(), t2.Unix())
	}
	// handleTaoLive must never trigger a CoinGecko fetch.
	if _, ok := sourceTelemetry.get("rest:coingecko"); ok {
		t.Fatal("handleTaoLive must not trigger CoinGecko telemetry or fetches")
	}
}

// Verify sparse TAO/USD Live Quotes presentation in the frontend:
//   - duplicate heartbeat polls never append quotes or flash;
//   - held-value extension draws muted/dashed from last real quote to current
//     heartbeat time with a visible current-value marker, labeled
//     "current quote held; not a new quote";
//   - real quote dots remain the only recorded observations (not counted as a
//     quote, not exported to CSV, not added to the lower quote-time strip);
//   - status bar keeps distinct "Last checked" and "Last price change / unchanged since" lines;
//   - hover/focus preserves exact CoinGecko TAO/USD readout, held inspection,
//     inert interior/trailing gaps, and keyboard stepping over real quotes only;
//   - one real change appends exactly one quote and clears held/unchanged state;
//   - range filtering (1H/24H/7D/30D/ALL) and honest gap labelling keep working.
func TestTaoLiveSparseHeldDisplayAndSemantics(t *testing.T) {
	for _, needle := range []string{
		`.mk-live-held{`,
		`.mk-live-held-ring{`,
		`.mk-live-held-core{`,
		`.mk-live-held-pulse{`,
		`.mk-live-held-note{`,
		`.mk-held-tag{`,
		`id="tao-held-tag"`,
		`.mk-live-held-pulse{animation:none!important`,
	} {
		if !strings.Contains(indexHTML, needle) {
			t.Fatalf("index.html missing %q", needle)
		}
	}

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
let taoChartWrites = 0, taoBarHtmlWrites = 0;
const fetchLog = [];
const els = {};
const mkEl = id => {
  let _html = '';
  const el = {
    id, textContent: '', className: '', hidden: false, disabled: false, style: {},
    attrs: {}, dataset: {}, offsetWidth: 100, children: [],
    get clientWidth(){ return (id === 'tao-xl' || id === 'tao-chart') ? 800 : 0; },
    get innerHTML(){ return _html; },
    set innerHTML(v){
      if (id === 'tao-chart') taoChartWrites++;
      if (id === 'tao-live-bar') taoBarHtmlWrites++;
      _html = v;
    },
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
  };
  return el;
};
const taoRangeBtns = ['1h','24h','7d','30d','ALL'].map(r => {
  const b = mkEl('tao-btn-' + r); b.dataset.r = r; return b;
});
const document = {
  activeElement: null, hidden: false,
  getElementById(id){ return els[id] || (els[id] = mkEl(id)); },
  querySelectorAll(sel){ return sel === '#tao-ranges button' ? taoRangeBtns : []; }
};
const localStorage = {getItem(){ return null; }, setItem(){}};
let reducedMotion = false;
const window = {matchMedia(){ return {matches: reducedMotion}; }};
let D = {price: {}};
let taoLivePayload = null;
const fetch = url => {
  fetchLog.push(url);
  if (url === '/api/tao-live?watch=1') {
    return Promise.resolve({ok: true, status: 200, json: async () => JSON.parse(JSON.stringify(taoLivePayload))});
  }
  if (url.startsWith('/api/tao-archive')) {
    const tf = url.split('timeframe=')[1];
    const step = tf === '30m' ? 1800 : tf === '4h' ? 14400 : 345600;
    const base = TAO.now || t0;
    const candles = [
      {t: base - 3 * step, open: 277, high: 280, low: 276, close: 279, source: 'coingecko', endpoint: '/api/v3/coins/bittensor/ohlc', kind: 'OHLC candle'},
      {t: base - 2 * step, open: 279, high: 282, low: 278, close: 281, source: 'coingecko', endpoint: '/api/v3/coins/bittensor/ohlc', kind: 'OHLC candle'},
      {t: base - step, open: 281, high: 284, low: 280, close: 283, source: 'coingecko', endpoint: '/api/v3/coins/bittensor/ohlc', kind: 'OHLC candle'},
    ];
    return Promise.resolve({ok: true, status: 200, json: async () => ({
      asset: 'TAO/USD', timeframe: tf, stepSeconds: step,
      hasStoredHistory: true, candles
    })});
  }
  return Promise.reject(new Error('unexpected fetch: ' + url));
};
`+csvField+code+`

const count = (id, cls) => (els[id].innerHTML.match(new RegExp('class="' + cls + '"', 'g')) || []).length;
const taoBarSpan = cls => {
  const m = els['tao-live-bar'].innerHTML.match(new RegExp('<span class="' + cls + '"[^>]*>([^<]*)</span>'));
  return m ? m[1] : '';
};
const clearFlash = () => {
  for (const id of ['tao-range-last', 'tao-live-badge']) {
    els[id].classList.remove('mk-flash-up', 'mk-flash-down', 'mk-flash-flat');
  }
};
const anyFlash = () => ['tao-range-last', 'tao-live-badge'].some(id =>
  els[id].classList.contains('mk-flash-up') || els[id].classList.contains('mk-flash-down') || els[id].classList.contains('mk-flash-flat'));

const t0 = Date.UTC(2030, 6, 10, 12, 0, 0) / 1000;

(async () => {
  document.getElementById('section-markets').classList.add('active');
  /* Stored TAO history exists so Live Quotes is chosen explicitly without no-history fallback. */
  TAO.arch['30m'] = {
    timeframe: '30m', stepSeconds: 1800,
    candles: [{t: t0 - 3600, open: 279, high: 281, low: 278, close: 280, source: 'coingecko'}]
  };
  TAO_MODE = 'live';
  TAO_RANGE = '1h';

  /* 1. Two isolated real TAO/USD price changes 5 minutes apart (t0 and t0+300). */
  const q0 = {t: t0, close: 280.15, source: 'coingecko'};
  const q1 = {t: t0 + 300, close: 282.40, source: 'coingecko'};
  TAO.now = t0 + 300;
  taoLivePayload = {
    asset: 'TAO/USD',
    points: [q0, q1],
    current: {t: t0 + 300, close: 282.40, source: 'coingecko'},
    intervalSeconds: 5,
    coingeckoLatency: 84,
    coingeckoChecked: t0 + 300,
    lastCheckedAt: t0 + 300,
    lastChangedAt: t0 + 300
  };
  await taoLoadLive();
  assert.equal(TAO.live.length, 2, 'initial 2 real TAO changes loaded');
  assert.equal(TAO.view.rows.length, 2);
  assert.equal(TAO.view.held, null, 'no held extension when checkedAt === lastChangedAt');
  assert.equal(count('tao-chart', 'mk-quote'), 2, '2 real quote dots');
  assert.equal(count('tao-chart', 'mk-live-held'), 0, 'no held extension drawn yet');
  assert.equal(count('tao-vol', 'mk-time-mark'), 2, 'lower strip has 2 real quote ticks');
  assert.equal(els['tao-held-tag'].hidden, true, 'on-chart held tag hidden before heartbeat advances');
  assert.equal(TAO.view.gaps.length, 1, '1 honest interior gap between the 2 isolated dots');

  /* 2. Duplicate heartbeat poll at +5s (same price, newer timestamp) must NOT append,
        draws muted/dashed held extension + current-value marker, labeled clearly. */
  clearFlash();
  TAO.now = t0 + 305;
  taoLivePayload = {
    asset: 'TAO/USD',
    points: [q0, q1, {t: t0 + 305, close: 282.40, source: 'coingecko'}],
    current: {t: t0 + 305, close: 282.40, source: 'coingecko'},
    intervalSeconds: 5,
    coingeckoLatency: 84,
    coingeckoChecked: t0 + 300,
    lastCheckedAt: t0 + 305,
    lastChangedAt: t0 + 300
  };
  await taoLoadLive();
  assert.equal(TAO.live.length, 2, 'duplicate heartbeat poll must not append a 3rd quote');
  assert.equal(TAO.view.rows.length, 2, 'view rows remain strictly 2 real observations');
  assert.equal(anyFlash(), false, 'heartbeat poll with unchanged price must not flash');
  assert.equal(count('tao-chart', 'mk-live-trail'), 0, 'heartbeat poll must not trigger trail animation');
  assert.equal(count('tao-chart', 'mk-live-extend'), 0, 'heartbeat poll must not trigger extend animation');
  assert.equal(count('tao-chart', 'mk-live-head-burst'), 0, 'heartbeat poll must not trigger head burst');
  assert.ok(TAO.view.held && TAO.view.held.from === t0 + 300 && TAO.view.held.to === t0 + 305 && TAO.view.held.close === 282.40,
    'held extension spans last real quote to current heartbeat time');
  assert.equal(count('tao-chart', 'mk-live-held'), 1, 'muted/dashed held extension rendered');
  assert.equal(count('tao-chart', 'mk-live-held-ring'), 1, 'visible current-value marker ring rendered');
  assert.equal(count('tao-chart', 'mk-live-held-core'), 1, 'visible current-value marker core rendered');
  assert.equal(count('tao-chart', 'mk-quote'), 2, 'real quote dots remain strictly 2');
  assert.equal(count('tao-vol', 'mk-time-mark'), 2, 'held extension does not appear in lower quote-time strip');
  assert.equal(els['tao-held-tag'].hidden, false, 'on-chart held tag visible');
  assert.equal(els['tao-held-tag'].textContent, 'current quote held; not a new quote');
  assert.ok(els['tao-legend'].innerHTML.includes('current quote held; not a new quote'), 'legend labels held extension');
  assert.equal(taoBarSpan('mk-live-held-note'), 'current quote held; not a new quote', 'live bar labels held extension');
  assert.ok(els['tao-info'].textContent.includes('2 recorded TAO quotes in range.') &&
    els['tao-info'].textContent.includes('1 gap.') &&
    els['tao-info'].textContent.includes('current quote held; not a new quote'),
    'footer counts only 2 real quotes and explains held extension: ' + els['tao-info'].textContent);

  /* CSV export contains ONLY the stored interval + 2 real quotes, NEVER the held extension. */
  const csv1 = taoCsv(TAO.raw).trim().split('\r\n');
  const liveCsv1 = csv1.filter(l => l.includes(',tao-live-tail,'));
  assert.equal(liveCsv1.length, 2, 'CSV exports only 2 real TAO live quotes: ' + liveCsv1.join(' | '));
  assert.ok(!csv1.some(l => l.includes(mkIso(t0 + 305))), 'held heartbeat timestamp must not appear in CSV');

  /* 3. Unchanged for 3 minutes (t0 + 480): distinct "Last checked" and "Last price change: unchanged since" lines. */
  clearFlash();
  TAO.now = t0 + 480;
  taoLivePayload = {
    asset: 'TAO/USD',
    points: [q0, q1],
    current: {t: t0 + 480, close: 282.40, source: 'coingecko'},
    intervalSeconds: 5,
    coingeckoLatency: 84,
    coingeckoChecked: t0 + 480,
    lastCheckedAt: t0 + 480,
    lastChangedAt: t0 + 300
  };
  await taoLoadLive();
  assert.equal(TAO.live.length, 2, 'still only 2 recorded quotes after 3m of flat heartbeats');
  assert.equal(count('tao-chart', 'mk-quote'), 2);
  assert.equal(count('tao-vol', 'mk-time-mark'), 2);
  assert.equal(TAO.view.gaps.length, 1, 'actively polled held period is not mislabeled as a missing-data gap; interior gap kept');
  assert.equal(TAO.view.x0, t0);
  assert.equal(TAO.view.x1, t0 + 480);
  const heldPathMatch = els['tao-chart'].innerHTML.match(/class="mk-live-held" d="M([0-9.]+) ([0-9.]+) H([0-9.]+)"/);
  assert.ok(heldPathMatch, 'held path geometry present');
  assert.ok(parseFloat(heldPathMatch[3]) === 1000 && parseFloat(heldPathMatch[1]) < 1000,
    'held dashed line extends from last quote dot to right heartbeat edge: ' + heldPathMatch[0]);
  const chkLine = taoBarSpan('mk-live-checked');
  const chgLine = taoBarSpan('mk-live-changed');
  assert.ok(chkLine.startsWith('Last checked: ') && chkLine.includes(mkIso(t0 + 480)), 'Last checked line: ' + chkLine);
  assert.ok(chgLine.startsWith('Last price change: unchanged since ') && chgLine.includes(mkIso(t0 + 300)),
    'Last price change / unchanged since line: ' + chgLine);
  assert.ok(!chgLine.includes(mkIso(t0 + 480)), 'price change line does not conflate heartbeat time');
  assert.ok(els['tao-source'].textContent.includes('/api/tao-live') && els['tao-source'].textContent.includes('coingecko'),
    'source label keeps CoinGecko: ' + els['tao-source'].textContent);

  /* Identical repeat poll (same points AND same lastCheckedAt) causes ZERO chart redraw. */
  const writesBeforeSame = taoChartWrites;
  await taoLoadLive();
  assert.equal(taoChartWrites, writesBeforeSame, 'identical TAO poll with same lastCheckedAt causes zero chart redraw');

  /* 4. Hover/focus inspection:
        - real dot hover shows exact CoinGecko quote readout;
        - interior gap hover stays completely inert;
        - held extension hover shows exact held quote & "current quote held; not a new quote" without touching lower strip;
        - lower quote-time strip under held extension stays inert;
        - keyboard navigation steps strictly over the 2 real quotes. */
  const xOf = t => (t - TAO.view.x0) / (TAO.view.x1 - TAO.view.x0) * 1000;
  taoPointer({clientX: xOf(t0), clientY: 120, pointerType: 'mouse'});
  assert.equal(TAO.idx, 0, 'hovering first real dot selects quote 0');
  assert.equal(TAO.heldHover, false);
  assert.equal(els['tao-tip'].hidden, false);
  assert.ok(els['tao-readout'].innerHTML.includes('$280.15') && els['tao-readout'].innerHTML.includes('coingecko'),
    'exact readout on real quote hover: ' + els['tao-readout'].innerHTML);

  /* Interior gap at t0 + 150 must stay inert. */
  taoLeave(true);
  const restRo = els['tao-readout'].innerHTML;
  taoPointer({clientX: xOf(t0 + 150), clientY: 120, pointerType: 'mouse'});
  assert.equal(TAO.idx, -1, 'interior gap hover does not select a quote');
  assert.equal(TAO.heldHover, false, 'interior gap hover does not trigger held hover');
  assert.equal(els['tao-tip'].hidden, true, 'interior gap produces no tooltip');
  assert.equal(els['tao-over'].innerHTML, '', 'interior gap produces no crosshair');
  assert.equal(els['tao-readout'].innerHTML, restRo, 'interior gap leaves readout unchanged');

  /* Hovering the dashed held extension at t0 + 420 inside main chart inspects the held state. */
  taoPointer({clientX: xOf(t0 + 420), clientY: 120, pointerType: 'mouse'});
  assert.equal(TAO.idx, -1, 'held hover does not invent a recorded quote index');
  assert.equal(TAO.heldHover, true, 'held hover active');
  assert.equal(els['tao-tip'].hidden, false, 'held hover shows tooltip');
  assert.ok(els['tao-tip'].innerHTML.includes('$282.4') && els['tao-tip'].innerHTML.includes('current quote held; not a new quote') &&
    els['tao-tip'].innerHTML.includes('coingecko'), 'held tooltip explains held quote & source: ' + els['tao-tip'].innerHTML);
  assert.ok(els['tao-readout'].innerHTML.includes('$282.4') && els['tao-readout'].innerHTML.includes('current quote held; not a new quote'),
    'held readout shows exact price and held label: ' + els['tao-readout'].innerHTML);
  assert.equal(els['tao-vover'].innerHTML, '', 'held hover does not highlight lower quote-time strip');

  /* Hovering the lower quote-time strip under the held extension must stay inert. */
  taoPointer({clientX: xOf(t0 + 420), clientY: 275, pointerType: 'mouse'});
  assert.equal(TAO.idx, -1);
  assert.equal(TAO.heldHover, false, 'quote-time strip has no mark under held extension');
  assert.equal(els['tao-tip'].hidden, true);

  /* Keyboard stepping visits ONLY the 2 real recorded quotes. */
  const press = k => taoKey({key: k, preventDefault(){}});
  taoFocusIn();
  assert.equal(TAO.idx, 1, 'focus starts on latest real quote');
  press('Home'); assert.equal(TAO.idx, 0);
  press('ArrowRight'); assert.equal(TAO.idx, 1);
  press('ArrowRight'); assert.equal(TAO.idx, 1, 'keyboard never steps onto a phantom held quote');
  taoLeave(true);

  /* If polling stops for >60s after lastCheckedAt, honest trailing gap appears and stays inert on hover. */
  TAO.now = t0 + 600;
  taoRender();
  assert.equal(TAO.view.gaps.length, 2, 'honest trailing gap added after lastCheckedAt + 60s');
  assert.deepEqual(TAO.view.gaps[1], [t0 + 480, t0 + 600]);
  taoPointer({clientX: xOf(t0 + 560), clientY: 120, pointerType: 'mouse'});
  assert.equal(TAO.idx, -1);
  assert.equal(TAO.heldHover, false, 'unchecked trailing gap past held marker stays inert');
  assert.equal(els['tao-tip'].hidden, true);

  /* 5. One real TAO/USD price change appends exactly ONE quote, updates badge, flashes, clears held/unchanged. */
  clearFlash();
  TAO.now = t0 + 610;
  const q2 = {t: t0 + 610, close: 285.75, source: 'coingecko'};
  taoLivePayload = {
    asset: 'TAO/USD',
    points: [q0, q1, q2],
    current: q2,
    intervalSeconds: 5,
    coingeckoLatency: 81,
    coingeckoChecked: t0 + 610,
    lastCheckedAt: t0 + 610,
    lastChangedAt: t0 + 610
  };
  await taoLoadLive();
  assert.equal(TAO.live.length, 3, 'one real change appends exactly one quote');
  assert.equal(TAO.view.rows.length, 3);
  assert.equal(count('tao-chart', 'mk-quote'), 3, '3 real quote dots');
  assert.equal(count('tao-vol', 'mk-time-mark'), 3, '3 lower strip ticks');
  assert.equal(TAO.view.held, null, 'fresh real change has no held extension yet');
  assert.equal(count('tao-chart', 'mk-live-held'), 0);
  assert.equal(els['tao-held-tag'].hidden, true);
  assert.equal(els['tao-live-badge'].textContent, '$285.75');
  assert.ok(els['tao-live-badge'].classList.contains('mk-flash-up'), 'badge flashes up on real price rise');
  assert.ok(!taoBarSpan('mk-live-changed').includes('unchanged since'), 'unchanged label clears on real change');
  const liveCsv2 = taoCsv(TAO.raw).trim().split('\r\n').filter(l => l.includes(',tao-live-tail,'));
  assert.equal(liveCsv2.length, 3, 'CSV now exports exactly 3 real TAO live quotes');

  /* 6. 1H stays on the live observation window; wider ranges (24H/7D/30D/ALL) select real archive timeframes
        instead of silently reusing the live tail. */
  const now2 = t0 + 36 * 3600;
  TAO.now = now2;
  TAO.live = [];
  TAO.lastLiveTs = 0;
  TAO.liveLoaded = false;
  const multi = [
    {t: now2 - 36 * 3600, close: 260.0, source: 'coingecko'},
    {t: now2 - 10 * 3600, close: 270.0, source: 'coingecko'},
    {t: now2 - 1200, close: 280.0, source: 'coingecko'},
    {t: now2 - 300, close: 284.5, source: 'coingecko'},
  ];
  taoLivePayload = {
    asset: 'TAO/USD',
    points: multi,
    current: {t: now2, close: 284.5, source: 'coingecko'},
    intervalSeconds: 5,
    coingeckoLatency: 79,
    coingeckoChecked: now2,
    lastCheckedAt: now2,
    lastChangedAt: now2 - 300
  };
  await taoLoadLive();

  await taoSelect('1h');
  assert.equal(TAO.view.effectiveLive, true, '1H keeps Live Quotes observation window');
  assert.equal(TAO.view.rows.length, 2, '1H filters to 2 quotes inside last hour');
  assert.equal(count('tao-chart', 'mk-quote'), 2);
  assert.equal(count('tao-vol', 'mk-time-mark'), 2);
  assert.equal(count('tao-chart', 'mk-live-held'), 1, '1H still shows held extension to current heartbeat');
  assert.ok(els['tao-info'].textContent.includes('2 of 4 retained TAO live quotes in 1H range'), els['tao-info'].textContent);
  assert.equal(taoCsv(TAO.view).trim().split('\r\n').filter(l => l.includes(',tao-live-tail,')).length, 2, '1H CSV exports only 2 filtered real quotes');

  await taoSelect('24h');
  assert.equal(TAO.view.effectiveLive, false, '24H switches to stored archive instead of live tail');
  assert.equal(TAO.view.source, 'archive');
  assert.equal(TAO.view.tf, '30m');
  assert.equal(count('tao-chart', 'mk-quote'), 0, '24H renders archive intervals, not live dots');
  assert.equal(count('tao-chart', 'mk-live-held'), 0, '24H hides live held extension');
  assert.equal(els['tao-held-tag'].hidden, true);
  assert.equal(els['tao-live-bar'].hidden, true);
  assert.equal(els['tao-live-badge'].hidden, true);

  await taoSelect('7d');
  assert.equal(TAO.view.effectiveLive, false);
  assert.equal(TAO.view.source, 'archive');
  assert.equal(TAO.view.tf, '4h');

  await taoSelect('30d');
  assert.equal(TAO.view.effectiveLive, false);
  assert.equal(TAO.view.source, 'archive');
  assert.equal(TAO.view.tf, '4h');

  await taoSelect('ALL');
  assert.equal(TAO.view.effectiveLive, false);
  assert.equal(TAO.view.source, 'archive');
  assert.equal(TAO.view.tf, '4d');
  assert.equal(count('tao-chart', 'mk-live-held'), 0);

  /* Clicking Live Quotes returns to the 1H short observation window with held extension intact. */
  taoSelectView('live');
  assert.equal(TAO_RANGE, '1h');
  assert.equal(TAO.view.effectiveLive, true);
  assert.equal(count('tao-chart', 'mk-live-held'), 1);

  /* Switching out of Live Quotes hides the held tag and live bar. */
  taoSelectView('close');
  assert.equal(els['tao-held-tag'].hidden, true);
  assert.equal(els['tao-live-bar'].hidden, true);
  assert.equal(els['tao-live-badge'].hidden, true);

  /* 7. Single isolated quote + held extension + prefers-reduced-motion + in-place live bar update. */
  TAO_MODE = 'live';
  TAO_RANGE = '1h';
  TAO.live = [{t: now2 - 120, close: 290.25, source: 'coingecko'}];
  TAO.current = {t: now2, close: 290.25, source: 'coingecko'};
  TAO.lastCheckedTs = now2;
  TAO.lastChangedTs = now2 - 120;
  reducedMotion = true;
  taoRender();
  assert.equal(TAO.view.rows.length, 1, 'single quote stays 1 real row');
  assert.equal(count('tao-chart', 'mk-quote'), 1, 'single real quote dot');
  assert.equal(count('tao-vol', 'mk-time-mark'), 1, 'single quote-time strip tick');
  assert.equal(count('tao-chart', 'mk-live-held'), 1, 'single quote still renders dashed held extension');
  assert.equal(count('tao-chart', 'mk-live-held-ring'), 1, 'reduced motion keeps visible current-value marker ring');
  assert.equal(count('tao-chart', 'mk-live-held-core'), 1, 'reduced motion keeps visible current-value marker core');
  assert.equal(count('tao-chart', 'mk-live-held-pulse'), 0, 'reduced motion omits pulsing halo');
  assert.equal(els['tao-held-tag'].textContent, 'current quote held; not a new quote');
  assert.equal(taoCsv(TAO.raw).trim().split('\r\n').filter(l => l.includes(',tao-live-tail,')).length, 1, 'single quote CSV has 1 live row');
  reducedMotion = false;

  /* In-place #tao-live-bar updates keep status lines distinct without rewriting innerHTML. */
  const pillNode = {className: ''}, cadNode = {textContent: ''}, chkNode = {textContent: ''}, chgNode = {textContent: ''}, heldNode = {textContent: '', hidden: false};
  els['tao-live-bar'].querySelector = sel => ({'.mk-watch-pill': pillNode, '.mk-watch-cad': cadNode, '.mk-live-checked': chkNode, '.mk-live-changed': chgNode, '.mk-live-held-note': heldNode}[sel] || null);
  const barWritesBefore = taoBarHtmlWrites;
  TAO.lastCheckedTs = now2 + 5;
  TAO.now = now2 + 5;
  taoRender();
  assert.equal(taoBarHtmlWrites, barWritesBefore, 'in-place update must not rewrite #tao-live-bar innerHTML');
  assert.ok(chkNode.textContent.includes(mkIso(now2 + 5)), 'in-place Last checked updated');
  assert.ok(chgNode.textContent.includes('unchanged since ' + mkIso(now2 - 120)), 'in-place Last price change preserved');
  assert.equal(heldNode.textContent, 'current quote held; not a new quote');
  assert.equal(heldNode.hidden, false);

  /* Verify zero direct CoinGecko URLs were ever fetched by the frontend. */
  assert.ok(fetchLog.every(u => u.startsWith('/api/tao-')), 'no extra CoinGecko calls: ' + fetchLog.join(', '));
  console.log('__node_done__');
})().catch(e => { console.error(e); process.exitCode = 1; });
`)
}
