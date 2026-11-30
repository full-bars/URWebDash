package main

import (
	"os/exec"
	"strings"
	"testing"
)

// The Legacy Payouts table was painted once and never refreshed, while the
// README promised a five-minute cadence. These pin the cycle, the manual path
// and the shape mapping between /api/payout-stats and the injected table rows.
func TestPayoutRefreshWiring(t *testing.T) {
	for _, want := range []string{
		"let payoutPolling=false, payoutSig=null, payoutReadAt=0;",
		"async function refreshPayoutData(){",
		"if(payoutPolling) return;",
		"setInterval(()=>{ if(!document.hidden&&payoutDue()) refreshPayoutData(); }, 300000);",
		"document.addEventListener('visibilitychange',()=>{ if(!document.hidden&&payoutDue()) refreshPayoutData(); });",
		"if(!PAY||!PAY.length) refreshPayoutData();",
		"await refreshPayoutData();",
	} {
		if strings.Count(indexHTML, want) != 1 {
			t.Errorf("index.html: want exactly one %q", want)
		}
	}
	/* the stats cadence must not have absorbed the payout clock */
	if strings.Count(indexHTML, "setInterval(()=>{ if(!document.hidden) refreshDashData(); }, 15000);") != 1 {
		t.Error("the 15s dashboard tick changed")
	}
	/* the old one-shot fetch is gone: one refresh path, not two */
	if strings.Contains(indexHTML, "fetch('/api/payout-stats').then(") {
		t.Error("the one-shot payout fetch is still in the page")
	}
}

func TestPayoutRefreshCycle(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	code := sliceBetween(t, indexHTML, "let payoutPolling=false", "/* balances live beside the coldkey")
	runNodeAsync(t, node, `
const assert=(ok,msg)=>{ if(!ok) throw Error(msg); };
let PAY=[{amount:1,type:'USDC',chain:'SOL',completed:true,create:'2026-01-01',pay:'2026-01-02',tx:'abc',bytes:5,points:2}];
let renders=0; function renderPayoutRows(){ renders++; }
let calls=0, mode='ok', payments=[];
let gate=null;
const fetch=async()=>{
  calls++;
  if(gate) await gate;
  if(mode==='http') return {ok:false,status:502,json:async()=>({})};
  if(mode==='bad') return {ok:true,json:async()=>null};
  return {ok:true,json:async()=>({payments:payments})};
};
`+code+`

(async()=>{
 /* the first read matches the rows the server injected: nothing to redraw */
 mode='ok'; payments=[{amount:1,type:'USDC',chain:'SOL',completed:true,create:'2026-01-01',pay:'2026-01-02',tx:'abc',bytes:5,points:2}];
 await refreshPayoutData();
 assert(calls===1&&renders===0,'an unchanged payload redrew the table');

 /* a new payment redraws, and PAY carries the page shape */
 mode='ok';
 payments=[{token_amount:12.5,token_type:'USDC',blockchain:'SOL',completed:true,create_time:'2026-02-01',payment_time:'2026-02-02',tx_hash:'def',payout_byte_count:99,points_earned:3}];
 await refreshPayoutData();
 assert(renders===1,'a new payment did not redraw the table: renders='+renders);
 assert(PAY.length===1&&PAY[0].amount===12.5&&PAY[0].pay==='2026-02-02'&&PAY[0].tx==='def'&&PAY[0].bytes===99&&PAY[0].points===3,
   'coordinator shape not mapped: '+JSON.stringify(PAY));
 assert(PAY[0].type==='USDC'&&PAY[0].chain==='SOL'&&PAY[0].completed===true,'defaults or flags lost');

 /* the same payload again: no second redraw */
 await refreshPayoutData();
 assert(renders===1,'an unchanged payload redrew again');

 /* a missing amount stays missing, not zero */
 payments=[{token_amount:null,token_type:'USDC',completed:false,create_time:'2026-03-01'}];
 await refreshPayoutData();
 assert(renders===2&&PAY[0].amount===null,'a missing amount must stay null: '+JSON.stringify(PAY[0]));

 /* an error keeps the last good rows */
 const before=JSON.stringify(PAY);
 mode='http'; await refreshPayoutData();
 assert(JSON.stringify(PAY)===before&&renders===2,'an HTTP error replaced the rows');
 mode='bad'; await refreshPayoutData();
 assert(JSON.stringify(PAY)===before&&renders===2,'a bad payload replaced the rows');

 /* two calls in flight make one request */
 mode='ok'; payments=[]; gate=(()=>{ let go; const p=new Promise(r=>{go=r}); p.open=go; return p; })();
 calls=0;
 const first=refreshPayoutData(), second=refreshPayoutData();
 assert(payoutPolling===true,'the in-flight guard did not latch');
 gate.open(); await first; await second; gate=null;
 assert(calls===1,'concurrent calls made '+calls+' requests');
 assert(PAY.length===0&&renders===3,'the empty list did not redraw once');

 /* due only after five minutes, and only after a read */
 assert(payoutDue(payoutReadAt+299999)===false,'due before five minutes');
 assert(payoutDue(payoutReadAt+300000)===true,'not due after five minutes');
 console.log('__node_done__');
})().catch(e=>{console.error(e);process.exitCode=1});
`)
}

// A refresh error is shown as text: the message carries an upstream error body,
// which must not be parsed as markup. The label comes back on the timer.
func TestRefreshButtonErrorText(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	fn := funcBody(t, indexHTML, "async function fakeRefresh(")
	runNodeAsync(t, node, `
const assert=(ok,msg)=>{ if(!ok) throw Error(msg); };
let restore=null;
const setTimeout=(f)=>{ restore=f; };
let mode='error', calls=[];
const fetch=async(url)=>{
  calls.push(url);
  if(mode==='error') return {ok:false, status:500, json:async()=>({error:'<img src=x onerror=alert(1)>boom'})};
  return {ok:true, status:200, json:async()=>({success:true})};
};
const refreshDashData=async()=>{ calls.push('dash'); };
const refreshPayoutData=async()=>{ calls.push('payout'); };
const epLiveStats=async()=>{ calls.push('epochs'); };
`+fn+`
(async()=>{
 const btn={disabled:false, innerHTML:'<span>Refresh</span>'};
 await fakeRefresh(btn);
 assert(btn.disabled===false,'button left disabled');
 assert(btn.textContent==='\u26a0 <img src=x onerror=alert(1)>boom','error text: '+JSON.stringify(btn.textContent));
 assert(btn.innerHTML.indexOf('<img')<0,'error text was written as markup: '+btn.innerHTML);
 restore();
 assert(btn.innerHTML==='<span>Refresh</span>','label not restored');

 mode='ok'; calls=[]; btn.textContent='';
 await fakeRefresh(btn);
 assert(calls.join(',')==='/api/refresh,/api/refresh-epochs,dash,payout,epochs','manual refresh path: '+calls.join(','));
 assert(btn.innerHTML==='<span>Refresh</span>','label changed on success');
 console.log('__node_done__');
})().catch(e=>{console.error(e);process.exitCode=1});
`)
}

// A missing payout amount is a dash, never $0.00, and the token type is text
// from the coordinator: it must not reach the DOM as markup.
func TestPayoutRowHonesty(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	rows := funcBody(t, indexHTML, "function renderPayoutRows(")
	esc := sliceBetween(t, indexHTML, "const esc=s=>", "\n")
	runNode(t, node, `const rows=[];
const payTable={innerHTML:'',appendChild(n){rows.push(n)}};
let PAY=[];
function renderPayoutSummary(){}
function money(usd){ return usd==null||!isFinite(usd)?'—':'$'+Number(usd).toFixed(2); }
function fmtBytes(b){ return b+' B'; }
function documentCreate(){ return {innerHTML:''}; }
const document={createElement:()=>documentCreate()};
`+esc+rows+`
PAY=[{amount:null,type:'USDC',points:null,bytes:null,completed:false}];
renderPayoutRows();
if(!rows[0].innerHTML.includes('— USDC')) throw Error('missing amount is not a dash: '+rows[0].innerHTML);
if(rows[0].innerHTML.includes('0.00')) throw Error('missing amount rendered as zero: '+rows[0].innerHTML);
if(!rows[0].innerHTML.includes('&mdash;')) throw Error('missing points/bytes are not dashes');
PAY=[{amount:0,type:'USDC',completed:true}];
rows.length=0; renderPayoutRows();
if(!rows[0].innerHTML.includes('$0.00')) throw Error('a real zero must stay zero: '+rows[0].innerHTML);
PAY=[{amount:2,type:'<img src=x onerror=1>',completed:true}];
rows.length=0; renderPayoutRows();
if(rows[0].innerHTML.includes('<img')) throw Error('token type reached the DOM as markup: '+rows[0].innerHTML);
if(!rows[0].innerHTML.includes('&lt;img')) throw Error('token type not escaped: '+rows[0].innerHTML);
`)
}

// A stalled payout read used to sit in front of the rest of the manual refresh,
// so the button stayed disabled and the epochs and wallet reads never ran. The
// read is now abandoned at its deadline, and a later normal read still lands.
func TestPayoutReadDeadlineDoesNotStallRefresh(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	code := sliceBetween(t, indexHTML, "let payoutPolling=false", "/* balances live beside the coldkey")
	refresh := funcBody(t, indexHTML, "async function fakeRefresh(")
	runNodeAsync(t, node, `
const assert=(ok,msg)=>{ if(!ok) throw Error(msg); };
let PAY=[];
let renders=0;
function renderPayoutRows(){ renders++; }
let dashCalls=0, epCalls=0;
const refreshDashData=async()=>{ dashCalls++; };
const epLiveStats=async()=>{ epCalls++; };
let stall=true, aborts=0;
const label='<span>Refresh</span>';
const fetch=async(url,opts)=>{
  if(url==='/api/refresh'||url==='/api/refresh-epochs') return {ok:true,json:async()=>({})};
  if(url!=='/api/payout-stats') throw new Error('unexpected fetch '+url);
  if(!stall) return {ok:true,json:async()=>({payments:[{amount:3,type:'USDC',chain:'SOL',completed:true,create:'2026-02-01'}]})};
  return new Promise((res,rej)=>{
    const sig=opts&&opts.signal;
    if(sig) sig.addEventListener('abort',()=>{ aborts++; rej(new Error('aborted')); });
  });
};
`+code+refresh+`

(async()=>{
  PAYOUT_READ_DEADLINE=40;
  const btn={disabled:false,innerHTML:label};
  /* a hard ceiling so a regression fails the test instead of hanging it */
  let guardTimer=0;
  const guard=new Promise(r=>{ guardTimer=setTimeout(()=>r(false),2000); });
  const t0=Date.now();
  const done=await Promise.race([fakeRefresh(btn).then(()=>true),guard]);
  clearTimeout(guardTimer);
  const took=Date.now()-t0;
  assert(done,'the stalled payout read held the refresh button');
  assert(took<2000,'the stalled payout read held the refresh for '+took+'ms');
  assert(aborts===1,'the stalled read was not aborted: '+aborts);
  assert(payoutPolling===false,'the stalled read stayed latched');
  assert(btn.disabled===false,'the button was left disabled');
  assert(btn.innerHTML===label,'the label was not restored: '+JSON.stringify(btn.innerHTML));
  assert(dashCalls===1&&epCalls===1,'steps after the payout read were skipped');
  assert(payoutReadAt===0,'a timed-out read must not count as fresh');
  assert(payoutDue(Date.now())===true,'a timed-out read must stay due');
  assert(PAY.length===0&&renders===0,'a timed-out read changed the table');

  /* the read after the stall still updates the table */
  stall=false;
  await refreshPayoutData();
  assert(PAY.length===1&&PAY[0].amount===3&&renders===1,'a normal read must still update the table: '+JSON.stringify(PAY));
 console.log('__node_done__');
})().catch(e=>{console.error(e);process.exitCode=1});
`)
}
