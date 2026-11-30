package main

import (
	"encoding/json"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The Trade mix card sits on the Markets page with its legend before the rows,
// says that the windows overlap and that counts are transactions, and loads
// with the page and on refresh.
func TestIndexHTML_TradeMixWiring(t *testing.T) {
	card := sliceBetween(t, indexHTML, `<div class="chart-container mk-card tf-card" id="tf-card">`, `<div id="section-payouts" class="section">`)
	markets := sliceBetween(t, indexHTML, `<div id="section-markets" class="section">`, `<div id="section-payouts" class="section">`)
	if !strings.Contains(markets, card) {
		t.Fatal("the Trade mix card must be inside the Markets section")
	}
	for _, want := range []string{
		`<span class="chart-title">Trade mix &middot; buys and sells</span>`,
		`<i class="mk-sw tf-sw-buy"></i>Buys</span><span><i class="mk-sw tf-sw-sell"></i>Sells</span>`,
		`The windows overlap: the last 24 hours include the last hour. Do not add the rows together.`,
		`The counts are transactions. They do not show dollars`,
		`It is not liquidity.`,
		`id="tf-readout" aria-live="polite"`,
		`id="tf-plot" tabindex="0"`,
		`onkeydown="tfKey(event)"`,
		`id="tf-hreadout" aria-live="polite"`,
		`<span id="tf-leg-gap" hidden><i class="mk-sw mk-sw-gap"></i>No snapshot</span>`,
		`Neighbouring bars cover overlapping time. Do not add them together.`,
		`The pool reports only the current windows, so no older history exists.`,
	} {
		if strings.Count(card, want) != 1 {
			t.Errorf("card: want exactly one %q", want)
		}
	}
	if l, r := strings.Index(card, `id="tf-legend"`), strings.Index(card, `id="tf-rows"`); l < 0 || r < 0 || l > r {
		t.Error("the legend must come before the rows")
	}
	for _, w := range tradeFlowWindows {
		if strings.Count(card, `onclick="tfWindow('`+w+`')"`) != 1 {
			t.Errorf("missing window button %s", w)
		}
	}
	for _, want := range []string{
		"function mkOpen(){ if(typeof tfOpen==='function') tfOpen(); mkRender(); mkLoadLive(); return mkLoad(); }",
		"  mkRender();\n  if(typeof renderTradeFlow==='function') renderTradeFlow();\n",
		".tf-sw-buy{background:#4ade80}.tf-sw-sell{background:#ED8FFF}",
		"@media (max-width:600px){.tf-row{grid-template-columns:1fr auto}",
	} {
		if strings.Count(indexHTML, want) != 1 {
			t.Errorf("index.html: want exactly one %q", want)
		}
	}
	code := sliceBetween(t, indexHTML, "/* ---- trade mix ---- */", "/* ---- end trade mix ---- */")
	for name, text := range map[string]string{"card": card, "script": code} {
		low := strings.ToLower(text)
		for _, banned := range []string{"forecast", "predict", "interpolat", "smooth", "average", "networkname", "canvas", "bittensor", "candle", "session"} {
			if strings.Contains(low, banned) {
				t.Errorf("%s mentions %q", name, banned)
			}
		}
		bare := regexp.MustCompile(`&#\d+;`).ReplaceAllString(text, "")
		if m := regexp.MustCompile(`\$\d|\b0\.\d{3,}|\b20\d\d-\d\d`).FindString(bare); m != "" {
			t.Errorf("%s carries a literal value or date: %s", name, m)
		}
	}
}

func TestTradeMixPageLogic(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	db := tradeFlowDB(t)
	var status, calls int32 = 200, 0
	tradeFlowServer(t, &status, &calls)
	base := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)
	get := func(now time.Time, q string) string {
		code, body := tradeFlowGet(t, db, now, q)
		if code != 200 {
			t.Fatalf("%s: HTTP %d %s", q, code, body)
		}
		return body
	}
	empty := get(base, "?window=h1")
	if _, err := fetchTradeFlow(db, base.Add(5*time.Second)); err != nil {
		t.Fatal(err)
	}
	one := get(base.Add(time.Minute), "?window=h1")
	/* snapshots at minutes 0-2 and 5-6: minutes 3 and 4 were never fetched */
	for _, m := range []int{1, 2, 5, 6} {
		if _, err := fetchTradeFlow(db, base.Add(time.Duration(m)*time.Minute+7*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	end := base.Add(7 * time.Minute)
	h24 := get(end, "?window=h24")
	week := get(end, "?window=h24&hours=168")
	fixture, _ := json.Marshal(tradeFlowFixtureValues(t))

	code := sliceBetween(t, indexHTML, "/* ---- trade mix ---- */", "/* ---- end trade mix ---- */")
	markets := sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */")
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")
	clock := sliceBetween(t, indexHTML, "function clockFormat(", "function clockSet(")
	fmtT := sliceBetween(t, indexHTML, "const fmtTime=s=>{", "/* a window is only late")
	runNodeAsync(t, node, escFn+`
const TZ='UTC'; let clockChoice='24h';
`+clock+fmtT+`
let D = {price: {}};
const EMPTY = `+empty+`, ONE = `+one+`, H24 = `+h24+`, WEEK = `+week+`, FIX = `+string(fixture)+`;
const mkEl = id => ({id, textContent: '', innerHTML: '', className: '', hidden: false, disabled: false, style: {},
  attrs: {}, dataset: {}, tagName: 'DIV', setAttribute(k, v){ this.attrs[k] = v; },
  classList: {set: new Set(), contains(c){ return this.set.has(c); }, toggle(c, on){ on ? this.set.add(c) : this.set.delete(c); }}});
const els = {}, rowEls = {};
const winButtons = ['m5','m15','m30','h1','h6','h24'].map(w => { const b = mkEl('w-' + w); b.tagName = 'BUTTON'; b.dataset.w = w; return b; });
const spanButtons = [1, 24, 168].map(h => { const b = mkEl('h-' + h); b.tagName = 'BUTTON'; b.dataset.h = String(h); return b; });
let rowsBuilt = 0;
const document = {activeElement: null, getElementById(id){ return els[id] || (els[id] = mkEl(id)); },
  querySelectorAll(sel){
    if (sel === '.tf-row') return [...(els['tf-rows'] ? els['tf-rows'].innerHTML.matchAll(/data-w="([^"]+)"/g) : [])]
      .map(m => { const e = rowEls[m[1]] || (rowEls[m[1]] = mkEl('row-' + m[1])); e.dataset.w = m[1]; e.classList.set.add('tf-row'); return e; });
    if (sel === '.tf-card [data-w]') return winButtons;
    if (sel === '.tf-card [data-h]') return spanButtons;
    return [];
  }};
let routes = {}, fetched = [];
const fetch = async url => { fetched.push(url); const r = routes[url];
  if (r === undefined) throw Error('unexpected fetch ' + url);
  if (r === 'fail') return {ok: false, status: 503, json: async () => ({})};
  return {ok: true, status: 200, json: async () => JSON.parse(JSON.stringify(r))}; };
`+markets+code+`
const assert = (ok, msg) => { if (!ok) throw Error(msg); };
const text = id => document.getElementById(id).textContent, html = id => document.getElementById(id).innerHTML;
const count = (s, re) => (s.match(re) || []).length;
const share = w => w.buys + w.sells ? (Math.round(w.buys / (w.buys + w.sells) * 1000) / 10) + '% buys' : 'no transactions';
const n = v => v.toLocaleString('en-US');

(async () => {
/* before the first load: a loading line, no rows, a dash readout */
renderTradeFlow();
assert(text('tf-source') === 'Loading the trade mix…' && html('tf-rows') === '', 'loading: ' + text('tf-source'));
assert(html('tf-readout').includes('—') && fetched.length === 0, 'the hidden page must not fetch');

/* nothing stored: an honest empty state in both parts */
routes['/api/trade-flow?window=h1&hours=24'] = EMPTY;
await tfOpen();
assert(EMPTY.latest === null && EMPTY.history.length === 0, 'empty fixture');
assert(text('tf-source').startsWith('No snapshot is stored yet.') && html('tf-rows') === '', 'empty rows: ' + text('tf-source'));
assert(text('tf-hsource') === 'Not enough history to draw yet. 0 snapshots are stored for this window in the last day. The chart appears once two are stored.', 'empty history: ' + text('tf-hsource'));
assert(html('tf-chart') === '' && html('tf-yl') === '' && html('tf-hreadout').includes('—'), 'empty chart');

/* one snapshot: every window has a row, the chart still waits for a second */
routes['/api/trade-flow?window=h1&hours=24'] = ONE; TF.now = ONE.latest.t + 60;
await tfLoad();
assert(count(html('tf-rows'), /class="tf-row"/g) === 6, 'six rows: ' + html('tf-rows'));
const order = [...html('tf-rows').matchAll(/data-w="([^"]+)"/g)].map(m => m[1]).join();
assert(order === 'm5,m15,m30,h1,h6,h24', 'row order: ' + order);
for (const [w, f] of Object.entries(FIX)) {
  const row = html('tf-rows').split('data-w="' + w + '"')[1].split('class="tf-row"')[0];
  for (const want of [n(f.Buys) + ' buys', n(f.Sells) + ' sells', share({buys: f.Buys, sells: f.Sells}), n(f.UniqueTraders) + ' unique traders', mkVolText(f.Volume) + ' reported volume', TF_LABELS[w]])
    assert(row.includes(esc(want)), w + ' row misses ' + want + ': ' + row);
  const tot = f.Buys + f.Sells;
  if (tot) assert(row.includes('class="tf-b" style="width:' + Math.round(f.Buys / tot * 10000) / 100 + '%"') &&
    row.includes('class="tf-s" style="width:' + Math.round(f.Sells / tot * 10000) / 100 + '%"'), w + ' bar: ' + row);
  else assert(!row.includes('class="tf-b"') && !row.includes('class="tf-s"'), w + ' with no transactions draws no bar');
}
assert(text('tf-hsource').startsWith('Not enough history to draw yet. 1 snapshot is stored'), 'one snapshot: ' + text('tf-hsource'));
assert(text('tf-source').includes(mkIso(ONE.latest.t)), 'snapshot time: ' + text('tf-source'));

/* hover and focus show the exact values of one window; leaving restores the default */
const before = rowsBuilt;
tfPick('h24');
const f = FIX.h24;
for (const want of ['Last 24 hours', mkIso(ONE.latest.t), n(f.Buys), n(f.Sells), share({buys: f.Buys, sells: f.Sells}), n(f.Buyers), n(f.Sellers), n(f.UniqueTraders), mkVolText(f.Volume), 'Buy share', 'Unique traders'])
  assert(html('tf-readout').includes(esc(want)), 'readout misses ' + want + ': ' + html('tf-readout'));
assert(rowEls.h24.classList.contains('on') && !rowEls.h1.classList.contains('on'), 'picked row is marked');
/* a redraw keeps the row nodes (and so keyboard focus) when nothing changed */
const rowsNow = html('tf-rows'); els['tf-rows'].innerHTML = rowsNow + '<!--kept-->';
renderTradeFlow();
assert(html('tf-rows').endsWith('<!--kept-->') && rowEls.h24.classList.contains('on'), 'rows must not be rebuilt on an unchanged refresh');
els['tf-rows'].innerHTML = rowsNow;
document.activeElement = rowEls.h6; tfRowsLeave();
assert(TF.pick === 'h6' && html('tf-readout').includes('Last 6 hours'), 'leaving with focus on a row keeps that row');
document.activeElement = null; tfRowsLeave();
assert(TF.pick === null && html('tf-readout').includes('Hover or focus a row'), 'leaving clears the readout');
tfPick('m5');
assert(html('tf-readout').includes('no transactions') || FIX.m5.Buys + FIX.m5.Sells > 0, 'zero window says no transactions');

/* stored history: one bar per snapshot, sells stacked on buys, the missing minutes shaded */
fetched = [];
routes['/api/trade-flow?window=h24&hours=24'] = H24; TF.now = H24.latest.t + 60;
await tfWindow('h24');
assert(fetched.join() === '/api/trade-flow?window=h24&hours=24', 'window fetch: ' + fetched);
assert(winButtons.map(b => b.attrs['aria-pressed']).join() === 'false,false,false,false,false,true', 'window pressed');
let v = TF.view;
assert(v.rows.length === 5 && H24.history.every((p, i) => i === 0 || p.t > H24.history[i - 1].t), 'history oldest first: ' + v.rows.length);
assert(v.gaps.length === 2 && v.gaps[1][0] === v.rows[2].t + 60 && v.gaps[1][1] === v.rows[3].t, 'gaps: ' + JSON.stringify(v.gaps));
const bars = s => count(s, /M/g);
const hb = html('tf-chart').match(/class="tf-hb" d="([^"]*)"/)[1], hs = html('tf-chart').match(/class="tf-hs" d="([^"]*)"/)[1];
assert(bars(hb) === (f.Buys ? 5 : 0) && bars(hs) === (f.Sells ? 5 : 0), 'bars: ' + bars(hb) + ' ' + bars(hs));
assert(count(html('tf-chart'), /class="mk-gap"/g) === 2 && !els['tf-leg-gap'].hidden, 'gap bands and legend');
const top = Math.max(2, Math.ceil((f.Buys + f.Sells) * 1.25));
assert(html('tf-yl').includes('>' + n(top) + '<') && html('tf-yl').includes('>0<') && count(html('tf-xl'), /<span/g) === 5, 'axes: ' + html('tf-yl'));
assert(text('tf-htitle') === 'Stored history · Last 24 hours, buys and sells as reported each minute', 'title: ' + text('tf-htitle'));
assert(text('tf-xcap').startsWith('Time axis: snapshot minute, UTC. Right axis: transactions in the window.'), 'xcap: ' + text('tf-xcap'));
assert(text('tf-hinfo') === '5 snapshots, ' + mkIso(v.rows[0].t) + ' to ' + mkIso(v.rows[4].t) + '. 2 shaded periods with no snapshot.', 'info: ' + text('tf-hinfo'));
assert(html('tf-hreadout').includes('Latest snapshot') && html('tf-hreadout').includes(esc(mkIso(v.rows[4].t))), 'default history readout');

/* keyboard: focus picks the latest, Home is the first missing period, arrows move */
let prevented = 0; const key = k => tfKey({key: k, preventDefault(){ prevented++; }});
tfFocusIn(); assert(TF.idx === 4, 'focus idx ' + TF.idx);
key('Home'); assert(TF.gap === 0 && html('tf-hreadout').includes('No snapshot') && !els['tf-tip'].hidden, 'home is the leading gap');
key('ArrowRight'); assert(TF.idx === 0 && TF.gap === -1, 'first snapshot');
for (const want of ['Snapshot 1 of 5', mkIso(v.rows[0].t), 'Last 24 hours', n(f.Buys), n(f.Sells), n(f.Buyers), n(f.Sellers), n(f.UniqueTraders), mkVolText(f.Volume), share({buys: f.Buys, sells: f.Sells})])
  assert(html('tf-hreadout').includes(esc(want)), 'history readout misses ' + want + ': ' + html('tf-hreadout'));
assert(html('tf-tip').includes('Buys ' + n(f.Buys) + ', sells ' + n(f.Sells)), 'tip: ' + html('tf-tip'));
key('ArrowRight'); key('ArrowRight'); key('ArrowRight');
assert(TF.gap === 1 && html('tf-hreadout').includes(esc(mkIso(v.gaps[1][0]))), 'middle gap: ' + TF.gap);
key('End'); assert(TF.idx === 4, 'end idx ' + TF.idx);
const p0 = prevented; key('a'); assert(prevented === p0 && TF.idx === 4, 'other keys pass through');
/* the pointer picks the nearest snapshot or the missing period under it */
els['tf-chart'].getBoundingClientRect = () => ({left: 0, width: 1000});
tfPointer({clientX: 1000 * (v.rows[3].t + 30 - v.x0) / (v.x1 - v.x0)}); assert(TF.idx === 3, 'pointer snapshot ' + TF.idx);
tfPointer({clientX: 1000 * (v.rows[3].t - 90 - v.x0) / (v.x1 - v.x0)}); assert(TF.gap === 1, 'pointer gap ' + TF.gap);
tfLeave(false); assert(TF.idx === -1 && TF.gap === -1 && els['tf-tip'].hidden, 'leave resets');

/* the last hour shows the same snapshots with no leading gap from a day ago */
routes['/api/trade-flow?window=h24&hours=1'] = {...H24, hours: 1};
await tfSpan(1);
assert(TF.view.rows.length === 5 && TF.view.x0 === TF.now - 3600 && text('tf-hsource').endsWith('in the last hour.'), 'hour span: ' + text('tf-hsource'));
/* a week of history uses the same bars; the span buttons follow */
routes['/api/trade-flow?window=h24&hours=168'] = WEEK;
await tfSpan(168);
assert(spanButtons.map(b => b.attrs['aria-pressed']).join() === 'false,false,true' && TF.view.rows.length === 5, 'week span');
assert(text('tf-hsource').endsWith('in the last week.'), 'week source: ' + text('tf-hsource'));

/* a failed fetch is named and the last stored snapshot stays */
routes['/api/trade-flow?window=h24&hours=168'] = {...WEEK, lastError: 'trade flow: HTTP 503', lastAttempt: WEEK.latest.t + 90};
await tfLoad();
assert(text('tf-source').includes('The last fetch failed at ' + fmtTime((WEEK.latest.t + 90) * 1000) + ', so the rows show the last stored snapshot.'), 'fail: ' + text('tf-source'));
assert(!text('tf-source').includes('503'), 'the raw error stays out of the page');
routes['/api/trade-flow?window=h24&hours=168'] = 'fail';
await tfLoad();
assert(text('tf-source').endsWith('Could not load the trade mix.') && count(html('tf-rows'), /tf-row/g) === 6, 'load failure keeps rows: ' + text('tf-source'));

/* the panel refetches at most once a minute, and only while the page is open */
fetched = []; TF.loadedAt = 0;
renderTradeFlow(); await Promise.resolve();
assert(fetched.length === 0, 'hidden page must not refetch');
els['section-markets'].classList.set.add('active');
routes['/api/trade-flow?window=h24&hours=168'] = WEEK;
renderTradeFlow(); await new Promise(r => setTimeout(r, 0));
assert(fetched.length === 1, 'open stale page refetches: ' + fetched);
fetched = []; renderTradeFlow(); await Promise.resolve();
assert(fetched.length === 0, 'fresh page must not refetch');
console.log('__node_done__');
})().catch(e => { console.error('FAIL', e); process.exitCode = 1; });
`)
}
