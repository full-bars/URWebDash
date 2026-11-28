package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// Every finalized-epochs table on the Bittensor page draws its rows through
// EP_ROWS, so the epoch that has closed but is not finalized yet shows on top
// of each of them as "finalizing".
func TestIndexHTML_FinalizingEpochRow(t *testing.T) {
	data, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(data)
	for _, def := range []string{"function EP_PENDING(D_){", "function EP_NOTE(p){", "function EP_ROWS(D_,row,pend,list){", "D_.served.pending"} {
		if !strings.Contains(html, def) {
			t.Fatalf("missing helper: %s", def)
		}
	}
	/* one snippet per render path, so a theme that drops the helper fails */
	paths := map[string]string{
		"legacy": `var rows = EP_ROWS(D, function (e) {
        var bar = Math.round(e.points / max * 80);`,
		"hero": `var rows = EP_ROWS(D, function (e) {
      var pts = e.points ? DS_FMT(e.points, 2)`,
		"console": `var rows = EP_ROWS(D, function (e) {
      var w = Math.round(e.points / max * 90);`,
		"urnetwork": `var rows = EP_ROWS(D, function (e) {
      return '<tr><td>' + e.epoch + EPR(e) + '</td><td>' + (e.points ? DS_FMT(e.points, 2) : '0')`,
		"tidal/ledger/route": `var rows = EP_ROWS(D, function (row) {
      var alpha = row.alpha == null`,
		"editorial": `var rows = EP_ROWS(D, function (r) {
        var w2 = Math.max(`,
		"orbit": `var rows = EP_ROWS(D, function (r) {
        return '<div class="rw"><b>'`,
		"timeline":     `log += EP_ROWS(D, function (r) {`,
		"served panel": `EP_ROWS(D,e=>'<tr><td>epoch '+e.epoch+EPR(e)+'</td><td class="r">'+svBytes(e.servedBytes)`,
	}
	for name, snip := range paths {
		if strings.Count(html, snip) != 1 {
			t.Errorf("%s: finalized-epochs table does not draw its rows through EP_ROWS", name)
		}
	}
	if n := strings.Count(html, "EP_ROWS(D,"); n != len(paths) {
		t.Errorf("EP_ROWS is called %d times, want %d (one per render path)", n, len(paths))
	}
	if strings.Contains(html, "D.epochs.map(function (row) {\n      var alpha") ||
		strings.Contains(html, "eps.map(e=>'<tr><td>epoch '") {
		t.Error("a finalized-epochs table still maps D.epochs directly")
	}
	if !strings.Contains(html, "finalizing") {
		t.Error("the placeholder must say finalizing")
	}
	/* nothing about one account or one epoch is baked in */
	helpers := sliceBetween(t, html, "function EP_PENDING(D_){", "function SV_WEEK(){")
	if regexp.MustCompile(`\d{4,}|Nov|20\d\d`).MatchString(helpers) {
		t.Errorf("EP helpers carry a literal date or figure:\n%s", helpers)
	}
	for _, baked := range []string{"3211675368137", "3,211,675,368,137", "3.21 TB", "1795199364000", "1795804164000", "1795794793000", "epoch 7 is", "Epoch 7 is"} {
		if strings.Contains(html, baked) {
			t.Errorf("index.html bakes in %q", baked)
		}
	}

	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	/* a real payload: finalized epochs in epoch_stats, the closed epoch only in
	   block_samples */
	db := servedTestDB(t)
	seedClosedEpoch(t, db)
	for _, ep := range []int64{11, 10} {
		if _, err := db.Exec(`INSERT INTO epoch_stats (epoch, points, share_bps, settlement, start_millis, end_millis, finalized, served_bytes, updated_at)
			VALUES (?, 3.5, 120, 'SETTLED_X', ?, ?, 1, ?, 'x')`, ep, pendStart-(12-ep)*7*86400000, pendStart-(11-ep)*7*86400000, ep*gb); err != nil {
			t.Fatal(err)
		}
	}
	d, _, _ := buildDashData(db, "")
	if d.Served.Pending == nil {
		t.Fatal("payload has no pending epoch")
	}
	payload, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	themes := sliceBetween(t, html, "/* ---- theme set ---- */", "/* ---- format set ---- */")
	helper := sliceBetween(t, html, "function EPR(e){", "function svSparkline(")
	escFn := sliceBetween(t, html, "const esc=s=>", "\n")
	runNode(t, node, `var window = {};
function clockFormat(d, l, o){ return d.toLocaleString(l || 'en-US', o); }
function walletExtra(){ return ''; }
function money(v){ return '$' + Number(v).toFixed(2); }
`+escFn+`
let D = `+string(payload)+`;
`+helper+themes+`
const ids = Object.keys(window.URTHEMES);
if (ids.length < 10) throw Error('only ' + ids.length + ' themes loaded');
const full = JSON.parse(JSON.stringify(D));
for (const id of ids) {
  D = JSON.parse(JSON.stringify(full));
  const out = window.URTHEMES[id].render(D);
  const at = out.indexOf('class="ep-pend"');
  if (at < 0 || out.indexOf('class="ep-pend"', at + 1) >= 0) throw Error(id + ': want exactly one finalizing row');
  if (!out.includes('finalizing')) throw Error(id + ': no finalizing label');
  if (!out.includes('Epoch 12 is finalizing: 41.00 GB served, counted through')) throw Error(id + ': note lacks bytes or as-of time');
  if (out.indexOf('SETTLED_X') < at) throw Error(id + ': finalizing row is not above the finalized rows');
  D.served.pending = null;
  const plain = window.URTHEMES[id].render(D);
  if (plain.includes('ep-pend') || plain.includes('finalizing')) throw Error(id + ': placeholder shown with no pending epoch');
  D = JSON.parse(JSON.stringify(full));
  D.epochs.unshift({epoch: 12, points: 0, shareBps: 0, alpha: null, settlement: 'SETTLED_X', servedBytes: null, startMillis: 0, endMillis: 0});
  if (window.URTHEMES[id].render(D).includes('ep-pend')) throw Error(id + ': placeholder duplicates a listed epoch');
}
D = full;
const p = EP_PENDING(D);
if (!p || p.epoch !== 12 || p.servedBytes !== D.served.pending.bytes) throw Error('EP_PENDING: ' + JSON.stringify(p));
const rows = EP_ROWS(D, e => '[' + e.epoch + ']', p => '<' + p.epoch + '>');
if (rows !== '<12>[11][10]') throw Error('EP_ROWS order: ' + rows);
if (EP_ROWS(D, e => '[' + e.epoch + ']', () => 'X', []) !== 'X') throw Error('EP_ROWS list');
for (const s of [undefined, {}, {served: {}}, {served: {pending: null}, epochs: []}, {served: {pending: {epoch: 3, bytes: null}}, epochs: []}]) {
  if (EP_PENDING(s) !== null) throw Error('EP_PENDING must be null for ' + JSON.stringify(s));
}`)
}
