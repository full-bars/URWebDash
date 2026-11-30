package main

import (
	"os/exec"
	"testing"
)

// freshnessHarness loads the clock helpers and the served-bytes formatters the
// freshness texts use. runNode pins the process zone to America/Los_Angeles.
func freshnessHarness(t *testing.T) (string, string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	clock := sliceBetween(t, indexHTML, "const TZ=", "/* a window is only late")
	sv := sliceBetween(t, indexHTML, "function svBytes(", "function svDayStart(")
	return node, `const localStorage={getItem(){return null},setItem(){}};
const assert=(b,m)=>{if(!b)throw Error(m)};
` + clock + sv + funcBody(t, indexHTML, "function svEpochWindow(")
}

func TestServedTopLast24hBounds(t *testing.T) {
	node, code := freshnessHarness(t)
	runNode(t, node, code+funcBody(t, indexHTML, "function servedTopHTML(")+`
/* 23:30 local on one day to 23:30 local on the next, so the window crosses midnight */
const from=Date.UTC(2030,0,2,7,30), to=from+24*3600e3;
let D={epochs:[],served:{block:{asOfMillis:to,blockStartMillis:from-3*86400e3,blockBytes:5e9,blockEpoch:7,epoch:null},
  total:{bytes:9e9},last24h:{bytes:1234567890,fromMillis:from,toMillis:to}}};
const card=html=>{const m=html.match(/data-sv="top-24">([^<]*)<\/div><div[^>]*>([^<]*)</); assert(m,'no last-24h card'); return {v:m[1],sub:m[2]};};
for(const [mode,start,end] of [['24h','01-01 23:30','01-02 23:30'],['12h','01-01 11:30 PM','01-02 11:30 PM'],['auto','01-01 23:30','01-02 23:30']]){
  clockChoice=mode;
  const c=card(servedTopHTML(D));
  assert(c.v===svBytes(1234567890),mode+': value changed: '+c.v);
  assert(c.sub==='Counted between '+start+' and '+end+' '+svTz(),mode+': '+c.sub);
}
D.served.last24h=null;
const c=card(servedTopHTML(D));
assert(c.v==='—','absent value must stay a dash: '+c.v);
assert(c.sub==='No sample from a day earlier in this week is available','absent text: '+c.sub);
`)
}

func TestQuoteFetchedText(t *testing.T) {
	node, code := freshnessHarness(t)
	runNode(t, node, code+funcBody(t, indexHTML, "function quoteFetchedText(")+
		funcBody(t, indexHTML, "function sparkPct(")+
		funcBody(t, indexHTML, "function sparkHeader(")+
		funcBody(t, indexHTML, "function sparkHeaderPaint(")+
		funcBody(t, indexHTML, "function renderPrice(")+`
let sparkLoading='', sparkSeq=0, priceRange='';
const els={}; for(const id of ['alpha-price','alpha-mcap','tao-price','alpha-change','price-fetched']) els[id]={};
const document={getElementById(id){return els[id]}};
const window={}; const money=v=>'$'+v;
const at='2030-01-02T07:30:00Z';
for(const [mode,want] of [['12h','Jan 1, 2030, 11:30:00 PM'],['24h','Jan 1, 2030, 23:30:00']]){
  clockChoice=mode;
  const got=quoteFetchedText(at);
  assert(got.startsWith('Quote fetched '+want+' ('),mode+': '+got);
  assert(got.includes('cached quote')&&got.includes('trend chart'),mode+' must name the cached quote: '+got);
}
for(const bad of ['not-a-time','',null,undefined]) assert(quoteFetchedText(bad)==='Quote time unavailable.','invalid '+bad+': '+quoteFetchedText(bad));
let D={price:{fetchedAt:at,alphaUsd:1,marketCapUsd:2,taoUsd:3,change24h:null}};
renderPrice();
assert(els['price-fetched'].textContent.startsWith('Quote fetched '),'strip line not set: '+els['price-fetched'].textContent);
D={price:{fetchedAt:'garbage',alphaUsd:1,marketCapUsd:2,taoUsd:3,change24h:null}};
renderPrice();
assert(els['price-fetched'].textContent==='Quote time unavailable.','invalid quote time shown: '+els['price-fetched'].textContent);
`)
}
