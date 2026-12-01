package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestIndexHTML_DashboardDataMutable(t *testing.T) {
	if strings.Contains(indexHTML, "const D =") || !strings.Contains(indexHTML, "let D = __D__;") {
		t.Fatal("dashboard data must be replaceable on refresh")
	}
}

func TestDashboardRefresh(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	start := strings.Index(indexHTML, " D = __D__;")
	if start < 0 {
		t.Fatal("dashboard data declaration missing")
	}
	lineStart := strings.LastIndex(indexHTML[:start], "\n") + 1
	declaration := strings.Replace(indexHTML[lineStart:start+len(" D = __D__;")], "__D__", `{old:true}`, 1)
	refresh := sliceBetween(t, indexHTML, "let dashPolling=", "setInterval(()=>{ if(!document.hidden) refreshDashData(); }")
	runNodeAsync(t, node, declaration+`
const document={hidden:false,getElementById(){return null}};
let epLive=null, calls=[];
const updateEpochSub=()=>calls.push('epoch'), renderPrice=()=>calls.push('price'), renderMountedTheme=()=>{calls.push('theme');return false;}, renderPayoutReport=()=>calls.push('report'), renderMarkets=()=>calls.push('markets'), svFill=()=>calls.push('fill');
let fail=false, warnings=0;
console.warn=(...args)=>{if(args[0]!=='dashboard refresh failed') throw Error('wrong warning'); warnings++};
const payload={epoch:{n:42,pct:10},epochs:[],points:{},wallet:{},alpha:{},legacy:{},traffic:{paidBytes:1,unpaidBytes:2}};
let response=payload;
const fetch=async()=>{if(fail) throw Error('offline'); return {ok:true,json:async()=>response}};
`+refresh+`
(async()=>{
 await refreshDashData();
 if(D!==payload || calls.join(',')!=='epoch,price,theme,report,markets,fill') throw Error('data or renders not refreshed: '+JSON.stringify({D,calls}));
 fail=true; await refreshDashData(); await refreshDashData();
 if(warnings!==1 || dashPolling) throw Error('failure streak not reported once');
 fail=false; await refreshDashData(); fail=true; await refreshDashData();
 if(warnings!==2) throw Error('warning did not reset after recovery');
 fail=false; await refreshDashData();
 for(const invalid of [{...payload,epoch:null},{...payload,traffic:null},{...payload,epoch:{}},{...payload,epochs:null}]){
   response=invalid; const previous=D; const before=calls.length;
   await refreshDashData();
   if(D!==previous || calls.length!==before) throw Error('invalid data replaced the last good payload');
 }
 if(warnings!==3) throw Error('invalid data streak was not reported once');
 response=payload; await refreshDashData();
 if(dashRefreshFailed) throw Error('valid data did not clear failure streak');
 console.log('__node_done__');
})().catch(e=>{console.error(e);process.exitCode=1});`)
}

// A failed refresh shows a fixed notice and keeps the last good data. The next
// valid refresh removes the notice.
func TestDashboardRefreshFailureNotice(t *testing.T) {
	const notice = `<div id="dash-refresh-warning" class="webhook-warning" role="status" hidden>Dashboard refresh failed; showing last loaded data.</div>`
	if !strings.Contains(indexHTML, notice) {
		t.Fatal("refresh failure notice element missing or changed")
	}
	if i, j := strings.Index(indexHTML, notice), strings.Index(indexHTML, `<div class="topbar">`); i < 0 || j < 0 || i > j {
		t.Fatal("refresh failure notice must sit right above the shared top bar")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	refresh := sliceBetween(t, indexHTML, "let dashPolling=", "setInterval(()=>{ if(!document.hidden) refreshDashData(); }")
	runNodeAsync(t, node, `const old={old:true}; let D=old;
const notice={hidden:true};
const document={hidden:false,getElementById(id){return id==='dash-refresh-warning'?notice:null}};
let epLive=null, renders=0;
const updateEpochSub=()=>renders++, renderPrice=()=>renders++, renderMountedTheme=()=>renders++, renderPayoutReport=()=>renders++, renderMarkets=()=>renders++, svFill=()=>renders++;
console.warn=()=>{};
const payload={epoch:{n:42,pct:10},epochs:[],points:{},wallet:{},alpha:{},legacy:{},traffic:{}};
let next;
const fetch=async()=>next();
const ok=()=>({ok:true,status:200,json:async()=>payload});
`+refresh+`
const assert=(b,m)=>{if(!b)throw Error(m)};
(async()=>{
 const cases=[
  ['HTTP failure',()=>({ok:false,status:502,json:async()=>payload})],
  ['malformed JSON',()=>({ok:true,status:200,json:async()=>{throw SyntaxError('Unexpected token')}})],
  ['non-object payload',()=>({ok:true,status:200,json:async()=>null})],
  ['missing fields',()=>({ok:true,status:200,json:async()=>({epoch:{pct:1}})})],
  ['thrown fetch error',()=>{throw TypeError('Failed to fetch')}],
 ];
 for(const [name,fail] of cases){
  D=old; renders=0; notice.hidden=true;
  next=fail; await refreshDashData();
  assert(!notice.hidden,name+': notice not shown');
  assert(D===old && renders===0,name+': last loaded data was replaced or redrawn');
  assert(!dashPolling,name+': polling flag stuck');
  next=ok; await refreshDashData();
  assert(notice.hidden,name+': notice not removed after recovery');
  assert(D===payload && !dashRefreshFailed,name+': recovery did not load data');
 }
 console.log('__node_done__');
})().catch(e=>{console.error(e);process.exitCode=1});`)
}
