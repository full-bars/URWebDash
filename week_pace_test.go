package main

import (
	"os/exec"
	"strconv"
	"testing"
)

// The "Cumulative pace" view of the week comparison: step lines on a
// matched-hours axis that break at unmatched hours, with a focus readout,
// while the two bar views keep their meaning.
func TestWeekComparisonCumulativePace(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	t.Setenv("TZ", "UTC")
	code := sliceBetween(t, indexHTML, "function EPR(", "function servedPanelHTML(")
	css := sliceBetween(t, indexHTML, ".srvd{--tp-pink", "@media(max-width:820px)")
	runNode(t, node, `process.env.TZ='UTC'; let clockChoice='24h'; const window={}; let D; const css=`+strconv.Quote(css)+`;`+funcBody(t, indexHTML, "function clockFormat(")+code+`
const check=(c,m)=>{if(!c) throw Error(m)};
const H=3600000, wk=7*86400000, start=Date.UTC(2030,0,6), prev=start-wk;
const iv=(f,t,b)=>({fromMillis:f,toMillis:t,bytes:b,kind:'interval'});
const line=(html,cls)=>{const m=html.match(new RegExp('<path class="tp-pace-line '+cls+'" d="([^"]*)"'));check(m,'missing line '+cls);return m[1];};
const segs=d=>d.split('M').filter(Boolean);
const tips=html=>[...html.matchAll(/<rect class="(tp-pace-hour|tp-pace-gap)"[^>]*tabindex="(-?\d)"[^>]*data-tip="([^"]*)"/g)].map(m=>({cls:m[1],tab:m[2],tip:m[3]}));
window.__tpMode='pace';

/* contiguous matched hours: one step line each, H/V moves only */
const flat=tpComparison([iv(prev,prev+H,100),iv(prev+H,prev+2*H,100),iv(start,start+H,150),iv(start+H,start+2*H,50)],start+2*H);
check(flat.includes('data-mode="pace"') && flat.includes('data-ctgroup'),'pace svg is one focus group');
for(const cls of ['tp-pace-cur','tp-pace-prev']){
  const d=line(flat,cls);
  check(segs(d).length===1,cls+' is one segment without gaps');
  check(/^M[\d.]+ [\d.]+(H[\d.]+V[\d.]+)+$/.test(d),cls+' uses only horizontal then vertical steps: '+d);
  const ys=[...d.matchAll(/V([\d.]+)/g)].map(m=>+m[1]);
  check(ys.every((y,i)=>i===0||y<=ys[i-1]),cls+' running total never falls');
}
check(line(flat,'tp-pace-cur')==='M56.0 128.0H223.0V44.0H390.0V16.0','this week steps at each hour end: '+line(flat,'tp-pace-cur'));
check(line(flat,'tp-pace-prev')==='M56.0 128.0H223.0V72.0H390.0V16.0','last week steps on the same matched hours: '+line(flat,'tp-pace-prev'));
check(!flat.includes('tp-pace-gap') && flat.includes('>This week</span>') && flat.includes('>Last week, same matched hours</span>') && flat.includes('Hours not measured in both weeks (line break)'),'legend names both lines and the break');

/* a gap hour breaks both lines and counts for nothing */
const gap=tpComparison([iv(prev,prev+H,100),iv(prev+2*H,prev+3*H,100),iv(start,start+H,150),iv(start+H,start+2*H,9999),iv(start+2*H,start+3*H,100)],start+3*H);
for(const cls of ['tp-pace-cur','tp-pace-prev']){
  const s=segs(line(gap,cls));
  check(s.length===2,cls+' breaks into two segments at the gap');
  const endX=+s[0].match(/H([\d.]+)V[\d.]+$/)[1], endY=s[0].match(/V([\d.]+)$/)[1];
  const [sx,sy]=s[1].split('H')[0].trim().split(' ');
  check(+sx>endX,cls+' resumes after a visible break');
  check(sy===endY,cls+' resumes at the same total, the gap adds nothing');
}
const gt=tips(gap);
check(gt.map(x=>x.cls).join()==='tp-pace-hour,tp-pace-gap,tp-pace-hour','marks follow time order: hour, gap, hour');
check(gt[1].tip.includes('1.0 hours not measured in both weeks, no data for this period'),'gap readout says no data');
check(gt[2].tip.includes('this week 250 B (250 bytes)') && !gap.includes('9999') && !gap.includes('10 kB'),'unmatched bytes are not counted');
check(gap.includes('2.0 of 3.0 hours matched. Both lines omit periods missing from either week.'),'coverage sentence kept');

/* matched-hour axis labels */
check(/<text[^>]*>0 h<\/text>/.test(gap) && /<text[^>]*>1 h<\/text>/.test(gap) && /<text[^>]*>2 h<\/text>/.test(gap) && !/>3 h</.test(gap),'axis counts matched hours, not wall-clock hours');
check(gap.includes('<p class="tp-pace-axis">Horizontal axis: matched hours elapsed (measured in both weeks)</p>') && gap.includes('<p class="tp-pace-axis">Vertical axis: running total, bytes</p>'),'axis captions are readable HTML at any width');
check(gap.includes('Cumulative pace: bytes served so far'),'visible chart title');
const hourly=(from,to,b)=>{const o=[];for(let t=from;t<to;t+=H) o.push(iv(t,t+H,b));return o;};
const long=tpComparison([...hourly(prev,prev+84*H,50),...hourly(start,start+84*H,100)],start+84*H);
check(['0 h','24 h','48 h','72 h'].every(l=>long.includes('>'+l+'</text>')) && !long.includes('>96 h<'),'long weeks use day-sized ticks');

/* focus readout: exact bytes and matched hours for both lines, one tab stop */
const ft=tips(flat);
check(ft.length===2 && ft.filter(x=>x.tab==='0').length===1 && ft[1].tab==='0','the latest hour is the single tab stop');
check(ft[0].tip==='After 1.0 matched hours (hour ending 01-06 01:00): this week 150 B (150 bytes), last week 100 B (100 bytes) in the same 1.0 matched hours','first hour readout: '+ft[0].tip);
check(ft[1].tip.includes('After 2.0 matched hours') && ft[1].tip.includes('this week 200 B (200 bytes), last week 200 B (200 bytes)'),'second hour readout');
const big=tpComparison([iv(prev,prev+H,1234567),iv(start,start+H,7654321)],start+H);
check(tips(big)[0].tip.includes('this week 7.7 MB (7,654,321 bytes), last week 1.2 MB (1,234,567 bytes)'),'exact byte counts for large values');
check(/\.srvd \.tp-pace-hour,\.srvd \.tp-pace-gap\{fill:transparent\}/.test(css) && /\.srvd \.tp-comparison rect:focus\{outline/.test(css),'hour marks catch the pointer and show focus');

/* mode switch: three buttons, bar modes unchanged */
check(gap.includes('<span class="tp-cmp-label">View:</span>') && gap.includes('aria-pressed="true" onclick="tpSetMode(\'pace\')">Cumulative pace</button>'),'pace button active');
const ivs=[iv(prev,prev+H,100),iv(prev+86400000,prev+86400000+H,300),iv(start,start+H,150),iv(start+86400000,start+86400000+H,200)], end=start+86400000+H;
window.__tpMode=undefined;
const bytes=tpComparison(ivs,end);
check(bytes.includes('data-mode="bytes"') && !bytes.includes('tp-pace') && bytes.includes('aria-pressed="false" onclick="tpSetMode(\'pace\')"'),'default is the served-per-day bars');
check(/<rect class="tp-current"[^>]*data-tip="Sun this week: 150 B in 1.0 matched hours"/.test(bytes) && bytes.includes('Both bars omit periods missing from either week.'),'served bars unchanged');
window.__tpMode='delta';
const delta=tpComparison(ivs,end);
check(delta.includes('data-mode="delta"') && !delta.includes('tp-pace') && /<rect class="tp-delta tp-behind"[^>]*data-tip="Mon, 1.0 matched hours: this week 200 B, last week 300 B, difference -100 B"/.test(delta),'difference bars unchanged');
window.__tpMode='bogus';
check(tpComparison(ivs,end).includes('data-mode="bytes"'),'unknown mode falls back to the bars');
window.__tpMode='pace';
check(tpComparison(ivs,end).includes('Matched hours: this week 350 B, last week 400 B · 12.5% behind'),'pace keeps the matched totals line');
window.__tpMode=undefined;
`)
}
