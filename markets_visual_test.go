package main

import (
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The Markets visual pass: the Close view is a connected line that breaks at
// every missing or carried interval, the live view animates only real new
// quotes, Move Tape tiles carry their volume, live swaps sit beside the price
// chart, and Sources draws its state marks in CSS instead of font glyphs.
func TestMarketsVisualPassStyles(t *testing.T) {
	for _, gone := range []string{".mk-col{", "mk-col-grad", "SRC_STATE_GLYPH", "Each bar cap marks"} {
		if strings.Contains(indexHTML, gone) {
			t.Errorf("index.html still contains %q", gone)
		}
	}
	for _, want := range []string{
		".mk-close-line{fill:none;stroke:var(--accent);stroke-width:3.5",
		".mk-close-area{fill:url(#mk-area-grad)",
		".mk-live-extend{",
		".mk-live-head-pulse,.mk-live-head-burst,.mk-live-trail,.mk-live-extend,.mk-watch-dot,",
		"#mk-price-card .mk-yl span,#tao-price-card .mk-yl span{left:10px;font:600 13.5px/1 var(--mono);color:var(--head)}",
		".mk-tile .mk-move{font:800 23px/1.15 var(--mono)",
		".src-ep-host{display:block;font-size:12.5px;color:var(--muted);white-space:nowrap;overflow:hidden;text-overflow:ellipsis}",
		"#la-card{container-type:inline-size;",
		"@container (max-width:720px)",
	} {
		if !strings.Contains(indexHTML, want) {
			t.Errorf("index.html missing %q", want)
		}
	}
	// The price pane must stay short enough that volume and live swaps are near the top.
	m := regexp.MustCompile(`#mk-price-card \.mk-pane,#tao-price-card \.mk-pane\{height:clamp\((\d+)px,min\(\d+vw,\d+vh\),(\d+)px\)`).FindStringSubmatch(indexHTML)
	if m == nil {
		t.Fatal("price pane height rule not found")
	}
	if hi, _ := strconv.Atoi(m[2]); hi > 280 {
		t.Errorf("price pane max height %dpx, want <= 280px", hi)
	}
	// Live swaps come right after the SN25 chart, inside the shared grid, before TAO.
	grid := strings.Index(indexHTML, `<div class="mk-main-grid" id="mk-main-grid">`)
	price := strings.Index(indexHTML, `id="mk-price-card"`)
	la := strings.Index(indexHTML, `id="la-card"`)
	tao := strings.Index(indexHTML, `id="tao-price-card" data-view="close"`)
	if grid < 0 || !(grid < price && price < la && la < tao) {
		t.Errorf("layout order grid=%d price=%d la=%d tao=%d", grid, price, la, tao)
	}
	laCard := indexHTML[la:tao]
	if strings.Index(laCard, `id="la-tx-wrap"`) > strings.Index(laCard, `id="la-windows"`) {
		t.Error("recent swaps must come before the rolling windows")
	}
}

func TestMarketsVisualPassRender(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	marketsJS := sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */")
	tradeMixJS := sliceBetween(t, indexHTML, "/* ---- trade mix ---- */", "/* ---- end trade mix ---- */")
	liveActJS := sliceBetween(t, indexHTML, "/* ---- live activity ---- */", "/* ---- end live activity ---- */")
	sourcesJS := sliceBetween(t, indexHTML, "/* ---- sources status ---- */", "/* ---- end sources status ---- */")

	runNodeAsync(t, node, escFn+`
const assert = require('node:assert/strict');
const TZ = 'UTC';
const els = {};
const mkEl = id => ({id, textContent: '', innerHTML: '', hidden: false, disabled: false, style: {}, attrs: {}, dataset: {},
  offsetWidth: 100, setAttribute(k, v){ this.attrs[k] = v; }, querySelector(){ return null; },
  getBoundingClientRect(){ return {left: 0, width: 1000}; },
  classList: {set: new Set(), add(...c){ c.forEach(x => this.set.add(x)); }, remove(...c){ c.forEach(x => this.set.delete(x)); },
    contains(c){ return this.set.has(c); }, toggle(c, on){ on ? this.set.add(c) : this.set.delete(c); }}});
const document = {activeElement: null, hidden: false, getElementById(id){ return els[id] || (els[id] = mkEl(id)); }, querySelectorAll(){ return []; }};
const localStorage = {getItem(){ return null; }, setItem(){}};
let reducedMotion = false;
const window = {matchMedia(q){ return {matches: q.includes('prefers-reduced-motion') && reducedMotion}; }};
let D = {price: {}};
let routes = {};
const fetch = async url => { const r = routes[url]; if (r === undefined) throw new Error('unexpected fetch ' + url);
  return {ok: true, status: 200, json: async () => JSON.parse(JSON.stringify(r))}; };
`+csvField+priceSourcesJS(t)+marketsJS+tradeMixJS+liveActJS+sourcesJS+`
const html = id => els[id].innerHTML;
const count = (id, cls) => (html(id).match(new RegExp('class="' + cls + '"', 'g')) || []).length;
const paths = (id, cls) => [...html(id).matchAll(new RegExp('class="' + cls + '" d="([^"]+)"', 'g'))].map(m => m[1]);
const xs = d => [...d.matchAll(/[ML]([-0-9.]+) /g)].map(m => +m[1]);

(async () => {
  /* 1. Close view: 24 hourly slots, slot 5 missing and slot 15 carried, so three runs. */
  const H = 3600, start = Date.UTC(2030, 4, 14) / 1000;
  const candles = [];
  for (let i = 0; i < 24; i++) {
    if (i === 5) continue;
    candles.push({t: start + i * H, open: 1 + i / 100, high: 1.1 + i / 100, low: .9 + i / 100, close: 1 + i / 100 + (i % 2 ? -.004 : .004),
      volume: 10 + i, source: 'bittensor.ai', carried: i === 15});
  }
  MK.arch['1h'] = {timeframe: '1h', stepSeconds: H, candles};
  MK.now = start + 24 * H; MK_RANGE = '24h'; MK_MODE = 'close';
  mkRender();
  assert.equal(MK.view.rows.length, 22);
  assert.equal(count('mk-chart', 'mk-close'), 22, 'one dot per stored interval');
  assert.equal(count('mk-chart', 'mk-col'), 0, 'no columns');
  const runs = mkCloseRuns(MK.view);
  assert.deepEqual(runs.map(r => r.length), [5, 9, 8], 'line breaks at the missing and the carried slot');
  const lines = paths('mk-chart', 'mk-close-line');
  assert.equal(lines.length, 3, 'one line per run');
  assert.equal(count('mk-chart', 'mk-close-area'), 3, 'one restrained area per run');
  lines.forEach((d, i) => {
    const lo = mkMarkX(MK.view, runs[i][0]), hi = mkMarkX(MK.view, runs[i][runs[i].length - 1]);
    xs(d).forEach(x => assert.ok(x >= lo - .01 && x <= hi + .01, 'line ' + i + ' stays inside its run'));
  });
  const head = paths('mk-chart', 'mk-close-head')[0], last = MK.view.rows[MK.view.rows.length - 1];
  assert.equal(head, 'M' + mkRound(mkMarkX(MK.view, last)) + ' ' + mkRound(MK.scale.y(last.close)) + ' h0', 'head marker sits on the latest close');
  assert.ok(els['mk-legend'].innerHTML.includes('joins neighbours only'));
  assert.ok(els['mk-meaning'].textContent.includes('breaks wherever an interval is missing'));
  assert.equal(els['mk-lane'].hidden, false, 'volume lane shown');
  assert.equal(count('mk-vol', 'mk-bar'), 22, 'one volume bar per stored interval');

  /* Range view keeps its OHLC marks and draws no close line. */
  MK_MODE = 'range'; mkRender();
  assert.equal(count('mk-chart', 'mk-close-line'), 0);
  assert.equal(count('mk-chart', 'mk-wick'), 22);

  /* 2. Move Tape tiles show the reported volume as text next to the meter. */
  MK_MODE = 'tape'; mkRender();
  const tape = html('mk-tape');
  assert.ok(tape.includes('class="mk-tile mk-tile-up"') && tape.includes('class="mk-tile mk-tile-down"'), 'up and down tones');
  assert.ok(tape.includes('<span class="mk-tile-vol"><span>Vol</span><b>' + mkCompact(candles[candles.length - 1].volume) + '</b></span>'), 'volume text on tile');
  assert.ok(tape.includes('class="mk-tile mk-tile-gap"'), 'gap tile for the missing slot');

  /* 3. Live Quotes: a real new quote draws in (extension), the badge flashes, the pill shows state and age. */
  const t0 = Math.floor(Date.now() / 1000) - 20;
  MK.now = t0 + 20; MK_MODE = 'live'; MK_RANGE = '1h';
  document.getElementById('section-markets').classList.add('active');
  const q = (t, c) => ({t, close: c, source: 'bittensor-rpc (OnFinality)', endpoint: 'OnFinality', taoUsdSource: 'coingecko'});
  routes['/api/price-live?watch=1'] = {points: [q(t0, .72), q(t0 + 5, .725)], intervalSeconds: 5, pool: {active: 'OnFinality'}};
  await mkLoadLive();
  assert.equal(count('mk-chart', 'mk-live-extend'), 0, 'first load does not animate an old segment');
  assert.ok(html('mk-live-bar').includes('class="mk-watch-dot"') && html('mk-live-bar').includes('is-watched'));
  assert.match(html('mk-live-bar'), /Last checked: .* · \d+ s ago/, 'last checked shows its age');
  assert.match(html('mk-live-bar'), /Last price change: .* · \d+ s ago/, 'last price change shows its age');
  routes['/api/price-live?watch=1'].points.push(q(t0 + 10, .731));
  await mkLoadLive();
  const ext = html('mk-chart').match(/<path class="mk-live-extend" pathLength="1" d="M([-0-9.]+) ([-0-9.]+) L([-0-9.]+) ([-0-9.]+)"\/>/);
  assert.ok(ext, 'new real quote extends the line');
  const v = MK.view, a = v.rows[v.rows.length - 2], b = v.rows[v.rows.length - 1];
  assert.deepEqual(ext.slice(1).map(Number), [mkRound(mkMarkX(v, a)), mkRound(MK.scale.y(a.close)), mkRound(mkMarkX(v, b)), mkRound(MK.scale.y(b.close))],
    'the extension joins the two newest recorded quotes only');
  assert.ok(els['mk-live-badge'].classList.contains('mk-flash-up'), 'badge flashes on a real rise');
  assert.equal(els['mk-live-badge'].textContent, mkUsd(.731));

  reducedMotion = true;
  els['mk-live-badge'].classList.remove('mk-flash-up');
  routes['/api/price-live?watch=1'].points.push(q(t0 + 15, .729));
  await mkLoadLive();
  assert.equal(count('mk-chart', 'mk-live-extend'), 0, 'reduced motion: no extension');
  assert.ok(!els['mk-live-badge'].classList.contains('mk-flash-down'), 'reduced motion: no flash');
  assert.equal(els['mk-live-badge'].textContent, mkUsd(.729), 'reduced motion still updates the value');
  reducedMotion = false;

  /* 4. Live swaps: tone and cell classes, verified link keeps its full id in the title. */
  TF.data = {source: 'geckoterminal pool 0-25', latest: null, tradesSource: 'geckoterminal pool 0-25/trades', trades: [
    {t: t0, direction: 'buy', alphaAmount: 10, taoAmount: .04, volumeUsd: 7.2, trader: '5Abcdefghijk', txId: '9609053-0007',
     explorerUrl: 'https://taostats.io/extrinsic/9609053-0007', source: 'geckoterminal pool 0-25/trades'},
    {t: t0 + 1, direction: 'sell', alphaAmount: 5, taoAmount: .02, volumeUsd: 3.6, trader: '5Zyx', txId: '0xfeed', explorerUrl: '', source: 'geckoterminal pool 0-25/trades'}]};
  renderLiveActivity();
  const tx = html('la-tx-wrap');
  assert.ok(tx.includes('class="la-tx-row la-row-buy"') && tx.includes('class="la-tx-row la-row-sell"'));
  for (const c of ['la-c-time', 'la-c-dir', 'la-c-amt', 'la-c-usd', 'la-c-trader', 'la-c-tx']) assert.ok(tx.includes('class="' + c + '"'), c);
  assert.ok(tx.includes('title="9609053-0007" href="https://taostats.io/extrinsic/9609053-0007"'));
  assert.ok(tx.includes('verified explorer link unavailable'), 'unverified hash keeps its notice');

  /* 5. Sources: CSS state dots, no font glyphs, full host in a title. */
  SRC_PAGE.data = {asOf: t0, sources: [
    {family: 'bittensor-rpc', endpoint: 'OnFinality', host: 'bittensor-finney.api.onfinality.io', capability: 'live / archive', state: 'cooldown', latencyMs: 41},
    {family: 'rest', endpoint: 'CoinGecko', host: 'api.coingecko.com', capability: 'TAO/USD', state: 'never checked'}]};
  srcStatusRender();
  const src = html('src-list');
  assert.ok(src.includes('<span class="src-badge src-st-cooldown"><i class="src-dot" aria-hidden="true"></i>cooldown</span>'));
  assert.ok(!/[◐●○▲✕]/.test(src), 'no font-dependent state glyphs');
  assert.ok(src.includes('<span class="src-ep-host" title="bittensor-finney.api.onfinality.io">'));
  console.log('__node_done__');
})().catch(e => { console.error('FAIL', e); process.exitCode = 1; });
`)
}

// Verify fixes for the Live Quotes visual defects:
// 1. Adaptive time-axis ticks and DOM overlap culling prevent label collisions.
// 2. Latest-price badge sits in a reserved right Y-axis gutter without covering plotted data.
// 3. Early isolated quotes and contiguous quotes all render consistent ringed dots with zero unexplained vertical stems.
// 4. The topbar settings/header panel stays in document flow and never floats over charts at 1440x900.
func TestMarketsLiveQuotesVisualDefects(t *testing.T) {
	for _, gone := range []string{
		".mk-quote-stem{",
		".mk-live-badge{position:absolute;right:4px;",
		".topbar{position:sticky;",
	} {
		if strings.Contains(indexHTML, gone) {
			t.Errorf("index.html still contains %q", gone)
		}
	}
	for _, want := range []string{
		`#mk-price-card[data-view="live"] .mk-plot,#tao-price-card[data-view="live"] .mk-plot{--mk-yw:108px}`,
		`.mk-live-badge{position:absolute;left:calc(100% + 12px);right:auto;max-width:calc(var(--mk-yw) - 12px);`,
		`.mk-yl .mk-yl-covered{visibility:hidden}`,
		`.mk-xl span.mk-xl-start{transform:none}.mk-xl span.mk-xl-mid{transform:translateX(-50%)}.mk-xl span.mk-xl-end{transform:translateX(-100%)}`,
		`.mk-quote-halo{stroke:var(--head);stroke-width:12;opacity:.92}`,
		`.mk-quote{stroke:var(--accent);stroke-width:7.5;opacity:1}`,
		`.topbar{position:relative;display:flex;`,
	} {
		if !strings.Contains(indexHTML, want) {
			t.Errorf("index.html missing %q", want)
		}
	}

	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	marketsJS := sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */")
	tradeMixJS := sliceBetween(t, indexHTML, "/* ---- trade mix ---- */", "/* ---- end trade mix ---- */")
	taoJS := sliceBetween(t, indexHTML, "/* ---- tao markets ---- */", "/* ---- end tao markets ---- */")

	runNode(t, node, escFn+`
const assert = require('node:assert/strict');
const TZ = 'UTC';
let chartWrites = 0;
let xlWidth = 560;
const els = {};
const mkEl = id => {
  let _html = '';
  return {
    id, textContent: '', className: '', hidden: false, disabled: false, style: {},
    attrs: {}, dataset: {}, offsetWidth: 100, children: [],
    get clientWidth(){ return (id === 'mk-xl' || id === 'tao-xl' || id === 'mk-chart' || id === 'tao-chart') ? xlWidth : 0; },
    get innerHTML(){ return _html; },
    set innerHTML(v){ if (id === 'mk-chart') chartWrites++; _html = v; },
    setAttribute(k, v){ this.attrs[k] = v; },
    querySelector(){ return null; },
    getBoundingClientRect(){
      if (id === 'mk-xl' || id === 'tao-xl') return {left: 0, top: 0, width: xlWidth, height: 24, bottom: 24};
      if (id === 'mk-chart' || id === 'tao-chart') return {left: 0, top: 10, width: xlWidth || 1000, height: 240, bottom: 250};
      if (id === 'mk-vol' || id === 'tao-vol') return {left: 0, top: 260, width: xlWidth || 1000, height: 34, bottom: 294};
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
};
const document = {
  activeElement: null, hidden: false,
  getElementById(id){ return els[id] || (els[id] = mkEl(id)); },
  querySelectorAll(){ return []; }
};
const localStorage = {getItem(){ return null; }, setItem(){}};
const window = {matchMedia(){ return {matches: false}; }, addEventListener(){}};
let D = {price: {}};
`+csvField+priceSourcesJS(t)+marketsJS+tradeMixJS+taoJS+`

const count = (id, cls) => (els[id].innerHTML.match(new RegExp('class="' + cls + '"', 'g')) || []).length;
const assertNoTickOverlap = (ax, minGap, label) => {
  assert.ok(ax.ticks.length >= 1, label + ': at least one tick');
  const seen = new Set();
  for (const tk of ax.ticks) {
    assert.ok(!seen.has(tk.text), label + ': duplicate tick label ' + tk.text);
    seen.add(tk.text);
  }
  for (let i = 0; i < ax.ticks.length - 1; i++) {
    const gap = ax.ticks[i + 1].left - ax.ticks[i].right;
    assert.ok(gap >= minGap, label + ': tick ' + i + ' (' + ax.ticks[i].text + ') overlaps tick ' + (i + 1) + ' (' + ax.ticks[i + 1].text + '), gap=' + gap);
  }
};

/* 1. Tick collision: adaptive density across widths, short spans (with seconds), multi-day spans, and tiny widths. */
const now = Date.UTC(2026, 10, 29, 7, 55, 0) / 1000;
const spanView = (spanSec) => ({
  mode: 'live', range: '24h', source: 'live', tf: '1h', step: 3600,
  x0: now - spanSec, x1: now, rows: [{t: now - spanSec, close: 0.74}, {t: now, close: 0.7494}], gaps: []
});

/* 84m span at wide 720px fits 5 clean ticks; at narrow 360px reduces density cleanly without overlap. */
const wide84m = mkTimeTicks(spanView(84 * 60), true, 720);
assert.equal(wide84m.ticks.length, 5, 'wide 84m fits 5 ticks');
assertNoTickOverlap(wide84m, 18, 'wide84m');

const narrow84m = mkTimeTicks(spanView(84 * 60), true, 360);
assert.ok(narrow84m.ticks.length < 5 && narrow84m.ticks.length >= 2, 'narrow 84m reduces density: ' + narrow84m.ticks.length);
assertNoTickOverlap(narrow84m, 18, 'narrow84m');

/* Short 120s span (includes seconds: 11:53:00 PM) at 540px split-grid width must reduce from 5 ticks to prevent overlap. */
const shortSec = mkTimeTicks(spanView(120), true, 540);
assert.ok(shortSec.ticks.length <= 4, 'short span with seconds adapts below 5 ticks: ' + shortSec.ticks.length);
assertNoTickOverlap(shortSec, 18, 'shortSec');

/* Multi-day 36h live span (includes date + time) at 560px 1440x900 width adapts down to avoid overlap. */
const multiDay = mkTimeTicks(spanView(36 * 3600), true, 560);
assert.ok(multiDay.ticks.length <= 3, 'multi-day live span adapts cleanly: ' + multiDay.ticks.length);
assertNoTickOverlap(multiDay, 18, 'multiDay');

/* Ultra-narrow width (130px) falls back to 1 centered tick rather than colliding. */
const tiny = mkTimeTicks(spanView(84 * 60), true, 130);
assert.equal(tiny.ticks.length, 1, 'ultra-narrow collapses to single tick');

/* Tiny 2-second span deduplicates identical formatted ticks. */
const twoSec = mkTimeTicks(spanView(2), true, 720);
assertNoTickOverlap(twoSec, 18, 'twoSec');

/* Post-render DOM overlap guard hides interior spans whose rendered boxes collide. */
const fakeKids = [
  {hidden: false, getBoundingClientRect(){ return {left: 0, right: 80, width: 80}; }},
  {hidden: false, getBoundingClientRect(){ return {left: 85, right: 165, width: 80}; }}, /* overlaps tick 0 (< 12px gap) */
  {hidden: false, getBoundingClientRect(){ return {left: 200, right: 280, width: 80}; }}, /* clear of tick 0 and tick 4 */
  {hidden: false, getBoundingClientRect(){ return {left: 330, right: 410, width: 80}; }}, /* overlaps tick 4 (< 12px gap) */
  {hidden: false, getBoundingClientRect(){ return {left: 415, right: 495, width: 80}; }},
];
mkCullAxisOverlap({children: fakeKids}, 12);
assert.deepEqual(fakeKids.map(k => k.hidden), [false, true, false, true, false], 'post-render guard hides colliding interior ticks only');

/* Hidden-tab render (width=0) followed by visible layout (width=340) updates #mk-xl without redrawing #mk-chart. */
const q = (t, c, b) => ({t, close: c, source: 'bittensor-rpc (OnFinality)', endpoint: 'OnFinality', block: b, taoUsdSource: 'coingecko'});
MK.now = now;
MK_MODE = 'live';
MK_RANGE = '1h';
MK.liveLoaded = true;
MK.live = [
  q(now - 2800, 0.7412, 1), /* early isolated quote before >60s gap */
  q(now - 2400, 0.7435, 2), /* early isolated quote before >60s gap */
  q(now - 1500, 0.7458, 3), /* early isolated quote before >60s gap */
  q(now - 20,   0.7485, 4), /* contiguous live tail */
  q(now - 10,   0.7490, 5),
  q(now - 5,    0.7492, 6),
  q(now,        0.7494, 7),
];
xlWidth = 0; /* simulate hidden tab before layout */
mkRender();
const ticksWhileHidden = (els['mk-xl'].innerHTML.match(/<span/g) || []).length;
assert.equal(ticksWhileHidden, 5);
const writesBeforeReveal = chartWrites;
xlWidth = 340; /* tab revealed at narrow width */
mkRender();
assert.equal(chartWrites, writesBeforeReveal, 'revealing tab recalculates axis ticks without redrawing #mk-chart');
const ticksAfterReveal = (els['mk-xl'].innerHTML.match(/<span/g) || []).length;
assert.ok(ticksAfterReveal <= 3, 'revealed narrow plot reduces visible ticks: ' + ticksAfterReveal);

/* 2. Latest-price badge placement and Y-axis tick clearance. */
xlWidth = 560;
MK.chartKey = '';
mkRender();
assert.equal(els['mk-live-badge'].hidden, false, 'live badge visible');
assert.equal(els['mk-live-badge'].textContent, '$0.7494', 'live badge displays exact formatted latest price');
const badgeTopVal = parseFloat(els['mk-live-badge'].style.top);
assert.ok(badgeTopVal >= 9 && badgeTopVal <= 91, 'live badge top clamped within [9%, 91%]: ' + badgeTopVal);
/* Any Y-axis tick within 12% vertically of the badge must be marked mk-yl-covered; far ticks remain uncovered. */
const ySpans = [...els['mk-yl'].innerHTML.matchAll(/<span([^>]*)style="top:([0-9.]+)%">([^<]+)<\/span>/g)];
assert.equal(ySpans.length, 4, 'all 4 Y-axis ticks present');
for (const [, attrs, topStr] of ySpans) {
  const diff = Math.abs(parseFloat(topStr) - badgeTopVal);
  const covered = attrs.includes('mk-yl-covered');
  assert.equal(covered, diff < 12, 'Y tick at ' + topStr + '% vs badge ' + badgeTopVal + '% covered=' + covered);
}

/* 3. Mark/stem consistency: every early isolated quote and contiguous quote renders a ringed dot, zero stems, 1:1 with lower strip. */
assert.equal(count('mk-chart', 'mk-quote-stem'), 0, 'no unexplained vertical stems in Live Quotes chart');
assert.equal(count('mk-chart', 'mk-quote'), MK.live.length, 'every quote (including early isolated ones) renders a mk-quote dot');
assert.equal(count('mk-chart', 'mk-quote-halo'), MK.live.length, 'every quote renders a contrasting mk-quote-halo');
assert.equal(count('mk-vol', 'mk-time-mark'), MK.live.length, 'lower strip matches quote marks 1:1');
/* Every quote dot uses non-zero renderable stroke segment h0.01 (never degenerate h0). */
const quotePaths = [...els['mk-chart'].innerHTML.matchAll(/class="mk-quote" d="([^"]+)"/g)].map(m => m[1]);
assert.equal(quotePaths.length, MK.live.length);
for (const d of quotePaths) {
  assert.ok(d.endsWith(' h0.01'), 'quote mark uses non-zero stroke segment: ' + d);
}
/* Head marker is painted after quote dots so it sits cleanly on top of the latest point. */
const lastQuoteIdx = els['mk-chart'].innerHTML.lastIndexOf('class="mk-quote"');
const headRingIdx = els['mk-chart'].innerHTML.indexOf('class="mk-live-head-ring"');
assert.ok(headRingIdx > lastQuoteIdx, 'live head marker paints above quote dots');
/* Only the contiguous 4-point tail connects with mk-live-path; the 3 early isolated quotes do NOT bridge gaps. */
assert.equal(count('mk-chart', 'mk-live-path'), 1, 'only contiguous segment draws connecting line');
assert.equal(MK.view.gaps.length, 3, 'gaps between early quotes stay intact');

/* Switching out of Live Quotes hides the live badge and unmasks all Y-axis ticks. */
MK.arch['1h'] = {timeframe: '1h', stepSeconds: 3600, candles: [
  {t: now - 7200, open: 0.74, high: 0.75, low: 0.73, close: 0.745, volume: 100, source: 'bittensor.ai'},
  {t: now - 3600, open: 0.745, high: 0.755, low: 0.74, close: 0.75, volume: 120, source: 'bittensor.ai'},
]};
MK_MODE = 'close';
mkRender();
assert.equal(els['mk-live-badge'].hidden, true, 'live badge hidden in Close view');
assert.ok(!els['mk-yl'].innerHTML.includes('mk-yl-covered'), 'no Y ticks masked when live badge is hidden');

/* TAO Live Quotes shares adaptive ticks, badge clearance, and zero stems. */
TAO.now = now;
TAO_MODE = 'live';
TAO_RANGE = '1h';
TAO.liveLoaded = true;
TAO.live = [
  {t: now - 2400, close: 310.5, source: 'coingecko'},
  {t: now - 15, close: 312.1, source: 'coingecko'},
  {t: now, close: 312.45, source: 'coingecko'},
];
xlWidth = 340;
taoRender();
assert.equal(count('tao-chart', 'mk-quote-stem'), 0, 'TAO live has zero vertical stems');
assert.equal(count('tao-chart', 'mk-quote'), 3, 'TAO live renders all 3 quote dots');
assert.equal(els['tao-live-badge'].hidden, false);
assert.equal(els['tao-live-badge'].textContent, '$312.45');
assert.ok((els['tao-xl'].innerHTML.match(/<span/g) || []).length <= 3, 'TAO narrow axis adapts density');
`)
}
