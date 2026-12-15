package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestIndexHTML_RootwatchWiring(t *testing.T) {
	for _, want := range []string{
		`id="rootwatch-banner"`,
		`id="rw-epochs-bt"`,
		`id="rw-epochs-pr"`,
		`/* ---- rootwatch ---- */`,
		`/* ---- end rootwatch ---- */`,
		`/api/rootwatch`,
	} {
		if !strings.Contains(indexHTML, want) {
			t.Errorf("index.html missing %q", want)
		}
	}
}

func TestRootwatchFrontendStates(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")
	dom := sliceBetween(t, indexHTML, "/* Replace a container's markup only when the markup changed.", "/* ---- payout report ---- */")
	code := sliceBetween(t, indexHTML, "/* ---- rootwatch ---- */", "/* ---- end rootwatch ---- */")

	script := escFn + "\n" + dom + "\n" + `
const els = {};
function makeEl(id){
  return {
    id, hidden: true, className: '', textContent: '', innerHTML: '',
    attrs: {},
    setAttribute(k, v){ this.attrs[k] = String(v); },
    getAttribute(k){ return this.attrs[k]; }
  };
}
const document = {
  hidden: false,
  getElementById(id){ return els[id] || (els[id] = makeEl(id)); }
};
globalThis.fetch = () => new Promise(() => {});
const setInterval = () => 0;
let prRenderCount = 0;
function renderPayoutReport(){ prRenderCount++; }
` + code + `
const assert = (ok, msg) => { if (!ok) throw Error(msg); };

// 1. Epoch 9 missed -> RED banner
renderRootwatch({
  status: 'missed',
  checked_at: '2026-12-13T04:03:05Z',
  head_block: 9710894,
  latest_closed: {
    epoch: 9, state: 'missed', end_block: 9700828, due_block: 9702028,
    due_time_utc: '2026-12-11T22:29:48Z', overdue_blocks: 8866, overdue_hours: 29.6
  },
  epochs: [
    { epoch: 10, state: 'not_closed', end_block: 9751228, due_block: 9752428 },
    { epoch: 9, state: 'missed', end_block: 9700828, due_block: 9702028, due_time_utc: '2026-12-11T22:29:48Z', overdue_blocks: 8866, overdue_hours: 29.6 },
    { epoch: 8, state: 'committed', end_block: 9650428, due_block: 9651628, commit_block: 9650447, commit_time_utc: '2026-12-04T22:20:00Z' }
  ]
});
const b = document.getElementById('rootwatch-banner');
assert(!b.hidden, 'missed banner must be visible');
assert(b.className.includes('rw-missed'), 'missed banner must have rw-missed class, got ' + b.className);
assert(b.innerHTML.includes('Epoch 9 payout root MISSED'), 'missed text missing: ' + b.innerHTML);
assert(b.innerHTML.includes('9,702,028'), 'missed due block missing: ' + b.innerHTML);
assert(b.innerHTML.includes('UTC'), 'missed UTC time missing: ' + b.innerHTML);
assert(b.innerHTML.includes('Epoch 9 payouts wait for the next root'), 'missed impact text missing');
assert(b.innerHTML.includes('Epoch 10 pool weight may be affected'), 'missed epoch 10 weight text missing');
const rowBt = document.getElementById('rw-epochs-bt');
assert(!rowBt.hidden, 'epochs row must be visible');
assert(rowBt.innerHTML.includes('9,650,447'), 'epochs row must show epoch 8 commit block');

// 2. Window open with 250 blocks left -> AMBER banner
renderRootwatch({
  status: 'warning',
  checked_at: '2026-12-11T21:40:00Z',
  head_block: 9701778,
  latest_closed: {
    epoch: 9, state: 'window_open', end_block: 9700828, due_block: 9702028,
    blocks_left: 250, minutes_left: 50
  },
  epochs: [
    { epoch: 10, state: 'not_closed', end_block: 9751228, due_block: 9752428 },
    { epoch: 9, state: 'window_open', end_block: 9700828, due_block: 9702028, blocks_left: 250, minutes_left: 50 }
  ]
});
assert(!b.hidden, 'warning banner must be visible');
assert(b.className.includes('rw-warning') && !b.className.includes('rw-missed'), 'warning banner must be amber, not red: ' + b.className);
assert(b.innerHTML.includes('Epoch 9 root not filed yet. Due by block 9,702,028 (in about 50 minutes).'), 'warning text mismatch: ' + b.innerHTML);

// 3. Epoch 8 committed in window -> banner hidden
renderRootwatch({
  status: 'ok',
  checked_at: '2026-12-05T00:00:00Z',
  head_block: 9670000,
  latest_closed: {
    epoch: 8, state: 'committed', end_block: 9650428, due_block: 9651628,
    commit_block: 9650447, commit_time_utc: '2026-12-04T22:20:00Z'
  },
  epochs: [
    { epoch: 9, state: 'not_closed', end_block: 9700828, due_block: 9702028 },
    { epoch: 8, state: 'committed', end_block: 9650428, due_block: 9651628, commit_block: 9650447, commit_time_utc: '2026-12-04T22:20:00Z' }
  ]
});
assert(b.hidden, 'banner must be hidden when latest closed epoch is committed');
assert(!b.className.includes('rw-missed'), 'no red banner when committed');

// 4. Unknown / chain read failed -> grey badge, never red
renderRootwatch({
  status: 'unknown',
  checked_at: '2026-12-13T04:03:05Z',
  head_block: 9710894,
  error: 'chain log read returned no EmissionCaptured events',
  latest_closed: { epoch: 9, state: 'unknown', end_block: 9700828, due_block: 9702028 },
  epochs: [
    { epoch: 10, state: 'not_closed', end_block: 9751228, due_block: 9752428 },
    { epoch: 9, state: 'unknown', end_block: 9700828, due_block: 9702028 }
  ]
});
assert(!b.hidden, 'unknown banner should show grey notice');
assert(b.className.includes('rw-unknown') && !b.className.includes('rw-missed'), 'unknown banner must be grey, never red: ' + b.className);
assert(b.innerHTML.includes('chain log read returned no EmissionCaptured events'), 'reported reason missing: ' + b.innerHTML);
assert(rowBt.innerHTML.includes('Unknown'), 'neutral unknown badge missing: ' + rowBt.innerHTML);

// 5. Covered epoch -> neutral pill "paid with a later root", no banner
renderRootwatch({
  status: 'ok',
  checked_at: '2026-12-13T04:03:05Z',
  head_block: 9710988,
  latest_closed: {
    epoch: 8, state: 'covered', end_block: 9650428, due_block: 9651628,
    reason: 'paid with a later root'
  },
  epochs: [
    { epoch: 9, state: 'not_closed', end_block: 9700828, due_block: 9702028 },
    { epoch: 8, state: 'covered', end_block: 9650428, due_block: 9651628, reason: 'paid with a later root' },
    { epoch: 7, state: 'covered', end_block: 9600028, due_block: 9601228, reason: 'paid with a later root' }
  ]
});
assert(b.hidden, 'banner must be hidden when latest closed epoch is covered');
assert(rowBt.innerHTML.includes('rw-st-covered'), 'covered epoch must use neutral rw-st-covered class: ' + rowBt.innerHTML);
assert(rowBt.innerHTML.includes('paid with a later root'), 'covered epoch label missing: ' + rowBt.innerHTML);

// 6. Arbitrary future/unknown state string -> does not break rendering
renderRootwatch({
  status: 'ok',
  checked_at: '2026-12-13T04:03:05Z',
  head_block: 9710988,
  latest_closed: { epoch: 8, state: 'future_state', end_block: 9650428, due_block: 9651628 },
  epochs: [
    { epoch: 8, state: 'future_state', end_block: 9650428, due_block: 9651628 }
  ]
});
assert(b.hidden, 'unknown future state with status ok should not show red banner');
assert(rowBt.innerHTML.includes('future_state'), 'future state string should render safely: ' + rowBt.innerHTML);
assert(rwData && rwData.head_block === 9710988, 'renderRootwatch must update shared rwData');
assert(prRenderCount === 6, 'renderRootwatch must re-render payout report on each update, got ' + prRenderCount);
for(const state of ['missed','window_open']) {
 const info=rwBannerInfo({stale:true,latest_closed:{state,blocks_left:10}});
 assert(info.cls==='rw-unknown' && info.badge==='STALE','stale alert must be labeled');
}
const deferred=rwBannerInfo({status:'unknown',latest_closed:{state:'unknown',reason:'emission deferred'}});
assert(deferred.msg==='emission deferred' && !deferred.msg.includes('read failed'),'deferred reason must be neutral');
(async()=>{
 const original=globalThis.fetch;
 const snapshot={status:'missed', latest_closed:{epoch:9,state:'missed'},epochs:[]};
 globalThis.fetch=()=>Promise.reject(new Error('network'));
 await loadRootwatch();
 assert(!rwData.stale && b.innerHTML.includes('unavailable') && !b.innerHTML.includes('Cached'), 'first failure must be unavailable without a cached claim');
 globalThis.fetch=()=>Promise.resolve({ok:true,json:async()=>snapshot});
 await loadRootwatch();
 assert(b.className.includes('rw-missed'), 'success must replace unavailable state');
 globalThis.fetch=()=>Promise.reject(new Error('network'));
 await loadRootwatch();
 assert(rwData.stale && rwData.latest_closed.epoch===9 && b.innerHTML.includes('STALE'),'network failure must retain and mark snapshot');
 globalThis.fetch=()=>Promise.resolve({ok:false});
 await loadRootwatch();
 assert(rwData.stale && b.innerHTML.includes('STALE'),'HTTP failure must remain stale');
 globalThis.fetch=()=>Promise.resolve({ok:true,json:async()=>snapshot});
 await loadRootwatch();
 assert(!rwData.stale && b.className.includes('rw-missed'),'success must clear stale');
 globalThis.fetch=original;
})().catch(e=>{console.error(e);process.exitCode=1});
`
	runNode(t, node, script)
}
