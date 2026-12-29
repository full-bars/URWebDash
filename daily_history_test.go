package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// dailyHistoryJS returns the byte formatters, the local day bounds and the
// whole daily-history block, which is everything the cards and the calendar
// share.
func dailyHistoryJS(t *testing.T) string {
	t.Helper()
	return sliceBetween(t, indexHTML, "function svBytes(", "/* Transfer rate:")
}

// dailyPanelJS returns the served panel with the daily-history block and the
// clock formatter its label helpers call.
func dailyPanelJS(t *testing.T) string {
	t.Helper()
	return "const svToggle=(k,a,b)=>b(), svLifetime=()=>\"\";\n" +
		funcBody(t, indexHTML, "function clockFormat(") +
		sliceBetween(t, indexHTML, "function EPR(", "/* The three figures that lead")
}

// The one grouping helper credits bytes to the local day the interval ends in
// (midnight counts to the day before), clips coverage to the day, ignores
// unmeasured intervals and works on 23 and 25 hour days.
func TestDailyHistoryDayGrouping(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	runNode(t, node, `const assert=(b,m)=>{ if(!b) throw Error(m); };
`+dailyHistoryJS(t)+`
const H=3600e3;
const L=(y,m,d,h)=>{ const x=new Date(y,m,d,h||0,0,0,0); return x.getTime(); };
const iv=(from,to,bytes,kind)=>Object.assign({fromMillis:from,toMillis:to,bytes:bytes,bytesPerSec:1,kind:kind||'interval'});

/* 23 and 25 hour local days bound the grouping, not 24 hour arithmetic */
const spring=L(2026,2,8), fall=L(2026,10,1);
assert(svNextDay(spring)-spring===23*H, 'spring day is '+(svNextDay(spring)-spring)/H+' h, want 23');
assert(svNextDay(fall)-fall===25*H, 'fall day is '+(svNextDay(fall)-fall)/H+' h, want 25');

/* a full ordinary day: 24 hourly intervals, the last ending at midnight */
const d0=L(2026,0,10);
const full=[];
for(let h=0;h<24;h++) full.push(iv(L(2026,0,10,h), L(2026,0,10)+h*H+H, 1e9));
let day=svDayGroup(full, d0, svNextDay(d0));
assert(day.bytes===24e9, 'full day bytes '+day.bytes);
assert(day.hours===24, 'full day hours '+day.hours);
assert(day.whole===true, 'a fully covered day must be whole');
assert(day.carry===false, 'a day of its own intervals must not carry');

/* midnight belongs to the day before: the last interval ends exactly at 00:00 */
const last=svDayGroup([iv(L(2026,0,11,23), L(2026,0,12), 7e9)], L(2026,0,11), svNextDay(L(2026,0,11)));
assert(last.bytes===7e9 && last.hours===1, 'the midnight interval must land on the day before: '+JSON.stringify(last));
const nextDay=svDayGroup([iv(L(2026,0,11,23), L(2026,0,12), 7e9)], L(2026,0,12), svNextDay(L(2026,0,12)));
assert(nextDay.bytes===null && nextDay.hours===0, 'midnight must not leak into the next day: '+JSON.stringify(nextDay));

/* a rollover or a correction measures nothing and covers nothing */
const gaps=svDayGroup([iv(L(2026,0,10,0), L(2026,0,10,6), null, 'rollover'), iv(L(2026,0,10,6), L(2026,0,10,12), 9e9, 'correction')], d0, svNextDay(d0));
assert(gaps.bytes===null && gaps.hours===0 && gaps.whole===false, 'gaps must add neither bytes nor coverage: '+JSON.stringify(gaps));

/* a normal hourly poll crossing midnight is not flagged and keeps the day
   whole: every day of a week of such polls carries its own figure */
const weekIvs=[];
for(let k=-1;k<7*24;k++){
  const from=L(2026,0,4)+k*H+37*60e3;
  weekIvs.push(iv(from, from+H, 1e9));
}
const weekDays=svDayGroups(weekIvs, svDayStarts(L(2026,0,10), 7));
assert(weekDays.every(d=>d.bytes===24e9 && d.hours===24 && d.whole===true && d.carry===false && d.carried===false),
  'a week of hourly polls crossing midnight must not be flagged: '+JSON.stringify(weekDays[0]));
assert(svDayTotalText(weekDays)==='7 days: 168.00 GB', 'a normal week is not partial: '+svDayTotalText(weekDays));
assert(svDayCardSub(weekDays[0])==='whole day counted', 'normal crossing card: '+svDayCardSub(weekDays[0]));
assert(svDhNote(weekDays[0], null)==='', 'normal crossing note: '+svDhNote(weekDays[0], null));

/* a span crossing midnight at the threshold (two poll spans) is not flagged */
const near=iv(L(2026,0,9,23), L(2026,0,10,1), 5e9);
assert(svDayGroup([near], L(2026,0,9), svNextDay(L(2026,0,9))).carried===false, 'a two-hour cross is not flagged');
assert(svDayGroup([near], d0, svNextDay(d0)).carry===false, 'a two-hour cross is not carried in');

/* the threshold follows the poll cadence: on a fifteen-minute poller a one
   hour span crossing midnight is clearly longer than a normal poll */
const q=15*60e3, fast=[];
for(let t=L(2026,0,9); t<L(2026,0,9,23)+30*60e3; t+=q) fast.push(iv(t, t+q, 1e9));
fast.push(iv(L(2026,0,9,23)+30*60e3, L(2026,0,10)+30*60e3, 1e9));
for(let t=L(2026,0,10)+30*60e3; t<L(2026,0,10,6); t+=q) fast.push(iv(t, t+q, 1e9));
const fastBefore=svDayGroup(fast, L(2026,0,9), svNextDay(L(2026,0,9)));
const fastAfter=svDayGroup(fast, L(2026,0,10), svNextDay(L(2026,0,10)));
assert(fastBefore.carried===true && fastAfter.carry===true, 'on a 15 min cadence a one hour cross is a gap: '+JSON.stringify([fastBefore.carried, fastAfter.carry]));

/* a gap from the day before: bytes on the ending day, coverage clipped both
   sides, both days flagged */
const gapIvs=[];
for(let h=0;h<22;h++) gapIvs.push(iv(L(2026,0,9,h), L(2026,0,9,h)+H, 1e9));
gapIvs.push(iv(L(2026,0,9,22), L(2026,0,10,3), 5e9));
for(let h=3;h<24;h++) gapIvs.push(iv(L(2026,0,10,h), L(2026,0,10,h)+H, 1e9));
const before=svDayGroup(gapIvs, L(2026,0,9), svNextDay(L(2026,0,9)));
const after=svDayGroup(gapIvs, L(2026,0,10), svNextDay(L(2026,0,10)));
assert(before.bytes===22e9 && before.hours===24 && before.whole===true && before.carried===true && before.carry===false, 'the day a long span starts in: '+JSON.stringify(before));
assert(after.bytes===26e9 && after.hours===24 && after.whole===true && after.carry===true && after.carried===false, 'the day a long span ends in carries it: '+JSON.stringify(after));
assert(svDhNote(before, null)==='a span ends the next day', 'note of the leaving day: '+svDhNote(before, null));
assert(svDhNote(after, null)==='includes a span from the day before', 'note of the entering day: '+svDhNote(after, null));
assert(svDayCardSub(before)==='spans two days', 'card of the leaving day: '+svDayCardSub(before));
assert(svDayCardSub(after)==='spans two days', 'card of the entering day: '+svDayCardSub(after));

/* a day whose last hourly span is a long gap running past midnight is whole
   in coverage but carries a span out; the next day carries it in */
const outIvs=[];
for(let h=0;h<23;h++) outIvs.push(iv(L(2026,0,14,h), L(2026,0,14,h)+H, 1e9));
outIvs.push(iv(L(2026,0,14,23), L(2026,0,15,3), 4e9));
const outDay=svDayGroup(outIvs, L(2026,0,14), svNextDay(L(2026,0,14)));
const inDay=svDayGroup(outIvs, L(2026,0,15), svNextDay(L(2026,0,15)));
assert(outDay.bytes===23e9 && outDay.hours===24 && outDay.whole===true && outDay.carried===true && outDay.carry===false, 'the day a span leaves: '+JSON.stringify(outDay));
assert(inDay.bytes===4e9 && inDay.hours===3 && inDay.carry===true && inDay.carried===false && inDay.whole===false, 'the day a span enters: '+JSON.stringify(inDay));
assert(svDhNote(outDay, null)==='a span ends the next day', 'note of the leaving day: '+svDhNote(outDay, null));
assert(svDhNote(inDay, null)==='3.0 h counted · includes a span from the day before', 'note of the entering day: '+svDhNote(inDay, null));
assert(svDayCardSub(outDay)==='spans two days', 'card of the leaving day: '+svDayCardSub(outDay));
assert(svDayCardSub(inDay)==='3.0 h counted · spans two days', 'card of the entering day: '+svDayCardSub(inDay));

/* a long span over three days is clipped per day and never split */
const long=iv(L(2026,0,10,22), L(2026,0,12,2), 9e9);
const days3=svDayGroups([long], [L(2026,0,10), L(2026,0,11), L(2026,0,12)]);
assert(days3[0].bytes===null && days3[0].hours===2, 'first day of a long span: '+JSON.stringify(days3[0]));
assert(days3[1].bytes===null && days3[1].hours===24, 'middle day of a long span: '+JSON.stringify(days3[1]));
assert(days3[2].bytes===9e9 && days3[2].hours===2 && days3[2].carry===true, 'ending day of a long span: '+JSON.stringify(days3[2]));

/* the middle day of a long span has coverage but no figure of its own */
assert(days3[1].bytes===null && days3[1].whole===true, 'middle day is covered');
assert(svDhNote(days3[1], null)==='included in a later day', 'middle day note: '+svDhNote(days3[1], null));

/* a 23 hour day fully covered is whole; one hour short is not */
const springIvs=[];
for(let h=0;h<23;h++) springIvs.push(iv(spring+h*H, spring+h*H+H, 1e9));
const springDay=svDayGroup(springIvs, spring, svNextDay(spring));
assert(springDay.hours===23 && springDay.whole===true, 'a full 23 h day must be whole: '+JSON.stringify(springDay));
const springShort=svDayGroup(springIvs.slice(0,22), spring, svNextDay(spring));
assert(springShort.hours===22 && springShort.whole===false, 'a 22 h day of 23 h must be partial: '+JSON.stringify(springShort));

/* a 25 hour day fully covered is whole; 24 of its 25 hours is not */
const fallIvs=[];
for(let h=0;h<25;h++) fallIvs.push(iv(fall+h*H, fall+h*H+H, 1e9));
const fallDay=svDayGroup(fallIvs, fall, svNextDay(fall));
assert(fallDay.hours===25 && fallDay.whole===true, 'a full 25 h day must be whole: '+JSON.stringify(fallDay));
const fallShort=svDayGroup(fallIvs.slice(0,24), fall, svNextDay(fall));
assert(fallShort.hours===24 && fallShort.whole===false, '24 h of a 25 h day must be partial: '+JSON.stringify(fallShort));
`)
}

// The total sums exactly the seven cards shown and says briefly when a day is
// partial or has no figure.
func TestDailyHistoryTotal(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	runNode(t, node, `const assert=(b,m)=>{ if(!b) throw Error(m); };
`+dailyHistoryJS(t)+`
const H=3600e3;
const L=(y,m,d,h)=>{ const x=new Date(y,m,d,h||0,0,0,0); return x.getTime(); };
const mk=(bytes,whole,hours)=>({start:0,end:1,bytes:bytes,whole:whole,hours:hours===undefined?24:hours});
const all=Array.from({length:7},()=>mk(100e9,true));
assert(svDayTotalText(all)==='7 days: 700.00 GB', 'full week: '+svDayTotalText(all));
const part=all.map((d,i)=>i===0?mk(50e9,false,12):d);
assert(svDayTotalText(part)==='7 days: 650.00 GB · partial', 'partial week: '+svDayTotalText(part));
const missing=all.map((d,i)=>i===2?mk(null,false,0):d);
assert(svDayTotalText(missing)==='6 of 7 days: 600.00 GB', 'missing day: '+svDayTotalText(missing));
const carriedDay=all.map((d,i)=>i===0?{start:0,end:1,bytes:100e9,whole:true,hours:24,carry:false,carried:true}:d);
assert(svDayTotalText(carriedDay)==='7 days: 700.00 GB · partial', 'a carried span marks the total partial: '+svDayTotalText(carriedDay));
const both=part.map((d,i)=>i===2?mk(null,false,0):d);
assert(svDayTotalText(both)==='6 of 7 days: 550.00 GB · partial', 'missing and partial: '+svDayTotalText(both));
assert(svDayTotalText(all.map(()=>mk(null,false,0)))==='0 of 7 days: —', 'no figure at all: '+svDayTotalText(all.map(()=>mk(null,false,0))));

/* the total is the sum of exactly the seven cards svDays returns: an eighth
   measured day exists in the intervals and must stay out of it */
const ivs=[];
let t=L(2026,0,13);
const end=L(2026,0,21,12);
while(t<end){ ivs.push({kind:'interval',fromMillis:t,toMillis:t+H,bytes:1e9,bytesPerSec:1}); t+=H; }
const window={};
let D={served:{block:{asOfMillis:end,blockStartMillis:L(2026,0,18),blockNumber:1,blockEpoch:1,blockBytes:1},intervals:ivs}};
assert(svDays(ivs).length===7, 'seven day cards');
assert(svDays(ivs)[0].start===L(2026,0,21), 'newest card is the newest measured day');
assert(svDays(ivs).every(d=>d.bytes!=null), 'each shown day has a figure');
/* Jan 15..20 are full (24 GB each), Jan 21 has 12 hours so far (12 GB) */
assert(svDayTotalText(svDays(ivs))==='7 days: 156.00 GB · partial', 'cards total: '+svDayTotalText(svDays(ivs)));
`)
}

// Paging back moves seven local days per step, reads weeks the 15-day payload
// covers from it, asks /api/served/days for older months and stops at the
// first reading.
func TestDailyHistoryCardPaging(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	runNode(t, node, `const assert=(b,m)=>{ if(!b) throw Error(m); };
const window={};
const fetched=[];
const fetch=url=>{ fetched.push(url); return new Promise(()=>{}); };
`+dailyHistoryJS(t)+`
const H=3600e3;
const L=(y,m,d,h)=>{ const x=new Date(y,m,d,h||0,0,0,0); return x.getTime(); };
const ivs=[];
let t=L(2026,0,5,12);
const end=L(2026,0,20,12);
while(t<end){ ivs.push({kind:'interval',fromMillis:t,toMillis:t+H,bytes:1e9,bytesPerSec:1}); t+=H; }
let D={served:{block:{asOfMillis:end,blockStartMillis:L(2026,0,18),blockNumber:1,blockEpoch:1,blockBytes:1},intervals:ivs}};

/* page 0: the newest seven days, all inside the payload */
let days=svDays(ivs);
assert(days.length===7 && days[0].start===L(2026,0,20) && days[6].start===L(2026,0,14), 'page 0 days');
assert(days.canOlder===true, 'page 0 can page back');
assert(fetched.length===0, 'page 0 must not fetch: '+fetched.join());

/* page 1: the seven days before it, still inside the 15-day payload */
window.__srvdPage=1;
days=svDays(ivs);
assert(days[0].start===L(2026,0,13) && days[6].start===L(2026,0,7), 'page 1 days: '+days.map(d=>new Date(d.start).getDate()));
assert(days.every(d=>d.bytes!=null), 'page 1 is still covered by the payload');
assert(fetched.length===0, 'page 1 must not fetch: '+fetched.join());

/* page 2 reaches before the payload: it asks for the two months it touches */
window.__srvdPage=2;
days=svDays(ivs);
assert(days.length===7, 'page 2 still shows seven cards');
assert(days.every(d=>d.loading===true && d.bytes===null), 'page 2 waits for its months');
assert(fetched.length===2, 'page 2 fetches its two months: '+fetched.join());
assert(fetched.indexOf('/api/served/days?start='+L(2025,11,1)+'&end='+L(2026,0,1))>=0, 'December request: '+fetched.join());
assert(fetched.indexOf('/api/served/days?start='+L(2026,0,1)+'&end='+L(2026,1,1))>=0, 'January request: '+fetched.join());
svDays(ivs);
assert(fetched.length===2, 'a pending month is not asked for twice');

/* when both months arrive the page renders from them, an interval on the
   month edge counted once */
const decIvs=[], novIvs=[];
for(let x=L(2025,11,30,23); x<L(2026,0,2); x+=H){ novIvs.push({kind:'interval',fromMillis:x,toMillis:x+H,bytes:1e9,bytesPerSec:1}); }
novIvs.push({kind:'interval',fromMillis:L(2025,11,31,23),toMillis:L(2026,0,1),bytes:1e9,bytesPerSec:1});
for(let x=L(2026,0,4); x<L(2026,0,7); x+=H){ decIvs.push({kind:'interval',fromMillis:x,toMillis:x+H,bytes:1e9,bytesPerSec:1}); }
svDhCache['2025-12']={intervals:novIvs,firstAsOf:L(2025,11,29),latestAsOf:end,archiveEnd:0};
svDhCache['2026-01']={intervals:decIvs,firstAsOf:L(2025,11,29),latestAsOf:end,archiveEnd:0};
delete svDhPending['2025-12']; delete svDhPending['2026-01'];
days=svDays(ivs);
assert(days[0].start===L(2026,0,6) && days[6].start===L(2025,11,31), 'page 2 days');
assert(days.every(d=>!d.loading), 'page 2 is ready');
assert(days[0].bytes===24e9, 'the interval on the month edge must be counted once: '+days[0].bytes);
assert(days.canOlder===true, 'readings exist before page 2');
svDhCache['2025-12'].firstAsOf=L(2025,11,31);
svDhCache['2026-01'].firstAsOf=L(2025,11,31);
days=svDays(ivs);
assert(days.canOlder===false, 'page 2 holds the first reading, so paging back stops');
delete svDhCache['2025-12'];
`)
}

// The calendar grid has a bar per day with a figure, blank cells without one,
// a pressed day, a note only when the day is partial or uncertain, and none of
// the rejected chrome.
func TestDailyHistoryCalendarHTML(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	runNode(t, node, `const assert=(b,m)=>{ if(!b) throw Error(m); };
`+dailyHistoryJS(t)+`
const H=3600e3;
const L=(y,m,d,h)=>{ const x=new Date(y,m,d,h||0,0,0,0); return x.getTime(); };
const iv=(from,to,bytes,kind)=>Object.assign({fromMillis:from,toMillis:to,bytes:bytes,bytesPerSec:1,kind:kind||'interval'});

assert(svMonthStarts('2026-09').length===30, 'September has 30 days');
assert(svMonthStarts('2026-10').length===31, 'October has 31 days');
assert(svMonthStarts('2028-02').length===29, 'February 2028 has 29 days');
assert(svMonthStarts('2026-02').length===28, 'February 2026 has 28 days');
assert(svMonthKey(L(2026,11,31))==='2026-12', 'month key crosses a year: '+svMonthKey(L(2026,11,31)));
assert(svMonthPrev('2026-01')==='2025-12' && svMonthNext('2025-12')==='2026-01', 'month steps cross a year');

/* September 2026 has no DST shift: days 1-4 full, day 5 three hours, day 6
   carries from day 5, days 7-8 full, day 9 nothing, later days nothing */
const ivs=[];
const fullDay=d=>{ for(let h=0;h<24;h++) ivs.push(iv(L(2026,8,d,h), L(2026,8,d,h)+H, 1e9)); };
[1,2,3,4,7,8].forEach(fullDay);
ivs.push(iv(L(2026,8,5,10), L(2026,8,5,13), 3e9));
ivs.push(iv(L(2026,8,5,22), L(2026,8,6,2), 5e9));
const starts=svMonthStarts('2026-09');
const meta={firstAsOf:L(2026,8,1), latestAsOf:L(2026,8,9,12), archiveEnd:0};
const days=svDayGroups(ivs, starts);
days.forEach(d=>{ d.future=d.start>L(2026,8,25); d.today=d.start===L(2026,8,25); });
const sel=L(2026,8,4);
const grid=svDhGridHTML(days, sel, meta);

assert((grid.match(/class="svdh-wd"/g)||[]).length===7, 'seven weekday cells');
assert((grid.match(/class="svdh-pad"/g)||[]).length===new Date(L(2026,8,1)).getDay(), 'pads before day 1');
assert((grid.match(/onclick="svDhPick\(/g)||[]).length===25, 'one pick button per past or present day: '+(grid.match(/onclick="svDhPick\(/g)||[]).length);
assert((grid.match(/class="svdh-day svdh-future"/g)||[]).length===5, 'days 26-30 are plain future cells');

const have=days.filter(d=>d.bytes!=null).length;
assert(have===8, 'eight days have a figure: '+have);
assert((grid.match(/class="svdh-bar"/g)||[]).length===have, 'one bar per day with a figure');
const noBarDay=grid.split('data-day="'+L(2026,8,9)+'"')[1].split('</button>')[0];
assert(!noBarDay.includes('svdh-bar') && noBarDay.includes('no figure'), 'a day without a reading stays blank: '+noBarDay);

assert((grid.match(/aria-pressed="true"/g)||[]).length===1, 'one pressed day');
const pressed=grid.split('aria-pressed="true"')[0].split('<button').pop();
assert(pressed.includes('data-day="'+sel+'"'), 'the pressed day is the picked day: '+pressed);

const info=(d,extra)=>svDhInfoHTML(days, d.start, extra||meta);
const fullInfo=info(days.find(d=>d.start===L(2026,8,4)));
assert(fullInfo.includes('24.00 GB'), 'info shows the picked day total: '+fullInfo);
assert(!fullInfo.includes('<small>'), 'a whole day carries no note: '+fullInfo);
const partInfo=info(days.find(d=>d.start===L(2026,8,5)));
assert(partInfo.includes('3.00 GB') && partInfo.includes('<small>') && partInfo.includes('h counted'), 'a partial day says how many hours counted: '+partInfo);
const carryInfo=info(days.find(d=>d.start===L(2026,8,6)));
assert(carryInfo.includes('5.00 GB') && carryInfo.includes('span from the day before'), 'a carried span is flagged: '+carryInfo);
const noneInfo=info(days.find(d=>d.start===L(2026,8,9)));
assert(noneInfo.includes('—') && noneInfo.includes('no readings'), 'a day with no reading says so: '+noneInfo);
const afterInfo=info(days.find(d=>d.start===L(2026,8,20)));
assert(afterInfo.includes('after the last reading'), 'a day past the last reading says so: '+afterInfo);
const beforeInfo=svDhInfoHTML(days, L(2026,8,9), {firstAsOf:L(2026,8,15), latestAsOf:L(2026,8,25), archiveEnd:0});
assert(beforeInfo.includes('before the first reading'), 'a day before the first reading says so: '+beforeInfo);
const archiveInfo=svDhInfoHTML(days, L(2026,8,9), {firstAsOf:L(2026,8,15), latestAsOf:L(2026,8,25), archiveEnd:L(2026,8,10)});
assert(archiveInfo.includes('old counters only'), 'a day the old counters cover says so: '+archiveInfo);

assert(grid.includes('aria-label="'+svDhDayLabel(L(2026,8,9))+', no figure, no readings"'), 'aria label of a blank day');
assert(grid.includes('aria-label="'+svDhDayLabel(L(2026,8,4))+', 24.00 GB"'), 'a whole day aria label carries no note');
assert(!/See Archive|Today|legend|●|>A</.test(grid+fullInfo+partInfo+noneInfo), 'rejected chrome appeared in the calendar');
assert(!grid.includes('data-sv="dh-0"'), 'a future day is not a button');
`)
}

// A midnight DST change must not double a day: every adjacent local date is
// built from year, month and day in both directions and page jumps, so day
// bounds meet, no interval is counted twice, and cards and calendar agree.
func TestDailyHistoryDSTDayBounds(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	cases := []struct {
		tz        string
		y, m, day int
	}{
		{"America/Santiago", 2026, 8, 6},
		{"America/Havana", 2026, 2, 8},
		{"America/Los_Angeles", 2026, 2, 8},
	}
	for _, tc := range cases {
		harness := `const assert=(b,m)=>{ if(!b) throw Error(m); };
const window={};
const fetch=()=>new Promise(()=>{});
` + dailyHistoryJS(t) + `
const H=3600e3;
const Y=__Y__, M=__M__, DAY=__DAY__;
const C=(y,m,d)=>new Date(y,m,d).getTime();
const L=(y,m,d,h,mi)=>{ const x=new Date(y,m,d,h||0,mi||0,0,0); return x.getTime(); };
const iv=(from,to,bytes,kind)=>Object.assign({fromMillis:from,toMillis:to,bytes:bytes,bytesPerSec:1,kind:kind||'interval'});
const dayKey=ms=>{ const x=new Date(ms); return x.getFullYear()+'-'+SV_P(x.getMonth()+1)+'-'+SV_P(x.getDate()); };

/* adjacent day bounds meet forward and backward across the DST day */
const spring=C(Y,M,DAY);
const endDay=svDayStart(spring+12*H);
assert(endDay===spring, 'day start of the transition day: '+new Date(endDay));
const starts=svDayStarts(endDay,7);
for(let i=0;i<7;i++){
  assert(starts[i]===C(Y,M,DAY-i), 'card start '+i+' must be local midnight of day '+(DAY-i)+': '+new Date(starts[i])+' vs '+new Date(C(Y,M,DAY-i)));
}
for(let i=1;i<7;i++){
  assert(svNextDay(starts[i])===starts[i-1], 'adjacent bounds must meet: '+new Date(svNextDay(starts[i]))+' vs '+new Date(starts[i-1]));
}
assert(svNextDay(spring)===C(Y,M,DAY+1), 'forward step across the transition day: '+new Date(svNextDay(spring)));

/* report reproduction: hourly intervals ending at :30, only the interval
   ending at 00:30 on the day after the transition carries 100 bytes */
const newest=L(Y,M,DAY+2,12,30);
const ivs=[];
for(let t=C(Y,M,DAY-7)+30*60e3; t<=newest; t+=H){
  ivs.push(iv(t-H,t,t===C(Y,M,DAY+1)+30*60e3?100:0));
}
let D={served:{block:{asOfMillis:newest,blockStartMillis:C(Y,M,DAY+1),blockNumber:1,blockEpoch:1,blockBytes:1},intervals:ivs}};
window.__srvdPage=0;
let cards=svDays(ivs);
assert(cards.length===7,'seven cards');
const onDay=cards.find(d=>d.start===C(Y,M,DAY));
const nextDay=cards.find(d=>d.start===C(Y,M,DAY+1));
assert(onDay&&nextDay, 'cards for the transition day and the day after');
assert(onDay.bytes===0, 'the transition day must not take the next day interval: '+onDay.bytes);
assert(nextDay.bytes===100, 'the day after the transition must take its own interval: '+nextDay.bytes);
let sum=0; for(const d of cards) sum+=d.bytes==null?0:d.bytes;
assert(sum===100,'cards week total must be 100: '+sum);

/* calendar bounds meet and the calendar agrees with every card */
const monthKey=svMonthKey(newest);
const calStarts=svMonthStarts(monthKey);
for(let i=1;i<calStarts.length;i++){
  assert(svNextDay(calStarts[i-1])===calStarts[i], 'calendar bounds must meet: '+new Date(calStarts[i-1])+' -> '+new Date(calStarts[i]));
}
const cal=svDayGroups(ivs,calStarts);
const byKey={}; for(const d of cal) byKey[dayKey(d.start)]=d;
for(const d of cards){
  const c=byKey[dayKey(d.start)];
  assert(c&&c.start===d.start, 'calendar day must have the same start as the card: '+dayKey(d.start)+' '+new Date(c&&c.start)+' vs '+new Date(d.start));
  assert(c.bytes===d.bytes&&c.ms===d.ms, 'calendar day must carry the card figure: '+dayKey(d.start)+' card='+d.bytes+' cal='+c.bytes);
}
const calOn=byKey[dayKey(spring)], calNext=byKey[dayKey(C(Y,M,DAY+1))];
assert(calOn.bytes===0&&calNext.bytes===100, 'calendar shows 0 on the transition day and 100 on the next: '+calOn.bytes+' '+calNext.bytes);
assert(calOn.end===C(Y,M,DAY+1), 'transition day ends at the next midnight');
assert(calOn.lenHours===23, 'transition day is 23 hours: '+calOn.lenHours);

/* no interval counted twice: every interval carries one byte */
const unitIvs=ivs.map(i=>Object.assign({},i,{bytes:1}));
D.served.intervals=unitIvs;
cards=svDays(unitIvs);
const oldest=cards[cards.length-1].start, newestEnd=svNextDay(cards[0].start);
for(let i=1;i<7;i++) assert(cards[i].end===cards[i-1].start, 'card bounds must meet with no overlap');
let totalMs=0, totalBytes=0, expectedBytes=0;
for(const d of cards){ totalMs+=d.ms; totalBytes+=d.bytes==null?0:d.bytes; }
for(const i of unitIvs) if(i.toMillis>oldest&&i.toMillis<=newestEnd) expectedBytes+=i.bytes;
assert(totalBytes===expectedBytes, 'no interval counted twice: cards='+totalBytes+' expected='+expectedBytes);
for(const i of unitIvs){
  if(i.toMillis<=oldest||i.toMillis>newestEnd) continue;
  let hits=0; for(const d of cards) if(i.toMillis>d.start&&i.toMillis<=d.end) hits++;
  assert(hits===1, 'interval ending '+new Date(i.toMillis)+' hit '+hits+' cards');
}
let covered=0;
for(const i of unitIvs){ const a=Math.max(i.fromMillis,oldest), b=Math.min(i.toMillis,newestEnd); if(b>a) covered+=b-a; }
assert(totalMs===covered, 'coverage counted once: cards='+totalMs+' union='+covered);
const calUnit=svDayGroups(unitIvs,calStarts);
let calSum=0; for(const c of calUnit) calSum+=c.bytes==null?0:c.bytes;
let calExpected=0; const mStart=C(Y,M,1), mEnd=C(Y,M+1,1);
for(const i of unitIvs) if(i.toMillis>mStart&&i.toMillis<=mEnd) calExpected+=i.bytes;
assert(calSum===calExpected, 'calendar no double count: '+calSum+' expected='+calExpected);

/* page jumps build the same local dates in both the cards and the dialog */
const springIvs=[];
for(let t=C(Y,M,DAY-15)+30*60e3; t<=L(Y,M,DAY,12,30); t+=H) springIvs.push(iv(t-H,t,1));
D={served:{block:{asOfMillis:L(Y,M,DAY,12,30)},intervals:springIvs}};
window.__srvdPage=0;
let p0=svDays(springIvs);
assert(p0[0].start===spring, 'newest card is the transition day start');
window.__srvdPage=1;
let p1=svDays(springIvs);
for(let i=0;i<7;i++) assert(p1[i].start===C(Y,M,DAY-7-i), 'page 1 card '+i+' start: '+new Date(p1[i].start)+' want '+new Date(C(Y,M,DAY-7-i)));
for(let i=1;i<7;i++) assert(svNextDay(p1[i].start)===p1[i-1].start, 'page 1 bounds meet: '+new Date(svNextDay(p1[i].start))+' vs '+new Date(p1[i-1].start));
let p1Sum=0; for(const d of p1) p1Sum+=d.bytes==null?0:d.bytes;
let p1Expected=0; const p1Oldest=p1[6].start, p1End=svNextDay(p1[0].start);
for(const i of springIvs) if(i.toMillis>p1Oldest&&i.toMillis<=p1End) p1Expected+=i.bytes;
assert(p1Sum===p1Expected, 'page 1 no double count: '+p1Sum+' expected='+p1Expected);
const fakeEl=()=>({open:false,disabled:false,textContent:'',innerHTML:'',showModal(){this.open=true;},setAttribute(){},removeAttribute(){},close(){}});
const els={};
['svdh-dialog','svdh-grid','svdh-info','svdh-month','svdh-prev','svdh-next','svdh-close'].forEach(id=>{ els[id]=fakeEl(); });
const document={getElementById:id=>els[id]||null, querySelector:()=>null};
function setHTML(el,html){ if(el.innerHTML===html) return false; el.innerHTML=html; return true; }
const realNow=Date.now;
Date.now=()=>L(Y,M,DAY+2,12);
window.__srvdPage=1;
svDhOpen();
assert(svDhState.sel===C(Y,M,DAY-7), 'dialog page-1 selection must be local midnight: '+new Date(svDhState.sel)+' want '+new Date(C(Y,M,DAY-7)));
Date.now=realNow;
`
		harness = strings.NewReplacer(
			"__Y__", fmt.Sprint(tc.y),
			"__M__", fmt.Sprint(tc.m),
			"__DAY__", fmt.Sprint(tc.day),
		).Replace(harness)
		runNodeTZ(t, node, tc.tz, harness)
	}
}

// The dialog opens on the week being viewed, never nests, steps months, picks
// days, keeps a load failure apart from no readings, and hands focus back.
func TestDailyHistoryDialog(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	runNode(t, node, `const assert=(b,m)=>{ if(!b) throw Error(m); };
`+dailyHistoryJS(t)+`
const H=3600e3;
const L=(y,m,d,h)=>{ const x=new Date(y,m,d,h||0,0,0,0); return x.getTime(); };
const realNow=Date.now;
Date.now=()=>L(2026,11,25,15);
const window={};

function fakeEl(id){ return {id:id, open:false, disabled:false, textContent:'', _html:'', __html:undefined,
  get innerHTML(){ return this._html; }, set innerHTML(v){ this._html=v; },
  showModal(){ if(this.open) throw Error('nested dialog'); this.open=true; modal++; },
  close(){ if(!this.open) return; this.open=false; svDhClosed(); },
  setAttribute(k,v){ if(k==='open') this.open=true; },
  removeAttribute(k){ if(k==='open') this.open=false; } }; }
let modal=0; const focused=[];
const els={};
['svdh-dialog','svdh-grid','svdh-info','svdh-month','svdh-prev','svdh-next','svdh-close'].forEach(id=>{ els[id]=fakeEl(id); });
function focusable(kind){ return {focus(){ focused.push(kind); } }; }
const historyBtn=focusable('day-history'), dayBtn=k=>focusable('day:'+k);
const document={
  activeElement:null,
  getElementById:id=>els[id]||null,
  querySelector(sel){
    if(sel==='[data-sv="day-history"]') return historyBtn;
    if(sel==='[data-sv="day-older"]') return focusable('day-older');
    const m=/^#svdh-grid \[data-sv="dh-(\d+)"\]$/.exec(sel);
    if(m) return els['svdh-grid'].innerHTML.includes('data-sv="dh-'+m[1]+'"')?dayBtn(m[1]):null;
    return null;
  }
};
function setHTML(el, html){ if(el.__html===html) return false; el.__html=html; el.innerHTML=html; return true; }
function svFill(){}

const dec=[];
for(let t=L(2026,11,1); t<L(2026,11,25,12); t+=H) dec.push({kind:'interval',fromMillis:t,toMillis:t+H,bytes:1e9,bytesPerSec:1});
const nov=[];
for(let t=L(2026,10,1); t<L(2026,11,10); t+=H) nov.push({kind:'interval',fromMillis:t,toMillis:t+H,bytes:2e9,bytesPerSec:1});
delete svDhCache['2026-12']; delete svDhCache['2026-11']; delete svDhFailed['2026-12']; delete svDhFailed['2026-11'];
svDhCache['2026-12']={intervals:dec,firstAsOf:L(2026,11,1),latestAsOf:L(2026,11,25,12),archiveEnd:0};
let D={served:{block:{asOfMillis:L(2026,11,25,12)},intervals:dec}};

/* opens on the week being viewed: page 1 ends Dec 18 */
window.__srvdPage=1;
svDhOpen();
assert(modal===1 && els['svdh-dialog'].open===true, 'the dialog opened once');
assert(svDhState.sel===L(2026,11,18), 'selected day is the newest day of the viewed week: '+new Date(svDhState.sel));
assert(svDhState.month==='2026-12', 'opens on that week month: '+svDhState.month);
assert(els['svdh-month'].textContent==='December 2026', 'month label: '+els['svdh-month'].textContent);
assert(els['svdh-grid'].innerHTML.includes('aria-pressed="true"'), 'a day is pressed');
assert(els['svdh-grid'].innerHTML.split('aria-pressed="true"')[0].split('<button').pop().includes('data-day="'+L(2026,11,18)+'"'), 'the viewed week day is pressed');
assert(els['svdh-info'].innerHTML.includes('Dec 18'), 'info names the picked day: '+els['svdh-info'].innerHTML);
assert(focused.includes('day:'+L(2026,11,18)), 'focus lands on the picked day: '+focused.join());
assert(els['svdh-next'].disabled===true, 'next is off on the current month');
assert(els['svdh-prev'].disabled===false, 'previous is open');

/* one dialog, never nested */
svDhOpen();
assert(modal===1, 'a second open must not open another dialog: '+modal);

/* picking a day moves the press and the info */
svDhPick(L(2026,11,10));
assert(svDhState.sel===L(2026,11,10), 'picked day kept');
assert(els['svdh-grid'].innerHTML.split('aria-pressed="true"')[0].split('<button').pop().includes('data-day="'+L(2026,11,10)+'"'), 'press moved to the picked day');
assert(els['svdh-info'].innerHTML.includes('Dec 10'), 'info follows the pick: '+els['svdh-info'].innerHTML);

/* stepping to a month the page has not loaded asks for it and shows Loading */
let asked=[];
const fetch=url=>{ asked.push(url); return new Promise(()=>{}); };
svDhStep(-1);
assert(svDhState.month==='2026-11', 'stepped to the previous month');
assert(els['svdh-month'].textContent==='November 2026', 'month label follows: '+els['svdh-month'].textContent);
assert(asked.length===1 && asked[0]==='/api/served/days?start='+L(2026,10,1)+'&end='+L(2026,11,1), 'asked for the month: '+asked.join());
assert(els['svdh-grid'].innerHTML.includes('Loading'), 'a month in flight shows Loading: '+els['svdh-grid'].innerHTML);
assert(els['svdh-info'].innerHTML==='', 'no info while the month is in flight');
assert(els['svdh-prev'].disabled===false && els['svdh-next'].disabled===false, 'nav stays open while loading');

/* when the month arrives the grid paints, selection clamps to the same day */
svDhCache['2026-11']={intervals:nov,firstAsOf:L(2026,10,1),latestAsOf:L(2026,11,10),archiveEnd:0};
delete svDhPending['2026-11'];
svDhRender();
assert(svDhState.sel===L(2026,10,10), 'selection follows the same day of month: '+new Date(svDhState.sel));
assert(els['svdh-grid'].innerHTML.includes('data-day="'+L(2026,10,10)+'"'), 'November grid painted');
assert(els['svdh-info'].innerHTML.includes('Nov 10'), 'info follows the month: '+els['svdh-info'].innerHTML);
assert(els['svdh-prev'].disabled===true, 'no month before the first reading: '+(els['svdh-prev'].disabled));

/* a failed month is told apart from a month with no readings */
svDhFailed['2026-10']=true;
svDhCache['2026-10']={intervals:[],firstAsOf:0,latestAsOf:0,archiveEnd:0};
delete svDhFailed['2026-10'];
svDhFailed['2026-10']=true;
els['svdh-prev'].disabled=false;
svDhState.month='2026-10';
svDhRender();
assert(els['svdh-grid'].innerHTML.includes('Load failed'), 'a failed month says Load failed: '+els['svdh-grid'].innerHTML);
svDhFailed['2026-10']=undefined; delete svDhFailed['2026-10'];
svDhRender();
assert(els['svdh-grid'].innerHTML.includes('data-day="'+L(2026,9,10)+'"') && els['svdh-info'].innerHTML.includes('no readings'), 'an empty month renders days with no readings');
assert(els['svdh-next'].disabled===false, 'next reopens from an older month');
svDhStep(1); svDhStep(1);
assert(svDhState.month==='2026-12', 'stepping forward lands on the current month: '+svDhState.month);
assert(els['svdh-next'].disabled===true, 'next is off on the current month');
svDhStep(1);
assert(svDhState.month==='2026-12', 'next past the current month does nothing');

/* closing hands focus back to Daily history and stops refresh repaints */
const before=els['svdh-grid'].innerHTML;
focused.length=0;
svDhClose();
assert(els['svdh-dialog'].open===false, 'dialog closed');
assert(svDhState.open===false, 'dialog state cleared');
assert(focused.includes('day-history'), 'focus returns to Daily history: '+focused.join());
D={served:{block:{asOfMillis:L(2026,11,25,12)},intervals:dec}};
svDhAfterFill();
assert(els['svdh-grid'].innerHTML===before, 'a closed dialog is not repainted');
Date.now=realNow;
`)
}

// The panel row carries the label, the total of the seven cards, the week
// arrows, Latest only after paging back, and Daily history, in that order.
func TestDailyHistoryPanelRow(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	runNode(t, node, `const assert=(b,m)=>{ if(!b) throw Error(m); };
const window={};
const fetch=()=>new Promise(()=>{});
let clockChoice='24h';
`+dailyPanelJS(t)+`
const H=3600e3;
const L=(y,m,d,h)=>{ const x=new Date(y,m,d,h||0,0,0,0); return x.getTime(); };
const ivs=[];
let t=L(2026,0,5,12);
const end=L(2026,0,20,12);
while(t<end){ ivs.push({kind:'interval',fromMillis:t,toMillis:t+H,bytes:1e9,bytesPerSec:1}); t+=H; }
let D={epochs:[],served:{block:{asOfMillis:end,blockStartMillis:L(2026,0,18),blockNumber:1,blockEpoch:1,blockBytes:1},
  intervals:ivs,weeks:[],last24h:null,total:null,pending:null,unlisted:[]}};

let html=servedPanelHTML(D,false);
const idx=s=>{ const i=html.indexOf(s); assert(i>=0, 'missing '+s); return i; };
assert(html.includes('data-sv="daytotal"'), 'the row shows a total');
assert(html.includes('>7 days: 156.00 GB · partial<'), 'total of the seven shown cards: '+html.slice(idx('daytotal')-40, idx('daytotal')+120));
assert(idx('data-sv="daytotal"')<idx('data-sv="day-older"'), 'total sits left of the arrows');
assert(idx('data-sv="day-older"')<idx('data-sv="day-newer"'), 'older then newer');
assert(idx('data-sv="day-newer"')<idx('data-sv="day-history"'), 'arrows sit left of Daily history');
assert(!html.includes('day-latest'), 'Latest stays hidden on the newest week');
assert(html.includes('data-sv="day-older" aria-label="Older week" onclick="svOlder()">'), 'older control present and enabled');
assert(html.includes('data-sv="day-newer" aria-label="Newer week" onclick="svNewer()" disabled>'), 'newer control is disabled on the newest week');
assert(html.includes('data-sv="day-history" onclick="svDhOpen()"'), 'Daily history opens the dialog');
assert(html.includes('Per day ('), 'the Per day label stays on the left');
assert(html.includes('>+12.00 GB<'), 'the newest card shows its figure: '+html.slice(idx('data-sv="day0"')-12, idx('data-sv="day0"')+60));
assert(html.includes('>12.0 h counted<'), 'the newest card says how much of the day is counted');
assert((html.match(/>whole day counted</g)||[]).length===6, 'the six full days say whole day counted: '+(html.match(/>whole day counted</g)||[]).length);

/* paging back: Latest appears at the left end of the control group, so the
   right-anchored arrows and Daily history never move under the pointer, and
   the paging position is kept across a rebuild */
window.__srvdPage=1;
html=servedPanelHTML(D,false);
assert(html.includes('data-sv="day-latest" onclick="svLatest()">Latest<'), 'Latest appears after paging back');
assert(idx('data-sv="day-latest"')<idx('data-sv="daytotal"'), 'Latest sits at the left of the controls, left of the arrows');
assert(idx('data-sv="day-older"')<idx('data-sv="day-newer"'), 'older then newer');
assert(idx('data-sv="day-newer"')<idx('data-sv="day-history"'), 'arrows sit left of Daily history');
assert(html.includes('data-sv="day-newer" aria-label="Newer week" onclick="svNewer()">'), 'newer is enabled away from the newest week');
assert(window.__srvdPage===1, 'the paging position survives a rebuild');
const again=servedPanelHTML(D,false);
assert(again===html, 'a refresh at the same page renders the same row');

/* a page older than the payload waits for its months without a stale total */
window.__srvdPage=2;
html=servedPanelHTML(D,false);
assert(!html.includes('data-sv="daytotal"'), 'no total while the older page loads');
assert(html.includes('>Loading…<'), 'cards say Loading while the older page loads: '+html.slice(idx('srvd-days'), idx('srvd-days')+400));
assert(html.includes('>Latest<'), 'Latest stays available while paging');
window.__srvdPage=0;
`)
}

// The day row is right anchored by margin-left:auto on the control group, so
// an element inserted at the group's left end extends it leftward and leaves
// every element to its right where it was. When Latest sat between the arrows
// and Daily history its width pushed both arrows left, and a second click at
// the previous-week arrow's spot landed on Latest and jumped back to the
// newest week. Latest belongs before the total, left of everything that
// holds still.
func TestDailyHistoryLatestKeepsArrowsStill(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	runNode(t, node, `const assert=(b,m)=>{ if(!b) throw Error(m); };
const window={};
const fetch=()=>new Promise(()=>{});
let clockChoice='24h';
`+dailyPanelJS(t)+`
const H=3600e3;
const L=(y,m,d,h)=>{ const x=new Date(y,m,d,h||0,0,0,0); return x.getTime(); };
const ivs=[];
let t=L(2026,0,5,12);
const end=L(2026,0,20,12);
while(t<end){ ivs.push({kind:'interval',fromMillis:t,toMillis:t+H,bytes:1e9,bytesPerSec:1}); t+=H; }
const D={epochs:[],served:{block:{asOfMillis:end,blockStartMillis:L(2026,0,18),blockNumber:1,blockEpoch:1,blockBytes:1},
  intervals:ivs,weeks:[],last24h:null,total:null,pending:null,unlisted:[]}};

const order=html=>{
  const ctl=html.slice(html.indexOf('class="srvd-dhctl"'), html.indexOf('Daily history'));
  return (ctl.match(/data-sv="[a-z-]+"/g)||[]);
};
window.__srvdPage=0;
const p0=order(servedPanelHTML(D,false));
assert(p0.join()==='data-sv="daytotal",data-sv="day-older",data-sv="day-newer",data-sv="day-history"', 'newest week controls: '+p0.join());

window.__srvdPage=1;
const p1=order(servedPanelHTML(D,false));
assert(p1[0]==='data-sv="day-latest"', 'Latest must lead the control group so the arrows never shift: '+p1.join());
assert(p1.join()==='data-sv="day-latest",data-sv="daytotal",data-sv="day-older",data-sv="day-newer",data-sv="day-history"', 'paged controls: '+p1.join());
/* everything the pointer can land on after the click must sit right of Latest */
for(const held of ['daytotal','day-older','day-newer','day-history']){
  assert(p1.indexOf('data-sv="'+held+'"')>0, held+' must keep its place right of Latest: '+p1.join());
}
window.__srvdPage=0;
`)
}

// Static pins on the page: one dialog outside the repainted cards, no rejected
// chrome, and the on-demand route registered beside /api/served.
func TestDailyHistoryStaticMarkers(t *testing.T) {
	if n := strings.Count(indexHTML, `id="svdh-dialog"`); n != 1 {
		t.Fatalf("svdh dialog count = %d, want exactly one dialog", n)
	}
	dialog := strings.Index(indexHTML, `<dialog id="svdh-dialog"`)
	if dialog < 0 {
		t.Fatal("the daily history dialog is missing")
	}
	if mainEnd := strings.Index(indexHTML, "</main>"); mainEnd < 0 || mainEnd > dialog {
		t.Error("the dialog must sit outside the repainted main content")
	}
	if slot := strings.Index(indexHTML, `<div id="served-ds"`); slot < 0 || dialog < slot {
		t.Error("the dialog must sit outside the served slots")
	}
	markup := sliceBetween(t, indexHTML, `<dialog id="svdh-dialog"`, `</dialog>`)
	for _, bad := range []string{"Today", "See Archive", "legend", "●", ">A<"} {
		if strings.Contains(markup, bad) {
			t.Errorf("the dialog markup carries rejected chrome %q", bad)
		}
	}
	for _, want := range []string{`aria-labelledby="svdh-title"`, `onclose="svDhClosed()"`, `id="svdh-close"`, `id="svdh-prev"`, `id="svdh-next"`, `id="svdh-grid"`, `onkeydown="svDhGridKey(event)"`, `id="svdh-info" class="svdh-info" aria-live="polite"`} {
		if !strings.Contains(markup, want) {
			t.Errorf("the dialog markup is missing %q", want)
		}
	}
	css := sliceBetween(t, indexHTML, "/* Daily history: the controls row above the day cards and the month dialog. */", ".rel-card{")
	for _, want := range []string{"dialog.svdh::backdrop", ".svdh-day:focus-visible", ".svdh-day[aria-pressed=true]", "@media (max-width:600px){.svdh-wrap", "var(--panel)", "var(--accent)", "var(--badge)"} {
		if !strings.Contains(css, want) {
			t.Errorf("the daily history style is missing %q", want)
		}
	}
	if strings.Contains(css, "#") && strings.Contains(css, "rgb(") {
		t.Error("the dialog style must use theme variables, not fixed colours")
	}
	// no fixed colour in the new blocks: every colour comes from the theme
	if strings.Contains(css, "background:#") || strings.Contains(css, "color:#") {
		t.Error("the dialog style hardcodes a colour instead of a theme variable")
	}
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), `mux.HandleFunc("/api/served/days", handleServedDays(db))`) {
		t.Error("the on-demand daily history route is not registered beside /api/served")
	}
	if !strings.Contains(string(src), `mux.HandleFunc("/api/served", handleServed(db))`) {
		t.Error("the 15-day /api/served route is missing")
	}
}
