package main

import (
	"os/exec"
	"testing"
)

// The filled rollover tail is drawn as an estimated interval in the rate chart
// and the table. Because the window is 3h 46m long it carries the long-window
// mark, and the hourly patterns include it as a bounded estimate.
func TestServedRolloverTailUI(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	code := `const assert=(b,m)=>{ if(!b) throw Error(m); };
let clockChoice='24h';
` + funcBody(t, indexHTML, "function clockFormat(") +
		dailyHistoryJS(t) +
		funcBody(t, indexHTML, "function svChart(") +
		funcBody(t, indexHTML, "function tpBuckets(") +
		funcBody(t, indexHTML, "function tpCoverage(") + `
const from=Date.UTC(2026,11,26,20,14), to=Date.UTC(2026,11,27,0,0);
const tail={kind:'interval',fromMillis:from,toMillis:to,bytes:67.1e9,bytesPerSec:67.1e9/((to-from)/1000),estimated:true};
const roll={kind:'rollover',fromMillis:to,toMillis:to+1800e3,bytes:null,bytesPerSec:0};

const chart=svChart([tail,roll],'all');
assert(chart.includes('srvd-bar2'),'filled tail must draw as a measured bar');
assert(chart.includes('srvd-bar2 srvd-est'),'filled tail bar must be marked estimated');
assert(chart.includes('67.10 GB'),'filled tail bytes missing from the chart: '+chart);
assert(chart.includes('12-26 12:14 → 12-26 16:00'),'filled tail span missing: '+chart);
assert(chart.includes('Estimated fill (average rate)'),'estimated legend missing: '+chart);
assert(chart.includes('estimated: average over a gap'),'estimated bar tooltip missing: '+chart);
assert(chart.includes('no data for this period (new week, not measured)'),'unfilled rollover must stay a gap');

/* the 3h 46m window credits its bytes to the day it ends in (PST) */
const dayStart=new Date(2026,11,26).getTime();
const day=svDayGroup([tail], dayStart, new Date(2026,11,27).getTime());
assert(day.bytes===67.1e9, 'tail day bytes '+day.bytes);
assert(Math.abs(day.hours-(to-from)/3600e3)<1e-9, 'tail day hours '+day.hours);
assert(day.carry===false&&day.carried===false, 'a same-day window carries nothing');

/* hourly patterns include the estimated tail and mark its hours */
const b=tpBuckets([tail],to);
const covered=b.hours.reduce((s,h)=>s+h.ms,0);
assert(covered===to-from,'estimated tail must cover its window: '+covered);
assert(Math.abs(b.hours.reduce((s,h)=>s+h.bytes,0)-67.1e9)<1,'estimated bytes spread over hours');
for(const h of [12,13,14,15]) assert(b.hours[h].ms>0&&b.hours[h].estMs===b.hours[h].ms,'hour '+h+' is estimated: '+JSON.stringify(b.hours[h]));
const tailDay=b.days.find(d=>d.start===dayStart);
assert(tailDay&&tailDay.estMs===to-from,'tail day estMs '+JSON.stringify(tailDay));
assert(tailDay.estSpanMs===to-from,'tail day estSpanMs '+tailDay.estSpanMs);

/* a plain interval longer than three hours is a gap fill, spread as an estimate */
const plain=tpBuckets([{kind:'interval',fromMillis:from,toMillis:to,bytes:67.1e9,bytesPerSec:1}],to);
assert(Math.abs(plain.hours.reduce((s,h)=>s+h.estMs,0)-(to-from))<1,'a plain 3h46m gap must fill its hours as an estimate: '+JSON.stringify(plain.hours));
assert(plain.hours.every(h=>h.ms===0||h.estMs===h.ms),'every filled hour is marked estimated');

/* a gap past a day stays excluded, estimated or not */
const huge=tpBuckets([{kind:'interval',fromMillis:from-21*3600e3,toMillis:to,bytes:67.1e9,bytesPerSec:1,estimated:true}],to);
assert(huge.hours.every(h=>h.ms===0),'an estimated fill over 24 hours must stay out');

const cov=tpCoverage([tail],from,from+3600e3);
assert(cov&&cov.estimated===true&&cov.estMs===3600e3,'estimated hour coverage: '+JSON.stringify(cov));
const covPlain=tpCoverage([{kind:'interval',fromMillis:from,toMillis:to,bytes:67.1e9}],from,from+3600e3);
assert(covPlain&&covPlain.estimated===true&&covPlain.estMs===3600e3,'a plain gap hour is covered as an estimate: '+JSON.stringify(covPlain));
`
	runNode(t, node, code)
}

// The served table shows the estimated tail with the estimate note, and an
// unfilled rollover keeps its unmeasured row.
func TestServedPanelShowsFilledRolloverTail(t *testing.T) {
	node, code := freshnessHarness(t)
	runNode(t, node, code+funcBody(t, indexHTML, "function servedPanelHTML(")+`
const window={};
const svToggle=(k,a,b)=>b(), svLifetime=()=>"";
const svDays=()=>[], svDaysRowHTML=()=>"", svWeeksChart=()=>"", svChart=()=>"", tpPanels=()=>({clock:"",rest:""}), EP_PENDING=()=>null;
const minute=60000, start=Date.UTC(2030,0,2);
const tail={kind:"interval",fromMillis:start,toMillis:start+226*minute,bytes:67.1e9,bytesPerSec:67.1e9/(226*60),estimated:true};
const roll={kind:"rollover",fromMillis:start+226*minute,toMillis:start+256*minute,bytes:null,bytesPerSec:0};
const html=servedPanelHTML({epochs:[],served:{block:{blockStartMillis:start,asOfMillis:start+256*minute,blockNumber:1,blockEpoch:1,blockBytes:1},intervals:[tail,roll]}},false);
assert(html.includes("Estimated hourly rate: exact total averaged over 3h 46m"),"estimate note for the filled tail");
assert(html.includes("67.10 GB"),"filled tail bytes missing");
assert((html.match(/new week, not measured/g)||[]).length===1,"only the unfilled rollover says not measured");
`)
}

// Hourly patterns show the rollover tail as a bounded estimate in the clock,
// heatmap, records and week comparison.
func TestTrafficPatternsEstimatedRolloverTail(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	runNodeTZ(t, node, "UTC", `const assert=(b,m)=>{ if(!b) throw Error(m); };
let clockChoice='24h'; const window={}; let D={epochs:[]};
`+funcBody(t, indexHTML, "function clockFormat(")+
		sliceBetween(t, indexHTML, "function svBytes(", "/* The three figures that lead")+`
const H=3600e3, D0=Date.UTC(2030,0,5);
const iv=(from,to,bytes,opt)=>Object.assign({kind:'interval',fromMillis:from,toMillis:to,bytes,bytesPerSec:bytes/((to-from)/1000)},opt||{});
const ivs=[];
for(let h=0;h<11;h++) ivs.push(iv(D0+h*H,D0+(h+1)*H,1e9));
ivs.push(iv(D0+11*H,D0+11.5*H,0.5e9));
ivs.push(iv(D0+11.5*H,D0+16*H,45e9,{estimated:true}));
for(let h=16;h<24;h++) ivs.push(iv(D0+h*H,D0+(h+1)*H,1e9));
const end=D0+24*H;
const b=tpBuckets(ivs,end);
const dayBucket=b.days.find(d=>d.start===D0);
assert(dayBucket&&Math.abs(dayBucket.ms-24*H)<1,'day coverage: '+JSON.stringify(dayBucket));
assert(Math.abs(b.hours[11].estMs-0.5*H)<1&&Math.abs(b.hours[11].ms-H)<1,'mixed hour: '+JSON.stringify(b.hours[11]));
assert(Math.abs(b.hours[13].estMs-H)<1&&Math.abs(b.hours[13].estSpanMs-4.5*H)<1,'estimated hour: '+JSON.stringify(b.hours[13]));

const heat=tpHeatmap(b);
assert(heat.includes('tp-est'),'heatmap marks the estimated cells');
assert(heat.includes('Estimated (gap average)'),'heatmap estimates legend missing');
assert(heat.includes('~10.00 GB/hour estimated (average over 4h 30m, 60 minutes)'),'fully estimated cell tooltip missing');
assert(heat.includes('~5.50 GB/hour (30 min measured, 30 min estimated)'),'mixed cell tooltip missing');
assert(heat.includes('Hatched cells include an estimate spread over a gap.'),'heatmap note missing');

const clock=tpClock(b);
assert(clock.includes('1.0 h estimated'),'clock estimated hours missing');
assert(!clock.includes('tp-sw tp-est'),'clock legend must not show a swatch no wedge uses');
assert(clock.includes('Hours that include an estimate say so on hover or focus.'),'clock estimate note missing');

const covMixed=tpCoverage(ivs,D0+11*H,D0+12*H);
assert(covMixed&&covMixed.estimated===true&&covMixed.estMs===1800e3&&Math.abs(covMixed.bytes-5.5e9)<1,'mixed hour coverage: '+JSON.stringify(covMixed));
const covAll=tpCoverage(ivs,D0+13*H,D0+14*H);
assert(covAll&&covAll.estimated===true&&covAll.estMs===H&&Math.abs(covAll.bytes-10e9)<1,'estimated hour coverage: '+JSON.stringify(covAll));

const rec=tpRecords(ivs,b,[]);
assert(rec.includes('<span>Fastest measured interval</span><strong>1.00 GB/hour</strong>'),'fastest interval stays measured: '+rec);
assert(!rec.includes('10.00 GB/hour'),'the estimated tail must not compete as the fastest interval');
assert(rec.includes('<span>Busiest complete day</span><strong>64.50 GB</strong>'),'busiest complete day counts the tail: '+rec);
assert(rec.includes('includes 4.5 h estimated'),'busiest day estimate note missing: '+rec);

const week=7*86400e3, prev=D0-week;
const curIvs=[];
for(let h=0;h<10;h++) curIvs.push(iv(D0+h*H,D0+(h+1)*H,1e9));
curIvs.push(iv(D0+10*H,D0+12*H,20e9,{estimated:true}));
const prevIvs=[];
for(let h=0;h<12;h++) prevIvs.push(iv(prev+h*H,prev+(h+1)*H,1e9));
const all=[...prevIvs,...curIvs];
const cmp=tpComparison(all,D0+12*H,D0);
assert(cmp.includes('30.00 GB')&&cmp.includes('12.00 GB')&&cmp.includes('150.0% ahead'),'comparison numbers: '+cmp);
assert(cmp.includes('includes 2.0 h estimated'),'comparison summary estimate note missing: '+cmp);
assert(cmp.includes('this week: 30.00 GB in 12.0 matched hours, includes 2.0 h estimated'),'comparison day tooltip estimate note missing: '+cmp);
window.__tpMode='pace';
const pace=tpComparison(all,D0+12*H,D0);
assert(pace.includes('includes 1.0 h estimated'),'pace hour tooltip estimate note missing: '+pace);
window.__tpMode=undefined;
`)
}

// Estimated hours are rolled into one shared matched-hour total by taking the
// longer estimate of the two weeks, not their sum: a one-hour slot cannot
// hold two hours of estimate, and each week's day bar keeps its own estimate.
func TestTrafficPatternsComparisonDoesNotDoubleCountEstimatedHours(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	runNodeTZ(t, node, "UTC", `const assert=(b,m)=>{ if(!b) throw Error(m); };
let clockChoice='24h'; const window={}; let D={epochs:[]};
`+funcBody(t, indexHTML, "function clockFormat(")+
		sliceBetween(t, indexHTML, "function svBytes(", "/* The three figures that lead")+`
const H=3600e3, D0=Date.UTC(2030,0,5), week=7*86400e3, prev=D0-week;
const iv=(from,to,bytes,opt)=>Object.assign({kind:'interval',fromMillis:from,toMillis:to,bytes,bytesPerSec:bytes/((to-from)/1000)},opt||{});
const curIvs=[];
for(let h=0;h<10;h++) curIvs.push(iv(D0+h*H,D0+(h+1)*H,1e9));
curIvs.push(iv(D0+10*H,D0+12*H,20e9,{estimated:true}));
const prevIvs=[];
for(let h=0;h<11;h++) prevIvs.push(iv(prev+h*H,prev+(h+1)*H,1e9));
prevIvs.push(iv(prev+11*H,prev+12*H,10e9,{estimated:true}));
const all=[...prevIvs,...curIvs];
const cmp=tpComparison(all,D0+12*H,D0);
assert(cmp.includes('this week 30.00 GB, last week 21.00 GB'),'summary numbers: '+cmp);
assert(cmp.includes('includes 2.0 h estimated'),'shared estimate must use the longer week, not the sum: '+cmp);
assert(!cmp.includes('3.0 h estimated'),'estimated hours were double counted: '+cmp);
assert(cmp.includes('last week: 21.00 GB in 12.0 matched hours, includes 1.0 h estimated'),'last week bar keeps its own estimate: '+cmp);
assert(cmp.includes('this week: 30.00 GB in 12.0 matched hours, includes 2.0 h estimated'),'this week bar keeps its own estimate: '+cmp);
window.__tpMode='pace';
const pace=tpComparison(all,D0+12*H,D0);
assert(pace.includes('same 11.0 matched hours, includes 1.0 h estimated'),'matched hour 10 estimate: '+pace);
assert(pace.includes('same 12.0 matched hours, includes 1.0 h estimated'),'matched hour 11 estimate: '+pace);
assert(!pace.includes('same 11.0 matched hours, includes 2.0 h'),'hour 10 sums both weeks estimates');
assert(!pace.includes('same 12.0 matched hours, includes 2.0 h'),'hour 11 sums both weeks estimates');
window.__tpMode=undefined;
`)
}
