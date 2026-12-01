package main

import (
	"os/exec"
	"testing"
)

// A quiet market still advances the live check clock. The SN25 Live Quotes card
// used to draw that unchanged interval as a growing "no quote" gap while its own
// bar said "Last checked: fresh", and the legend's held entry was unreachable
// because the view never carried one. The extension is held, not missing, and
// the redraw key must cover it so a heartbeat alone repaints the chart.
func TestMarketsLiveHeldExtension(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	code := priceSourcesJS(t) + sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")

	runNode(t, node, escFn+`
const assert=require('node:assert/strict');
const TZ='UTC';
const els={};
const mkEl=id=>({id,textContent:'',innerHTML:'',className:'',hidden:false,disabled:false,style:{},attrs:{},dataset:{},
  clientWidth:800,
  setAttribute(k,v){this.attrs[k]=v;},
  querySelectorAll(){return [];},
  classList:{set:new Set(),add(...c){c.forEach(x=>this.set.add(x))},remove(...c){c.forEach(x=>this.set.delete(x))},contains(c){return this.set.has(c)},toggle(c,on){on?this.set.add(c):this.set.delete(c)}}});
const document={hidden:false,getElementById(id){return els[id]||(els[id]=mkEl(id))},querySelectorAll(){return [];}};
const window={matchMedia(){return {matches:false};}};
const localStorage={getItem(){return null;},setItem(){}};
let D={price:{}};
`+csvField+code+`

const now=1764331200; /* 2025-11-28 12:00 UTC */
MK.now=now;
const quotes=[
  {t:now-300,close:1.02,source:'bittensor-rpc (OnFinality)',endpoint:'OnFinality',block:7},
  {t:now-240,close:1.03,source:'bittensor-rpc (OnFinality)',endpoint:'OnFinality',block:8},
];
MK.live=quotes;
MK.interval=5;

/* 1. The check clock is 60 s past the last quote: held, not a trailing gap. */
MK.lastCheckedTs=now-60; MK.lastChangedTs=now-240;
let raw=mkView('1h',now), v=mkPresent(raw,'live');
assert.equal(v.rows.length,2,'rows must stay the two real quotes');
assert.ok(v.held,'a quote held through the newer check must set held');
assert.equal(v.held.from,now-240,'held starts at the last real quote');
assert.equal(v.held.to,now-60,'held ends at the check time');
assert.equal(v.held.close,1.03,'held carries the last real close');
assert.equal(v.gaps.length,0,'a held extension must not be drawn as a missing-quote gap: '+JSON.stringify(v.gaps));
assert.equal(v.x1,now-60,'the plot ends at the held check, not the empty window edge');
assert.ok(mkLegend(v).includes('Held extension'),'legend must name the held extension: '+mkLegend(v));
assert.ok(mkLegend(v).includes('current quote held; not a new quote'),'legend must label held as not a new quote');

/* 2. The redraw key covers the held state: same rows, new check time repaints. */
const keyHeld=mkChartKey(v);
assert.notEqual(keyHeld,mkChartKey({...v,held:null}),'held state missing from the redraw key');
assert.notEqual(keyHeld,mkChartKey({...v,held:{from:now-240,to:now-30,close:1.03}}),'a moved held end must repaint');

/* 3. The held extension draws, and never reaches the quote-time strip or CSV. */
mkDrawTime(v);
const chart=els['mk-chart'].innerHTML;
assert.equal((chart.match(/class="mk-live-held"/g)||[]).length,1,'held extension not drawn: '+chart);
assert.equal((chart.match(/class="mk-live-held-ring"/g)||[]).length,1,'held marker ring missing');
assert.ok(!chart.includes('mk-live-head-pulse'),'the normal live head must not double the held marker');
assert.equal((els['mk-vol'].innerHTML.match(/mk-time-mark/g)||[]).length,2,'held extension must not add a strip tick');
const csv=mkCsv(raw).trim().split('\r\n');
assert.ok(!csv.some(l=>l.includes(mkIso(now-60))),'held check time must not appear in CSV');

/* 4. A check at or before the last quote is not held. */
MK.lastCheckedTs=now-240;
raw=mkView('1h',now); v=mkPresent(raw,'live');
assert.equal(v.held,null,'an unchanged check clock must not invent a held extension');
assert.equal(v.gaps.length,1,'without a held extension the trailing gap is honest again');

/* 5. Stale live data is never held (it would hide a real outage). */
MK.lastCheckedTs=now-60;
MK.live=[{t:now-7200,close:1.01,source:'bittensor-rpc (OnFinality)'}];
raw=mkView('1h',now); v=mkPresent(raw,'live');
assert.equal(v.stale,true,'fixture must be stale');
assert.equal(v.held,null,'stale live data must not be held');

console.log('ok');
`)
}
