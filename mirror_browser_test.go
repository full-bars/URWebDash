package main

import (
	"os/exec"
	"testing"
)

func TestMirrorBrowserRetryAndStatus(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	js := sliceBetween(t, indexHTML, "function remoteOpen(name){", "/* ---------- nav ---------- */")
	runNode(t, node, `const frames={mainnet:{dataset:{},contentWindow:{}},outages:{dataset:{},contentWindow:{}}}, labels={mainnet:{},outages:{}}; let listener,timer;
const document={getElementById(id){let [name,kind]=id.split('-');return kind==='frame'?frames[name]:labels[name]}};
const window={addEventListener(type,fn){listener=fn}}; const setTimeout=fn=>(timer=fn,1); const clearTimeout=()=>{};
`+js+`
remoteOpen('mainnet'); if(!frames.mainnet.dataset.loading)throw Error('not loading'); timer(); if(frames.mainnet.dataset.loading)throw Error('not retryable'); remoteOpen('mainnet');
listener({origin:'null',source:{},data:{type:'mirror-status',fetched:'2026-01-01T00:00:00Z',stale:false}}); if(frames.mainnet.dataset.opened)throw Error('accepted unknown source');
listener({origin:'null',source:frames.mainnet.contentWindow,data:{type:'mirror-status',fetched:'2026-01-01T00:00:00Z',stale:true}}); if(!frames.mainnet.dataset.opened||!labels.mainnet.textContent.includes('Old copy'))throw Error('status not applied');
console.log('`+nodeDoneMarker+`');`)
}

func TestReliabilityPaintRestoresFocus(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	js := sliceBetween(t, indexHTML, "function relPaint(){", "async function relLoad(){")
	runNode(t, node, `let restored=false; const old={}, fresh={focus(){restored=true}}; let painted=false;
const root={contains(x){return x===old},querySelectorAll(){return painted?[fresh]:[old]},set innerHTML(v){painted=true}};
const document={activeElement:old,getElementById(){return root}};
const REL={data:{window:null,history:null},days:15}; const relChecks=()=>''; const relStatus=()=>'';
`+js+`
relPaint(); if(!restored)throw Error('focus lost'); console.log('`+nodeDoneMarker+`');`)
}
