package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func loadBittensorFixtureCandles(t *testing.T, name, tf string) []priceCandle {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	var doc struct {
		Data []struct {
			OpenAt  string `json:"open_at"`
			Open    string `json:"open_price_usd"`
			High    string `json:"high_price_usd"`
			Low     string `json:"low_price_usd"`
			Close   string `json:"close_price_usd"`
			Volume  string `json:"volume_usd"`
			Trades  int64  `json:"trades"`
			Carried bool   `json:"carried"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	out := make([]priceCandle, 0, len(doc.Data))
	for _, r := range doc.Data {
		ts, err := time.Parse(time.RFC3339, r.OpenAt)
		if err != nil {
			t.Fatalf("time %s: %v", r.OpenAt, err)
		}
		o, _ := strconv.ParseFloat(r.Open, 64)
		h, _ := strconv.ParseFloat(r.High, 64)
		l, _ := strconv.ParseFloat(r.Low, 64)
		c, _ := strconv.ParseFloat(r.Close, 64)
		v, _ := strconv.ParseFloat(r.Volume, 64)
		tr := r.Trades
		out = append(out, priceCandle{
			T: ts.Unix(), Timeframe: tf, Source: sourceBittensorAI,
			Open: o, High: h, Low: l, Close: c, Volume: v, Trades: &tr, Carried: r.Carried,
		})
	}
	return out
}

// Verify 1H stored interval rendering (both 5m and hourly-only fallback),
// 24H plot-area utilization (fresh, partial, stale), honest stale labels,
// and that zero live external API calls occur.
func TestMarketsGraphPolish_1HAnd24HDensityAndStale(t *testing.T) {
	var externalCalls atomic.Int32
	guard := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		externalCalls.Add(1)
		http.Error(w, "live external API call forbidden in test", http.StatusTeapot)
	}))
	defer guard.Close()

	oldOHLCV, oldBT, oldTPools, oldTPrice := ohlcvBaseURL, bittensorAIBaseURL, taostatsPoolsURL, taostatsPriceURL
	ohlcvBaseURL, bittensorAIBaseURL, taostatsPoolsURL, taostatsPriceURL = guard.URL+"/", guard.URL+"/", guard.URL+"/", guard.URL+"/"
	t.Cleanup(func() {
		ohlcvBaseURL, bittensorAIBaseURL, taostatsPoolsURL, taostatsPriceURL = oldOHLCV, oldBT, oldTPools, oldTPrice
	})

	db := priceArchiveDB(t)
	c5m := loadBittensorFixtureCandles(t, "bittensor_ai_5m_1127.json", "5m")
	c1h := loadBittensorFixtureCandles(t, "bittensor_ai_1h_1127.json", "1h")
	latest5mEnd := c5m[len(c5m)-1].T + 300
	latest1hEnd := c1h[len(c1h)-1].T + 3600
	storeNow := time.Unix(max(latest5mEnd, latest1hEnd)+60, 0).UTC()

	if n, err := storeSourceCandles(db, sourceBittensorAI, "5m", 300, c5m, storeNow); err != nil || n == 0 {
		t.Fatalf("store 5m: n=%d err=%v", n, err)
	}
	if n, err := storeSourceCandles(db, sourceBittensorAI, "1h", 3600, c1h, storeNow); err != nil || n == 0 {
		t.Fatalf("store 1h: n=%d err=%v", n, err)
	}

	readPayload := func(tf string) string {
		rec := httptest.NewRecorder()
		handlePriceArchiveFill(db, func(string) string { return "" }, nil, func() time.Time { return storeNow })(
			rec, httptest.NewRequest("GET", "/api/price-archive?timeframe="+tf, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("archive %s: HTTP %d", tf, rec.Code)
		}
		return strings.TrimSpace(rec.Body.String())
	}
	arch5mJSON := readPayload("5m")
	arch1hJSON := readPayload("1h")
	if externalCalls.Load() != 0 {
		t.Fatalf("external API was called %d times", externalCalls.Load())
	}

	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	code := priceSourcesJS(t) + sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")

	runNode(t, node, escFn+`
const assert = require('node:assert/strict');
const TZ = 'UTC';
const els = {};
const mkEl = id => ({id, textContent: '', innerHTML: '', className: '', hidden: false, disabled: false, style: {},
  attrs: {}, dataset: {}, setAttribute(k, v){ this.attrs[k] = v; }, querySelector(){ return null; },
  getBoundingClientRect(){ return {left: 0, width: 1000}; },
  classList: {set: new Set(), contains(c){ return this.set.has(c); }, toggle(c, on){ on ? this.set.add(c) : this.set.delete(c); }}});
const document = {activeElement: null, getElementById(id){ return els[id] || (els[id] = mkEl(id)); }, querySelectorAll(){ return []; }};
const localStorage = {getItem(){ return null; }, setItem(){}};
let D = {price: {}};
let fetchLog = [];
const fetch = async url => {
  fetchLog.push(url);
  throw new Error('unexpected network fetch: ' + url);
};
`+csvField+code+`
const arch5m = `+arch5mJSON+`;
const arch1h = `+arch1hJSON+`;
const latest5mEnd = `+strconv.FormatInt(latest5mEnd, 10)+`;
const latest1hEnd = `+strconv.FormatInt(latest1hEnd, 10)+`;
const count = (id, cls) => (els[id].innerHTML.match(new RegExp('class="' + cls + '"', 'g')) || []).length;
const spanRatio = v => {
  const xs = v.rows.map(c => mkMarkX(v, c));
  return xs.length > 1 ? (Math.max(...xs) - Math.min(...xs)) / MK_W : (xs.length === 1 ? 1 : 0);
};

/* 1. 1H with fresh 5m fixture: renders 12 stored 5m intervals across the plot. */
MK.arch['5m'] = arch5m;
MK.arch['1h'] = arch1h;
MK.now = latest5mEnd;
MK_RANGE = '1h'; MK_MODE = 'close';
mkRender();
assert.equal(MK.view.rows.length, 12, '1h fresh should render 12 stored 5m intervals');
assert.equal(count('mk-chart', 'mk-close'), 12);
assert.equal(count('mk-chart', 'mk-col'), 0, 'close view draws no columns');
assert.equal(count('mk-chart', 'mk-close-line'), 1, '12 neighbouring intervals form one connected close line');
assert.equal(count('mk-chart', 'mk-close-area'), 1);
assert.ok(spanRatio(MK.view) > 0.85, '1h fresh must use plot width: ' + spanRatio(MK.view));
assert.equal(els['mk-window-note'].hidden, true, 'fresh 1h needs no stale banner');
assert.equal(els['mk-no-price'].hidden, true);

/* 2. 1H with stale 5m fixture (3h later): still renders 12 stored 5m intervals with honest stale label. */
MK.now = latest5mEnd + 3 * 3600;
mkRender();
assert.equal(MK.view.rows.length, 12, 'stale 1h must not blank stored 5m intervals');
assert.equal(MK.view.stale, true);
assert.equal(count('mk-chart', 'mk-close'), 12);
assert.ok(spanRatio(MK.view) > 0.85);
assert.equal(els['mk-window-note'].hidden, false);
assert.ok(els['mk-window-note'].textContent.includes('Stale data:'));
assert.ok(els['mk-window-note'].textContent.includes(mkIso(latest5mEnd)));
assert.ok(els['mk-window-note'].textContent.includes('3h ago'));
assert.ok(els['mk-grain'].textContent.includes('stale window'));

/* 3. 1H when 5m archive is empty and only hourly candles exist (fresh & stale): renders stored 1h interval, never blanks. */
MK.arch['5m'] = {timeframe: '5m', stepSeconds: 300, count: 0, candles: []};
MK.now = latest1hEnd + 900; /* 15m past last closed hour */
mkRender();
assert.equal(MK.view.source, 'archive');
assert.equal(MK.view.tf, '1h');
assert.equal(MK.view.fallbackTf, '5m');
assert.equal(MK.view.rows.length, 1, '1h with hourly-only archive must render its stored hourly interval');
assert.equal(count('mk-chart', 'mk-close'), 1);
assert.equal(els['mk-no-price'].hidden, true);
assert.equal(els['mk-window-note'].hidden, false);
assert.ok(els['mk-window-note'].textContent.includes('No stored 5m intervals are available yet'));
assert.ok(els['mk-window-note'].textContent.includes('hourly interval (1h)'));

MK.now = latest1hEnd + 18 * 3600; /* stale hourly-only fixture */
mkRender();
assert.equal(MK.view.rows.length, 1);
assert.equal(MK.view.stale, true);
assert.ok(els['mk-window-note'].textContent.includes('Stale data:'));
assert.ok(els['mk-window-note'].textContent.includes('18h ago'));

/* 4. 24H uses the plot area: fresh 24h, 20h-stale 24h, and partial 5-hour archive. */
MK.arch['5m'] = arch5m;
MK_RANGE = '24h'; MK_MODE = 'close';
MK.now = latest1hEnd;
mkRender();
assert.equal(MK.view.rows.length, 24);
assert.ok(spanRatio(MK.view) > 0.9, '24h fresh must span >90% of plot width');
assert.equal(els['mk-window-note'].hidden, true);
assert.ok(!els['mk-chart'].innerHTML.includes('<rect'), 'no rect elements in price SVG');

/* Price Range view renders high-contrast wicks, OHLC bodies, open and close ticks. */
MK_MODE = 'range'; mkRender();
assert.equal(count('mk-chart', 'mk-wick'), 24);
assert.equal(count('mk-chart', 'mk-open'), 24);
assert.equal(count('mk-chart', 'mk-close'), 24);
assert.equal((els['mk-chart'].innerHTML.match(/class="mk-body /g) || []).length, 24);

/* 20h-stale 24h fixture must anchor to stored 24h window rather than leaving 80% empty. */
MK_MODE = 'close';
MK.now = latest1hEnd + 20 * 3600;
mkRender();
assert.equal(MK.view.rows.length, 24, '20h-stale 24h must show all 24 stored intervals');
assert.equal(MK.view.stale, true);
assert.ok(spanRatio(MK.view) > 0.9, 'stale 24h must fill plot area');
assert.equal(els['mk-window-note'].hidden, false);
assert.ok(els['mk-window-note'].textContent.includes('20h ago'));

/* Short fresh archive (5 candles stored with 1 interior gap) frames plot to stored start instead of 19h empty left void. */
const shortCandles = arch1h.candles.slice(-6).filter((_, idx) => idx !== 2);
MK.arch['1h'] = {timeframe: '1h', stepSeconds: 3600, count: shortCandles.length, candles: shortCandles};
MK.now = latest1hEnd;
mkRender();
assert.equal(MK.view.rows.length, 5);
assert.equal(MK.view.gaps.length, 1, 'interior gap preserved without giant leading gap');
assert.equal(MK.view.partialCoverage, true);
assert.ok(spanRatio(MK.view) > 0.75, 'short archive must use plot area: ' + spanRatio(MK.view));
assert.equal(els['mk-window-note'].hidden, false);
assert.ok(els['mk-window-note'].textContent.includes('plot is framed to stored intervals'));

assert.deepEqual(fetchLog, [], 'no live API fetch occurred');
`)
}

// Verify hover AND keyboard-focus tooltips across Close, Price Range, Move Tape,
// and Live Quotes (including exact OHLC/quote precision, RPC endpoint, gap reason,
// and pointerleave/blur dismissal).
func TestMarketsGraphPolish_HoverAndFocusTooltips(t *testing.T) {
	section := sliceBetween(t, indexHTML, `<div id="section-markets" class="section">`, `<div id="section-payouts" class="section">`)
	for _, want := range []string{
		`id="mk-window-note" role="status" hidden`,
		`id="mk-tip" role="tooltip" hidden`,
		`onpointerleave="mkLeave(false)"`,
		`onblur="mkLeave(true)"`,
	} {
		if strings.Count(section, want) != 1 {
			t.Errorf("markets HTML: want exactly one %q", want)
		}
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	code := priceSourcesJS(t) + sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")

	runNode(t, node, escFn+`
const assert = require('node:assert/strict');
const TZ = 'UTC';
const els = {};
const mkEl = id => ({id, textContent: '', innerHTML: '', className: '', hidden: false, disabled: false, style: {},
  attrs: {}, dataset: {}, setAttribute(k, v){ this.attrs[k] = v; }, querySelector(){ return null; },
  getBoundingClientRect(){ return {left: 0, width: 1000}; },
  classList: {set: new Set(), contains(c){ return this.set.has(c); }, toggle(c, on){ on ? this.set.add(c) : this.set.delete(c); }}});
const document = {activeElement: null, getElementById(id){ return els[id] || (els[id] = mkEl(id)); }, querySelectorAll(){ return []; }};
const localStorage = {getItem(){ return null; }, setItem(){}};
let D = {price: {}};
`+csvField+code+`
const H = 3600, t0 = Date.UTC(2030, 5, 1) / 1000;
const c0 = {t: t0, timeframe: '1h', source: 'bittensor.ai', open: 0.712345, high: 0.789123, low: 0.701111, close: 0.7654321, volume: 12345.67, trades: 42};
const c1 = {t: t0 + H, timeframe: '1h', source: 'taostats', open: 0.76, high: 0.76, low: 0.76, close: 0.7612345, volume: 0};
const c2Carried = {t: t0 + 2 * H, timeframe: '1h', source: 'bittensor.ai', open: 0.76, high: 0.76, low: 0.76, close: 0.76, volume: 0, carried: true};
/* t0 + 3*H is completely missing (not carried, no row) */
const c4 = {t: t0 + 4 * H, timeframe: '1h', source: 'bittensor-rpc (Archive A)', endpoint: 'Archive A', open: 0.75, high: 0.77, low: 0.74, close: 0.768, volume: 500, trades: 9};
MK.arch['1h'] = {
  timeframe: '1h', stepSeconds: H, count: 4,
  candles: [c0, c1, c2Carried, c4],
  gaps: [{from: t0 + 2 * H, to: t0 + 3 * H, end: t0 + 4 * H, slots: 2, checked: ['bittensor.ai', 'geckoterminal']}]
};
MK.now = t0 + 5 * H;
MK.liveLoaded = true;
MK.live = [
  {t: MK.now - 180, close: 0.771234567, source: 'bittensor-rpc (Archive B)', endpoint: 'Archive B', block: 77, pool: 'active Archive B, warm standby Archive A'},
  {t: MK.now - 30, close: 0.773, source: 'geckoterminal pool 0-25'}
];

const tip = () => els['mk-tip'];
const key = k => mkKey({key: k, preventDefault(){}});
const xOf = t => (t - MK.view.x0) / (MK.view.x1 - MK.view.x0) * 1000;

/* 1. Close & Range: tooltip starts hidden, appears on hover AND keyboard focus with exact OHLC, time, meaning, source, endpoint, gap reason. */
for (const mode of ['close', 'range']) {
  MK_MODE = mode; MK_RANGE = '24h'; MK.idx = -1; MK.gap = -1;
  mkRender();
  assert.equal(tip().hidden, true, mode + ': tip must be hidden before interaction');

  /* Hover on c0 */
  mkPointer({clientX: xOf(c0.t + H / 2), pointerType: 'mouse'});
  assert.equal(tip().hidden, false, mode + ': hover must show tip');
  for (const want of ['$0.712345', '$0.789123', '$0.701111', '$0.7654321', '$12,345.67', '42', mkIso(c0.t), mkIso(c0.t + H), 'hourly stored interval (1h)', 'bittensor.ai']) {
    assert.ok(tip().innerHTML.includes(want), mode + ' hover tip missing ' + want + ': ' + tip().innerHTML);
  }
  const hoverTip = tip().innerHTML;

  /* Pointer leave hides tip when plot is not keyboard focused */
  document.activeElement = null;
  mkLeave(false);
  assert.equal(tip().hidden, true, mode + ': pointer leave hides tip');

  /* Keyboard focus + Home lands on c0 and produces identical tooltip content */
  document.activeElement = els['mk-plot'];
  mkFocusIn();
  assert.equal(tip().hidden, false, mode + ': keyboard focus shows tip');
  key('Home');
  assert.equal(tip().innerHTML, hoverTip, mode + ': keyboard tip matches hover tip');

  /* Pointer leave while keyboard-focused keeps tip open; blur dismisses it */
  mkLeave(false);
  assert.equal(tip().hidden, false, mode + ': focused plot keeps tip on pointer leave');
  mkLeave(true);
  assert.equal(tip().hidden, true, mode + ': blur hides tip');

  /* Arrow navigation skips the gap [t0+2H, t0+4H] (including carried c2) and lands on c1 then c4. */
  mkFocusIn(); key('Home'); key('ArrowRight');
  assert.ok(tip().innerHTML.includes('Pool sample (USD)') && tip().innerHTML.includes('$0.7612345') && !tip().innerHTML.includes('High'));
  key('ArrowRight'); /* skips carried c2 and missing t0+3H, lands directly on c4 with RPC endpoint */
  assert.ok(tip().innerHTML.includes('RPC endpoint: Archive A'));
  /* Hovering the gap leaves readout unchanged and produces no tooltip or crosshair. */
  const beforeGapReadout = els['mk-readout'].innerHTML;
  mkPointer({clientX: xOf(t0 + 3 * H), pointerType: 'mouse'});
  assert.equal(els['mk-readout'].innerHTML, beforeGapReadout, mode + ': hovering gap leaves readout unchanged');
  assert.equal(tip().hidden, true, mode + ': hovering gap hides tooltip');
  assert.equal(els['mk-over'].innerHTML, '', mode + ': hovering gap clears crosshair');
}

/* 2. Move Tape: hover on real tile updates tooltip; gap tile is non-interactive and keyboard skips it. */
MK_MODE = 'tape'; MK.idx = -1; MK.gap = -1;
mkRender();
assert.equal(tip().hidden, true);
assert.ok(els['mk-tape'].innerHTML.includes('class="mk-tile mk-tile-gap"'), 'gap tile remains visible');
assert.ok(!els['mk-tape'].innerHTML.includes('mk-tile-gap" data-mk-stop='), 'gap tile is not an interactive stop');
mkPointer({target: {closest: () => ({dataset: {mkStop: '0'}})}});
assert.equal(tip().hidden, false);
assert.equal(tip().classList.contains('mk-tip-tape'), true);
assert.ok(tip().innerHTML.includes('$0.7654321') && tip().innerHTML.includes('Rose') && tip().innerHTML.includes('bittensor.ai'));
const tapeBeforeGap = els['mk-readout'].innerHTML;
mkPointer({target: {closest: () => null}}); /* blank space or pointer-events:none gap tile */
assert.equal(els['mk-readout'].innerHTML, tapeBeforeGap, 'tape blank/gap hover leaves readout unchanged');
assert.equal(tip().hidden, true, 'tape blank/gap hover hides tooltip');
mkFocusIn(); key('Home'); key('ArrowRight'); key('ArrowRight'); /* skips gap tile, lands on c4 */
assert.ok(tip().innerHTML.includes('RPC endpoint: Archive A'));

/* 3. Live Quotes: clear ringed dots without vertical stems, hover/focus tooltip with RPC endpoint + block, keyboard skips live gap. */
MK_MODE = 'live'; MK.idx = -1; MK.gap = -1;
mkRender();
assert.equal((els['mk-chart'].innerHTML.match(/class="mk-quote"/g) || []).length, 2);
assert.equal((els['mk-chart'].innerHTML.match(/class="mk-quote-halo"/g) || []).length, 2);
assert.equal((els['mk-chart'].innerHTML.match(/class="mk-quote-stem"/g) || []).length, 0);
mkFocusIn(); key('Home');
for (const want of ['$0.771234567', 'live quote, not a stored interval', 'bittensor-rpc (Archive B)', 'RPC endpoint: Archive B at block #77', mkIso(MK.live[0].t)]) {
  assert.ok(tip().innerHTML.includes(want), 'live tip missing ' + want + ': ' + tip().innerHTML);
}
const liveBeforeGap = els['mk-readout'].innerHTML;
mkPointer({clientX: xOf((MK.live[0].t + MK.live[1].t) / 2), pointerType: 'mouse'});
assert.equal(els['mk-readout'].innerHTML, liveBeforeGap, 'live gap hover leaves readout unchanged');
assert.equal(tip().hidden, true, 'live gap hover hides tooltip');
assert.equal(els['mk-over'].innerHTML, '', 'live gap hover clears crosshair');
key('ArrowRight'); /* skips live gap (> 60s between -180s and -30s), lands on fallback quote */
assert.ok(tip().innerHTML.includes('geckoterminal pool 0-25') && !tip().innerHTML.includes('RPC endpoint:'));
`)
}

// Verify explicit empty, not-loaded, loading, and error states cannot be
// mistaken for broken charts and trigger zero live network calls.
func TestMarketsGraphPolish_ExplicitStatesAndNoLiveAPI(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	code := priceSourcesJS(t) + sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")

	runNode(t, node, escFn+`
const assert = require('node:assert/strict');
const TZ = 'UTC';
const els = {};
const mkEl = id => ({id, textContent: '', innerHTML: '', className: '', hidden: false, disabled: false, style: {},
  attrs: {}, dataset: {}, setAttribute(k, v){ this.attrs[k] = v; }, querySelector(){ return null; },
  getBoundingClientRect(){ return {left: 0, width: 1000}; },
  classList: {set: new Set(), contains(c){ return this.set.has(c); }, toggle(c, on){ on ? this.set.add(c) : this.set.delete(c); }}});
const document = {activeElement: null, hidden: false, getElementById(id){ return els[id] || (els[id] = mkEl(id)); }, querySelectorAll(){ return []; }};
const localStorage = {getItem(){ return null; }, setItem(){}};
let D = {price: {}};
let fetchCalls = 0;
const fetch = async () => { fetchCalls++; throw new Error('live API must not be called'); };
`+csvField+code+`
MK.now = Date.UTC(2030, 5, 1, 12) / 1000;

/* 1. Live Quotes before any request is in flight must not sit at "Loading live quotes…" */
MK_MODE = 'live'; MK.liveLoaded = false; MK.liveLoading = false; MK.liveErr = false; MK.live = [];
mkRender();
assert.equal(els['mk-no-price'].hidden, false);
assert.ok(els['mk-no-price'].innerHTML.includes('mk-empty-box'));
assert.ok(els['mk-no-price'].innerHTML.includes('Live quotes have not been loaded yet.'));
assert.ok(!els['mk-no-price'].innerHTML.includes('Loading live quotes'));

/* 2. Live Quotes while request is actively in flight shows explicit loading state */
MK.liveLoading = true;
mkRender();
assert.ok(els['mk-no-price'].innerHTML.includes('Loading live quotes…'));
assert.ok(els['mk-no-price'].innerHTML.includes('/api/price-live'));

/* 3. Live Quotes loaded empty explains memory retention and shows RPC pool status */
MK.liveLoading = false; MK.liveLoaded = true; MK.interval = 5;
MK.pool = {active: 'OnFinality', standby: 'openTensor archive'};
mkRender();
assert.ok(els['mk-no-price'].innerHTML.includes('No live quotes in this range.'));
assert.ok(els['mk-no-price'].innerHTML.includes('kept in memory'));
assert.ok(els['mk-no-price'].innerHTML.includes('Active RPC: OnFinality'));

/* 4. Live Quotes error state points user to stored views */
MK.liveErr = true;
mkRender();
assert.ok(els['mk-no-price'].innerHTML.includes('Could not load live quotes.'));
assert.ok(els['mk-no-price'].innerHTML.includes('stored intervals'));

/* 5. Empty archive + empty cache renders explicit empty state box */
MK_MODE = 'close'; MK_RANGE = '24h';
MK.arch['1h'] = {timeframe: '1h', stepSeconds: 3600, count: 0, candles: []};
MK.hist['24h'] = [];
mkRender();
assert.equal(els['mk-no-price'].hidden, false);
assert.ok(els['mk-no-price'].innerHTML.includes('mk-empty-box'));
assert.ok(els['mk-no-price'].innerHTML.includes('No stored interval in this range.'));
assert.equal(els['mk-csv'].disabled, true);
assert.equal(fetchCalls, 0, 'no live API fetch occurred');
`)
}
