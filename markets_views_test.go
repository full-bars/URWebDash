package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestMarketsPriceViews(t *testing.T) {
	section := sliceBetween(t, indexHTML, `id="mk-modes"`, `id="mk-view-title"`)
	for _, mode := range []string{"close", "range", "tape", "live"} {
		if strings.Count(section, `data-view="`+mode+`"`) != 1 || !strings.Contains(section, `onclick="mkSelectView('`+mode+`')"`) {
			t.Errorf("missing or miswired %s view button", mode)
		}
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	code := priceSourcesJS(t) + sliceBetween(t, indexHTML, "/* ---- markets ---- */", "/* ---- end markets ---- */")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")
	runNodeAsync(t, node, escFn+`
const assert = require('node:assert/strict');
const modes = ['close','range','tape','live'];
const saved = new Map([['urwebdash.markets.view','constructor']]);
const localStorage = {getItem:k=>saved.get(k), setItem:(k,v)=>saved.set(k,v)};
const elements = new Map();
function el(id){
  if(!elements.has(id)) elements.set(id,{textContent:'',innerHTML:'',hidden:false,disabled:false,attrs:{},
    setAttribute(k,v){ this.attrs[k]=v; }, querySelector(){ return null; },
    getBoundingClientRect(){ return {left:30,width:720}; }});
  return elements.get(id);
}
const buttons = modes.map(view=>Object.assign(el(view),{dataset:{view}}));
const range90=Object.assign(el('range-90'),{dataset:{r:'90d'}});
const document = {getElementById:el, querySelectorAll:s=>s==='#mk-modes button'?buttons:s==='#mk-ranges button'?[range90]:[]};
const TZ='UTC';
let requests=[], liveResponse;
const fetch = async url => {
  requests.push(url);
  assert.equal(url,'/api/price-live?watch=1');
  return {ok:liveResponse!==null,status:503,json:async()=>liveResponse};
};
`+csvField+code+`
const html = id => el(id).innerHTML, text = id => el(id).textContent;
const key = k => mkKey({key:k,preventDefault(){}});
const contains = (value,want) => assert.ok(value.includes(want), 'missing '+want+' in '+value);
const marks = cls => (html('mk-chart').match(new RegExp('class="'+cls+'"','g'))||[]).length;
const readout = () => html('mk-readout');
const pointAt = t => 30+720*(t-MK.view.x0)/(MK.view.x1-MK.view.x0);
const hover = t => mkPointer({clientX:pointAt(t),pointerType:'mouse'});
const tile = i => mkPointer({target:{closest:()=>({dataset:{mkStop:String(i)}})}});
const H=3600, start=Date.UTC(2030,4,14)/1000, end=start+24*H;
const plus={source:'bittensor.ai',open:1,high:1.9,low:.25,close:1.12345678912345,volume:0,trades:12,
  disputed:true,agreed:1,compared:2,alsoStored:['geckoterminal']};
const minus={source:'geckoterminal',open:1.6,high:1.65,low:1.1,close:1.2,volume:321.23456789};
const flat={source:'geckoterminal',open:1.5,high:1.9,low:1.4,close:1.5,volume:30};
const pool={source:'taostats',open:1.42,high:1.42,low:1.42,close:1.42,volume:0};
const rpc={...flat,source:'bittensor-rpc (Archive A)',endpoint:'Archive A'};
const sampleRows=[flat,minus,flat,pool,{...flat,open:null},rpc,plus,{...flat,open:1.5,close:1.50000003}];
const candles=[];
for(let i=0;i<24;i++) if(i!==8) candles.push({...(sampleRows[i]||flat),t:start+i*H,timeframe:'1h',carried:i===9});
const arch={timeframe:'1h',stepSeconds:H,candles,gaps:[{from:start+8*H,end:start+10*H,checked:['bittensor.ai']}]};
MK.arch['1h']=arch; MK.now=end+119;
const overlap={t:start+12*H,close:1.68,source:'bittensor-rpc (Archive A)',endpoint:'Archive A',block:34};
const head={t:end+10,close:1.692345678912345,source:'bittensor-rpc (Archive B)',endpoint:'Archive B',block:35};
const fallback={t:end+35,close:1.71,source:'geckoterminal pool 0-25'};

(async()=>{
  liveResponse={points:[overlap,head,fallback],intervalSeconds:5,pool:{active:'Archive B',standby:'Archive A'}};
  await mkLoadLive();
  assert.deepEqual(requests,['/api/price-live?watch=1']);
  requests=[];
  assert.equal(MK_MODE,'close','invalid preference must fall back to the default');
  assert.equal(MK.view.x1,end,'an open bucket must not appear as a missing completed interval');
  const rawCSV=mkCsv(MK.raw);
  contains(rawCSV,',bittensor.ai,traded interval,,geckoterminal,12,,disputed,1/2');
  contains(rawCSV,',bittensor-rpc (Archive A),traded interval,,,,Archive A,');
  contains(rawCSV,',"live tail point (one quote, not a closed interval) at block #35",,,,Archive B,,');
  for(const [i,mode] of modes.entries()){
    mkSelectView(mode);
    assert.deepEqual(buttons.map(b=>b.attrs['aria-pressed']),modes.map((_,j)=>String(i===j)));
    assert.equal(el('mk-price-card').attrs['data-view'],mode);
    assert.ok(text('mk-view-title')&&text('mk-grain')&&text('mk-meaning')&&html('mk-legend'));
    assert.equal(mkCsv(MK.raw),rawCSV,'every view has the same range export');
    assert.equal(MK_RANGE,'24h');
    assert.equal(el('mk-csv').disabled,false);
    assert.equal(range90.attrs['aria-label'],mode==='live'?'90 days':'90 days in 4-hour intervals');
    if(mode==='live') continue;
    contains(text('mk-source'),'/api/price-archive');
    assert.ok(MK.view.rows.every(c=>!c.live));
    const gap=MK.view.stops.findIndex(s=>s.t===start+8*H&&s.gap!=null);
    assert.ok(gap>0,'gap still tracked for visible mark and footer/legend');
    const beforeGapRow=MK.view.rows.findIndex(c=>c.t===start+7*H);
    key('Home');
    for(let j=0;j<beforeGapRow;j++) key('ArrowRight');
    contains(readout(),mkIso(start+7*H));
    key('ArrowRight');
    contains(readout(),mkIso(start+10*H));
    assert.ok(!readout().includes('No stored interval'),'keyboard skips missing intervals');
    key('ArrowLeft');
    contains(readout(),mkIso(start+7*H));
    const locked=readout();
    if(mode==='tape') tile(gap); else hover(start+9*H);
    assert.equal(readout(),locked,'pointer over gap leaves readout unchanged');
    assert.equal(MK.gap,-1,'gap is never selected');
    assert.equal(el('mk-tip').hidden,true,'pointer over gap produces no tooltip');
    if(mode!=='tape') assert.equal(html('mk-over'),'','pointer over gap produces no crosshair');
  }
  assert.deepEqual(requests,[],'changing view must not fetch');
  assert.equal(saved.get('urwebdash.markets.view'),'live');
  mkSelectView('__proto__');
  assert.equal(MK_MODE,'live');

  /* Live keeps observations that coincide with archive time and never draws volume. */
  assert.deepEqual(MK.view.rows.map(c=>c.t),[overlap.t,head.t,fallback.t]);
  assert.equal(marks('mk-quote'),3);
  assert.equal(marks('mk-wick'),0);
  assert.ok(!html('mk-vol').includes('mk-bar'));
  contains(text('mk-source'),'/api/price-live');
  contains(text('mk-info'),'Active RPC: Archive B · Warm standby: Archive A.');
  key('Home');
  contains(readout(),mkIso(overlap.t));
  const overlapReadout=readout();
  hover((overlap.t+head.t)/2);
  assert.equal(MK.gap,-1);
  assert.equal(readout(),overlapReadout,'hovering live gap leaves readout unchanged');
  assert.equal(html('mk-over'),'','hovering live gap produces no crosshair');
  assert.equal(el('mk-tip').hidden,true,'hovering live gap produces no tooltip');
  hover(head.t);
  for(const want of ['RPC endpoint','Archive B at block #35',head.source,mkIso(head.t),'$1.692345678912345']) contains(readout(),want);
  assert.ok(!readout().includes('Close (USD)')&&!readout().includes('volume'));
  key('ArrowRight');
  contains(readout(),fallback.source);
  assert.ok(!readout().includes('RPC endpoint'),'fallback must not inherit an endpoint');
  liveResponse=null; await mkLoadLive();
  contains(text('mk-info'),'Could not refresh live quotes.');
  assert.equal(MK.view.rows.length,3,'last response is kept on failure');
  key('End');
  contains(readout(),fallback.source);
  MK.now+=5; mkRender();
  contains(readout(),fallback.source);

  mkSelectView('range');
  assert.equal(marks('mk-wick'),MK.view.rows.length-2,'sample and missing open must not get OHLC');
  assert.equal(marks('mk-sample'),2);
  assert.equal(marks('mk-open'),marks('mk-wick'));
  assert.equal(marks('mk-close'),marks('mk-wick'));
  assert.ok(html('mk-vol').includes('class="mk-zero-vol"'),'reported zero is a mark');
  key('Home'); key('ArrowRight'); key('ArrowRight');
  contains(readout(),'Pool sample (USD)');
  assert.ok(!readout().includes('High (USD)'));
  key('ArrowRight');
  contains(readout(),'Complete range not available');
  key('ArrowRight');
  contains(readout(),'RPC endpoint</span><span class="mk-rv">Archive A');
  key('ArrowRight');
  for(const want of ['$1.12345678912345','$1.9','$0.25','$0','disputed: sources differ','1 of 2 sources agree'])
    contains(readout(),want);
  contains(text('mk-source-detail'),'Priority: bittensor.ai, taostats, geckoterminal.');

  mkSelectView('tape');
  assert.equal(MK.tapePage,1);
  mkTapeStep(-1);
  assert.equal(MK.tapePage,0);
  contains(html('mk-tape'),'−25.00%');
  contains(html('mk-tape'),'+12.35%');
  contains(html('mk-tape'),'+&lt;0.01%');
  contains(html('mk-tape'),'0.00%');
  contains(html('mk-tape'),'No move data');
  contains(html('mk-tape'),'Gap');
  key('Home');
  contains(readout(),'Fell · −25.00%');
  key('ArrowRight');
  contains(readout(),'Unchanged · 0.00%');
  key('ArrowRight');
  contains(readout(),'Move unavailable');
  assert.ok(!readout().includes('Open (USD)'));
  key('End');
  assert.equal(MK.tapePage,1);

  /* With no archive records, a cached close is neither OHLC nor a live quote. */
  MK.arch['1h']={...arch,candles:[]}; MK.hist['24h']=[{t:end-25,close:1.2123456789012}];
  mkSelectView('range');
  assert.deepEqual([marks('mk-wick'),marks('mk-sample')],[0,1]);
  assert.equal(el('mk-lane').hidden,true);
  contains(text('mk-source'),'/api/price-history');
  contains(readout(),'$1.2123456789012');
  assert.ok(!readout().includes('End (UTC)'));
  mkSelectView('tape');
  contains(html('mk-tape'),'Close only');
  contains(readout(),'Move unavailable');

  MK.hist['24h']=[]; liveResponse={points:[],intervalSeconds:5};
  await mkLoadLive();
  for(const mode of modes){
    mkSelectView(mode); mkFocusIn();
    contains(readout(),mode==='live'?'No live quotes in this range.':'No stored interval');
    assert.equal(el('mk-csv').disabled,true);
    assert.equal(MK.view.rows.length,0);
  }
  console.log('__node_done__');
})().catch(e=>{ console.error(e); process.exitCode=1; });
`)
}
