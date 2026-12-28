package main

import (
	"os/exec"
	"testing"
)

// The filled rollover tail is drawn as a measured interval in the rate chart
// and the table. Because the window is 3h 46m long it carries the long-window
// mark, and the hourly patterns leave it out like any other window over three
// hours.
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
const tail={kind:'interval',fromMillis:from,toMillis:to,bytes:67.1e9,bytesPerSec:67.1e9/((to-from)/1000)};
const roll={kind:'rollover',fromMillis:to,toMillis:to+1800e3,bytes:null,bytesPerSec:0};

const chart=svChart([tail,roll],'all');
assert(chart.includes('srvd-bar2'),'filled tail must draw as a measured bar');
assert(chart.includes('67.10 GB'),'filled tail bytes missing from the chart: '+chart);
assert(chart.includes('12-26 12:14 → 12-26 16:00'),'filled tail span missing: '+chart);
assert(chart.includes('no data for this period (new week, not measured)'),'unfilled rollover must stay a gap');

/* the 3h 46m window credits its bytes to the day it ends in (PST) */
const dayStart=new Date(2026,11,26).getTime();
const day=svDayGroup([tail], dayStart, new Date(2026,11,27).getTime());
assert(day.bytes===67.1e9, 'tail day bytes '+day.bytes);
assert(Math.abs(day.hours-(to-from)/3600e3)<1e-9, 'tail day hours '+day.hours);
assert(day.carry===false&&day.carried===false, 'a same-day window carries nothing');

/* hourly patterns skip a window longer than three hours */
const b=tpBuckets([tail],to);
assert(b.hours.every(h=>h.bytes===0&&h.ms===0),'tail must not fill an hourly bucket');
assert(b.days.every(d=>d.bytes===0&&d.ms===0),'tail must not fill a day bucket');
assert(tpCoverage([tail],from,from+3600e3)===null,'an hour under a 3h46m window is not covered');
`
	runNode(t, node, code)
}

// The served table shows the filled tail as a measured row with the long
// window note, and an unfilled rollover keeps its unmeasured row.
func TestServedPanelShowsFilledRolloverTail(t *testing.T) {
	node, code := freshnessHarness(t)
	runNode(t, node, code+funcBody(t, indexHTML, "function servedPanelHTML(")+`
const window={};
const svDays=()=>[], svDaysRowHTML=()=>"", svWeeksChart=()=>"", svChart=()=>"", tpPanels=()=>({clock:"",rest:""}), EP_PENDING=()=>null;
const minute=60000, start=Date.UTC(2030,0,2);
const tail={kind:"interval",fromMillis:start,toMillis:start+226*minute,bytes:67.1e9,bytesPerSec:67.1e9/(226*60)};
const roll={kind:"rollover",fromMillis:start+226*minute,toMillis:start+256*minute,bytes:null,bytesPerSec:0};
const html=servedPanelHTML({epochs:[],served:{block:{blockStartMillis:start,asOfMillis:start+256*minute,blockNumber:1,blockEpoch:1,blockBytes:1},intervals:[tail,roll]}},false);
assert(html.includes("Long window: this is an average over 3h 46m"),"long window note for the filled tail");
assert(html.includes("67.10 GB"),"filled tail bytes missing");
assert((html.match(/new week, not measured/g)||[]).length===1,"only the unfilled rollover says not measured");
`)
}
