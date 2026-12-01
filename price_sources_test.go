package main

import (
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

/* the shared source helpers that the Markets and price archive scripts use */
func priceSourcesJS(t *testing.T) string {
	t.Helper()
	return sliceBetween(t, indexHTML, "/* ---- price sources ---- */", "/* ---- end price sources ---- */")
}

/* the fixture's clock: 2026-11-28 12:00 UTC */
var srcNow = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

func hourTs(h int) int64 { return time.Date(2026, 11, 28, h, 0, 0, 0, time.UTC).Unix() }

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Final, closed rows with a full USD price are kept. Partial, non-final,
// still-open and priceless rows are dropped, and a carried row keeps its flag.
func TestParseBittensorAICandles(t *testing.T) {
	p, err := parseBittensorAICandles(readFixture(t, "bittensor_ai_candles_1h.json"), 3600, srcNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Candles) != 3 || p.Skipped != 4 || p.Carried != 1 {
		t.Fatalf("got %d candles, %d skipped, %d carried; want 3, 4, 1", len(p.Candles), p.Skipped, p.Carried)
	}
	c := p.Candles[0]
	if c.T != hourTs(6) || c.Source != sourceBittensorAI || c.Open != 0.70 || c.High != 0.76 || c.Low != 0.69 ||
		c.Close != 0.71 || c.Volume != 12.5 || c.Trades == nil || *c.Trades != 3 || c.Carried {
		t.Errorf("first row: %+v", c)
	}
	if !p.Candles[2].Carried || p.Candles[2].T != hourTs(8) {
		t.Errorf("the 08:00 row must be stored as carried: %+v", p.Candles[2])
	}
	for _, c := range p.Candles {
		if c.T >= hourTs(9) {
			t.Errorf("a partial, non-final, open or priceless row was kept: %d", c.T)
		}
	}
	if _, err := parseBittensorAICandles([]byte(`{"data":[{"open_at":"x","close_price_usd":"abc"}]}`), 3600, srcNow); err == nil {
		t.Error("a row with no interval start must be an error")
	}
}

func noSleep(time.Duration) {}

// One row per interval: bittensor.ai before GeckoTerminal, also for the
// newest interval, a traded row over a carried one, and values as stored.
func TestMergeSourcesPreference(t *testing.T) {
	n := func(v int64) *int64 { return &v }
	rows := []priceCandle{
		{T: 100, Source: sourceBittensorAI, Close: 1.0, Trades: n(4)},
		{T: 100, Source: sourceGecko, Close: 1.2},
		{T: 200, Source: sourceGecko, Close: 2.0},
		{T: 300, Source: sourceBittensorAI, Close: 3.0, Carried: true, Trades: n(0)},
		{T: 300, Source: sourceGecko, Close: 3.3},
		{T: 400, Source: sourceBittensorAI, Close: 4.0},
		{T: 400, Source: sourceGecko, Close: 4.4},
	}
	got := mergeSources(rows)
	want := []struct {
		t      int64
		source string
		close  float64
		choice string
	}{
		{100, sourceBittensorAI, 1.0, choicePriority},
		{200, sourceGecko, 2.0, choiceOnly},
		{300, sourceGecko, 3.3, choiceTraded},
		{400, sourceBittensorAI, 4.0, choicePriority},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d rows, want %d", len(got), len(want))
	}
	for i, w := range want {
		g := got[i]
		if g.T != w.t || g.Source != w.source || g.Close != w.close || g.Choice != w.choice {
			t.Errorf("row %d: got %d %s %v %q, want %+v", i, g.T, g.Source, g.Close, g.Choice, w)
		}
	}
	if len(got[0].AlsoStored) != 1 || got[0].AlsoStored[0] != sourceGecko || got[1].AlsoStored != nil {
		t.Errorf("alsoStored: %v / %v", got[0].AlsoStored, got[1].AlsoStored)
	}
	if len(mergeSources(nil)) != 0 || mergeSources(nil) == nil {
		t.Error("an empty archive merges to an empty list")
	}
}

// An archive from before sources were stored is rebuilt with every old row
// named geckoterminal, and the new key accepts a second source.
func TestPriceArchiveSourceMigration(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "old.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE price_candles (timeframe TEXT NOT NULL, ts INTEGER NOT NULL,
		open REAL NOT NULL, high REAL NOT NULL, low REAL NOT NULL, close REAL NOT NULL, volume REAL NOT NULL,
		fetched_at INTEGER NOT NULL, PRIMARY KEY (timeframe, ts))`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO price_candles VALUES ('1h', 3600, 1, 2, 0.5, 1.5, 9, 7200), ('1d', 86400, 1, 1, 1, 1, 1, 90000)`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := ensurePriceArchiveSchema(db); err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
	}
	rows, err := readCandles(db, "1h")
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows %v err %v", rows, err)
	}
	r := rows[0]
	if r.Source != sourceGecko || r.Close != 1.5 || r.Volume != 9 || r.FetchedAt != 7200 || r.Carried || r.Trades != nil {
		t.Errorf("migrated row: %+v", r)
	}
	if _, err := storeSourceCandles(db, sourceBittensorAI, "1h", 3600, []priceCandle{{T: 3600, Close: 1.6}}, time.Unix(100000, 0)); err != nil {
		t.Fatal(err)
	}
	if countCandles(t, db, "1h") != 2 || countCandles(t, db, "1d") != 1 {
		t.Error("the new key must hold one row per source for the same interval")
	}
}

// The endpoint serves merged rows oldest first with their sources, every raw
// row with view=all, and the 4h interval size.
func TestPriceArchiveHandlerSources(t *testing.T) {
	db := priceArchiveDB(t)
	tr := int64(2)
	if _, err := storeSourceCandles(db, sourceBittensorAI, "4h", 14400, []priceCandle{
		{T: 14400 * 3, Close: 3, Trades: &tr}, {T: 14400, Close: 1}, {T: 14400 * 2, Close: 2, Carried: true},
	}, srcNow); err != nil {
		t.Fatal(err)
	}
	if _, err := storeCandles(db, "4h", 14400, []priceCandle{{T: 14400, Close: 1.1}, {T: 14400 * 3, Close: 3.3}}, srcNow); err != nil {
		t.Fatal(err)
	}
	code, _, p := getArchive(t, db, "?timeframe=4h")
	if code != 200 || p.View != "merged" || p.StepSeconds != 14400 || p.Count != 3 ||
		p.Sources[sourceBittensorAI] != 3 || p.Sources[sourceGecko] != 2 {
		t.Fatalf("merged payload: %d %+v", code, p)
	}
	wantSrc := []string{sourceBittensorAI, sourceBittensorAI, sourceBittensorAI}
	for i, c := range p.Candles {
		if c.T != int64(14400*(i+1)) || c.Source != wantSrc[i] || c.Choice == "" {
			t.Errorf("merged %d: %+v", i, c)
		}
	}
	if !p.Candles[1].Carried || p.Candles[1].Choice != choiceOnly {
		t.Errorf("a carried row stays labelled carried: %+v", p.Candles[1])
	}
	_, _, all := getArchive(t, db, "?timeframe=4h&view=all")
	if all.View != "all" || all.Count != 5 {
		t.Fatalf("all payload: %+v", all)
	}
	for i := 1; i < len(all.Candles); i++ {
		a, b := all.Candles[i-1], all.Candles[i]
		if a.T > b.T || (a.T == b.T && a.Source >= b.Source) {
			t.Errorf("view=all order at %d: %d %s then %d %s", i, a.T, a.Source, b.T, b.Source)
		}
	}
	rec := httptest.NewRecorder()
	handlePriceArchive(db)(rec, httptest.NewRequest("GET", "/api/price-archive?timeframe=2h", nil))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "4h") {
		t.Errorf("bad timeframe: %d %s", rec.Code, rec.Body.String())
	}
	var raw map[string]json.RawMessage
	_, raw, _ = getArchive(t, db, "?timeframe=5m")
	if string(raw["candles"]) != "[]" || string(raw["sources"]) != "{}" {
		t.Errorf("empty archive: %s %s", raw["candles"], raw["sources"])
	}
}

// The price stored for an epoch never comes from a carried row, and when two
// sources hold the newest interval the source order decides.
func TestEpochPriceSkipsCarriedAndFollowsSourceOrder(t *testing.T) {
	db := priceArchiveDB(t)
	at := time.Unix(hourTs(10), 0)
	if _, err := storeSourceCandles(db, sourceBittensorAI, "1h", 3600, []priceCandle{
		{T: hourTs(8), Close: 0.8}, {T: hourTs(9), Close: 0.9, Carried: true},
	}, at); err != nil {
		t.Fatal(err)
	}
	p, ok := newestClosedCandle(db, at)
	if !ok || p.Close != 0.8 || p.CandleTs != hourTs(8) {
		t.Fatalf("carried row used: %+v %v", p, ok)
	}
	if _, err := storeSourceCandles(db, sourceBittensorAI, "1h", 3600, []priceCandle{{T: hourTs(7), Close: 0.7}}, at); err != nil {
		t.Fatal(err)
	}
	if _, err := storeCandles(db, "1h", 3600, []priceCandle{{T: hourTs(8), Close: 0.85}}, at); err != nil {
		t.Fatal(err)
	}
	if p, _ := newestClosedCandle(db, at); p.Close != 0.8 {
		t.Errorf("newest interval held by both sources: got %v, want the bittensor.ai 0.8", p.Close)
	}
	if _, err := storeSourceCandles(db, sourceTaostats, "1h", 3600, []priceCandle{{T: hourTs(8), Close: 0.82}}, at); err != nil {
		t.Fatal(err)
	}
	if p, _ := newestClosedCandle(db, at); p.Close != 0.8 {
		t.Errorf("taostats must not beat bittensor.ai: got %v", p.Close)
	}
}

// The 4h range is a Markets control named as 4-hour intervals, carried rows
// are not drawn, the readout and CSV name the source, and the price archive
// CSV carries the source fields.
func TestMarkets4hRangeAndSourceLabels(t *testing.T) {
	if strings.Count(indexHTML, `<button type="button" data-r="90d" aria-pressed="false" aria-label="90 days in 4-hour intervals" onclick="mkSelect('90d')">90D &middot; 4h</button>`) != 1 {
		t.Error("the 90D button must name 4-hour intervals")
	}
	if strings.Count(indexHTML, `data-tf="4h" onclick="paSelect('4h')">4-hour</button>`) != 1 {
		t.Error("the price archive needs a 4-hour button")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	src := priceSourcesJS(t)
	mk := sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */")
	pa := sliceBetween(t, indexHTML, "/* ---- price archive ---- */", "/* ---- end price archive ---- */")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")
	runNode(t, node, escFn+`
const TZ='UTC';
const mkEl = id => ({id, textContent: '', innerHTML: '', className: '', hidden: false, disabled: false, style: {},
  attrs: {}, dataset: {}, setAttribute(k, v){ this.attrs[k] = v; }, classList: {set: new Set(), contains(c){ return this.set.has(c); }, toggle(){}}});
const els = {};
const document = {getElementById(id){ return els[id] || (els[id] = mkEl(id)); }, querySelectorAll(){ return []; }};
`+csvField+src+pa+mk+`
const assert = (ok, msg) => { if (!ok) throw Error(msg); };
const S4 = 14400, t0 = 1764000000 - (1764000000 % S4);
const row = (i, source, extra) => Object.assign({t: t0 + i * S4, timeframe: '4h', source, open: 1, high: 1.2, low: 0.9, close: 1 + i / 100,
  volume: 10, trades: 3, carried: false, choice: 'only source'}, extra || {});
const candles = [row(0, 'bittensor.ai'), row(1, 'bittensor.ai', {choice: 'first in source order', alsoStored: ['geckoterminal']}),
  row(2, 'bittensor.ai', {carried: true, trades: 0}), row(3, 'bittensor.ai'), row(4, 'geckoterminal', {choice: 'traded interval preferred over a carried one', alsoStored: ['bittensor.ai'], trades: null})];
MK.arch['4h'] = {timeframe: '4h', stepSeconds: S4, count: 5, candles, sourceStates: [{source: 'bittensor.ai', state: 'ok'}, {source: 'taostats', state: 'unavailable', detail: 'HTTP 403, Cloudflare 1010'}, {source: 'geckoterminal', state: 'ok'}]};
MK.now = t0 + 5 * S4;
MK_RANGE = '90d'; mkRender();
const v = MK.view;
assert(v.source === 'archive' && v.tf === '4h' && v.rows.length === 4 && v.carried === 1, 'view: ' + JSON.stringify([v.source, v.tf, v.rows.length, v.carried]));
assert(v.rows.every(r => r.t !== t0 + 2 * S4), 'a carried row is drawn');
assert(v.gaps.some(g => g[0] === t0 + 2 * S4 && g[1] === t0 + 3 * S4), 'the carried interval must be a visible gap: ' + JSON.stringify(v.gaps));
const st = els['mk-source'].textContent;
assert(st.startsWith('Source: stored 4-hour intervals (4h)') && !st.includes('hourly') && st.includes('bittensor.ai 3, geckoterminal 1'), 'source text: ' + st);
assert(els['mk-info'].textContent.includes('1 carried interval (no trade) not drawn.'), 'info: ' + els['mk-info'].textContent);
assert(els['mk-readout'].innerHTML.includes('geckoterminal (traded interval preferred over a carried one; also stored: bittensor.ai)'), 'readout: ' + els['mk-readout'].innerHTML);
assert(els['mk-readout'].innerHTML.includes('4-hour stored interval (4h)'), 'kind: ' + els['mk-readout'].innerHTML);
mkFocus(1);
assert(els['mk-readout'].innerHTML.includes('bittensor.ai (first in source order; also stored: geckoterminal)'), 'history readout');
const csv = mkCsv(v).split('\r\n');
assert(csv[0] === 'source,timeframe,time_utc,open_usd,high_usd,low_usd,close_usd,volume_usd,price_source,interval_state,source_choice,also_stored,trades,endpoint,validation_status,sources_agreed', 'mk header: ' + csv[0]);
assert(csv[2].endsWith(',bittensor.ai,traded interval,first in source order,geckoterminal,3,,,') && csv[4].endsWith(',geckoterminal,traded interval,traded interval preferred over a carried one,bittensor.ai,,,,'), 'mk rows: ' + csv[2] + ' / ' + csv[4]);
assert(csv.length === 6, 'carried rows stay out of the chart CSV: ' + csv.length);

/* the price archive card */
PA_TF = '4h'; PA = {timeframe: '4h', stepSeconds: S4, count: 5, candles};
paRender();
assert(els['pa-info'].textContent.startsWith('4 4-hour intervals since') && els['pa-info'].textContent.includes('1 carried interval (no trade) not drawn.'), 'pa info: ' + els['pa-info'].textContent);
assert(paSeries().gaps.length === 1, 'pa gap: ' + JSON.stringify(paSeries().gaps));
assert(els['pa-readout'].innerHTML.includes('<span class="mk-rv">geckoterminal (traded interval preferred'), 'pa readout: ' + els['pa-readout'].innerHTML);
const pcsv = paCsv(candles).split('\r\n');
assert(pcsv[0].endsWith(',fetched_at_utc,source,interval_state,source_choice,also_stored,trades,carried,endpoint,validation_status,sources_agreed'), 'pa header: ' + pcsv[0]);
assert(pcsv[3].endsWith(',bittensor.ai,"carried (no trade, previous price)",only source,,0,true,,,') && pcsv[5].endsWith(',geckoterminal,traded interval,traded interval preferred over a carried one,bittensor.ai,,false,,,'), 'pa rows: ' + pcsv[3] + ' / ' + pcsv[5]);
const detail = els['mk-source-detail'].textContent;
assert(detail.includes('Priority: bittensor.ai, taostats, geckoterminal') && detail.endsWith('Source state: bittensor.ai ok · taostats unavailable (HTTP 403, Cloudflare 1010) · geckoterminal ok.'), 'source detail: ' + detail);
assert(srcVol({source: 'taostats', volume: 5000}) === null && srcVol({source: 'bittensor.ai', volume: 5}) === 5, 'taostats has no interval volume');
assert(srcStates(undefined) === '', 'no states, no text');
assert(srcEsc('<b>') === '&lt;b&gt;' && srcText({source: 'x<y'}) === 'x<y', 'escaping');
`)
}

// The Markets inspector and Payout Report tooltip both name the source and
// state, and show which sources were checked for a missing interval.
func TestPriceGapAndSourceReadouts(t *testing.T) {
	for _, want := range []string{
		`id="mk-provenance" hidden><summary>Archive sources &amp; validation</summary>`,
		`id="mk-readout" aria-live="polite"`,
		`<span id="pa-leg-gap" hidden><i class="mk-sw mk-sw-gap"></i>No stored interval</span>`,
	} {
		if strings.Count(indexHTML, want) < 1 {
			t.Errorf("missing %s", want)
		}
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	src := priceSourcesJS(t)
	mk := sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */")
	pa := sliceBetween(t, indexHTML, "/* ---- price archive ---- */", "/* ---- end price archive ---- */")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")
	runNode(t, node, escFn+`
const TZ='UTC';
const mkEl = id => ({id, textContent: '', innerHTML: '', className: '', hidden: false, disabled: false, style: {},
  attrs: {}, dataset: {}, setAttribute(k, v){ this.attrs[k] = v; }, classList: {set: new Set(), contains(c){ return this.set.has(c); }, toggle(){}}});
const els = {};
const document = {getElementById(id){ return els[id] || (els[id] = mkEl(id)); }, querySelectorAll(){ return []; }};
`+csvField+src+pa+mk+`
const assert = (ok, msg) => { if (!ok) throw Error(msg); };
const H = 3600, t0 = 1764000000 - (1764000000 % H);
const row = (i, source, extra) => Object.assign({t: t0 + i * H, timeframe: '1h', source, open: 1, high: 1.25, low: 0.75, close: 1.123456,
  volume: 10, trades: 2, carried: false, choice: 'only source'}, extra || {});
const candles = [row(0, 'bittensor.ai'), row(1, 'taostats', {trades: null, volume: 0}), row(4, 'geckoterminal'), row(5, 'bittensor.ai')];
const arch = {timeframe: '1h', stepSeconds: H, count: 4, candles,
  coverage: [{source: 'bittensor.ai', rows: 2, firstTs: t0, lastTs: t0 + 5 * H}, {source: 'taostats', rows: 1, firstTs: t0 + H, lastTs: t0 + H}, {source: 'geckoterminal', rows: 0}],
  gaps: [{from: t0 + 2 * H, to: t0 + 3 * H, end: t0 + 4 * H, slots: 2, checked: ['bittensor.ai', 'taostats']}],
  sourceStates: [{source: 'bittensor.ai', state: 'ok'}]};
MK.arch['1h'] = arch; MK.now = t0 + 6 * H; MK_RANGE = '24h'; mkRender();
const st = els['mk-source-detail'].textContent;
assert(st.includes('Coverage: bittensor.ai 2 (') && st.includes('taostats 1 (') && !st.includes('geckoterminal 0') && st.includes('2 expected intervals have no stored row.'), 'coverage: ' + st);
const ro = () => els['mk-readout'].innerHTML;
mkFocus(1);
assert(ro().includes('taostats') && ro().includes('pool snapshot (one sampled price, no trades counted)') && ro().includes('$1.123456') && !ro().includes('High (USD)'), 'taostats sample: ' + ro());
mkFocus(0);
assert(ro().includes('bittensor.ai') && ro().includes('Open (USD)'), 'bittensor.ai interval');
const gi = MK.view.gaps.findIndex(g => g[0] === t0 + 2 * H);
assert(gi >= 0, 'gap: ' + JSON.stringify(MK.view.gaps));
const beforeGapRo = ro();
mkGo({gap: gi});
assert(MK.idx === 0 && MK.gap === -1 && ro() === beforeGapRo, 'markets gap is not an interactive stop: ' + ro());
assert(srcGapChecked({gaps: [{from: 0, end: 10, checked: []}]}, 0, 10) === 'Sources checked: none yet', 'none yet');
assert(srcGapChecked({gaps: []}, 0, 10) === 'Sources checked: not known for this period', 'unknown');
assert(srcState({carried: true, source: 'bittensor.ai'}) === 'carried (no trade, previous price)' && srcState({partial: true}) === 'partial (interval not final)', 'states');

PA_TF = '1h'; PA = arch; paRender();
assert(els['pa-info'].textContent.includes('Coverage: bittensor.ai 2'), 'pa info: ' + els['pa-info'].textContent);
PA_SEL = {idx: 1, gap: -1}; paCursor();
const tip = els['pa-tip'].innerHTML;
assert(tip.includes('Source: taostats') && tip.includes('pool snapshot') && tip.includes('$1.123456'), 'pa tip: ' + tip);
PA_SEL = {idx: -1, gap: 0}; paCursor();
assert(els['pa-readout'].innerHTML.includes('No stored interval') && els['pa-tip'].innerHTML.includes('Sources checked: bittensor.ai, taostats'), 'pa gap: ' + els['pa-tip'].innerHTML);
`)
}

// A 200 that is not a candle list (an error object) is a failed read, not an
// empty answer: recording "no row" for its slots would skip bittensor.ai for
// them after it recovers. A valid empty array is still an answer.
func TestParseBittensorAICandlesRequiresCandleList(t *testing.T) {
	now := time.Unix(hourTs(12), 0)
	step := int64(3600)
	for _, body := range []string{`{"error":"temporarily unavailable"}`, `{"data":null}`, `{}`} {
		if _, err := parseBittensorAICandles([]byte(body), step, now); err == nil {
			t.Errorf("%s: parsed as an answer, want an error", body)
		}
	}
	for _, body := range []string{`{"data":[]}`, `[]`} {
		p, err := parseBittensorAICandles([]byte(body), step, now)
		if err != nil || len(p.Candles) != 0 || len(p.Pending) != 0 {
			t.Errorf("%s: candles %d pending %v err %v, want a valid empty answer", body, len(p.Candles), p.Pending, err)
		}
	}
}
