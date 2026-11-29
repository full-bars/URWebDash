package main

import (
	"os/exec"
	"strings"
	"testing"
)

// Verify Markets (SN25 and TAO) hover, pointer and keyboard interactions respond
// only to rendered data marks/intervals that actually exist. Blank plot space
// and gap marks produce no tooltip, crosshair, highlight or readout change while
// remaining visible and described in legend/footer, and keyboard navigation skips
// every missing or carried interval.
func TestMarketsHoverIgnoresBlankAndGapAreas(t *testing.T) {
	for _, want := range []string{
		`#mk-price-card .mk-plot,#tao-price-card .mk-plot{--mk-yw:84px;margin-top:4px;cursor:default}`,
		`#mk-price-card .mk-plot.is-hit,#tao-price-card .mk-plot.is-hit{cursor:crosshair}`,
		`#mk-price-card .mk-svg .mk-gap,#tao-price-card .mk-svg .mk-gap{pointer-events:none}`,
		`.mk-gap-mark{stroke:var(--muted);stroke-width:2;stroke-dasharray:2 5;opacity:.52;pointer-events:none}`,
		`.mk-tile:not(.mk-tile-gap):hover{border-color:var(--head)}`,
		`.mk-tile.mk-tile-gap{background:transparent;border-style:dashed;border-left-style:dashed;border-left-color:var(--muted);opacity:.78;pointer-events:none;cursor:default}`,
	} {
		if !strings.Contains(indexHTML, want) {
			t.Errorf("index.html missing CSS %q", want)
		}
	}
	if strings.Contains(indexHTML, `mk-cur-gap`) {
		t.Error("index.html must not keep interactive gap highlight class mk-cur-gap")
	}

	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	srcJS := priceSourcesJS(t)
	marketsJS := sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */")
	tradeMixJS := sliceBetween(t, indexHTML, "/* ---- trade mix ---- */", "/* ---- end trade mix ---- */")
	taoJS := sliceBetween(t, indexHTML, "/* ---- tao markets ---- */", "/* ---- end tao markets ---- */")

	runNode(t, node, escFn+`
const assert = require('node:assert/strict');
const TZ = 'UTC';
const els = {};
const mkEl = id => ({id, textContent: '', innerHTML: '', className: '', hidden: false, disabled: false, style: {},
  attrs: {}, dataset: {},
  setAttribute(k, v){ this.attrs[k] = v; },
  querySelector(){ return null; },
  getBoundingClientRect(){
    if (id === 'mk-chart' || id === 'tao-chart') return {left: 0, top: 10, width: 1000, height: 240, bottom: 250};
    if (id === 'mk-vol' || id === 'tao-vol') return {left: 0, top: 260, width: 1000, height: 58, bottom: 318};
    return {left: 0, top: 0, width: 1000, height: 300, bottom: 300};
  },
  classList: {set: new Set(),
    add(...cs){ cs.forEach(c => this.set.add(c)); },
    remove(...cs){ cs.forEach(c => this.set.delete(c)); },
    contains(c){ return this.set.has(c); },
    toggle(c, on){ on ? this.set.add(c) : this.set.delete(c); }}});
const document = {activeElement: null, hidden: false,
  getElementById(id){ return els[id] || (els[id] = mkEl(id)); },
  querySelectorAll(){ return []; }};
const localStorage = {getItem(){ return null; }, setItem(){}};
let D = {price: {}};
`+csvField+srcJS+marketsJS+tradeMixJS+taoJS+`

const H = 3600, t0 = Date.UTC(2030, 5, 1, 0) / 1000;
const c0 = {t: t0, timeframe: '1h', source: 'bittensor.ai', open: 0.71, high: 0.75, low: 0.70, close: 0.7421, volume: 1200, trades: 11};
const c2Carried = {t: t0 + 2 * H, timeframe: '1h', source: 'bittensor.ai', open: 0.74, high: 0.74, low: 0.74, close: 0.74, volume: 0, carried: true};
const c4 = {t: t0 + 4 * H, timeframe: '1h', source: 'bittensor-rpc (Archive A)', endpoint: 'Archive A', open: 0.73, high: 0.77, low: 0.72, close: 0.7654, volume: 850, trades: 7};
const c6 = {t: t0 + 6 * H, timeframe: '1h', source: 'geckoterminal', open: 0.76, high: 0.79, low: 0.75, close: 0.7812, volume: 910, trades: 9};
/* Gaps: [t0+1H, t0+4H] (missing + carried + missing), [t0+5H, t0+6H], trailing [t0+7H, t0+9H]. */
MK.arch['1h'] = {timeframe: '1h', stepSeconds: H, count: 4, candles: [c0, c2Carried, c4, c6]};
MK.now = t0 + 9 * H;

const mkKeyPress = k => mkKey({key: k, preventDefault(){}});
const mkXOf = t => (t - MK.view.x0) / (MK.view.x1 - MK.view.x0) * 1000;
const assertNoHoverOverlay = (prefix, label) => {
  assert.equal(els[prefix + '-tip'].hidden, true, label + ': tooltip must stay hidden');
  assert.equal(els[prefix + '-over'].innerHTML, '', label + ': price overlay must have no crosshair or highlight');
  assert.equal(els[prefix + '-vover'].innerHTML, '', label + ': volume overlay must have no crosshair');
  assert.equal(els[prefix + '-plot'].classList.contains('is-hit'), false, label + ': plot must not show hit cursor');
};

/* 1. SN25 Close & Range views: blank/gap hover produces nothing; real mark updates readout; keyboard skips gaps. */
for (const mode of ['close', 'range']) {
  MK_MODE = mode; MK_RANGE = '24h'; MK.idx = -1; MK.gap = -1; MK.hover = false;
  mkRender();
  assert.equal(MK.view.rows.length, 3);
  assert.equal(MK.view.gaps.length, 3);
  assert.equal((els['mk-chart'].innerHTML.match(/class="mk-gap-mark"[^>]*pointer-events="none"/g) || []).length, 3, mode + ': gap marks visible and non-interactive');
  assert.ok(els['mk-legend'].innerHTML.includes('No stored interval'), mode + ': legend still describes gaps');
  assert.ok(els['mk-info'].textContent.includes('3 gaps.'), mode + ': footer still describes gaps');
  assertNoHoverOverlay('mk', mode + ' initial');

  /* Hovering gap / carried / trailing blank space from rest changes nothing. */
  const initialRo = els['mk-readout'].innerHTML;
  for (const blankT of [t0 + 1.5 * H, t0 + 2.5 * H, t0 + 5.5 * H, t0 + 8.0 * H]) {
    mkPointer({clientX: mkXOf(blankT), clientY: 120, pointerType: 'mouse'});
    assert.equal(MK.idx, -1, mode + ': blank hover must not select a row');
    assert.equal(MK.gap, -1, mode + ': blank hover must not select a gap');
    assert.equal(els['mk-readout'].innerHTML, initialRo, mode + ': blank hover from rest leaves readout unchanged');
    assertNoHoverOverlay('mk', mode + ' blank from rest');
  }

  /* Hovering a real interval updates readout with exact fields and shows crosshair/tooltip. */
  mkPointer({clientX: mkXOf(c4.t + H / 2), clientY: 120, pointerType: 'mouse'});
  assert.equal(MK.idx, 1);
  assert.equal(els['mk-tip'].hidden, false);
  assert.ok(els['mk-over'].innerHTML.includes('class="mk-cur"') && els['mk-over'].innerHTML.includes('class="mk-cur-ring"'));
  assert.ok(els['mk-vover'].innerHTML.includes('class="mk-cur"'));
  assert.equal(els['mk-plot'].classList.contains('is-hit'), true);
  for (const want of [mkIso(c4.t), mkIso(c4.t + H), '$0.73', '$0.77', '$0.72', '$0.7654', 'bittensor-rpc (Archive A)', 'Archive A', 'hourly stored interval (1h)']) {
    assert.ok(els['mk-readout'].innerHTML.includes(want), mode + ' readout missing ' + want);
  }
  const c4Ro = els['mk-readout'].innerHTML;

  /* Moving pointer into gap, X-axis, or right Y-axis leaves readout unchanged and removes crosshair/tooltip. */
  mkPointer({clientX: mkXOf(t0 + 2.5 * H), clientY: 120, pointerType: 'mouse'});
  assert.equal(els['mk-readout'].innerHTML, c4Ro, mode + ': moving to gap leaves readout unchanged');
  assertNoHoverOverlay('mk', mode + ' moved to gap');

  /* Re-hovering the same real interval brings crosshair/tooltip right back. */
  mkPointer({clientX: mkXOf(c4.t + H / 2), clientY: 120, pointerType: 'mouse'});
  assert.equal(els['mk-tip'].hidden, false, mode + ': re-hovering same real mark restores tooltip');
  assert.ok(els['mk-over'].innerHTML.includes('class="mk-cur"'));

  /* Moving pointer over X-axis labels (clientY=330) or Y-axis (clientX=1040) clears hover without changing readout. */
  mkPointer({clientX: mkXOf(c4.t + H / 2), clientY: 330, pointerType: 'mouse'});
  assert.equal(els['mk-readout'].innerHTML, c4Ro, mode + ': X-axis hover leaves readout unchanged');
  assertNoHoverOverlay('mk', mode + ' X-axis');

  mkPointer({clientX: mkXOf(c4.t + H / 2), clientY: 120, pointerType: 'mouse'});
  mkPointer({clientX: 1040, clientY: 120, pointerType: 'mouse'});
  assert.equal(els['mk-readout'].innerHTML, c4Ro, mode + ': Y-axis hover leaves readout unchanged');
  assertNoHoverOverlay('mk', mode + ' Y-axis');

  /* Keyboard skips every gap (interior, carried, trailing) in both directions. */
  MK.idx = -1; MK.hover = false; mkRender();
  mkFocusIn();
  assert.equal(MK.idx, 2, mode + ': focus lands on latest real point, skipping trailing gap');
  mkKeyPress('Home');
  assert.equal(MK.idx, 0); assert.ok(els['mk-readout'].innerHTML.includes(mkIso(c0.t)));
  mkKeyPress('ArrowRight');
  assert.equal(MK.idx, 1); assert.ok(els['mk-readout'].innerHTML.includes(mkIso(c4.t)));
  mkKeyPress('ArrowRight');
  assert.equal(MK.idx, 2); assert.ok(els['mk-readout'].innerHTML.includes(mkIso(c6.t)));
  mkKeyPress('ArrowRight');
  assert.equal(MK.idx, 2, mode + ': clamped at last real point, never enters trailing gap');
  mkKeyPress('ArrowLeft');
  assert.equal(MK.idx, 1);
  mkKeyPress('ArrowLeft');
  assert.equal(MK.idx, 0);
}

/* 2. Move Tape: gap tiles remain visible without data-mk-stop; hovering gap/blank leaves readout unchanged; keyboard skips gaps. */
MK_MODE = 'tape'; MK.idx = -1; MK.gap = -1; MK.hover = false;
mkRender();
assert.ok(els['mk-tape'].innerHTML.includes('class="mk-tile mk-tile-gap"'));
assert.ok(!els['mk-tape'].innerHTML.includes('mk-tile-gap" data-mk-stop='));
const tapeStartRo = els['mk-readout'].innerHTML;
mkPointer({target: {closest: () => null}});
assert.equal(els['mk-readout'].innerHTML, tapeStartRo);
assert.equal(els['mk-tip'].hidden, true);
const gapStopIdx = MK.view.stops.findIndex(s => s.gap != null);
mkPointer({target: {closest: () => ({dataset: {mkStop: String(gapStopIdx)}})}});
assert.equal(els['mk-readout'].innerHTML, tapeStartRo, 'synthetic gap tile target cannot change readout');
assert.equal(els['mk-tip'].hidden, true);
mkFocusIn(); mkKeyPress('Home');
assert.equal(MK.idx, 0);
mkKeyPress('ArrowRight');
assert.equal(MK.idx, 1, 'tape ArrowRight skips gap tile');
mkKeyPress('ArrowRight');
assert.equal(MK.idx, 2);

/* 3. Live Quotes: contiguous segment responds; live gap, trailing blank, and space around a single dot produce nothing. */
MK_MODE = 'live'; MK_RANGE = '1h'; MK.idx = -1; MK.gap = -1; MK.hover = false;
MK.liveLoaded = true;
const q0 = {t: MK.now - 300, close: 0.72, source: 'bittensor-rpc (OnFinality)', endpoint: 'OnFinality', block: 10};
const q1 = {t: MK.now - 290, close: 0.725, source: 'bittensor-rpc (OnFinality)', endpoint: 'OnFinality', block: 11};
const q2 = {t: MK.now - 100, close: 0.74, source: 'geckoterminal pool 0-25'};
MK.live = [q0, q1, q2];
mkRender();
assert.equal(MK.view.gaps.length, 2, 'live gap between q1 and q2 plus trailing gap after q2');
assertNoHoverOverlay('mk', 'live initial');

/* Contiguous segment [q0, q1] responds */
mkPointer({clientX: mkXOf(MK.now - 295), clientY: 120, pointerType: 'mouse'});
assert.ok(MK.idx === 0 || MK.idx === 1, 'contiguous live segment hits real quote');
assert.equal(els['mk-tip'].hidden, false);
const liveSelectedRo = els['mk-readout'].innerHTML;

/* Interior live gap [q1, q2] and trailing gap [q2, now] leave readout unchanged with no crosshair/tooltip */
mkPointer({clientX: mkXOf(MK.now - 200), clientY: 120, pointerType: 'mouse'});
assert.equal(els['mk-readout'].innerHTML, liveSelectedRo, 'interior live gap leaves readout unchanged');
assertNoHoverOverlay('mk', 'live interior gap');

mkPointer({clientX: mkXOf(MK.now - 20), clientY: 120, pointerType: 'mouse'});
assert.equal(els['mk-readout'].innerHTML, liveSelectedRo, 'trailing live blank space leaves readout unchanged');
assertNoHoverOverlay('mk', 'live trailing blank');

/* Keyboard skips both interior and trailing live gaps */
mkFocusIn(); mkKeyPress('Home');
assert.equal(MK.idx, 0);
mkKeyPress('ArrowRight'); assert.equal(MK.idx, 1);
mkKeyPress('ArrowRight'); assert.equal(MK.idx, 2, 'live ArrowRight skips interior gap');
mkKeyPress('End'); assert.equal(MK.idx, 2, 'live End skips trailing gap');

/* Single isolated live quote: blank space far from center dot produces nothing; hovering center dot works. */
MK.live = [{t: MK.now, close: 0.75, source: 'bittensor-rpc (OnFinality)', endpoint: 'OnFinality', block: 12}];
MK.idx = -1; MK.hover = false;
mkRender();
const singleRo = els['mk-readout'].innerHTML;
mkPointer({clientX: 100, clientY: 120, pointerType: 'mouse'});
assert.equal(MK.idx, -1); assert.equal(els['mk-readout'].innerHTML, singleRo);
assertNoHoverOverlay('mk', 'single live quote left blank');
mkPointer({clientX: 500, clientY: 120, pointerType: 'mouse'});
assert.equal(MK.idx, 0); assert.equal(els['mk-tip'].hidden, false);

/* 4. Cached closes: hovering blank space between sparse dots produces nothing; hovering a dot updates readout. */
MK_MODE = 'close'; MK_RANGE = '24h'; MK.idx = -1; MK.hover = false;
MK.arch['1h'] = {timeframe: '1h', stepSeconds: H, count: 0, candles: []};
MK.hist['24h'] = [{t: t0, close: 0.71}, {t: t0 + 10 * H, close: 0.79}];
MK.now = t0 + 10 * H;
mkRender();
assert.equal(MK.view.source, 'cache');
const cacheRo = els['mk-readout'].innerHTML;
mkPointer({clientX: 500, clientY: 120, pointerType: 'mouse'}); /* halfway between dots (500px away) */
assert.equal(MK.idx, -1); assert.equal(els['mk-readout'].innerHTML, cacheRo);
assertNoHoverOverlay('mk', 'cache blank space');
mkPointer({clientX: 0, clientY: 120, pointerType: 'mouse'}); /* on first dot */
assert.equal(MK.idx, 0); assert.equal(els['mk-tip'].hidden, false);
assert.ok(els['mk-readout'].innerHTML.includes('$0.71'));

/* 5. TAO/USD series: stored OHLC with gap, Move Tape, and no-history single quote follow the same rules. */
const T30 = 1800;
const tc0 = {t: t0, timeframe: '30m', source: 'coingecko', open: 180, high: 185, low: 179, close: 184};
const tc3 = {t: t0 + 3 * T30, timeframe: '30m', source: 'coingecko', open: 184, high: 188, low: 183, close: 187};
TAO.arch['30m'] = {timeframe: '30m', stepSeconds: T30, count: 2, candles: [tc0, tc3]};
TAO.now = t0 + 6 * T30;
TAO_RANGE = '24h'; TAO_MODE = 'range'; TAO.idx = -1; TAO.gap = -1; TAO.hover = false;
taoRender();
assert.equal(TAO.view.rows.length, 2);
assert.equal(TAO.view.gaps.length, 2);
assert.ok(els['tao-legend'].innerHTML.includes('No stored interval'), 'TAO legend describes gaps');
assert.ok(els['tao-info'].textContent.includes('2 gaps.'), 'TAO footer describes gaps');
assertNoHoverOverlay('tao', 'TAO initial');

const taoXOf = t => (t - TAO.view.x0) / (TAO.view.x1 - TAO.view.x0) * 1000;
const taoInitRo = els['tao-readout'].innerHTML;
taoPointer({clientX: taoXOf(t0 + 1.5 * T30), clientY: 120, pointerType: 'mouse'});
assert.equal(TAO.idx, -1); assert.equal(TAO.gap, -1);
assert.equal(els['tao-readout'].innerHTML, taoInitRo, 'TAO gap hover from rest leaves readout unchanged');
assertNoHoverOverlay('tao', 'TAO gap from rest');

taoPointer({clientX: taoXOf(tc0.t + T30 / 2), clientY: 120, pointerType: 'mouse'});
assert.equal(TAO.idx, 0);
assert.equal(els['tao-tip'].hidden, false);
assert.ok(els['tao-over'].innerHTML.includes('class="mk-cur"'));
assert.ok(els['tao-readout'].innerHTML.includes('$184') && els['tao-readout'].innerHTML.includes('coingecko'));
const taoC0Ro = els['tao-readout'].innerHTML;

taoPointer({clientX: taoXOf(t0 + 5 * T30), clientY: 120, pointerType: 'mouse'});
assert.equal(els['tao-readout'].innerHTML, taoC0Ro, 'TAO trailing blank hover leaves readout unchanged');
assertNoHoverOverlay('tao', 'TAO trailing blank');

const taoKeyPress = k => taoKey({key: k, preventDefault(){}});
taoFocusIn(); taoKeyPress('Home');
assert.equal(TAO.idx, 0);
taoKeyPress('ArrowRight');
assert.equal(TAO.idx, 1, 'TAO keyboard skips interior gap');
taoKeyPress('ArrowRight');
assert.equal(TAO.idx, 1, 'TAO keyboard skips trailing gap');

/* Missing 24H archive does not reuse live tail and stays completely inert on hover. */
TAO.arch = {};
TAO.live = [{t: TAO.now, close: 181.5, source: 'coingecko'}];
TAO.idx = -1; TAO.hover = false;
taoRender();
assert.equal(TAO.view.rows.length, 0, '24H archive range does not fall back to live tail');
taoPointer({clientX: 500, clientY: 120, pointerType: 'mouse'});
assert.equal(TAO.idx, -1);
assertNoHoverOverlay('tao', 'TAO missing archive empty state');

/* TAO single live quote in Live Quotes (1H): blank space away from dot produces nothing; center dot hits. */
TAO_MODE = 'live'; TAO_RANGE = '1h';
TAO.idx = -1; TAO.hover = false;
taoRender();
const taoLiveRo = els['tao-readout'].innerHTML;
taoPointer({clientX: 120, clientY: 120, pointerType: 'mouse'});
assert.equal(TAO.idx, -1); assert.equal(els['tao-readout'].innerHTML, taoLiveRo);
assertNoHoverOverlay('tao', 'TAO single live quote blank space');
taoPointer({clientX: 500, clientY: 120, pointerType: 'mouse'});
assert.equal(TAO.idx, 0); assert.equal(els['tao-tip'].hidden, false);
`)
}
