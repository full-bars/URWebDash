package main

import (
	"os/exec"
	"strings"
	"testing"
)

// The Leaderboard page is a section with three tabs. It is reached from the nav,
// the saved section and the go() call, and the UID badge sits in two places.
func TestIndexHTML_LeaderboardWiring(t *testing.T) {
	for _, want := range []string{
		`<a href="#" data-section="leaderboard" onclick="return go('leaderboard')">`,
		`<div id="section-leaderboard" class="section">`,
		`leaderboard:'Leaderboard'`,
		`if(name==='leaderboard' && typeof lbOpen==='function') lbOpen();`,
		`onclick="lbTab('protocol')"`,
		`onclick="lbTab('points')"`,
		`onclick="lbTab('data')"`,
		`<span class="lb-uid" id="hero-uid" hidden></span>`,
		`<span class="lb-uid" id="net-uid" hidden></span>`,
		`fetch('/api/leaderboard/'+path`,
	} {
		if strings.Count(indexHTML, want) != 1 {
			t.Errorf("index.html: want exactly one %q", want)
		}
	}
	/* the leaderboard places the Protocol, Points and Data tabs in this order,
	   and the nav entry sits after Bittensor Stats and before Payout Report */
	nav := sliceBetween(t, indexHTML, `data-section="bittensor"`, `data-section="payouts"`)
	if !strings.Contains(nav, `data-section="leaderboard"`) {
		t.Error("the Leaderboard nav entry must sit between Bittensor Stats and Payout Report")
	}
	section := sliceBetween(t, indexHTML, `<div id="section-leaderboard" class="section">`, `<div id="section-payouts" class="section">`)
	if i, j := strings.Index(section, `lbTab('protocol')`), strings.Index(section, `lbTab('points')`); i < 0 || j < i {
		t.Error("tabs must be in the order Protocol, Points, Data")
	}
	/* the public page must not invent a USD figure or an apy claim */
	low := strings.ToLower(section)
	for _, banned := range []string{"usd", "apy", "forecast"} {
		if strings.Contains(low, banned) {
			t.Errorf("leaderboard section mentions %q", banned)
		}
	}
	code := sliceBetween(t, indexHTML, "/* ---- leaderboard helpers ---- */", "/* ---- end leaderboard page ---- */")
	if strings.Contains(code, "token") && strings.Contains(code, "Authorization") {
		t.Error("the browser code must never build an Authorization header")
	}
	if strings.Contains(code, "<table") {
		t.Error("the leaderboard lists are rows like the app, not tables")
	}
	if strings.Contains(code, "<select") {
		t.Error("the leaderboard uses pill buttons, not a select whose list the theme cannot colour")
	}
}

func TestLeaderboardPageNode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	/* the helpers are pure, and the page block only needs its DOM stubs to load:
	   fetch is undefined here, so the badge timers never start */
	esc := sliceBetween(t, indexHTML, "  function esc(value) {", "  function num(value, digits) {")
	helpers := sliceBetween(t, indexHTML, "/* ---- leaderboard helpers ---- */", "/* ---- end leaderboard helpers ---- */")
	page := sliceBetween(t, indexHTML, "/* ---- leaderboard page ---- */", "/* ---- end leaderboard page ---- */")
	runNode(t, node, esc+`
const document = {getElementById(){ return null; }, querySelectorAll(){ return []; }};
const fetch = undefined;
`+helpers+page+`
const assert = (ok, msg) => { if (!ok) throw Error(msg); };

/* status chip: unmeasurable wins, unknown labels fall back to Estimate */
assert(lbChip({measurable:false,label:'Likely'}).text === 'Not measurable', 'unmeasurable chip');
assert(lbChip({measurable:true,label:'Likely'}).cls === 'lb-chip-likely', 'likely class');
assert(lbChip({measurable:true,label:'Borderline'}).text === 'Borderline', 'borderline chip');
assert(lbChip({measurable:true,label:'weird'}).text === 'Estimate', 'unknown label');
assert(lbChip({label:'Unlikely'}).text === 'Unlikely', 'missing measurable is not unmeasurable');

/* signed values keep their sign, and trend shows the arrow */
assert(lbSigned(-2.5,1) === '-2.5' && lbSigned(3,0) === '+3' && lbSigned(0,0) === '0', 'signed');
assert(lbSigned(null,1) === '-', 'signed missing');
assert(lbTrend(-1).cls === 'lb-down' && lbTrend(2).cls === 'lb-up' && lbTrend(0).text === '0', 'trend');

/* UID zero is a real UID. Only a missing, non-number or unbound UID hides the badge */
assert(lbBadgeVisible({bound:true,in_head:true,uid:0}) === true, 'uid zero shows');
assert(lbBadgeVisible({bound:true,in_head:true,uid:7}) === true, 'uid seven shows');
assert(lbBadgeText({uid:0}) === 'UID 0', 'uid zero text');
assert(lbBadgeVisible({bound:false,in_head:true,uid:7}) === false, 'unbound hides');
assert(lbBadgeVisible({bound:true,in_head:false,uid:7}) === false, 'not in head hides');
assert(lbBadgeVisible({bound:true,in_head:true,uid:null}) === false, 'null uid hides');
assert(lbBadgeVisible({bound:true,in_head:true}) === false, 'missing uid hides');
assert(lbBadgeVisible({bound:"true",in_head:true,uid:7}) === false, 'string bound hides');
assert(lbBadgeVisible({bound:true,in_head:true,uid:"7"}) === false, 'string uid hides');
assert(lbBadgeVisible(null) === false, 'no answer hides');

/* Hide balances masks the personal figure, and the mask is plain */
assert(lbMask('12', true) === '\u2022\u2022\u2022\u2022' && lbMask('12', false) === '12', 'mask');

/* chart: points follow date order whatever the input order, and a missing day adds no point.
   The scale is the app's: head seats join the ranks and a tenth of the span pads each end. */
const c = lbChartPoints([{day:'2026-12-03',rank:9,score:1},{day:'2026-12-01',rank:4,score:2},{day:'2026-12-02',rank:null},{day:'2026-12-02',rank:6}], 5, 600, 180, 12);
assert(c.points.map(p => p.day).join() === '2026-12-01,2026-12-02,2026-12-03', 'chart order ' + c.points.map(p => p.day));
assert(c.points.length === 3, 'null rank dropped');
assert(c.top === 3 && c.bottom === 10, 'app scale ' + c.top + ' ' + c.bottom);
assert(Math.abs(c.points[0].y - (12 + (1/7) * (c.plotBottom - 12))) < 1e-9, 'rank 4 y ' + c.points[0].y);
assert(c.points[0].x === c.left && c.points[2].x === 588, 'even spacing from the axis to the right edge');
assert(Math.abs(c.headY - (12 + (2/7) * (c.plotBottom - 12))) < 1e-9, 'head seat line at rank 5');
assert(c.points[1].y < c.points[2].y, 'rank 1 is the top, higher rank is lower on screen');
assert(lbChartPoints([], null, 600, 180).points.length === 0, 'empty history');
assert(lbChartPoints([{day:'2026-12-01',rank:1}], null, 600, 180).points[0].x === 317, 'single point centred in the plot');
/* the svg carries the labels: title text, both ranks, the head line name, the first and last date */
const svg = lbChartSvg(c);
assert(svg.includes('>#4<') && svg.includes('>#9<'), 'best and worst rank labelled');
const flat = lbChartSvg(lbChartPoints([{day:'2026-12-01',rank:14},{day:'2026-12-02',rank:15},{day:'2026-12-03',rank:15}], 200, 1100, 150, 10));
assert(!flat.includes('>#14<') && flat.includes('>#15<'), 'a flat line gets one rank label, not two that overlap');
assert(svg.includes('>Top 5 line<') && svg.includes('>#5<'), 'head line named and ranked');
assert(svg.includes('>Dec 1<') && svg.includes('>Dec 3<'), 'first and last date labelled: ' + svg);
const panel = lbChartPanel([{day:'2026-12-01',rank:4},{day:'2026-12-02',rank:6}], 5);
assert(panel.includes('Projected rank, last 90 days') && panel.includes('id="lb-readout"'), 'chart title and readout');
/* the card wording follows the app */
assert(lbMarginText(0.12) === '12% above the Top 200 line' && lbMarginText(-0.08) === '8% below the Top 200 line', 'margin text');
assert(lbMarginText(0.004) === '0.4% above the Top 200 line', 'a small margin never reads 0%');
assert(lbTrendText(9) === 'up 9 since the last update' && lbTrendText(-2) === 'down 2 since the last update' && lbTrendText(0) === null, 'trend text');
/* rows: own row, uid chip from the claimed fleet, line after the last head seat */
const ctx = {headSeats: 2, totalRanked: 5, lineScore: 41.25};
const mine = lbProtocolRow({position:2,name:'me',projected_score:41.25,trend:1,label:'Likely',measurable:true,is_me:true,fleets:[{uid:81},{uid:77}]}, ctx);
assert(mine.includes('lb-me') && mine.includes('lb-chip-likely') && mine.includes('UID 77') && mine.includes('#2'), 'own row ' + mine);
assert(mine.includes('Top 2 line') && mine.includes('score 41.3'), 'line after the last head seat');
const other = lbProtocolRow({position:3,name:'',projected_score:40,trend:0,measurable:true}, ctx);
assert(!other.includes('Top 2 line') && other.includes('Anonymous') && !other.includes('lb-above'), 'rows below the line');
assert(lbProtocolRow({position:1,name:'x',measurable:true}, ctx).includes('lb-above'), 'head rows tinted');
assert(lbProtocolRow({position:4,name:'',fleets:[{uid:5}],measurable:true}, ctx).includes('UID 5'), 'anonymous claimed network is named by uid');
/* names are escaped, and an absent name gets the anonymous label */
const html = lbProtocolRow({position:1,name:'<img src=x onerror=alert(1)>',projected_score:1,margin:-2,trend:1,label:'Likely',measurable:true});
assert(!html.includes('<img') && html.includes('&lt;img'), 'name escaped: ' + html);
assert(html.includes('up 1 since the last update'), 'row trend');
const dim = lbProtocolRow({position:2,name:'b',measurable:false});
assert(dim.includes('lb-dim') && dim.includes('Not measurable yet'), 'dimmed unmeasurable row');
const pr = lbPointsRow({position:3,network_name:'Alpha',total_points:12345,blocks_with_points:7,streak:3,is_me:true}, 'points');
assert(pr.includes('lb-me') && pr.includes('#3') && pr.includes('12,345') && pr.includes('lb-em'), 'points row ' + pr);
assert(lbPointsRow({position:1,network_name:'',total_points:1,blocks_with_points:1,streak:1}, 'streak').includes('Anonymous network'), 'anonymous points row');
assert(lbPointsName({anonymous:true}) === 'Anonymous network' && lbPointsName({network_name:'Alpha'}) === 'Alpha', 'points names');
assert(lbDataRow({network_name:'<b>x</b>',net_mib_count:2.5},0).includes('&lt;b&gt;'), 'data name escaped');
/* head tier card: what /sn/head reports, in words; the personal figures mask under Hide balances */
const hr = lbHeadRows({in_head:true,eligible:true,measurable:true,bound:true,uid:61,rank:12,rank_estimate:17,score:233.5,floor:41.25,cutoff:200,epoch:11,claim_prompt:false}, false);
assert(hr.includes('Inside the top 200') && hr.includes('#17') && hr.includes('233.5') && hr.includes('41.3') , 'head rows ' + hr);
assert(hr.includes('Bound') && hr.includes('UID <b>61</b>') && hr.includes('rank <b>#12</b>') && hr.includes('Settlement epoch'), 'bound row');
const hm = lbHeadRows({in_head:true,eligible:true,measurable:true,bound:true,uid:61,rank_estimate:17,score:233.5,cutoff:200}, true);
assert(!hm.includes('233.5') && !hm.includes('#17'), 'score and rank masked under hide balances');
const hn = lbHeadRows({in_head:true,eligible:false,measurable:false,bound:false,claim_prompt:true,rank_estimate:15,score:9,floor:0,cutoff:200,not_measurable_reason:'not_in_cohort'}, false);
assert(hn.includes('measured by the validator yet') && hn.includes('Fewer than 200 networks') && hn.includes('A spot is open for you'), 'unmeasured and unbound row ' + hn);
assert(lbHeadRows({in_head:false,measurable:true,eligible:false,rank_estimate:0}, false).includes('No score yet'), 'no score');
/* data is shown in the dashboard's decimal units, from the coordinator's MiB */
assert(lbData(35693324) === '37.43 TB', 'tib-scale ' + lbData(35693324));
assert(lbData(1666125) === '1.75 TB' && lbData(793482.1) === '832.03 GB', 'tb and gb ' + lbData(1666125) + ' ' + lbData(793482.1));
assert(lbData(0.5) === '524 kB' && lbData(3) === '3.1 MB', 'small ' + lbData(0.5) + ' ' + lbData(3));
assert(lbData(2e9) === '2.10 PB', 'pb ' + lbData(2e9));
assert(lbData(null) === '-' && lbData(-1) === '-' && lbData(NaN) === '-', 'unknown stays a dash');
assert(lbNum(3458.664,1) === '3,458.7' && lbNum(1234567,0) === '1,234,567', 'thousands separators');
assert(lbDataRow({network_name:'a',net_mib_count:35693324},0).includes('37.43 TB'), 'data row uses the unit');
`)
}

// The UID badge follows the predicate and its refresh rules. The fetch is a stub,
// so the test runs the real badge code without the network.
func TestLeaderboardBadgeNode(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	esc := sliceBetween(t, indexHTML, "  function esc(value) {", "  function num(value, digits) {")
	helpers := sliceBetween(t, indexHTML, "/* ---- leaderboard helpers ---- */", "/* ---- end leaderboard helpers ---- */")
	page := sliceBetween(t, indexHTML, "/* ---- leaderboard page ---- */", "/* ---- end leaderboard page ---- */")
	out := runNodeAsync(t, node, esc+`
const hero = {hidden: true, textContent: '', title: ''};
const net = {hidden: true, textContent: '', title: ''};
const els = {'hero-uid': hero, 'net-uid': net};
const document = {getElementById(id){ return els[id] || null; }, querySelectorAll(){ return []; }};
const setInterval = () => 0;
let NEXT = null;
const fetch = async () => {
  if (!NEXT) return {ok: false, status: 502, json: async () => ({})};
  return {ok: NEXT.status === 200, status: NEXT.status, json: async () => NEXT.body};
};
`+helpers+page+`
const assert = (ok, msg) => { if (!ok) throw Error(msg); };
const shown = (el) => !el.hidden && el.textContent !== '';
(async () => {
  await lbBadgeRefresh();
  assert(!shown(hero) && !shown(net), 'no badge when the first fetch fails');

  NEXT = {status: 200, body: {in_head: true, bound: true, uid: 0}};
  await lbBadgeRefresh();
  assert(shown(hero) && hero.textContent === 'UID 0' && net.textContent === 'UID 0', 'uid zero shown in both places');
  assert(hero.title === LB_UID_TIP, 'tooltip text');

  NEXT = {status: 200, body: {in_head: true, bound: true, uid: 7}};
  await lbBadgeRefresh();
  assert(hero.textContent === 'UID 7', 'uid seven shown');

  for (const body of [
    {in_head: true, bound: false, uid: 7},
    {in_head: false, bound: true, uid: 7},
    {in_head: true, bound: true, uid: null},
    {in_head: true, bound: true}
  ]) {
    NEXT = {status: 200, body};
    await lbBadgeRefresh();
    assert(!shown(hero) && !shown(net), 'hidden for ' + JSON.stringify(body));
  }

  /* a failed refresh keeps the last good answer for up to 30 minutes */
  NEXT = {status: 200, body: {in_head: true, bound: true, uid: 7}};
  await lbBadgeRefresh();
  NEXT = {status: 502, body: {}};
  await lbBadgeRefresh();
  assert(hero.textContent === 'UID 7', 'last good kept after a failed refresh');
  lbHeadGood.at = Date.now() - 29 * 60 * 1000;
  lbBadgePaint();
  assert(hero.textContent === 'UID 7', 'still kept at 29 minutes');
  lbHeadGood.at = Date.now() - 31 * 60 * 1000;
  lbBadgePaint();
  assert(!shown(hero) && !shown(net), 'dropped after 30 minutes');

  /* an auth failure drops the badge at once */
  NEXT = {status: 200, body: {in_head: true, bound: true, uid: 3}};
  await lbBadgeRefresh();
  assert(hero.textContent === 'UID 3', 'uid three shown');
  NEXT = {status: 401, body: {}};
  await lbBadgeRefresh();
  assert(!shown(hero) && !shown(net), '401 drops the badge');
  console.log('`+nodeDoneMarker+`');
})().catch((e) => { console.error(e); process.exit(1); });
`)
	if !strings.Contains(out, nodeDoneMarker) {
		t.Fatalf("badge harness did not finish: %s", out)
	}
}
