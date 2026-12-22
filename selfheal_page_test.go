package main

import (
	"os/exec"
	"testing"
)

func TestPayoutNoticeTellsAReadInProgressFromAFailure(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	runNodeAsync(t, node, `
const el={hidden:true,textContent:''}, document={getElementById:()=>el};
let PAY=[], answer={};
const fetch=async()=>({ok:true,json:async()=>answer});
`+sliceBetween(t, indexHTML, "let payoutPolling=false", "/* balances live beside the coldkey")+`
(async()=>{
 answer={payments:[],fresh:false,error:'',last_update:'T1'};
 await refreshPayoutData();
 if(el.hidden||/failed/.test(el.textContent)||!/T1/.test(el.textContent)) throw Error('in progress: '+el.textContent);
 answer.error='down';
 await refreshPayoutData();
 if(!/failed/.test(el.textContent)) throw Error('failed: '+el.textContent);
 answer={payments:[],fresh:true,error:''};
 await refreshPayoutData();
 if(!el.hidden) throw Error('the notice stayed');
 console.log('__node_done__');
})().catch(e=>{console.error(e);process.exitCode=1});
`)
}
