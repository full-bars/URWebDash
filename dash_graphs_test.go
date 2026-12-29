package main

import (
	"os/exec"
	"testing"
)

// Each new graph draws from sample data without NaN or undefined, and a gap
// longer than 36 hours is spread over the days it covers without losing bytes.
func TestNewGraphsRenderAndSpreadGaps(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	runNode(t, node, `const assert=(b,m)=>{ if(!b) throw Error(m); };
const window={}, document={querySelector:()=>null}, svNextDay=ms=>ms+864e5;
const svBytes=v=>Math.round(v)+' B', svTime=v=>'t'+v, tpHour=h=>h+':00';
`+sliceBetween(t, indexHTML, "function svSw(", "function svFill(")+
		funcBody(t, indexHTML, "function svBuckets(")+funcBody(t, indexHTML, "function tpRace(")+
		funcBody(t, indexHTML, "function tpWeekStart(")+`
const D=864e5, start=Date.UTC(2026,11,20);
const ivs=Array.from({length:30},(_,i)=>({kind:'interval',fromMillis:start+i*36e5,toMillis:start+(i+1)*36e5,bytes:1e9+i,bytesPerSec:3e5+i}));
const weeks=[{startMillis:start-7*D,bytes:2e13},{startMillis:start,bytes:3e12,partial:true}];
const days=[2,1,0].map(k=>({start:start+k*D,bytes:k===2?300:null}));
const gap={kind:'interval',fromMillis:start,toMillis:start+3*D,bytes:300,bytesPerSec:1};
const spread=svSpread(days,[gap]);
assert(Math.abs(spread.reduce((a,d)=>a+d.bytes,0)-300)<1e-6,'spread keeps the total');
assert(spread.every(d=>d.est&&Math.abs(d.bytes-100)<1e-6),'spread is even: '+JSON.stringify(spread));
const flat=ivs.map(i=>({...i,bytesPerSec:0}));
const fp=svPulse(flat,'all'); assert(fp.includes('Latest 0 B/s')&&fp.includes('Fastest, slowest 0 B/s'),'all three are named, at zero');
assert(!svLifetime(weeks.map(w=>({...w,bytes:0}))).includes('climb: 1 B'),'zero total stays zero');
const data={days:[{start,hours:Array.from({length:24},(_,h)=>({bytes:h*1e6,ms:36e5}))}]};
const out={pulse:svPulse(ivs,'all'),typical:svTypical(spread),clocks:tpClocks(data),life:svLifetime(weeks),buckets:svBuckets(weeks,'all',{blockEpoch:3,blockStartMillis:start}),race:tpRace(ivs,start+30*36e5,start)};
for(const [name,html] of Object.entries(out)){ assert(html.includes('<svg'),name+' has no graph'); assert(!/NaN|undefined|Infinity/.test(html),name+' has a bad number'); }
`)
}
