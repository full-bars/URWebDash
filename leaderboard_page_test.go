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
	if strings.Count(code, `<table class="pr-fit lb-table">`) != 3 {
		t.Error("each leaderboard table must use the pr-fit class so headers wrap without a sideways scrollbar")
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

/* chart: points follow date order whatever the input order, and a missing day adds no point */
const c = lbChartPoints([{day:'2026-12-03',rank:9,score:1},{day:'2026-12-01',rank:4,score:2},{day:'2026-12-02',rank:null},{day:'2026-12-02',rank:6}], 5, 600, 180, 12);
assert(c.points.map(p => p.day).join() === '2026-12-01,2026-12-02,2026-12-03', 'chart order ' + c.points.map(p => p.day));
assert(c.points.length === 3, 'null rank dropped');
assert(c.points[0].rank === 4 && Math.abs(c.points[0].y - 70.5) < 1e-9, 'rank 4 y ' + c.points[0].y);
assert(c.points[0].x === 12 && c.points[2].x === 588, 'even spacing');
assert(Math.abs(c.headY - 90) < 1e-9, 'head seat line at rank 5');
assert(c.points[1].y < c.points[2].y, 'rank 1 is the top, higher rank is lower on screen');
assert(lbChartPoints([], null, 600, 180).points.length === 0, 'empty history');
assert(lbChartPoints([{day:'2026-12-01',rank:1}], null, 600, 180).points[0].x === 300, 'single point centred');

/* names are escaped, and an absent name gets the anonymous label */
const html = lbProtocolRow({position:1,name:'<img src=x onerror=alert(1)>',projected_score:1,margin:-2,trend:1,label:'Likely',measurable:true});
assert(!html.includes('<img') && html.includes('&lt;img'), 'name escaped: ' + html);
assert(html.includes('lb-chip-likely') && html.includes('+1'), 'row chip and trend');
const dim = lbProtocolRow({position:2,name:'b',measurable:false});
assert(dim.includes('lb-dim') && dim.includes('Not measurable yet'), 'dimmed unmeasurable row');
assert(lbPointsName({anonymous:true}) === 'Anonymous network' && lbPointsName({network_name:'Alpha'}) === 'Alpha', 'points names');
assert(lbDataRow({network_name:'<b>x</b>',net_mib_count:2.5},0).includes('&lt;b&gt;'), 'data name escaped');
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
