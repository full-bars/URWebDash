package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The settlement column names the payout model only. The epoch number says
// nothing about payment status, so no theme may add "pending" or "cohort"
// to a finalized row from it.
func TestIndexHTML_SettlementShowsModelOnly(t *testing.T) {
	data, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(data)
	for _, bad := range []string{"e.epoch >= 4", "' · pending'", "' · cohort'", "cohort only'"} {
		if strings.Contains(html, bad) {
			t.Errorf("index.html still derives a settlement label from the epoch number: %q", bad)
		}
	}

	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	db := servedTestDB(t)
	seedClosedEpoch(t, db)
	/* one epoch above and one below the old cut-off at epoch 4 */
	for _, ep := range []int64{11, 3} {
		if _, err := db.Exec(`INSERT INTO epoch_stats (epoch, points, share_bps, settlement, start_millis, end_millis, finalized, served_bytes, updated_at)
			VALUES (?, 3.5, 120, 'MODEL_X', ?, ?, 1, ?, 'x')`, ep, pendStart-(12-ep)*7*86400000, pendStart-(11-ep)*7*86400000, ep*gb); err != nil {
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
const full = JSON.parse(JSON.stringify(D));
for (const id of ['legacy', 'hero', 'console']) {
  if (!window.URTHEMES[id]) throw Error(id + ': theme not loaded');
}
for (const id of Object.keys(window.URTHEMES)) {
  D = JSON.parse(JSON.stringify(full));
  const out = window.URTHEMES[id].render(D);
  /* finalized rows: the settlement model and nothing after it */
  const rows = out.split(/<tr|<li|class="rw"/).map(r => r.split(/<\/tr>|<\/li>|<\/tbody>|<\/table>/)[0]).filter(r => r.includes('MODEL_X'));
  if (rows.length < 2) throw Error(id + ': want both finalized rows, got ' + rows.length);
  for (const r of rows) {
    if (/MODEL_X\s*[··]/.test(r) || /pending|cohort/i.test(r)) throw Error(id + ': finalized row carries a status label: ' + r);
  }
  /* the finalizing placeholder row is unchanged */
  const at = out.indexOf('class="ep-pend"');
  if (at < 0 || out.indexOf('class="ep-pend"', at + 1) >= 0) throw Error(id + ': want exactly one finalizing row');
  if (!out.includes('finalizing')) throw Error(id + ': no finalizing label');
}`)
}
