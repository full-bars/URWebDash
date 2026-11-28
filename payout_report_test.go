package main

import (
	"encoding/json"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// The Payout Report page is a section of its own, reachable from the nav, the
// hash and the saved section, and it is redrawn when the dashboard data is.
func TestIndexHTML_PayoutReportWiring(t *testing.T) {
	for _, want := range []string{
		`<a href="#" data-section="payouts" onclick="return go('payouts')">`,
		`Payout Report</a>`,
		`<div id="section-payouts" class="section">`,
		`payouts:'Payout Report'`,
		`if(name==='payouts' && typeof renderPayoutReport==='function') renderPayoutReport();`,
		"    renderMountedTheme();\n    renderPayoutReport();\n",
		"renderPayoutReport();\n(function restoreSection(){",
		`onclick="prDownload('csv')"`,
		`onclick="prDownload('json')"`,
	} {
		if strings.Count(indexHTML, want) != 1 {
			t.Errorf("index.html: want exactly one %q", want)
		}
	}
	/* the section only shows what the data supports, and nothing about one
	   account or one epoch is baked in */
	section := sliceBetween(t, indexHTML, `<div id="section-payouts" class="section">`, `<div id="section-webhook" class="section">`)
	code := sliceBetween(t, indexHTML, "/* ---- payout report ---- */", "/* ---- end payout report ---- */")
	for name, text := range map[string]string{"section": section, "script": code} {
		low := strings.ToLower(text)
		for _, banned := range []string{"usd", "apy", "efficien", "forecast", "claim", "money(", "— means zero"} {
			if strings.Contains(low, banned) {
				t.Errorf("%s mentions %q, which the data does not support", name, banned)
			}
		}
		/* entities and \u escapes are glyphs, not figures */
		bare := regexp.MustCompile(`&#\d+;|\\u[0-9a-fA-F]{4}`).ReplaceAllString(text, "")
		if m := regexp.MustCompile(`\d{4,}|\b(Jan|Feb|Mar|Apr|May|Jun|Jul|Aug|Sep|Oct|Nov|Dec)\b`).FindString(bare); m != "" {
			t.Errorf("%s carries a literal epoch, date or amount: %s", name, m)
		}
	}
}

func TestPayoutReportRenderAndExport(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	/* a real payload: epoch 12 is closed but only in the served samples, 11 has
	   its alpha reported, 10 does not */
	db := servedTestDB(t)
	seedClosedEpoch(t, db)
	for _, r := range []struct {
		epoch      int64
		alphaRao   any
		settlement string
	}{
		{11, int64(1_500_000_000), `SETTLED, "X"`},
		{10, nil, "=SETTLED_Y"},
	} {
		if _, err := db.Exec(`INSERT INTO epoch_stats (epoch, points, share_bps, alpha_rao, settlement, start_millis, end_millis, finalized, served_bytes, updated_at)
			VALUES (?, 3.5, 125, ?, ?, ?, ?, 1, ?, 'x')`,
			r.epoch, r.alphaRao, r.settlement, pendStart-(12-r.epoch)*7*86400000, pendStart-(11-r.epoch)*7*86400000, r.epoch*gb); err != nil {
			t.Fatal(err)
		}
	}
	d, _, _ := buildDashData(db, "")
	if d.Served.Pending == nil || len(d.Epochs) != 2 {
		t.Fatalf("fixture: pending=%v epochs=%d", d.Served.Pending, len(d.Epochs))
	}
	payload, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	code := sliceBetween(t, indexHTML, "/* ---- payout report ---- */", "/* ---- end payout report ---- */")
	helpers := sliceBetween(t, indexHTML, "function EP_PENDING(D_){", "function EP_NOTE(p){") +
		sliceBetween(t, indexHTML, "function svBytes(b){", "function svSparkline(")
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")
	runNode(t, node, escFn+`
let D = `+string(payload)+`;
const els = {};
const document = {getElementById(id){ return els[id] || (els[id] = {textContent: '', innerHTML: ''}); }};
`+helpers+code+`
const assert = (ok, msg) => { if (!ok) throw Error(msg); };
const full = JSON.parse(JSON.stringify(D));

/* rows: newest first, the finalizing row from served.pending only */
const rows = prRows(D);
assert(rows.map(r => r.epoch).join() === '12,11,10', 'order: ' + rows.map(r => r.epoch));
assert(rows[0].status === 'finalizing' && rows[1].status === 'finalized' && rows[2].status === 'finalized', 'status: ' + JSON.stringify(rows));
assert(rows[0].servedBytes === D.served.pending.bytes && rows[0].alpha === null && rows[0].points === null, 'finalizing row: ' + JSON.stringify(rows[0]));
assert(rows[1].alpha === 1.5 && rows[1].sharePct === 1.25 && rows[1].points === 3.5, 'alpha row: ' + JSON.stringify(rows[1]));
assert(rows[2].alpha === null, 'missing alpha must stay null, got ' + rows[2].alpha);

const s = prSummary(D, rows);
assert(s.alphaEpochs === 1 && s.epochs === 2 && s.alphaTotal === 1.5 && s.points === D.points.total, 'summary: ' + JSON.stringify(s));
assert(prSummary({points: {}}, []).alphaTotal === null, 'no alpha must not sum to zero');

/* CSV: header, standard quoting, formula guard, empty for not reported */
const csv = prCsv(rows).split('\r\n');
assert(csv[0] === 'epoch,start,end,points,share_pct,served_bytes,alpha,settlement,status', 'header: ' + csv[0]);
assert(csv.length === 5 && csv[4] === '', 'want 3 rows and a final CRLF: ' + JSON.stringify(csv));
const iso = ms => new Date(ms).toISOString();
const p = D.served.pending, e11 = D.epochs.find(e => e.epoch === 11), e10 = D.epochs.find(e => e.epoch === 10);
assert(csv[1] === '12,' + iso(p.startMillis) + ',' + iso(p.endMillis) + ',,,' + p.bytes + ',,,finalizing', 'pending line: ' + csv[1]);
assert(csv[2] === '11,' + iso(e11.startMillis) + ',' + iso(e11.endMillis) + ',3.5,1.25,' + e11.servedBytes + ',1.5,"SETTLED, ""X""",finalized', 'quoted line: ' + csv[2]);
assert(csv[3] === '10,' + iso(e10.startMillis) + ',' + iso(e10.endMillis) + ',3.5,1.25,' + e10.servedBytes + ",,'=SETTLED_Y,finalized", 'formula line: ' + csv[3]);
assert(prCsvField('a\nb') === '"a\nb"' && prCsvField(-2) === '-2' && prCsvField(0) === '0', 'field quoting');

/* JSON: same rows, fixed keys, null for not reported */
const j = JSON.parse(prJson(rows));
assert(Object.keys(j).join() === 'epochs' && j.epochs.length === 3, 'json shape: ' + Object.keys(j));
for (const r of j.epochs) assert(Object.keys(r).join() === PR_FIELDS.join(), 'json keys: ' + Object.keys(r));
assert(j.epochs[0].status === 'finalizing' && j.epochs[0].alpha === null && j.epochs[0].served_bytes === p.bytes, 'json pending: ' + JSON.stringify(j.epochs[0]));
assert(j.epochs[1].alpha === 1.5 && j.epochs[1].settlement === 'SETTLED, "X"' && j.epochs[1].start === iso(e11.startMillis), 'json alpha row: ' + JSON.stringify(j.epochs[1]));
assert(j.epochs[2].alpha === null && j.epochs[2].settlement === '=SETTLED_Y', 'json missing alpha: ' + JSON.stringify(j.epochs[2]));

/* render: a dash for not reported, one finalizing row, text escaped */
renderPayoutReport();
let html = els['pr-table'].innerHTML;
assert((html.match(/<tr>/g) || []).length === 3, 'want 3 rows: ' + html);
assert((html.match(/>finalizing</g) || []).length === 1, 'want one finalizing cell');
assert((html.match(/>finalized</g) || []).length === 2, 'want two finalized cells');
assert(html.includes('SETTLED, &quot;X&quot;') && !html.includes('SETTLED, "X"'), 'settlement not escaped');
assert(html.includes('1.5000 α') && !html.includes('0.0000'), 'alpha cell: ' + html);
assert(els['pr-alpha-epochs'].textContent === '1' && els['pr-alpha-epochs-sub'].textContent === 'of 2 finalized', 'alpha epochs card');
assert(els['pr-alpha-total'].textContent === '1.5000 α', 'alpha total card: ' + els['pr-alpha-total'].textContent);

/* refresh: new data redraws the table, and the finalizing row goes once the
   epoch is finalized */
D = JSON.parse(JSON.stringify(full));
D.epochs.unshift({epoch: 12, points: 2, shareBps: 50, alpha: 0.25, settlement: 'SETTLED_Z', servedBytes: p.bytes, startMillis: p.startMillis, endMillis: p.endMillis});
renderPayoutReport();
html = els['pr-table'].innerHTML;
assert(!html.includes('finalizing') && (html.match(/>finalized</g) || []).length === 3, 'refresh did not redraw: ' + html);
assert(html.includes('SETTLED_Z') && els['pr-alpha-total'].textContent === '1.7500 α', 'refreshed alpha total: ' + els['pr-alpha-total'].textContent);

/* no epochs at all: a message, never a zero */
D = {epochs: [], served: {pending: null}, points: {}};
renderPayoutReport();
assert(els['pr-table'].innerHTML.includes('No epochs reported yet.') && els['pr-alpha-total'].textContent === '—' && els['pr-points'].textContent === '—', 'empty state');
`)
}
