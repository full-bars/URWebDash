package main

import (
	"os/exec"
	"strings"
	"testing"
)

// refreshUpdate and the dismiss button can hide the update badge while the
// dialog is open; closing the dialog then focused a display:none link and left
// focus on the body. The fallback target must be a real, focusable element.
func TestUpdateDialogFocusFallback(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	page := readPage(t)
	if !strings.Contains(page, `id="page-name" tabindex="-1"`) {
		t.Fatal(`#page-name needs tabindex="-1" to be a programmatic focus target`)
	}
	close := funcBody(t, page, "function closeUpdateDialog(")

	runNode(t, node, `
const assert=(ok,msg)=>{ if(!ok) throw Error(msg); };
const focused=[];
function el(id){ return {id,hidden:false,focus(){focused.push(this);}}; }
const els={};
const document={getElementById:id=>els[id]||(els[id]=el(id))};
const updateOverlay={hidden:false};
`+close+`
els['update-link']=el('update-link');
els['update-badge']=el('update-badge');
els['page-name']=el('page-name');
closeUpdateDialog();
assert(updateOverlay.hidden===true,'closing the dialog must hide it');
assert(focused.length===1&&focused[0].id==='update-link','focus must return to the visible badge link');

const badge=els['update-badge'];
badge.hidden=true;
focused.length=0;
closeUpdateDialog();
assert(focused.length===1&&focused[0].id==='page-name','a hidden badge must fall back to the page name: '+(focused[0]&&focused[0].id));

console.log('ok');
`)
}

// The wallet pager rebuilt its Prev/Next buttons on every render, so the click
// that paged the table destroyed the button that had focus. The trade-mix rows
// replaced their whole list on any count change and dropped focus with it.
func TestWalletPagerAndTradeMixFocusSurvive(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	page := readPage(t)
	wallet := funcBody(t, page, "function renderWalletTable(")
	tradeMix := sliceBetween(t, page, "/* ---- trade mix ---- */", "/* ---- end trade mix ---- */")

	runNode(t, node, pageFormatters(t, page)+`
const assert=(ok,msg)=>{ if(!ok) throw Error(msg); };

/* ---------- wallet pager: built once, state updated in place ---------- */
const created=[];
function node(tag){
  const n={tagName:tag,className:'',textContent:'',disabled:false,onclick:null,children:[],parent:null,
    appendChild(c){ c.parent=n; n.children.push(c); return c; }};
  created.push(n);
  return n;
}
let tbodyWrites=0;
const tbody={children:[], appendChild(c){ tbodyWrites++; tbody.children.push(c); }};
Object.defineProperty(tbody,'innerHTML',{get(){return ''},set(){tbody.children=[];}});
const pager=node('DIV');
const els={'history-table':tbody,'table-pagination':pager};
const document={
  activeElement:null,
  getElementById:id=>els[id]||null,
  createElement:tag=>node(tag),
  createDocumentFragment:()=>({children:[], appendChild(c){ this.children.push(c); }}),
};
const PAGE_SIZE=50;
let walletPage=1, WALLETROWS=null, WALLET_PAGER=null;
WALLETROWS=Array.from({length:120},(_,i)=>({created_at:new Date(Date.UTC(2026,10,2,21,45,0)-i*900e3).toISOString(),
  updated_at:new Date(Date.UTC(2026,10,2,21,45,0)-i*900e3).toISOString(),
  paid_bytes:1000+i, unpaid_bytes:2000+i, change_bytes:i}));

`+wallet+`

renderWalletTable();
const buttons=()=>created.filter(n=>String(n.tagName).toLowerCase()==='button');
assert(buttons().length===2,'first render must build two pager buttons: '+buttons().length);
const [prev,next]=buttons();
const info=created.find(n=>String(n.tagName).toLowerCase()==='span');
assert(info.textContent==='Page 1 of 3 (120 entries)','pager info: '+info.textContent);
assert(prev.disabled===true && next.disabled===false,'page 1 pager state');
assert(pager.children.length===3 && pager.children[0]===prev && pager.children[2]===next,'pager order');

/* a second render (auto-refresh) must reuse the controls, not recreate them */
walletPage=2;
renderWalletTable();
assert(buttons().length===2,'render recreated the pager buttons: '+buttons().length);
assert(pager.children[0]===prev && pager.children[2]===next,'pager buttons were replaced');
assert(info.textContent==='Page 2 of 3 (120 entries)','pager info not updated: '+info.textContent);
assert(prev.disabled===false && next.disabled===false,'page 2 pager state');

/* the focused Next button pages the table and survives the re-render */
document.activeElement=next;
next.onclick();
assert(walletPage===3,'Next did not page');
assert(pager.children[2]===next && document.activeElement===next,'the focused pager button was destroyed');
assert(next.disabled===true && prev.disabled===false,'last page pager state');
prev.onclick();
assert(walletPage===2 && pager.children[0]===prev,'Prev did not page or was replaced');

/* a table reload keeps the same controls too */
renderWalletTable();
assert(buttons().length===2,'a later render recreated the pager');

/* ---------- trade-mix rows: focus follows data-w across a rebuild ---------- */
const mkIso=t=>new Date(t*1000).toISOString();
function mkSet(id,txt){ (els[id]||(els[id]={})).textContent=txt; }
/* volume formatting lives in the markets helpers; tfRow only needs it to quote */
const mkVolume=v=>v;
const mkVolText=v=>v==null?'—':String(v);
`+tradeMix+`
/* the readout needs the markets helpers; the focus behaviour under test does not */
function tfReadout(){}

const rowsEl={_rows:[],writes:0,attrs:{},getAttribute(){return null;}};
Object.defineProperty(rowsEl,'innerHTML',{get(){return ''},set(v){
  rowsEl.writes++;
  const re=/data-w="([^"]*)"/g; const rows=[]; let m;
  while((m=re.exec(String(v)))!==null){
    const row={dataset:{w:m[1]},classList:{set:new Set(['tf-row']),contains(c){return this.set.has(c)},toggle(c,on){on?this.set.add(c):this.set.delete(c)},add(){},remove(){}},
      focus(){ document.activeElement=row; }, tagName:'DIV'};
    rows.push(row);
  }
  rowsEl._rows=rows;
}});
rowsEl.querySelectorAll=sel=>sel==='.tf-row'?rowsEl._rows:[];
els['tf-rows']=rowsEl;
document.activeElement=null;

const now=1764331200;
TF.data={source:'geckoterminal pool 0-25',latest:{t:now,fetchedAt:now,windows:[
  {window:'m5',buys:1,sells:1,buyers:1,sellers:1,uniqueTraders:2,volumeUsd:10},
  {window:'h1',buys:2,sells:2,buyers:2,sellers:2,uniqueTraders:4,volumeUsd:20},
]}};
document.querySelectorAll=sel=>sel==='.tf-row'?rowsEl._rows:[];
tfRenderRows();
assert(rowsEl._rows.length===2 && rowsEl.writes===1,'first trade-mix paint: '+rowsEl._rows.length);
const keepRow=rowsEl._rows[1];
document.activeElement=keepRow;
TF.data.latest.windows[1].buys=9;
tfRenderRows();
assert(rowsEl.writes===2,'a changed count must rebuild the rows');
assert(document.activeElement.dataset.w==='h1','focus did not return to the same trade-mix row: '+(document.activeElement&&document.activeElement.dataset.w));
assert(rowsEl._rows[0].dataset.w==='m5','the rebuild lost the first row');

/* an unchanged refresh leaves the list (and the focused node) alone */
const kept=document.activeElement;
tfRenderRows();
assert(rowsEl.writes===2,'an unchanged trade-mix refresh rebuilt the list');
assert(document.activeElement===kept,'an unchanged refresh moved focus');

console.log('ok');
`)
}
