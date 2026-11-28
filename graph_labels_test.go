package main

import (
	"os/exec"
	"strings"
	"testing"
)

// Every chart says what it shows, what its axes mean, and what a mark means on
// hover or keyboard focus. The gap bands and the volume bars carry their own
// on-chart labels, so the notes below a chart are not the only explanation.
func TestIndexHTML_GraphLabels(t *testing.T) {
	markets := sliceBetween(t, indexHTML, `<div id="section-markets" class="section">`, `<div id="section-payouts" class="section">`)
	archive := sliceBetween(t, indexHTML, `<div class="chart-container pa-card">`, `<div id="section-webhook" class="section">`)
	for name, c := range map[string]struct {
		text string
		want []string
	}{
		"markets": {markets, []string{
			`<span class="chart-title">SN25 <span class="mk-a">&alpha;</span> price</span>`,
			`<i class="mk-sw mk-sw-line"></i>Price at interval end, USD</span>`,
			`<span id="mk-leg-gap" hidden><i class="mk-sw mk-sw-gap"></i>No stored interval</span>`,
			`<i class="mk-sw mk-sw-bar"></i>Pool volume, USD &middot; reported, not liquidity</span>`,
			`id="mk-xcap"`, `id="mk-tip"`,
			`onblur="mkLeave(true)"`, `onpointerleave="mkLeave(false)"`,
		}},
		"archive": {archive, []string{
			`<span class="chart-title">Price archive</span>`,
			`id="pa-plot" tabindex="0" role="group"`,
			`aria-describedby="pa-readout" onkeydown="paKey(event)" onfocus="paFocusIn()"`,
			`<i class="mk-sw mk-sw-line"></i>Price at interval end, USD</span>`,
			`<span id="pa-leg-gap" hidden><i class="mk-sw mk-sw-gap"></i>No stored interval</span>`,
			`id="pa-cap"`, `id="pa-tip"`, `id="pa-readout" aria-live="polite"`,
		}},
	} {
		for _, w := range c.want {
			if strings.Count(c.text, w) != 1 {
				t.Errorf("%s: want exactly one %q", name, w)
			}
		}
	}
	panel := funcBody(t, indexHTML, "function servedPanelHTML(")
	for _, w := range []string{`<div class="srvd-k">Served per week</div>`, `<div class="srvd-k">Transfer rate</div>`} {
		if !strings.Contains(panel, w) {
			t.Errorf("served panel: missing chart title %q", w)
		}
	}
	tp := funcBody(t, indexHTML, "function tpPanels(")
	for _, w := range []string{`<h3>When traffic flows</h3>`, `<h3>This week vs. last week</h3>`, `<h3>Traffic by day &amp; hour</h3>`} {
		if !strings.Contains(tp, w) {
			t.Errorf("traffic panels: missing chart title %q", w)
		}
	}
	/* no served or traffic mark keeps a hover-only native tooltip */
	served := sliceBetween(t, indexHTML, "function svChart(", "function svSetWeeks(")
	traffic := sliceBetween(t, indexHTML, "function tpClock(", "function tpPanels(")
	for name, text := range map[string]string{"served": served, "traffic": traffic} {
		if strings.Contains(text, `title="`) || strings.Contains(text, `<title>`) {
			t.Errorf("%s charts still use a hover-only title tooltip", name)
		}
	}
	if !strings.Contains(indexHTML, ".ct-tip{position:fixed;") {
		t.Error("the shared chart tip has no style")
	}
}

// The Markets chart: the gap band is a keyboard and pointer stop whose readout
// and tip say there is no data, and an interval shows its exact pool volume.
func TestMarketsGapAndVolumeReadout(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	code := priceSourcesJS(t) + sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */")
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")
	runNode(t, node, escFn+`
const TZ='UTC';
const mkEl = id => ({id, textContent: '', innerHTML: '', className: '', hidden: false, disabled: false, style: {},
  attrs: {}, dataset: {}, setAttribute(k, v){ this.attrs[k] = v; }, classList: {set: new Set(), contains(c){ return this.set.has(c); }}});
const els = {};
const document = {activeElement: null, getElementById(id){ return els[id] || (els[id] = mkEl(id)); }, querySelectorAll(){ return []; }};
function prCsvField(v){ return v==null?'':String(v); }
`+code+`
const assert = (ok, msg) => { if (!ok) throw Error(msg); };
const H = 3600, now = 1800000000 - (1800000000 % H);
/* 24 hourly intervals ending now, with hours 10 and 11 missing */
const candles = [];
for (let k = 0; k < 24; k++) if (k !== 10 && k !== 11) {
  const t = now - (24 - k) * H, p = 0.5 + k / 1000;
  candles.push({t, timeframe: '1h', open: p, high: p, low: p, close: p, volume: 1234.56 + k});
}
MK.now = now; MK.arch['1h'] = {timeframe: '1h', stepSeconds: H, count: candles.length, candles};
mkRender();
const v = MK.view, ro = () => els['mk-readout'].innerHTML, tip = () => els['mk-tip'];
assert(v.rows.length === 22 && v.gaps.length === 1, 'view: ' + v.rows.length + ' rows, ' + v.gaps.length + ' gaps');
assert(els['mk-leg-gap'].hidden === false, 'the gap legend shows when a gap is drawn');
assert(els['mk-xcap'].textContent === 'Time axis: interval start, UTC. Right axis: price in USD.', 'x caption: ' + els['mk-xcap'].textContent);
assert(ro().includes('Latest interval') && ro().includes('Pool volume, USD (reported, not liquidity)') && tip().hidden, 'default readout, no tip');

/* keyboard: from the tenth interval, ArrowRight lands on the gap, then on the next interval */
let prevented = 0; const key = k => mkKey({key: k, preventDefault(){ prevented++; }});
mkFocusIn(); key('Home');
for (let k = 0; k < 9; k++) key('ArrowRight');
assert(MK.idx === 9 && MK.gap === -1, 'tenth interval: ' + MK.idx);
const c9 = v.rows[9];
assert(!tip().hidden && tip().innerHTML.includes('Pool volume, USD ' + mkVolText(c9.volume)) && tip().innerHTML.includes(esc(mkExact(c9.close))), 'interval tip: ' + tip().innerHTML);
assert(mkVolText(c9.volume) === '$1,243.56', 'exact volume: ' + mkVolText(c9.volume));
key('ArrowRight');
assert(MK.gap === 0, 'ArrowRight stops on the gap: ' + MK.gap);
assert(ro().includes('No stored interval') && ro().includes('No data for this period') && ro().includes('Sources checked:') && ro().includes(mkIso(v.gaps[0][0]) + ' to ' + mkIso(v.gaps[0][1])), 'gap readout: ' + ro());
assert(!ro().includes('$') && (ro().match(/>—</g) || []).length === 3, 'a gap has no value, only dashes: ' + ro());
assert(!tip().hidden && tip().innerHTML.includes('No stored interval') && tip().innerHTML.includes('Sources checked:'), 'gap tip: ' + tip().innerHTML);
assert(els['mk-over'].innerHTML.includes('class="mk-gapon"') && els['mk-vover'].innerHTML.includes('class="mk-gapon"') && els['mk-dot'].hidden, 'gap highlight in both panes');
key('ArrowRight');
assert(MK.gap === -1 && MK.idx === 10 && v.rows[10].t === v.gaps[0][1], 'after the gap: ' + MK.idx);
key('ArrowLeft'); assert(MK.gap === 0, 'ArrowLeft returns to the gap');

/* pointer: inside the band picks the gap, outside picks the nearest interval */
els['mk-chart'].getBoundingClientRect = () => ({left: 0, width: 1000});
const xOf = t => (t - v.x0) / (v.x1 - v.x0) * 1000;
mkLeave(true);
mkPointer({clientX: xOf((v.gaps[0][0] + v.gaps[0][1]) / 2)});
assert(MK.gap === 0 && ro().includes('No data for this period'), 'pointer in the gap');
mkPointer({clientX: xOf(v.rows[0].t)});
assert(MK.gap === -1 && MK.idx === 0, 'pointer on an interval: ' + MK.idx);
/* leaving resets to the latest interval and hides the tip, unless focus stays */
document.activeElement = els['mk-plot'];
mkLeave(false); assert(MK.idx === 0, 'focus keeps the choice');
document.activeElement = null;
mkLeave(false); assert(MK.idx === -1 && MK.gap === -1 && tip().hidden, 'leave resets');

/* no gap: the gap legend hides */
const full = [];
for (let k = 0; k < 24; k++) { const t = now - (24 - k) * H; full.push({t, timeframe: '1h', open: 1, high: 1, low: 1, close: 1, volume: null}); }
MK.arch['1h'] = {timeframe: '1h', stepSeconds: H, count: full.length, candles: full};
mkRender();
assert(MK.view.gaps.length === 0 && els['mk-leg-gap'].hidden === true, 'gap legend hides with no gap');
/* an unknown volume is a dash, never zero */
mkFocus(0);
assert(els['mk-readout'].innerHTML.includes('Pool volume, USD (reported, not liquidity)</span><span class="mk-rv">—<') && tip().innerHTML.includes('Pool volume, USD —'), 'unknown volume: ' + tip().innerHTML);
`)
}

// The Payout Report price archive chart has the same focus model as Markets.
func TestPriceArchiveFocusReadout(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	code := priceSourcesJS(t) + sliceBetween(t, indexHTML, "/* ---- price archive ---- */", "/* ---- end price archive ---- */")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	runNode(t, node, `
const els = {};
const document = {activeElement: null, getElementById(id){ return els[id] || (els[id] = {textContent: '', innerHTML: '', hidden: false, style: {}}); }, querySelectorAll(){ return []; }};
`+csvField+code+`
const assert = (ok, msg) => { if (!ok) throw Error(msg); };
const H = 3600, t0 = 1700000000 - (1700000000 % H);
const c = (t, close) => ({t, timeframe: '1h', open: close, high: close, low: close, close, volume: 98765.4321, fetchedAt: t + H});
PA_TF = '1h';
PA = {timeframe: '1h', stepSeconds: H, count: 4, candles: [c(t0, 0.25), c(t0 + H, 0.3), c(t0 + 5 * H, 0.31), c(t0 + 6 * H, 0.32)]};
paRender();
const ro = () => els['pa-readout'].innerHTML, tip = () => els['pa-tip'];
assert((els['pa-chart'].innerHTML.match(/class="pa-gap"/g) || []).length === 1, 'one gap band: ' + els['pa-chart'].innerHTML);
assert(els['pa-leg-gap'].hidden === false, 'gap legend shows');
assert(els['pa-cap'].textContent.startsWith('Time axis: interval start') && els['pa-cap'].textContent.includes('price in USD'), 'axis caption: ' + els['pa-cap'].textContent);
assert(ro().includes('Newest interval') && ro().includes('$0.32') && tip().hidden, 'default readout: ' + ro());

let prevented = 0; const key = k => paKey({key: k, preventDefault(){ prevented++; }});
paFocusIn(); assert(PA_SEL.idx === 3, 'focus picks the newest');
key('Home'); key('ArrowRight');
assert(PA_SEL.idx === 1 && ro().includes('Interval 2 of 4') && ro().includes('Pool volume, USD (reported, not liquidity)') && ro().includes('$98,765.43'), 'interval readout: ' + ro());
assert(!tip().hidden && tip().innerHTML.includes('Pool volume, USD $98,765.43') && tip().innerHTML.includes('Interval end $0.3'), 'interval tip: ' + tip().innerHTML);
key('ArrowRight');
assert(PA_SEL.gap === 0 && ro().includes('No stored interval') && ro().includes('No data for this period'), 'gap readout: ' + ro());
assert(ro().includes(paIso(t0 + 2 * H) + ' to ' + paIso(t0 + 5 * H)) && !tip().hidden && tip().innerHTML.includes('No stored interval'), 'gap span and tip');
assert(els['pa-chart'].innerHTML.includes('class="pa-gapon"'), 'gap highlight');
key('ArrowRight'); assert(PA_SEL.idx === 2 && PA_SEL.gap === -1, 'past the gap');
const before = prevented; key('a'); assert(prevented === before, 'other keys pass');

els['pa-chart'].getBoundingClientRect = () => ({left: 0, width: 600});
paPointer({clientX: 300}); assert(PA_SEL.gap === 0, 'pointer in the gap: ' + JSON.stringify(PA_SEL));
paPointer({clientX: 0}); assert(PA_SEL.idx === 0, 'pointer on the first interval');
paLeave(false); assert(PA_SEL.idx === -1 && tip().hidden, 'leave resets');

PA = {timeframe: '1h', stepSeconds: H, count: 0, candles: []};
paRender();
assert(ro().includes('—') && els['pa-leg-gap'].hidden === true && els['pa-cap'].textContent === '', 'empty archive: ' + ro());
`)
}

// Served and traffic charts: a legend, an axis caption, and a value on every
// mark that the shared tip shows on hover and on focus. The bar charts are one
// tab stop each, and the arrow keys move between bars.
func TestServedAndTrafficChartLabels(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	t.Setenv("TZ", "UTC")
	code := sliceBetween(t, indexHTML, "function EPR(", "function servedPanelHTML(")
	tips := sliceBetween(t, indexHTML, "/* ---- chart tips ----", "/* ---- end chart tips ---- */")
	runNode(t, node, `process.env.TZ='UTC'; let clockChoice='24h'; const window={innerWidth:800, listeners:{}, addEventListener(n,f){ this.listeners[n]=f; }};
let D={epochs:[]};`+funcBody(t, indexHTML, "function clockFormat(")+code+`
const assert=(b,m)=>{if(!b)throw Error(m)};
const count=(s,re)=>(s.match(re)||[]).length;
const H=3600000, start=Date.UTC(2030,0,6);
const iv=(from,to,bytes,kind='interval')=>({fromMillis:from,toMillis:to,bytes,bytesPerSec:bytes/((to-from)/1000),kind});

/* transfer rate: legend, axis caption, a value and a tab index on every mark */
const rate=svChart([iv(start,start+H,3600),iv(start+H,start+2*H,0,'rollover'),iv(start+2*H,start+3*H,7200)],'all');
assert(rate.includes('Transfer rate per measured interval (bar height, per second)') && rate.includes('<i class="srvd-sw srvd-sw-gap"></i>Not measured'),'rate legend');
assert(rate.includes('<span>Interval time, '),'rate axis caption');
assert(rate.includes('data-ctgroup') && count(rate,/data-tip="/g)===3 && count(rate,/tabindex="0"/g)===1 && count(rate,/tabindex="-1"/g)===2,'rate marks: '+rate);
assert(rate.includes('no data for this period (new week, not measured)'),'rate gap value');
assert(!svChart([iv(start,start+H,3600)],'all').includes('Not measured'),'no gap legend without a gap');

/* weekly: legend for full and running weeks, a value on every bar */
const weeks=svWeeksChart([{startMillis:start-7*86400000,bytes:5e9,partial:false},{startMillis:start,bytes:2e9,partial:true}],'all');
assert(weeks.includes('Bytes served per week (bar height)') && weeks.includes('Running week, so far'),'weekly legend');
assert(count(weeks,/data-tip="Week of [^"]* served/g)===2 && weeks.includes(' so far') && count(weeks,/tabindex="0"/g)===1 && weeks.includes('data-ctgroup'),'weekly marks: '+weeks);
assert(weeks.includes('<span>week of '),'weekly axis');

/* clock, heatmap, comparison: legends, and a value on every focusable mark */
const ivs=[iv(start-7*86400000,start-7*86400000+H,100),iv(start,start+H,150)];
const data=tpBuckets(ivs,start+3*H);
const clock=tpClock(data);
assert(clock.includes('Rate by local hour (wedge length)') && clock.includes('Busiest hour') && clock.includes('No measurements'),'clock legend');
assert(count(clock,/<path [^>]*tabindex="0"[^>]*data-tip="/g)===24 && clock.includes('no data for this period'),'clock marks');
const heat=tpHeatmap(data);
assert(heat.includes('Lower rate') && heat.includes('Higher rate') && heat.includes('<span>Day / hour</span>'),'heatmap legend and axis');
assert(count(heat,/class="tp-cell[^"]*"[^>]*tabindex="0"[^>]*data-tip="/g)===count(heat,/class="tp-cell/g) && heat.includes(': no data for this period'),'heatmap marks');
const cmp=tpComparison(ivs,start+H);
assert(cmp.includes('Bar height: bytes served per local day, in matched hours.') && cmp.includes('Last week') && cmp.includes('This week') && cmp.includes('No matched hours'),'comparison legend');
assert(count(cmp,/<rect [^>]*tabindex="0"[^>]*data-tip="/g)===2,'comparison marks');
window.__tpMode='delta';
assert(tpComparison(ivs,start+H).includes('The line is no difference.'),'delta caption');
window.__tpMode=undefined;

/* the shared tip: focus shows the value of the mark, arrows move within a group */
const listeners={};
const mk=(tip,group)=>({tip,attrs:{tabindex:'-1','data-tip':tip},getAttribute(k){return this.attrs[k]},setAttribute(k,v){this.attrs[k]=v},
  closest(sel){return sel==='[data-tip]'?this:sel==='[data-ctgroup]'?group:null},focus(){document.activeElement=this;listeners.focusin({target:this})},
  getBoundingClientRect(){return {left:100,top:200,width:10,bottom:240}}});
const group={querySelectorAll(){return marks}};
const marks=[mk('a: 1 B',group),mk('b: no data for this period',group),mk('c: 3 B',group)];
let tipEl=null;
const document={activeElement:null,body:{appendChild(e){tipEl=e}},getElementById(id){return id==='ct-tip'?tipEl:null},
  createElement(){return {style:{},hidden:false,offsetWidth:120,offsetHeight:30,setAttribute(){}}},
  addEventListener(n,f){listeners[n]=f}};
`+tips+`
marks[2].attrs.tabindex='0';
marks[2].focus();
assert(tipEl&&!tipEl.hidden&&tipEl.textContent==='c: 3 B','focus shows the tip: '+(tipEl&&tipEl.textContent));
assert(tipEl.style.top==='162px' && tipEl.style.left==='45px','tip sits above the mark: '+tipEl.style.left+' '+tipEl.style.top);
let prevented=0; const key=k=>listeners.keydown({key:k,target:document.activeElement,preventDefault(){prevented++}});
key('ArrowLeft');
assert(document.activeElement===marks[1] && tipEl.textContent==='b: no data for this period','arrow moves focus and the tip');
assert(marks.map(m=>m.attrs.tabindex).join()==='-1,0,-1','roving tab index: '+marks.map(m=>m.attrs.tabindex));
key('Home'); assert(document.activeElement===marks[0],'home');
key('End'); assert(document.activeElement===marks[2],'end');
const before=prevented; key('Tab'); assert(prevented===before,'Tab passes through');
listeners.focusout({}); assert(tipEl.hidden,'blur hides the tip');
listeners.pointerover({target:marks[0]}); assert(!tipEl.hidden && tipEl.textContent==='a: 1 B','hover shows the tip');
document.activeElement=null; listeners.pointerout({target:marks[0],relatedTarget:null}); assert(tipEl.hidden,'pointer out hides the tip');
`)
}
