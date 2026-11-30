package main

import (
	"os/exec"
	"testing"
)

// The 15s tick used to rebuild three containers whether or not anything moved,
// which dropped focus, hover and selection in them. These pins hold the guard:
// identical markup is not written, a real change is, focus survives the
// rebuild, and a closed section is repainted when it opens rather than on the
// tick.
func TestServedDOMStable(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	helpers := sliceBetween(t, indexHTML, "/* Replace a container's markup only when the markup changed.", "/* ---- payout report ---- */")
	runNode(t, node, `
const assert=(ok,msg)=>{ if(!ok) throw Error(msg); };
const window={};

/* --- a small DOM: enough for contains, tag/attr identity and focus --- */
let focused=[];
function el(attrs, kids){
  const n={
    tagName:attrs.tag||'DIV', attrs:attrs, children:kids||[],
    classList:{add(){},remove(){}},
    getAttribute(k){ return n.attrs[k]===undefined?null:n.attrs[k]; },
    contains(x){ if(x===n) return true; return n.children.some(c=>c.contains&&c.contains(x)); },
    querySelectorAll(sel){
      if(sel==='*'){ const out=[]; const walk=x=>x.children.forEach(c=>{ out.push(c); walk(c); }); walk(n); return out; }
      return [];
    },
    focus(){ focused.push(n); },
  };
  return n;
}

/* --- setHTML: write only when the string changed --- */
let writes=0, html='';
const root=el({});
Object.defineProperty(root,'innerHTML',{get(){return html},set(v){html=v;writes++;}});
let document={activeElement:null};

`+helpers+`

assert(setHTML(root,'a')===true && writes===1 && html==='a','first write');
assert(setHTML(root,'a')===false && writes===1,'identical markup wrote again');
assert(setHTML(root,'b')===true && writes===2,'changed markup did not write');

/* --- focus comes back when a real change forces the rebuild --- */
const btnAttrs={onclick:"svSetWin('7d')", 'data-sv':'week'};
const live=el(btnAttrs), other=el({onclick:"svSetWin('24h')"});
const focusedRoot=el({},[live,other]);
let fw=0, fh='';
Object.defineProperty(focusedRoot,'innerHTML',{get(){return fh},set(v){fh=v;fw++;}});
/* the rebuilt node list: the same control, with a new sibling */
focusedRoot.querySelectorAll=sel=>sel==='*'?[el(btnAttrs), other]:[];
document={activeElement:live};
focused=[];
assert(setHTML(focusedRoot,'<button>x</button>')===true && fw===1,'forced rebuild');
assert(focused.length===1 && focused[0].getAttribute('onclick')==="svSetWin('7d')",'focus not restored: '+focused.length);
/* a click elsewhere must not be stolen */
document={activeElement:el({})};
focused=[];
setHTML(focusedRoot,'<button>y</button>');
assert(focused.length===0,'focus outside the container was stolen');

/* --- a chart mark whose own figure changed still gets focus back --- */
/* data-tip carries the figure, so the exact key changes every refresh; the
   structural slot plus the mark's ordinal must put focus on the same mark. */
const mark=tip=>el({tag:'DIV',class:'srvd-bar2','data-tip':tip});
const oldMark=mark('old a'), oldMark2=mark('old b');
const newMark=mark('new a'), newMark2=mark('new b');
let chartKids=[oldMark,oldMark2];
const chartRoot=el({},chartKids);
let chh='';
Object.defineProperty(chartRoot,'innerHTML',{get(){return chh},set(v){chh=v;chartKids=[newMark,newMark2];}});
chartRoot.querySelectorAll=sel=>sel==='*'?chartKids:[];
document={activeElement:oldMark2};
focused=[];
assert(setHTML(chartRoot,'rebuilt')===true,'forced mark rebuild');
assert(focused.length===1 && focused[0]===newMark2,'focus did not follow the changed mark: '+focused.length);
/* the same control still wins over the structural fallback */
const keepBtn=el({tag:'BUTTON',class:'sv-win',onclick:"svSetWin('24h')"});
const ring=el({tag:'BUTTON',class:'sv-win',onclick:"svSetWin('24h')"});
let ctlKids=[keepBtn,ring];
const ctlRoot=el({},ctlKids);
Object.defineProperty(ctlRoot,'innerHTML',{get(){return ''},set(){ctlKids=[ring];}});
ctlRoot.querySelectorAll=sel=>sel==='*'?ctlKids:[];
document={activeElement:keepBtn};
focused=[];
setHTML(ctlRoot,'x');
assert(focused.length===1 && focused[0]===ring,'exact-key restore stopped matching a stable control');

/* --- pageVisible: first paint always, then only while the section is open --- */
const active={classList:{contains:c=>c==='active'}};
const hidden={classList:{contains:c=>false}};
const unpainted=el({}); unpainted.closest=()=>hidden;
assert(pageVisible(unpainted)===true,'an unpainted slot must be filled even when hidden');
unpainted.__html='x';
assert(pageVisible(unpainted)===false,'a painted slot in a closed section must be skipped');
unpainted.closest=()=>active;
assert(pageVisible(unpainted)===true,'a painted slot in the open section must be repainted');
const loose=el({}); loose.__html='x';
assert(pageVisible(loose)===true,'a slot outside a section must not be skipped');

/* --- svFill: same data does not rewrite; hidden sections are skipped --- */
let panelCalls=0, topCalls=0;
function servedPanelHTML(d,withCards){ panelCalls++; return 'FULL '+withCards+' '+JSON.stringify(d.served); }
function servedTopHTML(d){ topCalls++; return 'TOP '+JSON.stringify(d.served); }
function svTime(ms){ return 't'+ms; }
function svTz(){ return 'UTC'; }
function svAgo(ms){ return 'ago'; }
let D={served:{block:{asOfMillis:1},total:{bytes:2}}};

function slot(kind){
  const s={
    kind:kind, section:null, _html:'', writes:0,
    getAttribute(k){ return k==='data-srvd-slot'?kind:null; },
    closest(){ return s.section; },
    querySelectorAll(){ return []; },
    contains(){ return false; },
    focus(){},
  };
  Object.defineProperty(s,'innerHTML',{get(){return s._html},set(v){s._html=v;s.writes++;}});
  return s;
}
const wallet={classList:{contains:c=>c==='active'}};
const bit={classList:{contains:c=>false}};
const top=slot('top'), lean=slot('lean'), inner=slot('');
top.section=wallet; lean.section=wallet; inner.section=bit;
document={querySelectorAll:sel=>sel==='[data-srvd-slot]'?[top,lean,inner]:[], getElementById:()=>null};

svFill();
assert(top.writes===1&&lean.writes===1&&inner.writes===1,'first paint missed a slot');
assert(panelCalls===2&&topCalls===1,'one build per kind per call: '+panelCalls+'/'+topCalls);
svFill();
assert(top.writes===1&&lean.writes===1&&inner.writes===1,'identical data rewrote a slot');
D={served:{block:{asOfMillis:2},total:{bytes:3}}};
svFill();
assert(top.writes===2&&lean.writes===2,'an open section did not repaint');
assert(inner.writes===1,'a closed section repainted on the tick');
/* a closed slot is not even built: only the full panel the open section needs */
wallet.classList={contains:()=>false}; bit.classList={contains:c=>c==='active'};
panelCalls=0; topCalls=0;
svFill();
assert(topCalls===0&&panelCalls===1,'a hidden slot still built a panel: '+topCalls+'/'+panelCalls);
assert(inner.writes===2,'opening the section did not repaint its slot');
`)
}

// renderMountedTheme rebuilt the whole theme on every tick even when its own
// render was identical, and it rebuilt a section the user was not looking at.
func TestMountedThemeStable(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	helpers := sliceBetween(t, indexHTML, "/* Replace a container's markup only when the markup changed.", "/* Fill every served slot")
	theme := funcBody(t, indexHTML, "function renderMountedTheme(")
	runNode(t, node, `
const assert=(ok,msg)=>{ if(!ok) throw Error(msg); };
const window={};
const setTimeout=()=>{};
function enhanceEpochBar(){} function enhanceOrbit(){} function epWalletBalance(){} function epTextTrack(){}
let fills=0; function svFill(){ fills++; }
let focused=[];
function el(attrs, kids){
  const n={
    tagName:attrs.tag||'DIV', attrs:attrs, children:kids||[],
    classList:{add(){},remove(){}},
    getAttribute(k){ return n.attrs[k]===undefined?null:n.attrs[k]; },
    contains(x){ if(x===n) return true; return n.children.some(c=>c.contains&&c.contains(x)); },
    querySelectorAll(){ return []; },
    focus(){ focused.push(n); },
  };
  return n;
}
`+helpers+`

const mountSection={classList:{contains:c=>c==='active'}};
const mount=el({}); mount.closest=()=>mountSection;
let mw=0, mh='';
Object.defineProperty(mount,'innerHTML',{get(){return mh},set(v){mh=v;mw++;}});
let document={getElementById:id=>id==='theme-mount'?mount:null, activeElement:null};
window.URTHEMES={x:{render:d=>'<div>'+d.n+'</div>'}};
let currentTheme='x';
let D={n:1,epoch:{known:true}};

`+theme+`

renderMountedTheme();
assert(mw===1&&fills===1,'first paint of the mount');
assert(mh.indexOf('<div>1</div>')===0,'theme render missing: '+mh);
renderMountedTheme();
assert(mw===1&&fills===1,'an unchanged render rebuilt the mount');
D={n:2,epoch:{known:true}};
renderMountedTheme();
assert(mw===2&&fills===2,'changed data did not rebuild the mount');
mountSection.classList={contains:c=>false};
D={n:3,epoch:{known:true}};
renderMountedTheme();
assert(mw===2&&fills===2,'a closed section rebuilt the mount');
mountSection.classList={contains:c=>c==='active'};
renderMountedTheme();
assert(mw===3&&fills===3,'reopening the section did not rebuild the mount');
D={n:3,epoch:{known:false}};
renderMountedTheme();
assert(mw===4,'the epoch warning did not rebuild the mount');
assert(mh.indexOf('No epoch data yet')>=0 && mh.indexOf('No epoch data yet')<mh.indexOf('<div>3</div>'),'missing epoch warning must come first: '+mh);
assert(mh.indexOf('<div data-srvd-slot></div>')>=0,'served slot missing from the mount');

/* --- focus inside the refilled slot survives a mount rebuild --- */
/* the rebuild empties the served slot before svFill fills it again, so the
   restore has to happen after the fill, not inside setHTML */
const mkMark=tip=>el({tag:'DIV',class:'srvd-bar2','data-tip':tip});
const oldSlotMark=mkMark('old');
let newSlotMark=null;
mount.children=[oldSlotMark];
mount.querySelectorAll=sel=>sel==='*'?(mount.children||[]):[];
svFill=()=>{ fills++; newSlotMark=mkMark('new'); mount.children=[newSlotMark]; };
document={getElementById:id=>id==='theme-mount'?mount:null, activeElement:oldSlotMark};
focused=[];
D={n:5,epoch:{known:true}};
renderMountedTheme();
assert(focused.length>=1 && focused[focused.length-1]===newSlotMark,'focus inside the refilled slot was not restored: '+focused.length);
`)
}
