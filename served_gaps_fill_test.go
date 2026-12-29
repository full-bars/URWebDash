package main

import (
	"os/exec"
	"testing"
	"time"
)

// A gap whose cumulative total is known on both sides is filled automatically:
// the rollover tail from the closed epoch, and a same-block gap no poll
// measured. Every filled hour is spread evenly and marked estimated, up to 24
// hours; a longer gap stays out. An estimate never shows as measured, never
// counts twice across hours/days/weeks, and never becomes a record.
func TestTrafficPatternsFillGapsUpToADay(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	runNodeTZ(t, node, "UTC", `const assert=(b,m)=>{ if(!b) throw Error(m); };
let clockChoice='24h'; const window={}; let D={epochs:[]};
`+funcBody(t, indexHTML, "function clockFormat(")+
		sliceBetween(t, indexHTML, "function svBytes(", "/* The three figures that lead")+`
const H=3600e3, D0=Date.UTC(2030,0,6); // Sunday
const iv=(from,to,bytes,opt)=>Object.assign({kind:'interval',fromMillis:from,toMillis:to,bytes,bytesPerSec:bytes/((to-from)/1000)},opt||{});

/* ten measured hours, then six hours with no poll, then eight measured hours.
   The block counter is exact on both sides of the gap: 12 GB for 6 hours. */
const ivs=[];
for(let h=0;h<10;h++) ivs.push(iv(D0+h*H,D0+(h+1)*H,1e9));
ivs.push(iv(D0+10*H,D0+16*H,12e9));
for(let h=16;h<24;h++) ivs.push(iv(D0+h*H,D0+(h+1)*H,1e9));
const end=D0+24*H;
const b=tpBuckets(ivs,end);

const day=b.days.find(d=>d.start===D0);
assert(day&&Math.abs(day.ms-24*H)<1,'the gap fills its day: '+JSON.stringify(day));
assert(Math.abs(day.bytes-30e9)<1,'the day keeps the exact total: '+day.bytes);
assert(Math.abs(day.estMs-6*H)<1,'the six gap hours are estimated: '+JSON.stringify(day));
assert(day.estSpanMs===6*H,'the day names the gap it was averaged over: '+day.estSpanMs);
for(const h of [10,11,12,13,14,15]){
  assert(Math.abs(b.hours[h].ms-H)<1&&Math.abs(b.hours[h].estMs-H)<1,'hour '+h+' filled and estimated: '+JSON.stringify(b.hours[h]));
  assert(Math.abs(b.hours[h].bytes-2e9)<1,'hour '+h+' spreads the gap bytes: '+b.hours[h].bytes);
}
for(const h of [0,9,16,23]) assert(b.hours[h].ms===H&&b.hours[h].estMs===0,'measured hour '+h+' stays measured: '+JSON.stringify(b.hours[h]));
assert(Math.abs(b.hours.reduce((s,h)=>s+h.bytes,0)-30e9)<1,'the hours hold every byte once: '+b.hours.reduce((s,h)=>s+h.bytes,0));
assert(Math.abs(b.days.reduce((s,d)=>s+d.bytes,0)-30e9)<1,'the days hold every byte once: '+b.days.reduce((s,d)=>s+d.bytes,0));
assert(Math.abs(b.days.reduce((s,d)=>s+d.estMs,0)-6*H)<1,'the days hold the six estimated hours once: '+b.days.reduce((s,d)=>s+d.estMs,0));

/* the week comparison covers the gap hour and marks it estimated */
const covGap=tpCoverage(ivs,D0+12*H,D0+13*H);
assert(covGap&&covGap.estimated===true&&covGap.estMs===H&&Math.abs(covGap.bytes-2e9)<1,'gap hour coverage: '+JSON.stringify(covGap));
const covMeas= tpCoverage(ivs,D0+2*H,D0+3*H);
assert(covMeas&&covMeas.estimated===false&&covMeas.estMs===0&&Math.abs(covMeas.bytes-1e9)<1,'measured hour coverage: '+JSON.stringify(covMeas));

const week=7*86400e3, prev=D0-week;
const prevIvs=[]; for(let h=0;h<24;h++) prevIvs.push(iv(prev+h*H,prev+(h+1)*H,1e9));
const all=[...prevIvs,...ivs];
const cmp=tpComparison(all,end,D0);
assert(cmp.includes('Matched hours: this week 30.00 GB, last week 24.00 GB'),'comparison totals: '+cmp);
assert(cmp.includes('includes 6.0 h estimated'),'comparison summary marks the estimate: '+cmp);
assert(!cmp.includes('estimated from rollover'),'a same-block gap is not called a rollover estimate: '+cmp);
assert(cmp.includes('this week: 30.00 GB in 24.0 matched hours, includes 6.0 h estimated'),'day bar notes its own estimate: '+cmp);
assert(cmp.includes('last week: 24.00 GB in 24.0 matched hours')&&!cmp.includes('24.00 GB in 24.0 matched hours, includes'),'a measured week is not called estimated: '+cmp);
window.__tpMode='pace';
const pace=tpComparison(all,end,D0);
assert(pace.includes('includes 6.0 h estimated')&&!pace.includes('estimated from rollover'),'pace tooltip marks the estimate without naming a rollover: '+pace);
window.__tpMode=undefined;

/* the heatmap and clock show the estimated hours as estimates */
const heat=tpHeatmap(b);
assert(heat.includes('tp-est'),'heatmap hatches the estimated cells: '+heat);
assert(heat.includes('~2.00 GB/hour estimated (average over 6h 00m, 60 minutes)'),'fully estimated cell tooltip: '+heat);
assert(heat.includes('Hatched cells include an estimate'),'heatmap note: '+heat);
assert(!heat.includes('rollover'),'heatmap does not call a same-block gap a rollover: '+heat);
const clock=tpClock(b);
assert(clock.includes('1.0 h estimated'),'clock tooltip marks estimated hours: '+clock);
assert(!clock.includes('rollover'),'clock does not call a same-block gap a rollover: '+clock);

/* a mixed hour: half measured, half estimated */
const mixed=[iv(D0+10*H,D0+10.5*H,1e9),iv(D0+10.5*H,D0+16*H,11e9)];
const mb=tpBuckets(mixed,end);
const mday=mb.days.find(d=>d.start===D0);
assert(mday&&Math.abs(mday.estMs-5.5*H)<1,'mixed day estimate: '+JSON.stringify(mday));
assert(mb.hours[10].ms===H&&Math.abs(mb.hours[10].estMs-0.5*H)<1,'mixed hour: '+JSON.stringify(mb.hours[10]));
assert(tpHeatmap(mb).includes('~2.00 GB/hour (30 min measured, 30 min estimated)'),'mixed cell tooltip: '+tpHeatmap(mb));

/* records: the gap never wins the measured record, the day counts its estimate */
const rec=tpRecords(ivs,b,[]);
assert(rec.includes('<span>Fastest measured interval</span><strong>1.00 GB/hour</strong>'),'fastest interval stays measured: '+rec);
assert(!rec.includes('2.00 GB/hour'),'the gap must not compete as the fastest measured interval: '+rec);
assert(rec.includes('<span>Busiest complete day</span><strong>30.00 GB</strong>'),'busiest day counts the gap total: '+rec);
assert(rec.includes('includes 6.0 h estimated'),'busiest day notes its estimate: '+rec);
const recMeasureOnly=tpRecords(prevIvs,tpBuckets(prevIvs,prev+24*H),[]);
assert(recMeasureOnly.includes('Busiest complete day</span><strong>24.00 GB</strong>')&&!recMeasureOnly.includes('estimated'),'a measured day carries no estimate note: '+recMeasureOnly);

/* the boundary: three hours stays measured, longer counts as an estimate,
   and a fill reaches at most 24 hours */
const three=tpBuckets([iv(D0,D0+3*H,3e9)],D0+6*H);
assert(three.hours.slice(0,3).every(h=>h.ms===H&&h.estMs===0),'a three hour interval is measured: '+JSON.stringify(three.hours.slice(0,3)));
const four=tpBuckets([iv(D0,D0+4*H,4e9)],D0+6*H);
assert(four.hours.slice(0,4).every(h=>h.ms===H&&h.estMs===H),'a four hour interval is an estimate: '+JSON.stringify(four.hours.slice(0,4)));
const day23=tpBuckets([iv(D0,D0+23*H,23e9)],D0+24*H);
assert(day23.hours.slice(0,23).every(h=>h.ms===H&&h.estMs===H)&&day23.hours[23].ms===0,'a 23 hour gap fills: '+JSON.stringify(day23.hours.map(h=>h.ms)));
const day25=tpBuckets([iv(D0,D0+25*H,25e9)],D0+24*H);
assert(day25.hours.every(h=>h.ms===0),'a 25 hour gap stays out: '+JSON.stringify(day25.hours.map(h=>h.ms)));
const est23=tpBuckets([iv(D0,D0+23*H,23e9,{estimated:true})],D0+24*H);
assert(est23.hours.slice(0,23).every(h=>h.ms===H&&h.estMs===H),'a 23 hour rollover tail fills: '+JSON.stringify(est23.hours.map(h=>h.ms)));
const est25=tpBuckets([iv(D0,D0+25*H,25e9,{estimated:true})],D0+24*H);
assert(est25.hours.every(h=>h.ms===0),'a 25 hour rollover tail stays out: '+JSON.stringify(est25.hours.map(h=>h.ms)));
assert(tpCoverage([iv(D0,D0+25*H,25e9)],D0+5*H,D0+6*H)===null,'a 25 hour gap is not covered');
assert(tpCoverage([iv(D0,D0+23*H,23e9)],D0+5*H,D0+6*H).estimated===true,'a 23 hour gap is covered as an estimate');
const est25cov=tpCoverage([iv(D0,D0+25*H,25e9,{estimated:true})],D0+5*H,D0+6*H);
assert(est25cov===null,'a 25 hour rollover tail is not covered');
`)
}

// The served panel marks a same-block gap up to 24 hours as an estimate in the
// rate chart and the interval table, and leaves a gap longer than a day as a
// plain long window.
func TestServedPanelMarksSameBlockGapEstimated(t *testing.T) {
	node, code := freshnessHarness(t)
	runNode(t, node, code+funcBody(t, indexHTML, "function svChart(")+funcBody(t, indexHTML, "function servedPanelHTML(")+`
const window={};
const svToggle=(k,a,b)=>b(), svLifetime=()=>"";
const svDays=()=>[], svDaysRowHTML=()=>"", svWeeksChart=()=>"", tpPanels=()=>({clock:"",rest:""}), EP_PENDING=()=>null;
const minute=60000, start=Date.UTC(2030,0,2);
const gap={kind:"interval",fromMillis:start,toMillis:start+300*minute,bytes:50e9,bytesPerSec:50e9/18000};
const long={kind:"interval",fromMillis:start+300*minute,toMillis:start+(300+25*60)*minute,bytes:100e9,bytesPerSec:100e9/(25*3600)};
const chart=svChart([gap,long],"all");
assert(chart.includes("srvd-bar2 srvd-est"),"a 5h gap bar must be marked estimated: "+chart);
assert(chart.includes("estimated: average over a gap"),"estimated bar tooltip: "+chart);
assert(chart.includes("Estimated fill (average rate)"),"estimated legend: "+chart);
assert((chart.match(/srvd-bar2 srvd-est/g)||[]).length===1,"a 25h window is not an estimate fill: "+chart);
const html=servedPanelHTML({epochs:[],served:{block:{blockStartMillis:start,asOfMillis:start+(300+25*60)*minute,blockNumber:1,blockEpoch:1,blockBytes:1},intervals:[gap,long]}},false);
assert(html.includes("Estimated hourly rate: exact total averaged over 5h 00m"),"the gap row carries the estimate note: "+html);
assert(html.includes("Long window: this is an average over 25h 00m"),"the 25h row keeps its long window note: "+html);
`)
}

// A same-block gap whose hours the views spread as an estimate never fires a
// spike alert; an ordinary missed poll window still does.
func TestServedSpikeSkipsASameBlockGapFill(t *testing.T) {
	srv, closeSrv := newSpikeCountServer()
	defer closeSrv()
	t.Setenv("DISCORD_WEBHOOK_URL", srv.URL)
	t.Setenv("SPIKE_THRESHOLD", "1GB")
	t.Setenv("STATS_INTERVAL", "")
	db := servedTestDB(t)

	// four hours at 10 GB/hour: over the live window it would alert, and the
	// hourly views spread it as an estimate
	storeServedSample(db, blockAt(1, 10*gb, servedT0), nil, servedT0)
	storeServedSample(db, blockAt(1, 50*gb, servedT0.Add(4*time.Hour)), nil, servedT0)
	checkServedSpike(db, servedT0.Add(4*time.Hour).UnixMilli(), servedT0)
	time.Sleep(60 * time.Millisecond)
	if srv.count() != 0 {
		t.Fatalf("4h gap: %d alerts, want none for a gap spread as an estimate", srv.count())
	}

	// a missed poll window still alerts
	db2 := servedTestDB(t)
	storeServedSample(db2, blockAt(1, 10*gb, servedT0), nil, servedT0)
	storeServedSample(db2, blockAt(1, 30*gb, servedT0.Add(2*time.Hour)), nil, servedT0)
	checkServedSpike(db2, servedT0.Add(2*time.Hour).UnixMilli(), servedT0)
	for i := 0; i < 50 && srv.count() == 0; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if srv.count() != 1 {
		t.Fatalf("2h gap: %d alerts, want 1", srv.count())
	}
}
