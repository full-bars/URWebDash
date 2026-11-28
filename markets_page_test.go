package main

import (
	"encoding/json"
	"net/http/httptest"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The Markets page is a section of its own, reachable from the nav, the hash
// and the saved section, and its quote strip is redrawn on every refresh.
func TestIndexHTML_MarketsWiring(t *testing.T) {
	for _, want := range []string{
		`<a href="#" data-section="markets" onclick="return go('markets')">&#128200; Markets</a>`,
		`<div id="section-markets" class="section">`,
		`markets:'Markets'`,
		`if(name==='markets' && typeof mkOpen==='function') mkOpen();`,
		"    renderPayoutReport();\n    renderMarkets();\n",
		`ufRefreshSample(); renderMarkets();`,
		`onclick="mkDownload()"`,
		`id="mk-plot" tabindex="0"`,
		`onkeydown="mkKey(event)"`,
		`id="mk-readout" aria-live="polite"`,
		`It is not liquidity, and it is not a size you could trade`,
		`No TAO history is stored, so there is no TAO chart.`,
	} {
		if strings.Count(indexHTML, want) != 1 {
			t.Errorf("index.html: want exactly one %q", want)
		}
	}
	for _, r := range []string{"1h", "24h", "7d", "30d", "ALL"} {
		if strings.Count(indexHTML, `onclick="mkSelect('`+r+`')"`) != 1 {
			t.Errorf("missing range button %s", r)
		}
	}
	section := sliceBetween(t, indexHTML, `<div id="section-markets" class="section">`, `<div id="section-payouts" class="section">`)
	code := priceSourcesJS(t) + sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */")
	for name, text := range map[string]string{"section": section, "script": code} {
		low := strings.ToLower(text)
		for _, banned := range []string{"forecast", "predict", "apy", "interpolat", "smooth", "average", "earned", "networkname", "canvas"} {
			if strings.Contains(low, banned) {
				t.Errorf("%s mentions %q", name, banned)
			}
		}
		bare := regexp.MustCompile(`&#\d+;`).ReplaceAllString(text, "")
		if m := regexp.MustCompile(`\$\d|\b0\.\d{3,}|\b20\d\d-\d\d|\b(Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)\b`).FindString(bare); m != "" {
			t.Errorf("%s carries a literal price or date: %s", name, m)
		}
	}
	/* controls wrap on a phone and the chart has no fixed pixel width */
	for _, want := range []string{
		`.mk-ranges{display:inline-flex;flex-wrap:wrap;`,
		`.mk-head{display:flex;flex-wrap:wrap;`,
		`.mk-strip{display:grid;grid-template-columns:repeat(auto-fit,minmax(150px,1fr));`,
		`.mk-svg{position:absolute;inset:0;width:100%;height:100%;`,
		`@media (max-width:600px){.mk-plot{--mk-yw:54px}`,
	} {
		if strings.Count(indexHTML, want) != 1 {
			t.Errorf("css: want exactly one %q", want)
		}
	}
}

func marketsArchiveJSON(t *testing.T, h func(w *httptest.ResponseRecorder), tf string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	h(rec)
	if rec.Code != 200 {
		t.Fatalf("archive %s: HTTP %d", tf, rec.Code)
	}
	return strings.TrimSpace(rec.Body.String())
}

func TestMarketsPageLogic(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	/* fill a real archive from the fixtures through the warmer's own fetch */
	db := priceArchiveDB(t)
	var calls int32
	srv := ohlcvFixtureServer(t, &calls)
	old := ohlcvBaseURL
	ohlcvBaseURL = srv.URL + "/"
	t.Cleanup(func() { ohlcvBaseURL = old })
	cache := map[string][]pricePoint{}
	for _, sel := range []string{"24h", "7d", "30d"} {
		pts, err := fetchOHLCV(db, ohlcvRanges[sel])
		if err != nil {
			t.Fatalf("%s: %v", sel, err)
		}
		cache[sel] = pts
	}
	archive := map[string]string{}
	for _, tf := range []string{"5m", "1h", "1d"} {
		archive[tf] = marketsArchiveJSON(t, func(w *httptest.ResponseRecorder) {
			handlePriceArchive(db)(w, httptest.NewRequest("GET", "/api/price-archive?timeframe="+tf, nil))
		}, tf)
	}
	cacheJSON, _ := json.Marshal(cache)
	archiveJSON, _ := json.Marshal(archive)
	chg := -1.25
	price, _ := json.Marshal(map[string]any{"price": dashPrice{
		AlphaUSD: cache["24h"][len(cache["24h"])-1].Close, TaoUSD: 412.5, Change24h: &chg,
		Pool: "SN25 / TAO", Source: "geckoterminal pool 0-25", FetchedAt: time.Unix(1_762_560_000, 0).UTC().Format(time.RFC3339),
	}})

	code := priceSourcesJS(t) + sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")
	clock := sliceBetween(t, indexHTML, "function clockFormat(", "function clockSet(")
	fmtT := sliceBetween(t, indexHTML, "const fmtTime=s=>{", "/* a window is only late")
	runNode(t, node, escFn+`
const TZ='UTC'; let clockChoice='24h';
`+clock+fmtT+`
let D = `+string(price)+`;
const ARCH = `+string(archiveJSON)+`, CACHE = `+string(cacheJSON)+`;
const mkEl = id => ({id, textContent: '', innerHTML: '', className: '', hidden: false, disabled: false, style: {},
  attrs: {}, dataset: {}, setAttribute(k, v){ this.attrs[k] = v; }, classList: {set: new Set(), contains(c){ return this.set.has(c); }}});
const els = {};
const buttons = ['1h','24h','7d','30d','ALL'].map(r => { const b = mkEl('btn-' + r); b.dataset.r = r; return b; });
const document = {getElementById(id){ return els[id] || (els[id] = mkEl(id)); },
  querySelectorAll(sel){ return sel === '.mk-ranges button' ? buttons : []; }};
let routes = {}, fetched = [];
const fetch = async url => { fetched.push(url); const r = routes[url];
  if (r === undefined) throw Error('unexpected fetch ' + url);
  if (r === 'fail') return {ok: false, status: 503, json: async () => ({})};
  return {ok: true, status: 200, json: async () => JSON.parse(JSON.stringify(r))}; };
`+csvField+code+`
const assert = (ok, msg) => { if (!ok) throw Error(msg); };
const text = id => document.getElementById(id).textContent, html = id => document.getElementById(id).innerHTML;
const count = (s, re) => (s.match(re) || []).length;
const arch = tf => JSON.parse(ARCH[tf]);
const archRoutes = () => { routes = {}; for (const tf of ['5m','1h','1d']) routes['/api/price-archive?timeframe=' + tf] = arch(tf); };
const hours = arch('1h').candles, days = arch('1d').candles;
const lastHour = hours[hours.length - 1].t;

(async () => {
/* quote strip before any candle is loaded: quote values, no session range */
renderMarkets();
assert(text('mk-last') === mkUsd(D.price.alphaUsd) && text('mk-last') !== '—', 'last: ' + text('mk-last'));
assert(text('mk-chg') === '-1.25%' && els['mk-chg'].className === 'mk-v down', 'change: ' + text('mk-chg') + ' ' + els['mk-chg'].className);
assert(text('mk-tao') === '$412.50', 'tao: ' + text('mk-tao'));
assert(text('mk-src') === 'geckoterminal pool 0-25 · SN25 / TAO', 'source: ' + text('mk-src'));
assert(text('mk-fetched') === fmtTime(D.price.fetchedAt) && text('mk-fetched').includes('2025'), 'fetched: ' + text('mk-fetched'));
assert(text('mk-hi') === '—' && text('mk-lo') === '—', 'session range must be a dash before candles load');
assert(text('mk-source') === 'Loading stored intervals…' && els['mk-csv'].disabled, 'loading state: ' + text('mk-source'));
assert(fetched.length === 0, 'the strip alone must not fetch');

/* 24h from the archive: one hourly candle per hour, no gap, no cache request */
MK.now = lastHour + 3600;
archRoutes();
await mkSelect('24h');
let v = MK.view;
assert(v.source === 'archive' && v.rows.length === 24 && v.gaps.length === 0, '24h view: ' + v.source + ' ' + v.rows.length + ' gaps ' + v.gaps.length);
assert(fetched.join() === '/api/price-archive?timeframe=1h', 'fetches: ' + fetched);
assert(text('mk-source').startsWith('Source: stored hourly intervals (1h)'), 'source text: ' + text('mk-source'));
const day = hours.filter(c => c.t >= MK.now - 86400);
assert(text('mk-hi') === mkUsd(Math.max(...day.map(c => c.high))) && text('mk-lo') === mkUsd(Math.min(...day.map(c => c.low))), 'session hi/lo: ' + text('mk-hi') + ' ' + text('mk-lo'));
assert(text('mk-hilo-sub') === 'Last 24h, 24 stored hourly intervals', 'session sub: ' + text('mk-hilo-sub'));
let line = html('mk-chart').match(/class="mk-line" d="([^"]*)"/)[1];
assert(count(line, /M/g) === 1 && count(line, /L/g) === 23, 'continuous line: ' + line);
assert(count(html('mk-chart'), /class="mk-gap"/g) === 0, 'no gap band expected');
assert(count(html('mk-vol'), /class="mk-bar"/g) === 24, 'volume bars');
assert(count(html('mk-xl'), /<span/g) === 5 && count(html('mk-yl'), /<span/g) === 4, 'axis labels');
assert(text('mk-info').startsWith('24 stored intervals, ' + mkIso(day[0].t) + ' to ' + mkIso(lastHour)) && text('mk-info').endsWith('No gaps.'), 'info: ' + text('mk-info'));
assert(!els['mk-csv'].disabled && text('mk-range-last') === mkUsd(day[23].close), 'header: ' + text('mk-range-last'));
assert(buttons.map(b => b.attrs['aria-pressed']).join() === 'false,true,false,false,false', 'pressed: ' + buttons.map(b => b.attrs['aria-pressed']));
/* the readout shows the latest candle until one is chosen */
assert(html('mk-readout').includes('Latest interval') && html('mk-readout').includes(mkIso(lastHour)), 'default readout');

/* keyboard: focus picks the latest, Home/End/arrows/PageUp move, other keys pass */
let prevented = 0; const key = k => mkKey({key: k, preventDefault(){ prevented++; }});
mkFocusIn(); assert(MK.idx === 23, 'focus idx ' + MK.idx);
key('Home'); assert(MK.idx === 0, 'home idx ' + MK.idx);
const c0 = day[0];
for (const want of ['Interval 1 of 24', mkIso(c0.t), fmtTime(c0.t * 1000), mkExact(c0.open), mkExact(c0.high), mkExact(c0.low), mkExact(c0.close), mkVolText(c0.volume), 'hourly stored interval (1h)', 'geckoterminal'])
  assert(html('mk-readout').includes(esc(want)), 'readout misses ' + want + ': ' + html('mk-readout'));
assert(mkExact(0.123456789) === '$0.12345679' && mkExact(null) === '—', 'exact: ' + mkExact(0.123456789));
key('ArrowLeft'); assert(MK.idx === 0, 'clamped at the first candle');
key('ArrowRight'); assert(MK.idx === 1 && html('mk-readout').includes(mkIso(day[1].t)), 'right idx ' + MK.idx);
key('End'); key('PageUp'); assert(MK.idx === 13, 'pageup idx ' + MK.idx);
const before = prevented; key('a'); key('Tab');
assert(prevented === before && MK.idx === 13, 'other keys must pass through');
assert(html('mk-over').includes('class="mk-cur"') && !els['mk-dot'].hidden && els['mk-dot'].style.left.endsWith('%'), 'cursor drawn');
/* the pointer picks the nearest candle */
els['mk-chart'].getBoundingClientRect = () => ({left: 100, width: 500});
mkPointer({clientX: 100}); assert(MK.idx === 0, 'pointer left ' + MK.idx);
mkPointer({clientX: 600}); assert(MK.idx === 23, 'pointer right ' + MK.idx);

/* range switching: 7d is the week of hourly candles, 30d and ALL the daily ones */
fetched = [];
await mkSelect('7d');
assert(MK.idx === -1 && MK.view.rows.length === 168 && MK.view.source === 'archive' && MK.view.gaps.length === 0, '7d view: ' + MK.view.rows.length);
assert(buttons.map(b => b.attrs['aria-pressed']).join() === 'false,false,true,false,false', '7d pressed');
fetched = [];
await mkSelect('30d');
assert(fetched.join() === '/api/price-archive?timeframe=1d,/api/price-archive?timeframe=1h', '30d fetches: ' + fetched);
assert(MK.view.rows.length === 30 && MK.view.step === 86400 && MK.view.gaps.length === 0, '30d view: ' + MK.view.rows.length + ' gaps ' + JSON.stringify(MK.view.gaps));
await mkSelect('ALL');
assert(MK.view.rows.length === days.length && MK.view.x0 === days[0].t && MK.view.x1 === days[days.length - 1].t + 86400, 'ALL view');
assert(text('mk-hi') === mkUsd(Math.max(...day.map(c => c.high))), 'session range stays the hourly 24h on every range');

/* gaps: missing candles break the line and are shaded, a lone candle is a dot */
const holey = arch('1h'); const drop = new Set([10, 12]);
holey.candles = holey.candles.filter((c, i) => !(i >= holey.candles.length - 24 && drop.has(i - (holey.candles.length - 24))));
routes['/api/price-archive?timeframe=1h'] = holey;
await mkSelect('24h');
v = MK.view;
line = html('mk-chart').match(/class="mk-line" d="([^"]*)"/)[1];
assert(v.rows.length === 22 && v.gaps.length === 2, 'gap view: ' + v.rows.length + ' ' + JSON.stringify(v.gaps));
assert(count(line, /M/g) === 3 && line.includes(' h0'), 'gapped line: ' + line);
assert(count(html('mk-chart'), /class="mk-gap"/g) === 2 && count(html('mk-vol'), /class="mk-gap"/g) === 2, 'gap bands in both panes');
assert(text('mk-info').endsWith('2 shaded gaps with no data.'), 'gap info: ' + text('mk-info'));
/* no segment crosses a gap: every point of a run sits outside the shaded bands */
for (const g of v.gaps) for (const c of v.rows) assert(!(c.t > g[0] && c.t < g[1]), 'candle inside a gap');

/* a stale archive leaves the old period empty and shades the missing tail */
MK.now = lastHour + 3600 + 6 * 3600; archRoutes();
await mkSelect('24h');
assert(MK.view.rows.length === 18 && MK.view.gaps.length === 1 && MK.view.gaps[0][1] === MK.now, 'stale tail: ' + JSON.stringify(MK.view.gaps));
MK.now = lastHour + 3600;

/* empty archive: the price cache is shown, labelled, close only */
MK = {arch: {}, hist: {}, view: null, idx: -1, seq: 0, err: '', loadedAt: 0, now: lastHour + 3600};
routes = {'/api/price-archive?timeframe=1h': {timeframe: '1h', stepSeconds: 3600, count: 0, candles: []},
  '/api/price-history?range=24h': CACHE['24h']};
fetched = [];
await mkSelect('24h');
v = MK.view;
assert(fetched.join() === '/api/price-archive?timeframe=1h,/api/price-history?range=24h', 'fallback fetches: ' + fetched);
assert(v.source === 'cache' && v.rows.length === 24 && v.step === 3600, 'cache view: ' + v.source + ' ' + v.rows.length + ' ' + v.step);
assert(text('mk-source').startsWith('Source: the in-memory price cache, interval-end prices only.'), 'cache label: ' + text('mk-source'));
assert(count(html('mk-vol'), /mk-bar/g) === 0 && html('mk-vl').includes('no volume'), 'no volume from the cache');
assert(text('mk-hi') === '—' && text('mk-hilo-sub') === 'No stored hourly interval in the last 24h', 'session from the archive only');
mkFocus(0);
assert(html('mk-readout').includes('interval-end price only, from the price cache') && count(html('mk-readout'), />—</g) === 7, 'cache readout: ' + html('mk-readout'));
let csv = mkCsv(v).split('\r\n');
assert(csv[0] === 'source,timeframe,time_utc,open_usd,high_usd,low_usd,close_usd,volume_usd,price_source,interval_state,source_choice,also_stored,trades,endpoint,validation_status,sources_agreed' && csv.length === 27 && csv[26] === '', 'cache csv shape');
const liveRow = 'live-quote,,' + mkIso(Math.floor(Date.parse(D.price.fetchedAt) / 1000)) + ',,,,' + D.price.alphaUsd + ',,geckoterminal pool 0-25,live quote,,,,,,';
assert(csv[25] === liveRow, 'live quote row names its source: ' + csv[25]);
assert(csv[1] === 'price-cache,,' + mkIso(CACHE['24h'][0].t) + ',,,,' + CACHE['24h'][0].close + ',,geckoterminal,interval-end price from the cache,,,,,,', 'cache csv line: ' + csv[1]);

/* the 1h range has no 5m candles in the fixture archive, so it falls back too */
routes['/api/price-archive?timeframe=5m'] = arch('5m'); routes['/api/price-history?range=1h'] = CACHE['24h'].slice(-12);
await mkSelect('1h');
assert(MK.view.source === 'cache' && MK.view.rows.length === 1 && MK.view.step === 300, '1h from the cache keeps only the last hour: ' + MK.view.rows.length);

/* nothing stored and nothing cached: a message, a dash, no export */
routes['/api/price-history?range=24h'] = [];
MK = {arch: {}, hist: {}, view: null, idx: -1, seq: 0, err: '', loadedAt: 0, now: lastHour + 3600};
await mkSelect('24h');
assert(MK.view.source === 'none' && text('mk-source').startsWith('No stored interval and no cached price'), 'empty: ' + text('mk-source'));
assert(html('mk-chart') === '' && text('mk-range-last') === '—' && els['mk-csv'].disabled && html('mk-readout').includes('—'), 'empty render');
mkKey({key: 'Home', preventDefault(){ throw Error('no candle, nothing to move'); }});

/* a failed archive request is reported and the cache is not asked */
routes = {'/api/price-archive?timeframe=1h': 'fail'}; fetched = [];
MK = {arch: {}, hist: {}, view: null, idx: -1, seq: 0, err: '', loadedAt: 0, now: lastHour + 3600};
await mkSelect('24h');
assert(text('mk-source') === 'Could not load the price archive.' && fetched.length === 1, 'archive failure: ' + text('mk-source') + ' ' + fetched);

/* CSV of the archive range: fixed header, ISO time, quoting and formula guard */
archRoutes(); MK.err = '';
await mkSelect('24h');
csv = mkCsv(MK.view).split('\r\n');
const h0 = day[0];
assert(csv.length === 27 && csv[25] === liveRow && csv[1] === ['price-archive', '1h', mkIso(h0.t), h0.open, h0.high, h0.low, h0.close, h0.volume, 'geckoterminal', 'traded interval', 'only source', '', '', '', '', ''].join(','), 'archive csv: ' + csv[1]);
const odd = {source: 'archive', rows: [{t: h0.t, timeframe: '=1h,"x"', open: 1, high: 2, low: 0.5, close: 1.5, volume: 0, source: '=src'}]};
assert(mkCsv(odd).split('\r\n')[1] === 'price-archive,"\'=1h,""x""",' + mkIso(h0.t) + ',1,2,0.5,1.5,0,\'=src,traded interval,,,,,,','escaping: ' + mkCsv(odd));
assert(mkCsv(null) === MK_FIELDS.join(',') + '\r\n', 'empty csv is the header only');

/* refresh: a new quote redraws the strip, unknown values are a dash, never zero */
D = {price: {...D.price, alphaUsd: D.price.alphaUsd * 2, change24h: null, fetchedAt: '2026-01-01T00:00:00Z'}};
renderMarkets();
assert(text('mk-last') === mkUsd(D.price.alphaUsd) && text('mk-chg') === '—' && els['mk-chg'].className === 'mk-v', 'refreshed strip: ' + text('mk-last'));
assert(text('mk-fetched') === fmtTime('2026-01-01T00:00:00Z'), 'refreshed fetch time');
D = {price: {alphaUsd: 0, taoUsd: 0, change24h: 0, fetchedAt: ''}};
renderMarkets();
for (const id of ['mk-last', 'mk-chg', 'mk-tao', 'mk-src', 'mk-fetched']) assert(text(id) === '—', id + ' without a quote: ' + text(id));
D = {price: {alphaUsd: 0, taoUsd: NaN, change24h: 0, fetchedAt: '2026-01-01T00:00:00Z'}};
renderMarkets();
assert(text('mk-last') === '—' && text('mk-tao') === '—' && text('mk-chg') === '+0.00%', 'zero price must be a dash: ' + text('mk-last'));
/* the candles are asked again only while the page is open and stale */
fetched = []; MK.loadedAt = 0;
renderMarkets(); await Promise.resolve();
assert(fetched.length === 0, 'hidden page must not refetch');
els['section-markets'].classList.set.add('active');
renderMarkets(); await new Promise(r => setTimeout(r, 0));
assert(fetched.length === 1, 'open stale page refetches: ' + fetched);
fetched = []; renderMarkets(); await Promise.resolve();
assert(fetched.length === 0, 'fresh page must not refetch');
})().catch(e => { console.error('FAIL', e); process.exitCode = 1; });
`)
}
