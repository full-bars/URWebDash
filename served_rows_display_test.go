package main

import "testing"

func TestServedIntervalRows(t *testing.T) {
	node, code := freshnessHarness(t)
	runNode(t, node, code+funcBody(t, indexHTML, "function servedPanelHTML(")+`
const window={};
const svToggle=(k,a,b)=>b(), svLifetime=()=>"";
const svDays=()=>[], svDaysRowHTML=()=>"", svWeeksChart=()=>"", svChart=()=>"", tpPanels=()=>({clock:"",rest:""}), EP_PENDING=()=>null;
const minute=60000, start=Date.UTC(2030,0,2);
const iv=(from,mins,bytes,rate)=>({kind:"interval",fromMillis:start+from*minute,toMillis:start+(from+mins)*minute,bytes,bytesPerSec:rate});
const intervals=[iv(0,30,1e9,111),iv(30,61,2e9,222),iv(91,90,3e9,333),iv(181,232,4e9,999999),iv(413,30,1e9,444),iv(443,30,1e9,555)];
const html=servedPanelHTML({epochs:[],served:{block:{blockStartMillis:start,asOfMillis:start+473*minute,blockNumber:1,blockEpoch:1,blockBytes:1},intervals}},false);
assert(html.includes("<th class=\"r\">Length</th>")&&html.includes("Per hour"),"missing columns");
assert(html.includes("30m")&&html.includes("1h 01m")&&html.includes("3h 52m"),"duration formatting");
assert(html.includes("2.00 GB/h"),"hourly rate");
assert(html.includes("Estimated hourly rate: exact total averaged over 3h 52m"),"the 3h 52m gap carries the estimate note");
assert((html.match(/Long window: this is an average over/g)||[]).length===0,"a gap up to 24h is an estimate, not a plain long window");
assert(/srvd-long-mark/.test(html),"the long window mark stays on the row");
assert(!html.includes("999999 B/s"),"estimated interval in sparkline");
`)
}
