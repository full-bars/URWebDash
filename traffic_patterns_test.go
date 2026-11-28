package main

import (
	"os/exec"
	"testing"
)

func TestTrafficPatterns(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	t.Setenv("TZ", "UTC")
	code := sliceBetween(t, indexHTML, "function EPR(", "function servedPanelHTML(")
	runNode(t, node, `process.env.TZ='UTC'; let clockChoice='24h'; const window={}; let D;`+funcBody(t, indexHTML, "function clockFormat(")+code+`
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
check((gaps.match(/class="tp-current"/g)||[]).length===2,'comparison breaks at gaps');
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
