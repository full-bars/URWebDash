package main

import (
	"os/exec"
	"strings"
	"testing"
)

// The Visual style selector offers the four renderers, and each one keeps the
// shared design tokens, a per-datum source readout and non-interactive gaps.
func TestMarketsStylesMarkup(t *testing.T) {
	for _, want := range []string{
		`id="ms-styles" role="group" aria-labelledby="ms-style-label"`,
		`<span class="ms-lab" id="ms-style-label">Visual style</span>`,
		`onclick="msSelectStyle('terminal')">Terminal</button>`,
		`onclick="msSelectStyle('heatmap')">Heatmap</button>`,
		`onclick="msSelectStyle('pulse')">Pulse</button>`,
		`onclick="msSelectStyle('compare')">Compare</button>`,
		`id="ms-ranges" role="group" aria-label="Range for both series"`,
		"--ms-up:#22c55e;--ms-down:#ef4444;--ms-vol:#3b82f6",
		".ms-status[hidden]{display:none}",
		"if(typeof msRender==='function') msRender();",
	} {
		if !strings.Contains(indexHTML, want) {
			t.Errorf("index.html missing %q", want)
		}
	}
	// The style card sits above the existing price grid, which stays in place.
	card := strings.Index(indexHTML, `id="ms-card"`)
	grid := strings.Index(indexHTML, `<div class="mk-main-grid" id="mk-main-grid">`)
	if card < 0 || grid < 0 || card > grid {
		t.Errorf("style card at %d, price grid at %d", card, grid)
	}
	js := sliceBetween(t, indexHTML, "/* ---- markets styles ---- */", "/* ---- end markets styles ---- */")
	for _, gone := range []string{"setInterval(", "Math.random", "alphaTao"} {
		if strings.Contains(js, gone) {
			t.Errorf("styles block contains %q", gone)
		}
	}
}

func TestMarketsStylesRender(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	code := priceSourcesJS(t) +
		sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */") +
		sliceBetween(t, indexHTML, "/* ---- tao markets ---- */", "/* ---- end tao markets ---- */") +
		sliceBetween(t, indexHTML, "/* ---- markets styles ---- */", "/* ---- end markets styles ---- */")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")
	runNode(t, node, escFn+`
const TZ='UTC';
const store = {};
const localStorage = {getItem(k){ return store[k] ?? null; }, setItem(k, v){ store[k] = String(v); }};
const mkEl = id => ({id, textContent: '', innerHTML: '', className: '', hidden: false, disabled: false, style: {}, clientWidth: 1000,
  attrs: {}, dataset: {}, setAttribute(k, v){ this.attrs[k] = v; }, removeAttribute(k){ delete this.attrs[k]; },
  getBoundingClientRect(){ return {left: 0, top: 0, width: 1000, height: 400}; },
  classList: {set: new Set(), contains(c){ return this.set.has(c); }, toggle(c, on){ on ? this.set.add(c) : this.set.delete(c); }}});
const els = {};
const btn = (attr, val) => { const b = mkEl(val); b.dataset[attr] = val; return b; };
const styleBtns = ['terminal', 'heatmap', 'pulse', 'compare'].map(s => btn('style', s));
const rangeBtns = ['1h', '24h', '7d', '30d', '90d', 'ALL'].map(r => btn('r', r));
const document = {hidden: false, activeElement: null, getElementById(id){ return els[id] || (els[id] = mkEl(id)); },
  querySelectorAll(sel){ return sel === '#ms-styles button' ? styleBtns : sel === '#ms-ranges button' ? rangeBtns : []; }};
globalThis.fetch = () => Promise.resolve({ok: true, json: () => Promise.resolve({})});
let D = {price: {}};
`+csvField+code+`
const assert = (ok, msg) => { if (!ok) throw Error(msg); };
const now = 1795867200; /* 2026-11-28 12:00 UTC */
MK.now = now; TAO.now = now;
/* Compare only asks for the TAO archive while Markets is on screen */
document.getElementById('section-markets').classList.set.add('active');
/* 24 hourly SN25 candles with 13:00 and 14:00 hours before now missing */
const candles = [];
for (let t = now - 24 * 3600; t < now; t += 3600) {
  if (t === now - 5 * 3600 || t === now - 4 * 3600) continue;
  const up = (t / 3600) % 2 === 0;
  candles.push({t, timeframe: '1h', source: 'bittensor.ai', open: 1, high: 1.2, low: 0.9, close: up ? 1.1 : 0.95, volume: 100});
}
MK.arch['1h'] = {timeframe: '1h', stepSeconds: 3600, candles};
/* change-only live quotes with one 300 s break */
MK.live = [
  {t: now - 400, close: 1.01, source: 'bittensor-rpc (OnFinality)', endpoint: 'OnFinality', block: 1},
  {t: now - 388, close: 1.02, source: 'bittensor-rpc (OnFinality)', endpoint: 'OnFinality', block: 2},
  {t: now - 60, close: 1.00, source: 'bittensor-rpc (OnFinality)', endpoint: 'OnFinality', block: 3},
  {t: now - 48, close: 1.03, source: 'bittensor-rpc (OnFinality)', endpoint: 'OnFinality', block: 4},
];
MK.liveLoaded = true; MK.lastCheckedTs = now - 2; MK.lastChangedTs = now - 48;
const tao = [];
for (let t = now - 24 * 3600; t < now; t += 1800) tao.push({t, timeframe: '30m', source: 'coingecko', open: 400, high: 410, low: 395, close: 405});
TAO.arch['30m'] = {timeframe: '30m', stepSeconds: 1800, candles: tao};
MK.raw = mkView('24h', now); TAO.raw = taoView('24h', now);

const svg = () => els['ms-svg'].innerHTML;
const hitAtGap = () => {
  const m = svg().match(/<g class="ms-gap" pointer-events="none"><rect x="([\d.]+)" y="([\d.]+)" width="([\d.]+)" height="([\d.]+)"/);
  assert(m, 'no gap band drawn in ' + MS_STYLE);
  return msHitAt(+m[1] + +m[3] / 2, +m[2] + +m[4] / 2);
};
const readout = i => { MS.idx = i; MS.hover = true; msCursor(); return els['ms-readout'].innerHTML; };

/* Terminal: real candles, volume, a non-interactive gap, and an exact OHLC + source readout */
msSelectStyle('terminal');
assert(els['ms-card'].attrs['data-style'] === 'terminal', 'card style attr');
assert(styleBtns[0].attrs['aria-pressed'] === 'true' && styleBtns[1].attrs['aria-pressed'] === 'false', 'pressed state');
assert(store['urwebdash.markets.style'] === 'terminal', 'style saved');
assert(MS.hits.length === candles.length, 'one hit per stored candle: ' + MS.hits.length);
assert((svg().match(/class="ms-body /g) || []).length === candles.length, 'one body per candle');
assert(svg().includes('class="ms-vol"') && svg().includes('class="ms-prof"'), 'volume lane and profile');
assert(svg().includes('Source: bittensor.ai 22'), 'panel source label');
assert(hitAtGap() === -1, 'terminal gap must not be a hit');
let ro = readout(MS.hits.length - 1);
assert(ro.includes('Open') && ro.includes('$1.2') && ro.includes('$0.95') && ro.includes('Source') && ro.includes('bittensor.ai') && ro.includes('hourly stored interval'), 'terminal readout: ' + ro);
assert(els['ms-src'].textContent.includes('/api/price-archive'), 'source line: ' + els['ms-src'].textContent);
assert(els['ms-status'].hidden === true, 'status chips only in pulse');

/* Heatmap: one cell per slot, real open-to-close moves, hatched gap cells with no hit */
msSelectStyle('heatmap');
assert(MS.hits.length === candles.length, 'heatmap hits: ' + MS.hits.length);
assert((svg().match(/class="ms-cell ms-up"/g) || []).length + (svg().match(/class="ms-cell ms-down"/g) || []).length === candles.length, 'every cell coloured by its move');
assert((svg().match(/<g class="ms-gap"/g) || []).length === 2, 'two gap cells');
assert(hitAtGap() === -1, 'heatmap gap must not be a hit');
ro = readout(0);
assert(ro.includes('Open to close') && /Rose|Fell/.test(ro) && ro.includes('bittensor.ai'), 'heatmap readout: ' + ro);

/* Pulse: held steps, no diagonal between quotes, a hatched break, and both status times */
msSelectStyle('pulse');
assert(MS.hits.length === 4, 'pulse hits: ' + MS.hits.length);
assert(!/class="ms-hold"[^>]*d="M[\d.]+ [\d.]+ L/.test(svg()), 'held segments are flat, never interpolated');
assert((svg().match(/class="ms-hold"/g) || []).length === 2, 'two held segments, none across the break');
assert(svg().includes('class="ms-head-ring'), 'head marker');
assert(hitAtGap() === -1, 'pulse break must not be a hit');
assert(els['ms-status'].hidden === false && els['ms-status'].innerHTML.includes('Last checked') && els['ms-status'].innerHTML.includes('Last price change'), 'status chips');
const hb = msPulseHeartbeat(MS.views.sn);
assert(hb.includes('class="ms-held"'), 'held extension to the last check: ' + hb);
MK.lastCheckedTs = now - 48; assert(msPulseHeartbeat(MS.views.sn) === '', 'no extension without a later check');
MK.lastCheckedTs = now - 2;
ro = readout(3);
assert(ro.includes('Quote (USD)') && ro.includes('$1.03') && ro.includes('OnFinality') && ro.includes('live quote'), 'pulse readout: ' + ro);

/* Compare: two panels, own sources and kinds, shared axis, linked readout, never alpha in TAO */
msSelectStyle('compare');
assert(MS.hits.some(h => h.panel === 'sn') && MS.hits.some(h => h.panel === 'tao'), 'both panels interactive');
assert(svg().includes('SN25 \u200e\u05D0 / USD · 24H') && svg().includes('TAO / USD · 24H'), 'panel names with range');
assert(svg().includes('/api/price-archive') && svg().includes('/api/tao-archive') && svg().includes('Source: coingecko 48'), 'each panel names its source');
assert(rangeBtns[4].disabled === false && rangeBtns[3].disabled === false, '90D enabled in Compare now that TAO has a 90D series');
assert(hitAtGap() === -1, 'compare gap must not be a hit');
const ti = MS.hits.findIndex(h => h.panel === 'tao' && h.v.rows[h.row].t === now - 3600);
ro = readout(ti);
assert(ro.includes('TAO / USD') && ro.includes('$405') && ro.includes('coingecko') && ro.includes('Same time, other panel') && ro.includes('SN25 \u200e\u05D0 / USD'), 'linked readout: ' + ro);
assert(!ro.includes('TAO per alpha'), 'no alpha conversion');
const sx = MS.hits.filter(h => h.panel === 'sn').map(h => h.cx), tx = MS.hits.filter(h => h.panel === 'tao').map(h => h.cx);
assert(Math.max(...sx) <= MS.plot.R && Math.max(...tx) <= MS.plot.R && Math.abs(MS.plot.X(now - 3600) - MS.hits[ti].x) < 0.01, 'shared time axis');

/* keyboard walks one panel, and the up arrow moves to the other panel */
MS.idx = ti; msKey({key: 'ArrowLeft', preventDefault(){}});
assert(MS.hits[MS.idx].panel === 'tao' && MS.hits[MS.idx].v.rows[MS.hits[MS.idx].row].t === now - 5400, 'left arrow in panel');
msKey({key: 'ArrowUp', preventDefault(){}});
assert(MS.hits[MS.idx].panel === 'sn', 'up arrow to the other panel');

/* regression: the TAO card on its own 1H range (a saved Live Quotes view) must
   not shrink Compare to the one or two 30m candles of that hour */
TAO_RANGE = '1h'; TAO.raw = taoView('1h', now);
assert(TAO.raw.history.length <= 2, 'fixture: TAO card holds at most two 30m candles in 1H: ' + TAO.raw.history.length);
MS.key = ''; msRender();
assert(MS.hits.filter(h => h.panel === 'tao').length === 48, 'compare TAO panel follows the shared 24H range: ' + MS.hits.filter(h => h.panel === 'tao').length);
assert(svg().includes('TAO / USD · 24H') && !svg().includes('TAO / USD · 1H'), 'TAO panel names the shared range');
/* a shared range whose TAO timeframe is not loaded asks /api/tao-archive for it once, and shows no other range's rows */
const asked = [];
globalThis.fetch = url => { asked.push(url); return Promise.resolve({ok: true, json: () => Promise.resolve({})}); };
MK_RANGE = '7d'; MK.raw = mkView('7d', now); MS.key = ''; msRender(); msRender();
assert(asked.filter(u => u === '/api/tao-archive?timeframe=4h').length === 1, 'one 4h archive request: ' + JSON.stringify(asked));
assert(MS.hits.every(h => h.panel !== 'tao') && svg().includes('TAO / USD · 7D'), 'no 30m rows reused for 7D');

/* F4: Compare source line is honest when TAO has zero rows vs populated rows */
assert(els['ms-src'].textContent.includes('TAO: no stored rows for this range (from /api/tao-archive)'), 'empty TAO archive source line: ' + els['ms-src'].textContent);
assert(!els['ms-src'].textContent.includes('TAO: stored 4-hour intervals'), 'must not claim stored TAO intervals when empty: ' + els['ms-src'].textContent);
const liveEmptySrc = msSourceLine({sn: MS.views.sn, tao: {effectiveLive: true, noHist: true, tf: '30m', rows: []}});
assert(liveEmptySrc.includes('TAO: no live quotes for this range (from /api/tao-live)'), 'empty live TAO source line: ' + liveEmptySrc);
const livePopSrc = msSourceLine({sn: MS.views.sn, tao: {effectiveLive: true, noHist: true, tf: '30m', rows: [{t: now, close: 400}]}});
assert(livePopSrc.includes('TAO: /api/tao-live (current quote only; no stored TAO history)'), 'live TAO source line: ' + livePopSrc);
MK_RANGE = '24h'; MK.raw = mkView('24h', now); MS.key = ''; msRender();
assert(els['ms-src'].textContent.includes('TAO: stored 30-minute intervals from /api/tao-archive'), 'populated TAO archive source line: ' + els['ms-src'].textContent);

/* F6b: Compare vertical grid lines stay strictly inside each panel and never cross the inter-panel dead space */
const vgrids = [...svg().matchAll(/<line class="ms-vgrid" x1="([\d.]+)" x2="([\d.]+)" y1="([\d.]+)" y2="([\d.]+)"\/>/g)]
  .map(m => ({x: +m[1], y1: +m[3], y2: +m[4]}));
assert(vgrids.length >= 4, 'compare draws vertical gridlines in both panels: ' + vgrids.length);
const [p1Top, p1Bot] = MS.plot.panels.sn, [p2Top, p2Bot] = MS.plot.panels.tao;
assert(vgrids.some(g => g.y1 === p1Top && g.y2 === p1Bot), 'panel 1 vgrids present');
assert(vgrids.some(g => g.y1 === p2Top && g.y2 === p2Bot), 'panel 2 vgrids present');
for (const g of vgrids) {
  const inP1 = g.y1 >= p1Top && g.y2 <= p1Bot;
  const inP2 = g.y1 >= p2Top && g.y2 <= p2Bot;
  assert(inP1 || inP2, 'vgrid crosses inter-panel dead space: ' + JSON.stringify(g) + ' vs p1=' + p1Top + '..' + p1Bot + ' p2=' + p2Top + '..' + p2Bot);
}

/* F6a: msGap omits or shortens labels that would overhang narrow bands while keeping gaps non-interactive */
assert(!msGap(10, 40, 28, 120, 'no stored interval').includes('ms-gap-label'), 'very narrow gap band has no text label');
assert(msGap(10, 40, 70, 120, 'no stored interval').includes('>gap<'), 'medium gap band uses short gap label instead of overhanging');
assert(!msGap(10, 40, 70, 120, 'no stored interval').includes('no stored interval'), 'medium gap band does not draw overhanging long label');
assert(msGap(10, 40, 180, 120, 'no stored interval').includes('>no stored interval<'), 'wide gap band draws full label');
assert(msGap(10, 40, 70, 120, 'no stored interval').includes('pointer-events="none"'), 'gap band stays non-interactive');

/* F3: panel labels stay single-line at 1440px and wrap cleanly at 449px without clipping or removing source text */
els['ms-stage'].clientWidth = 1440;
for (const st of ['terminal', 'heatmap', 'pulse', 'compare']) {
  msSelectStyle(st);
  assert(!svg().includes('ms-pl-wrap'), st + ' stays single-line at 1440px');
  assert(svg().includes('class="ms-pl-src"'), st + ' keeps source tspan at 1440px');
}
els['ms-stage'].clientWidth = 449;
for (const st of ['terminal', 'heatmap', 'pulse', 'compare']) {
  msSelectStyle(st);
  assert(svg().includes('class="ms-pl ms-pl-wrap"'), st + ' wraps panel label at 449px');
  assert(svg().includes('<tspan class="ms-pl-src" x="8" dy="14.5">'), st + ' wraps source tspan onto second line at 449px');
  assert(els['ms-src'].textContent.includes('/api/'), st + ' keeps full source line below chart at 449px');
  const wrappedSrcs = [...svg().matchAll(/<tspan class="ms-pl-src" x="8" dy="14\.5">([^<]+)<\/tspan>/g)].map(m => m[1]);
  assert(wrappedSrcs.length >= 1, st + ' has wrapped source text at 449px');
  for (const s of wrappedSrcs) {
    assert(s.length * 7.2 <= 449 - 16 + 0.01, st + ' wrapped source fits within 449px viewBox: ' + s);
  }
}
/* ultra-long source truncates with ellipsis rather than overflowing a narrow stage */
const longLbl = msPanelLabel(8, 18, 'SN25 \u200e\u05D0 / USD', 'stored 4-hour intervals (4h) · stale window', 'Source: bittensor-rpc (OnFinality) 120 · geckoterminal 45 · coingecko 12 via /api/price-archive', 433);
assert(longLbl.includes('ms-pl-wrap') && longLbl.includes('…'), 'overlong label wraps and trims cleanly: ' + longLbl);
els['ms-stage'].clientWidth = 1000;
msSelectStyle('compare');

/* unknown styles are ignored */
msSelectStyle('candles3d');
assert(MS_STYLE === 'compare', 'unknown style ignored');
console.log('ok');
`)
}
