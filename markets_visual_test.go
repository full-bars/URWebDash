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

	runNode(t, node, escFn+`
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
  assert.match(html('mk-live-bar'), /Last update: .* · \d+ s ago/, 'last update shows its age');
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
})().catch(e => { console.error('FAIL', e); process.exitCode = 1; });
`)
}
