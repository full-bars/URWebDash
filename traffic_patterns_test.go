package main

import (
	"os/exec"
	"strconv"
	"testing"
)

func TestTrafficPatterns(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	t.Setenv("TZ", "UTC")
	code := sliceBetween(t, indexHTML, "function EPR(", "function servedPanelHTML(")
	css := sliceBetween(t, indexHTML, ".srvd{--tp-pink", "@media(max-width:820px)")
	runNode(t, node, `process.env.TZ='UTC'; let clockChoice='24h'; const window={}; let D; const css=`+strconv.Quote(css)+`;`+funcBody(t, indexHTML, "function clockFormat(")+code+`
const check=(condition,message)=>{if(!condition) throw Error(message)};
const start=Date.UTC(2030,0,6); // Sunday
const iv=(from,to,bytes,kind='interval')=>({fromMillis:from,toMillis:to,bytes,kind});
let b=tpBuckets([iv(start+1800000,start+5400000,3600)],start+7200000);
check(Math.abs(b.hours[0].bytes-1800)<1e-8 && Math.abs(b.hours[1].bytes-1800)<1e-8,'split at hour');
check(b.hours[0].ms===1800000 && b.hours[1].ms===1800000,'coverage');
b=tpBuckets([iv(start,start+3600000,0),iv(start+3600000,start+7200000,100,'rollover'),iv(start,start+14400000,100)],start+14400000);
check(b.hours[0].ms===3600000 && b.hours[1].ms===0,'zero, gaps and long intervals');
check(tpCoverage([iv(start,start+3600000,50)],start,start+3600000).bytes===50,'complete interval');
check(tpCoverage([iv(start+10000,start+3600000,50)],start,start+3600000)===null,'gap rejected');
const wk=7*86400000, prev=start-wk;
const html=tpComparison([iv(prev,prev+3600000,100),iv(start,start+3600000,150)],start+3600000);
check(html.includes('50.0% ahead') && html.includes('1.0 of 1.0 hours matched'),'matched comparison');
check(tpComparison([iv(start,start+3600000,150)],start+3600000).includes('No matching'),'missing history');
const gaps=tpComparison([iv(prev,prev+3600000,100),iv(prev+7200000,prev+10800000,100),iv(start,start+3600000,100),iv(start+7200000,start+10800000,100)],start+10800000);
check((gaps.match(/class="tp-current"/g)||[]).length===1 && gaps.includes('Sun this week: 200 B in 2.0 matched hours') && gaps.includes('2.0 of 3.0 hours matched'),'gap hour left out of the day bar');
const day=86400000, spread=tpComparison([iv(prev,prev+3600000,100),iv(prev+2*day,prev+2*day+3600000,100),iv(start,start+3600000,100),iv(start+2*day,start+2*day+3600000,100)],start+2*day+3600000);
check((spread.match(/class="tp-current"/g)||[]).length===2 && (spread.match(/class="tp-previous"/g)||[]).length===2 && (spread.match(/class="tp-gap"/g)||[]).length===1 && spread.includes('Mon: no hours measured in both weeks'),'day without matched hours is a gap group');
const pair=tpComparison([iv(prev,prev+3600000,100),iv(start,start+3600000,150)],start+3600000);
check(pair.includes('data-mode="bytes"') && pair.includes('aria-pressed="true" onclick="tpSetMode(\'bytes\')"') && pair.includes('>Sun</text>'),'default mode with local weekday label');
check(/<rect class="tp-previous"[^>]*><title>Sun last week: 100 B in 1.0 matched hours<\/title>/.test(pair) && /<rect class="tp-current"[^>]*><title>Sun this week: 150 B in 1.0 matched hours<\/title>/.test(pair),'paired bars carry byte values');
check(pair.includes('Both bars omit periods missing from either week.'),'bars wording');
const unmatched=tpComparison([iv(prev,prev+3600000,100),iv(prev+2*3600000,prev+3*3600000,700),iv(start,start+3600000,100),iv(start+3600000,start+2*3600000,500)],start+3*3600000);
check(unmatched.includes('Sun this week: 100 B in 1.0 matched hours') && unmatched.includes('Sun last week: 100 B in 1.0 matched hours') && unmatched.includes('this week 100 B, last week 100 B · even'),'unmatched hours do not inflate either bar');
window.__tpMode='delta';
const mixed=tpComparison([iv(prev,prev+3600000,100),iv(prev+day,prev+day+3600000,300),iv(start,start+3600000,150),iv(start+day,start+day+3600000,200)],start+day+3600000);
check(mixed.includes('data-mode="delta"') && mixed.includes('aria-pressed="true" onclick="tpSetMode(\'delta\')"') && mixed.includes('Pink bars below the line'),'delta mode marker');
check(/<rect class="tp-delta tp-ahead"[^>]*><title>Sun, 1.0 matched hours: this week 150 B, last week 100 B, difference \+50 B<\/title>/.test(mixed),'positive delta uses the accent');
check(/<rect class="tp-delta tp-behind"[^>]*><title>Mon, 1.0 matched hours: this week 200 B, last week 300 B, difference -100 B<\/title>/.test(mixed),'negative delta bar');
check(/\.srvd \.tp-behind\{fill:var\(--tp-pink\)\}/.test(css) && /\.srvd\{--tp-pink:#ED8FFF\}/.test(css),'negative bars use the pink token');
check(mixed.includes('Matched hours: this week 350 B, last week 400 B · 12.5% behind'),'delta mode keeps matched totals');
window.__tpMode=undefined;
check(tpComparison([iv(prev,prev+3600000,100),iv(start,start+3600000,100)],start+3600000).includes('last week 100 B · even'),'equal weeks print even');
const missingDay=tpBuckets([iv(start,start+3600000,100)],start+3*86400000);
check(missingDay.days.some(d=>d.start===start+86400000 && d.ms===0),'missing day retained');
process.env.TZ='America/Los_Angeles';
const spring=Date.parse('2030-03-10T09:30:00Z');
const springData=tpBuckets([iv(spring,spring+3600000,3600)],spring+3600000);
check(springData.hours[1].ms===1800000 && springData.hours[2].ms===0 && springData.hours[3].ms===1800000,'spring daylight saving');
const dstStart=Date.parse('2030-03-10T09:00:00Z'), oldStart=Date.parse('2030-03-03T09:00:00Z');
const dstHtml=tpComparison([iv(oldStart,oldStart+7200000,200),iv(dstStart,dstStart+3600000,100)],dstStart+3600000,dstStart);
check(dstHtml.includes('1.0 of 1.0 hours matched') && dstHtml.includes('this week 100 B, last week 100 B · even'),'DST week compared by UTC hour');
const hourly=(from,to,bytes)=>{const out=[];for(let t=from;t<to;t+=3600000) out.push(iv(t,t+3600000,bytes));return out;};
const serverWeek=Date.parse('2030-01-13T00:00:00Z'), wed=Date.parse('2030-01-16T12:00:00Z');
const weekIvs=[...hourly(serverWeek-wk,wed-wk,50),iv(serverWeek-1800000,serverWeek,999,'rollover'),...hourly(serverWeek,wed,100)];
const since=weekIvs.filter(i=>i.kind==='interval'&&i.fromMillis>=serverWeek).reduce((a,i)=>a+i.bytes,0);
const la=tpComparison(weekIvs,wed,serverWeek);
check(la.includes('Matched hours: this week '+svBytes(since)+', last week '+svBytes(since/2)+' · 100.0% ahead') && la.includes('84.0 of 84.0 hours matched'),'server-week anchor in Los Angeles');
check(la.includes('4:00 PM (server week)')===false && la.includes('16:00 (server week)'),'start label 24h');
clockChoice='12h';
check(tpComparison(weekIvs,wed,serverWeek).includes('4:00 PM (server week)'),'start label 12h');
clockChoice='24h';
check(tpComparison(weekIvs,wed).includes('84.0 of 84.0 hours matched'),'fallback anchor is UTC Sunday of end');
check(tpComparison(weekIvs,wed,wed+3600000).includes('84.0 of 84.0 hours matched'),'future block start falls back');
const autumn=Date.parse('2030-11-03T08:30:00Z');
const autumnData=tpBuckets([iv(autumn,autumn+3600000,3600)],autumn+3600000);
check(autumnData.hours[1].ms===3600000,'fall repeated hour');
process.env.TZ='Asia/Tokyo';
const tokyo=tpComparison(weekIvs,wed,serverWeek);
check(tokyo.includes('this week '+svBytes(since)+',') && tokyo.includes('84.0 of 84.0 hours matched') && tokyo.includes('09:00 (server week)'),'no rollover hour lost in Tokyo');
const near=(a,b)=>Math.abs(a-b)<1e-6;
const splitIvs=[...hourly(serverWeek-wk,serverWeek+86400000-wk,50),...hourly(serverWeek,serverWeek+86400000,100)];
for(const [zone,sunHours] of [['Asia/Kolkata',18.5],['Asia/Kathmandu',18.25]]){
  process.env.TZ=zone;
  const r=tpComparisonDays(splitIvs,serverWeek,serverWeek+86400000);
  check(r.days.length===2 && near(r.days[0].ms,sunHours*3600000) && near(r.days[1].ms,(24-sunHours)*3600000),zone+' hour split at local midnight');
  check(near(r.days[0].cur,100*sunHours) && near(r.days[0].prev,50*sunHours),zone+' Sunday gets only its share');
  check(near(r.days[1].cur,100*(24-sunHours)) && near(r.days[1].prev,50*(24-sunHours)),zone+' Monday gets the rest');
  check(r.current===2400 && r.previous===1200 && r.measured===86400000,zone+' matched totals unchanged');
  check(near(r.days.reduce((a,d)=>a+d.cur,0),r.current) && near(r.days.reduce((a,d)=>a+d.prev,0),r.previous),zone+' day totals sum to matched totals');
  check(tpComparison(splitIvs,serverWeek+86400000,serverWeek).includes('24.0 of 24.0 hours matched'),zone+' coverage text');
}
process.env.TZ='America/Santiago';
const midnightStart=new Date(2027,8,5).getTime(), midnightEnd=new Date(2027,8,6).getTime();
const midnightIvs=[]; for(let t=midnightStart;t<midnightEnd;t+=3600000) midnightIvs.push(iv(t,Math.min(t+3600000,midnightEnd),100));
const midnightData=tpBuckets(midnightIvs,new Date(2027,8,7,12).getTime());
check(new Set(midnightData.days.map(d=>new Date(d.start).toDateString())).size===midnightData.days.length,'unique local dates after midnight DST');
check(tpRecords(midnightIvs,midnightData,[]).includes('<span>Busiest complete day</span><strong>2 kB</strong>'), 'complete midnight transition day included');
process.env.TZ='UTC';
check(tpHeatmap(tpBuckets([],start)).includes('No measured'),'empty heatmap');
check(tpClock(tpBuckets([],start)).includes('needs measured'),'empty clock');
`)
}
