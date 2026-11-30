package main

import (
	"os/exec"
	"testing"
)

// Async answers outlived their request. The trend percentage could be printed
// under another range's name (and stayed on "… range" after a failure), a stale
// price-archive failure could print over a chart that had already drawn, the TAO
// dashboard could inject an old current quote into the middle of the live tail,
// and the header printed whatever percentage it held under the current range.
func TestFrontendRangeRaces(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	page := readPage(t)

	spark := funcBody(t, page, "function sparkPct(") +
		funcBody(t, page, "function sparkHeader(") +
		funcBody(t, page, "function sparkHeaderPaint(") +
		funcBody(t, page, "async function renderPriceSpark(")
	price := funcBody(t, page, "function quoteFetchedText(") + funcBody(t, page, "function renderPrice(")
	pa := funcBody(t, page, "function paLoad(")
	tao := sliceBetween(t, page, "/* ---- markets ---- */", "/* ---- end markets ---- */") +
		sliceBetween(t, page, "/* ---- tao markets ---- */", "/* ---- end tao markets ---- */")

	runNodeAsync(t, node, pageFormatters(t, page)+`
const assert=(ok,msg)=>{ if(!ok) throw Error(msg); };
assert.equal=(a,b,msg)=>{ if(a!==b) throw Error(msg+' (got '+JSON.stringify(a)+' want '+JSON.stringify(b)+')'); };
assert.ok=(ok,msg)=>{ if(!ok) throw Error(msg); };
assert.notEqual=(a,b,msg)=>{ if(a===b) throw Error(msg+' (both '+JSON.stringify(a)+')'); };
const els={};
const mkEl=id=>({id,textContent:'',className:'',hidden:false,disabled:false,style:{},attrs:{},dataset:{},
  setAttribute(k,v){this.attrs[k]=v;},
  getAttribute(k){return this.attrs[k]===undefined?null:this.attrs[k];},
  querySelectorAll(){return [];},
  classList:{set:new Set(),add(c){this.set.add(c)},remove(c){this.set.delete(c)},contains(c){return this.set.has(c)},toggle(c,on){on?this.set.add(c):this.set.delete(c)}}});
const document={hidden:false,getElementById(id){return els[id]||(els[id]=mkEl(id))},querySelectorAll(){return [];}};
const window={};
let priceRange='24h', sparkSeq=0, sparkLoading='';
let D={price:{}};
const money=v=>'$'+v;
const localStorage={getItem(){return null},setItem(){}};
const setTimeout=()=>0;
/* price archive state (normally declared on the page) */
let PA=null, PA_TF='1d', PA_SEL={idx:-1,gap:-1}, paSeq=0, renders=0;
function paRender(){ renders++; }

/* a controllable fetch: each call returns a promise the test resolves by hand */
const pending=[];
globalThis.fetch=url=>new Promise((res,rej)=>pending.push({url,res,rej}));
const okRes=data=>({ok:true,status:200,json:async()=>data});

`+spark+price+pa+tao+`

(async()=>{
  /* 1. 7D then 30D: the late 7D answer must not relabel the 30D chart. */
  priceRange='7d';
  const p7=renderPriceSpark();
  assert.equal(els['alpha-change'].textContent,'… 7d','range click must show the pending range');
  priceRange='30d';
  const p30=renderPriceSpark();
  pending[1].res(okRes([{close:1},{close:2}]));
  await p30;
  assert.equal(window.__sparkPct.range,'30d','the 30d answer must own the percentage');
  assert.ok(els['alpha-change'].textContent.endsWith('% 30d'),'header labels 30d: '+els['alpha-change'].textContent);
  const drawn=els['alpha-spark-line'].attrs.points;
  assert.ok(drawn&&drawn.length>0,'the 30d line was drawn');
  pending[0].res(okRes([{close:5},{close:5}]));
  await p7;
  assert.equal(window.__sparkPct.range,'30d','a late 7d answer overwrote the 30d percentage');
  assert.ok(els['alpha-change'].textContent.endsWith('% 30d'),'a late 7d answer relabelled the header: '+els['alpha-change'].textContent);
  assert.equal(els['alpha-spark-line'].attrs.points,drawn,'a late 7d answer redrew the 30d chart');

  /* 2. A failed fetch must clear the pending label instead of stranding it. */
  priceRange='1h';
  const pf=renderPriceSpark();
  assert.equal(els['alpha-change'].textContent,'… 1h','pending label for 1h');
  pending[2].rej(new Error('boom'));
  await pf;
  assert.notEqual(els['alpha-change'].textContent,'… 1h','the loading label survived a failed fetch');
  assert.ok(!window.__sparkPct||window.__sparkPct.range!=='1h','a failed range must not own a percentage');

  /* 3. An older failure must not clear a newer successful range. */
  priceRange='7d';
  const pOld=renderPriceSpark();
  priceRange='30d';
  const pNew=renderPriceSpark();
  pending[4].res(okRes([{close:3},{close:4}]));
  await pNew;
  pending[3].rej(new Error('late boom'));
  await pOld;
  assert.equal(window.__sparkPct.range,'30d','a late failure replaced the newer range');
  assert.ok(els['alpha-change'].textContent.endsWith('% 30d'),'a late failure relabelled the header: '+els['alpha-change'].textContent);

  /* 4. The quote strip prints a percentage only under its own range. */
  window.__sparkPct={pct:1.5,range:'24h'};
  priceRange='7d';
  D={price:{fetchedAt:'2030-01-02T07:30:00Z',alphaUsd:1,marketCapUsd:2,taoUsd:3,change24h:2.5}};
  sparkLoading='';
  renderPrice();
  assert.equal(els['alpha-change'].textContent,'+2.50% 24h','a 24h percentage must not be labelled 7d: '+els['alpha-change'].textContent);
  priceRange='24h';
  renderPrice();
  assert.equal(els['alpha-change'].textContent,'+1.50% 24h','the matching range keeps its percentage: '+els['alpha-change'].textContent);
  priceRange='7d';
  sparkLoading='7d';
  renderPrice();
  assert.equal(els['alpha-change'].textContent,'… 7d','the pending label must not be clobbered by the 15s refresh');

  /* 5. A stale price-archive failure must not print over a newer chart. */
  const pa1=paLoad();
  PA_TF='1h';
  const pa2=paLoad();
  pending[6].res(okRes({timeframe:'1h',candles:[{t:1}]}));
  await pa2;
  assert.equal(PA.timeframe,'1h','the newer archive answer was stored');
  pending[5].rej(new Error('HTTP 500'));
  await pa1;
  assert.equal(PA.timeframe,'1h','an older archive failure replaced the newer data');
  assert.notEqual(document.getElementById('pa-info').textContent,'Could not load the price archive.','an older archive failure printed over the newer chart');

  PA_TF='24h';
  const pa3=paLoad();
  pending[7].rej(new Error('HTTP 500'));
  await pa3;
  assert.equal(document.getElementById('pa-info').textContent,'Could not load the price archive.','a current archive failure must still be reported');

  /* the same timeframe twice: only the newest answer may land */
  PA_TF='1d';
  const pa4=paLoad();
  const pa5=paLoad();
  pending[9].res(okRes({timeframe:'1d',marker:'new'}));
  await pa5;
  pending[8].res(okRes({timeframe:'1d',marker:'old'}));
  await pa4;
  assert.equal(PA.marker,'new','a late duplicate answer replaced the newest chart');

  /* 6. TAO current is injected only when it is newer than the tail. */
  let now=1764331200;
  TAO.arch={};
  TAO.live=[{t:now-300,close:2.0,source:'coingecko'},{t:now-240,close:2.2,source:'coingecko'}];
  TAO.current={t:now-600,close:1.9,source:'coingecko'};
  let v=taoView('1h',now);
  assert.ok(!v.quotes.some(p=>p.t===now-600),'a stale current quote was injected into the live tail');
  assert.equal(v.quotes.length,2,'the stale current created a phantom point');

  TAO.current={t:now-120,close:2.5,source:'coingecko'};
  v=taoView('1h',now);
  assert.ok(v.quotes.some(p=>p.t===now-120),'a newer changed current quote must join the tail');
  assert.equal(v.quotes[v.quotes.length-1].t,now-120,'the newer current must sort last');

  TAO.current={t:now-120,close:2.2,source:'coingecko'};
  v=taoView('1h',now);
  assert.ok(!v.quotes.some(p=>p.t===now-120),'an unchanged quote is not a new observation');

  Date.now=()=>now*1000;
  console.log('__node_done__');
})().catch(e=>{ console.error(e); process.exitCode=1; });
`)
}
