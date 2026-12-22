package main

import (
	"encoding/json"
	"os"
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
		"    const themePainted=renderMountedTheme();\n    renderPayoutReport();\n",
		"renderPayoutReport();\n(function restoreSection(){",
		`onclick="prDownload('csv')"`,
		`onclick="prDownload('json')"`,
		`<th>Status</th><th>Root</th>`,
		`<th class="text-right">Alpha</th><th class="text-right">Pool</th>`,
	} {
		if strings.Count(indexHTML, want) != 1 {
			t.Errorf("index.html: want exactly one %q", want)
		}
	}
	/* the section only shows what the data supports, and nothing about one
	   account or one epoch is baked in */
	/* the price archive card below the table is a USD price chart with its own
	   test (TestIndexHTML_PriceArchiveCard), so the payout check stops before it */
	section := sliceBetween(t, indexHTML, `<div id="section-payouts" class="section">`, `<div class="chart-container pa-card">`)
	code := sliceBetween(t, indexHTML, "/* ---- payout report ---- */", "/* ---- end payout report ---- */")
	for name, text := range map[string]string{"section": section, "script": code} {
		/* the one USD figure allowed is the stored price-when-reported field */
		low := strings.ToLower(strings.ReplaceAll(text, "reportedPriceUsd", ""))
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
	/* epoch 11 got a price when its alpha first appeared, 10 has none */
	if _, err := db.Exec(`INSERT INTO epoch_reported_price (epoch, close, timeframe, candle_ts, fetched_at, recorded_at)
		VALUES (11, 0.5, '1h', 1700000000, 1700003700, 1700003800)`); err != nil {
		t.Fatal(err)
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
	/* the report now shares the compare-before-write helpers with the served
	   panels, so the harness needs them too */
	dom := sliceBetween(t, indexHTML, "/* Replace a container's markup only when the markup changed.", "/* ---- payout report ---- */")
	helpers := sliceBetween(t, indexHTML, "function EP_FINALIZED(D_, e){", "function EP_NOTE(p){") +
		sliceBetween(t, indexHTML, "function svBytes(b){", "function svSparkline(")
	escFn := sliceBetween(t, indexHTML, "const esc=s=>", "\n")
	runNode(t, node, escFn+`
let D = `+string(payload)+`;
const els = {};
const document = {getElementById(id){ return els[id] || (els[id] = {textContent: '', innerHTML: ''}); }};
`+helpers+dom+code+`
const assert = (ok, msg) => { if (!ok) throw Error(msg); };
const full = JSON.parse(JSON.stringify(D));

/* rows: newest first, the finalizing row from served.pending only */
const rows = prRows(D);
assert(rows.map(r => r.epoch).join() === '12,11,10', 'order: ' + rows.map(r => r.epoch));
assert(rows[0].status === 'finalizing' && rows[1].status === 'finalized' && rows[2].status === 'finalized', 'status: ' + JSON.stringify(rows));
assert(rows[0].servedBytes === D.served.pending.bytes && rows[0].alpha === null && rows[0].points === null, 'finalizing row: ' + JSON.stringify(rows[0]));
assert(rows[1].alpha === 1.5 && rows[1].sharePct === 1.25 && rows[1].points === 3.5, 'alpha row: ' + JSON.stringify(rows[1]));
assert(rows[2].alpha === null, 'missing alpha must stay null, got ' + rows[2].alpha);
assert(rows[1].price === 0.5 && rows[1].value === 0.75 && rows[1].priceIntervalMs === 1700000000000 && rows[1].priceFetchedMs === 1700003700000, 'price row: ' + JSON.stringify(rows[1]));
assert(rows[0].price === null && rows[0].value === null && rows[2].price === null && rows[2].value === null, 'no stored price must stay null');
/* a price without alpha has no value */
assert(prRows({epochs: [{epoch: 9, alpha: null, reportedPriceUsd: 2}]})[0].value === null, 'value without alpha');

/* a live epoch stored in the list is not finalized: it keeps no finalized
   wording or count, and the export calls it open */
const liveOpen = {epochs: [
  {epoch: 13, points: 1, shareBps: 10, servedBytes: 5, finalized: 0},
  {epoch: 12, points: 2, shareBps: 20, servedBytes: 6, finalized: 1}
], points: {total: 9, epochsFinalized: 1}};
const lo = prRows(liveOpen);
assert(lo[0].status === 'open' && lo[1].status === 'finalized', 'open row status: ' + JSON.stringify(lo));
assert(prSummary(liveOpen, lo).epochs === 1, 'an open row counted as finalized');
assert(prCsv(lo).split('\r\n')[1].split(',')[PR_FIELDS.indexOf('status')] === 'open', 'csv open status: ' + prCsv(lo));
assert(JSON.parse(prJson(lo)).epochs[0].status === 'open', 'json open status');

/* the closed, unfinalized epoch keeps one finalizing row even when the
   payload carries a row for it */
const closedRow = {served: {pending: {epoch: 12, bytes: 7, startMillis: 1, endMillis: 2, asOfMillis: 3}},
  epochs: [{epoch: 12, points: 0, servedBytes: 7, finalized: 0}, {epoch: 11, points: 3, finalized: 1}],
  points: {total: 3, epochsFinalized: 1}};
const cr = prRows(closedRow);
assert(cr.length === 2 && cr[0].epoch === 12 && cr[0].status === 'finalizing' && cr[0].servedBytes === 7, 'closed row: ' + JSON.stringify(cr));
assert(prSummary(closedRow, cr).epochs === 1, 'the unfinalized row counted as finalized');

/* a payload without the flag still keeps the newest rows out of the
   finalized count: epochs finalize in order */
const noFlag = {points: {epochsFinalized: 1}, epochs: [{epoch: 13, points: 1}, {epoch: 12, points: 2}]};
const nf = prRows(noFlag);
assert(nf[0].status === 'open' && nf[1].status === 'finalized', 'count fallback: ' + JSON.stringify(nf));

const s = prSummary(D, rows);
assert(s.alphaEpochs === 1 && s.epochs === 2 && s.alphaTotal === 1.5 && s.points === D.points.total, 'summary: ' + JSON.stringify(s));
assert(prSummary({points: {}}, []).alphaTotal === null, 'no alpha must not sum to zero');

/* CSV: header, standard quoting, formula guard, empty for not reported */
const csv = prCsv(rows).split('\r\n');
assert(csv[0] === 'epoch,start,end,points,share_pct,served_bytes,alpha,price_when_reported,price_interval_at,price_fetched_at,value_when_reported,settlement,status,root_status,root_due_block', 'header: ' + csv[0]);
assert(csv.length === 5 && csv[4] === '', 'want 3 rows and a final CRLF: ' + JSON.stringify(csv));
const iso = ms => new Date(ms).toISOString();
const p = D.served.pending, e11 = D.epochs.find(e => e.epoch === 11), e10 = D.epochs.find(e => e.epoch === 10);
assert(csv[1] === '12,' + iso(p.startMillis) + ',' + iso(p.endMillis) + ',,,' + p.bytes + ',,,,,,,finalizing,,', 'pending line: ' + csv[1]);
assert(csv[2] === '11,' + iso(e11.startMillis) + ',' + iso(e11.endMillis) + ',3.5,1.25,' + e11.servedBytes + ',1.5,0.5,' + iso(1700000000000) + ',' + iso(1700003700000) + ',0.75,"SETTLED, ""X""",finalized,,', 'quoted line: ' + csv[2]);
assert(csv[3] === '10,' + iso(e10.startMillis) + ',' + iso(e10.endMillis) + ',3.5,1.25,' + e10.servedBytes + ",,,,,,'=SETTLED_Y,finalized,,", 'formula line: ' + csv[3]);
assert(prCsvField('a\nb') === '"a\nb"' && prCsvField(-2) === '-2' && prCsvField(0) === '0', 'field quoting');

/* JSON: same rows, fixed keys, null for not reported */
const j = JSON.parse(prJson(rows));
assert(Object.keys(j).join() === 'epochs' && j.epochs.length === 3, 'json shape: ' + Object.keys(j));
for (const r of j.epochs) assert(Object.keys(r).join() === PR_FIELDS.join(), 'json keys: ' + Object.keys(r));
assert(j.epochs[0].status === 'finalizing' && j.epochs[0].alpha === null && j.epochs[0].served_bytes === p.bytes, 'json pending: ' + JSON.stringify(j.epochs[0]));
assert(j.epochs[1].alpha === 1.5 && j.epochs[1].settlement === 'SETTLED, "X"' && j.epochs[1].start === iso(e11.startMillis), 'json alpha row: ' + JSON.stringify(j.epochs[1]));
assert(j.epochs[1].price_when_reported === 0.5 && j.epochs[1].value_when_reported === 0.75 && j.epochs[1].price_interval_at === iso(1700000000000) && j.epochs[1].price_fetched_at === iso(1700003700000), 'json price: ' + JSON.stringify(j.epochs[1]));
for (const i of [0, 2]) assert(j.epochs[i].price_when_reported === null && j.epochs[i].value_when_reported === null && j.epochs[i].price_interval_at === null && j.epochs[i].price_fetched_at === null, 'json null price: ' + JSON.stringify(j.epochs[i]));
assert(j.epochs[2].alpha === null && j.epochs[2].settlement === '=SETTLED_Y', 'json missing alpha: ' + JSON.stringify(j.epochs[2]));

/* render: a dash for not reported, one finalizing row, text escaped */
renderPayoutReport();
let html = els['pr-table'].innerHTML;
assert((html.match(/<tr>/g) || []).length === 3, 'want 3 rows: ' + html);
assert((html.match(/>finalizing</g) || []).length === 1, 'want one finalizing cell');
assert((html.match(/>finalized</g) || []).length === 2, 'want two finalized cells');
assert(html.includes('SETTLED, &quot;X&quot;') && !html.includes('SETTLED, "X"'), 'settlement not escaped');
assert(html.includes('1.5000 \u200e\u05D0') && !html.includes('0.0000'), 'alpha cell: ' + html);
assert(html.includes('>$0.5000</td>') && html.includes('>$0.75</td>') && html.includes('title="Interval ' + iso(1700000000000) + '"'), 'price cells: ' + html);
/* only the Price and Value columns (cells 7 and 8, after the Pool column): the Pool cell has its own dashes */
const priceValueDashes = (html.match(/<tr>[\s\S]*?<\/tr>/g) || []).reduce((n, row) =>
  n + (row.match(/<td[^>]*>[\s\S]*?<\/td>/g) || []).slice(7, 9).filter(c => c === '<td class="text-right"><span class="text-gray">—</span></td>').length, 0);
assert(priceValueDashes === 4, 'null price and value cells must be dashes: ' + html);
assert(els['pr-alpha-epochs'].textContent === '1' && els['pr-alpha-epochs-sub'].textContent === 'of 2 finalized', 'alpha epochs card');
assert(els['pr-alpha-total'].textContent === '1.5000 \u200e\u05D0', 'alpha total card: ' + els['pr-alpha-total'].textContent);

/* render: a live row says open, never finalized */
D = {epochs: [{epoch: 13, points: 1, servedBytes: 5, finalized: 0}], served: {pending: null}, points: {total: 1, epochsFinalized: 0}};
renderPayoutReport();
html = els['pr-table'].innerHTML;
assert(html.includes('class="text-yellow">open</td>') && !html.includes('>finalized</td>'), 'open row labelled finalized: ' + html);
assert(els['pr-alpha-epochs-sub'].textContent === 'of 0 finalized', 'open row counted as finalized: ' + els['pr-alpha-epochs-sub'].textContent);

/* refresh: new data redraws the table, and the finalizing row goes once the
   epoch is finalized */
D = JSON.parse(JSON.stringify(full));
D.epochs.unshift({epoch: 12, points: 2, shareBps: 50, alpha: 0.25, settlement: 'SETTLED_Z', servedBytes: p.bytes, startMillis: p.startMillis, endMillis: p.endMillis, finalized: 1});
renderPayoutReport();
html = els['pr-table'].innerHTML;
assert(!html.includes('finalizing') && (html.match(/>finalized</g) || []).length === 3, 'refresh did not redraw: ' + html);
assert(html.includes('SETTLED_Z') && els['pr-alpha-total'].textContent === '1.7500 \u200e\u05D0', 'refreshed alpha total: ' + els['pr-alpha-total'].textContent);

/* a tick that carries the same rows must not rebuild the table */
const pr = els['pr-table'];
let prHtml = pr.innerHTML, prWrites = 0;
Object.defineProperty(pr, 'innerHTML', { get() { return prHtml; }, set(v) { prHtml = v; prWrites++; } });
renderPayoutReport();
assert(prWrites === 0, 'an unchanged payout table was rebuilt');
/* a closed section is painted when it opens, not on every tick */
pr.closest = () => ({ classList: { contains: () => false } });
D = JSON.parse(JSON.stringify(full));
D.epochs.unshift({ epoch: 13, points: 9, shareBps: 1, alpha: 0.1, settlement: 'SETTLED_13', servedBytes: p.bytes, startMillis: p.startMillis, endMillis: p.endMillis, finalized: 1 });
renderPayoutReport();
assert(prWrites === 0, 'a closed section rebuilt the payout table');
pr.closest = () => ({ classList: { contains: () => true } });
renderPayoutReport();
assert(prWrites === 1 && prHtml.includes('SETTLED_13'), 'reopening the section did not repaint the table');

/* no epochs at all: a message, never a zero */
D = {epochs: [], served: {pending: null}, points: {}};
renderPayoutReport();
assert(els['pr-table'].innerHTML.includes('No epochs reported yet.') && els['pr-alpha-total'].textContent === '—' && els['pr-points'].textContent === '—', 'empty state');
assert(els['pr-table'].innerHTML.includes('colspan="12"'), 'empty state colspan must match 12 columns: ' + els['pr-table'].innerHTML);

/* rootwatch join: Root column pills, red miss row, exports, and unlisted empty cells */
const origFields = ['epoch','start','end','points','share_pct','served_bytes','alpha',
  'price_when_reported','price_interval_at','price_fetched_at','value_when_reported','settlement','status'];
assert(PR_FIELDS.slice(0, origFields.length).join() === origFields.join(), 'existing field order changed: ' + PR_FIELDS.join());
assert(PR_FIELDS.slice(origFields.length).join() === 'root_status,root_due_block', 'new fields must be appended at end: ' + PR_FIELDS.join());

D = {
  served: {pending: {epoch: 9, bytes: 1000, startMillis: 1700000000000, endMillis: 1700604800000, asOfMillis: 1700604800000}},
  epochs: [
    {epoch: 8, points: 1204, shareBps: 62, alpha: 12.8, settlement: 'v2', servedBytes: 2000, finalized: 1},
    {epoch: 7, points: 1150, shareBps: 60, alpha: 1.05, settlement: 'v2', servedBytes: 1800, finalized: 1},
    {epoch: 6, points: 900, shareBps: 50, alpha: 1.0, settlement: 'v2', servedBytes: 1500, finalized: 1},
    {epoch: 5, points: 800, shareBps: 45, alpha: 0.9, settlement: 'v2', servedBytes: 1400, finalized: 1},
    {epoch: 4, points: 700, shareBps: 40, alpha: 0.8, settlement: 'v2', servedBytes: 1300, finalized: 1},
    {epoch: 3, points: 600, shareBps: 35, alpha: 0.7, settlement: 'v2', servedBytes: 1200, finalized: 1},
    {epoch: 2, points: 500, shareBps: 30, alpha: 0.6, settlement: 'v2', servedBytes: 1100, finalized: 1}
  ],
  points: {total: 5854, epochsFinalized: 7}
};
rwData = {
  epochs: [
    {epoch: 9, state: 'missed', due_block: 9702028, overdue_hours: 29.6},
    {epoch: 8, state: 'committed', due_block: 9651628, commit_block: 9650447},
    {epoch: 7, state: 'covered', due_block: 9601228},
    {epoch: 6, state: 'window_open', due_block: 9550828, blocks_left: 250},
    {epoch: 5, state: 'window_open', due_block: 9500428, blocks_left: 800},
    {epoch: 4, state: 'unknown', due_block: 9450028},
    {epoch: 3, state: 'committed', due_block: 9399628}
  ]
};
const rwRows = prRows(D);
const rwRec9 = prRecord(rwRows[0]);
const rwRec2 = prRecord(rwRows[rwRows.length - 1]);
assert(rwRec9.root_status === 'missed' && rwRec9.root_due_block === 9702028, 'prRecord missed: ' + JSON.stringify(rwRec9));
assert(rwRec2.root_status === null && rwRec2.root_due_block === null, 'prRecord unlisted must be null: ' + JSON.stringify(rwRec2));

const rwCsv = prCsv(rwRows).split('\r\n');
assert(rwCsv[1].endsWith(',finalizing,missed,9702028'), 'csv missed row: ' + rwCsv[1]);
assert(rwCsv[2].endsWith(',finalized,committed,9651628'), 'csv committed row: ' + rwCsv[2]);
assert(rwCsv[3].endsWith(',finalized,covered,9601228'), 'csv covered row: ' + rwCsv[3]);
assert(rwCsv[6].endsWith(',finalized,unknown,9450028'), 'csv unknown row: ' + rwCsv[6]);
assert(rwCsv[8].endsWith(',finalized,,'), 'csv unlisted row must leave root fields empty: ' + rwCsv[8]);

const rwJson = JSON.parse(prJson(rwRows));
assert(rwJson.epochs[0].root_status === 'missed' && rwJson.epochs[0].root_due_block === 9702028, 'json missed: ' + JSON.stringify(rwJson.epochs[0]));
assert(rwJson.epochs[1].root_status === 'committed' && rwJson.epochs[1].root_due_block === 9651628, 'json committed: ' + JSON.stringify(rwJson.epochs[1]));
assert(rwJson.epochs[7].root_status === null && rwJson.epochs[7].root_due_block === null, 'json unlisted: ' + JSON.stringify(rwJson.epochs[7]));

renderPayoutReport();
html = els['pr-table'].innerHTML;
const trs = html.match(/<tr[^>]*>.*?<\/tr>/g) || [];
assert(trs.length === 8, 'want 8 rows, got ' + trs.length);
/* epoch 9 missed: red row class, Missed pill, due by block & overdue hours */
assert(trs[0].startsWith('<tr class="miss">'), 'missed row must have class="miss": ' + trs[0]);
assert(trs[0].includes('rw-pill rw-st-missed">Missed</span>') && trs[0].includes('due by block 9,702,028, 30 h late'), 'missed cell: ' + trs[0]);
/* epoch 8 committed with commit_block */
assert(trs[1].startsWith('<tr>') && trs[1].includes('rw-pill rw-st-committed">Filed</span>') && trs[1].includes('block 9,650,447'), 'committed cell: ' + trs[1]);
/* epoch 7 covered */
assert(trs[2].startsWith('<tr>') && trs[2].includes('rw-pill rw-st-covered">Paid with a later root</span>'), 'covered cell: ' + trs[2]);
/* epoch 6 window_open < 300 blocks left -> amber */
assert(trs[3].startsWith('<tr>') && trs[3].includes('rw-pill rw-st-window_open"') && !trs[3].includes('rw-open-calm') && trs[3].includes('>Open</span>'), 'amber open cell: ' + trs[3]);
/* epoch 5 window_open >= 300 blocks left -> neutral */
assert(trs[4].startsWith('<tr>') && trs[4].includes('rw-pill rw-st-window_open rw-open-calm') && trs[4].includes('>Open</span>'), 'calm open cell: ' + trs[4]);
/* epoch 4 unknown -> grey, never miss class */
assert(trs[5].startsWith('<tr>') && !trs[5].includes('miss') && trs[5].includes('rw-pill rw-st-unknown">Unknown</span>'), 'unknown cell: ' + trs[5]);
/* epoch 3 committed without commit_block -> Filed with no block subtext */
assert(trs[6].includes('rw-pill rw-st-committed">Filed</span>') && !trs[6].includes('pr-root-sub'), 'committed without commit_block: ' + trs[6]);
/* epoch 2 unlisted -> empty Root cell, no pill */
assert(trs[7].startsWith('<tr>') && trs[7].endsWith('>finalized</td><td></td></tr>'), 'unlisted epoch must have empty Root cell: ' + trs[7]);
assert(!els['pr-gap-note'].textContent && els['pr-gap-note'].hidden === true, 'no gap: the note must be empty and hidden: ' + els['pr-gap-note'].textContent);

/* an epoch the root watch tracks but the coordinator does not list keeps its row, with dashes and a plain explanation */
D = {
  served: {pending: null},
  epochs: [
    {epoch: 10, points: 100, shareBps: 70, alpha: 5, settlement: 'v2', servedBytes: 3000, finalized: 1},
    {epoch: 8, points: 1204, shareBps: 62, alpha: 12.8, settlement: 'v2', servedBytes: 2000, finalized: 1},
    {epoch: 7, points: 1150, shareBps: 60, alpha: 1.05, settlement: 'v2', servedBytes: 1800, finalized: 1}
  ],
  points: {total: 2454, epochsFinalized: 3}
};
rwData = {epochs: [
  {epoch: 10, state: 'committed', due_block: 9752428, commit_block: 9751372},
  {epoch: 9, state: 'covered', due_block: 9701228},
  {epoch: 8, state: 'committed', due_block: 9651628, commit_block: 9650447},
  {epoch: 7, state: 'covered', due_block: 9601228}
]};
D.served.unlisted = [{epoch: 9, bytes: 3620000000000, asOfMillis: 1700500000000, startMillis: 1700000000000, endMillis: 1700604800000}];
const gapRows = prRows(D);
assert(gapRows.map(r => r.epoch).join() === '10,9,8,7', 'gap row missing: ' + gapRows.map(r => r.epoch).join());
assert(gapRows[1].servedBytes === 3620000000000 && gapRows[1].startMillis === 1700000000000, 'gap row keeps the last served figure: ' + JSON.stringify(gapRows[1]));
assert(gapRows[1].gap === true && gapRows[1].points === null && gapRows[1].alpha === null && gapRows[1].status === 'awaiting payout', 'gap row values: ' + JSON.stringify(gapRows[1]));
const gapRec = prRecord(gapRows[1]);
assert(gapRec.alpha === null && gapRec.points === null && gapRec.served_bytes === 3620000000000 && gapRec.root_status === 'covered', 'gap export: ' + JSON.stringify(gapRec));
renderPayoutReport();
const gapTrs = els['pr-table'].innerHTML.match(/<tr[^>]*>.*?<\/tr>/g) || [];
assert(gapTrs.length === 4 && gapTrs[1].includes('<td>9</td>') && gapTrs[1].includes('awaiting payout') && gapTrs[1].includes('Paid with a later root'), 'gap row html: ' + gapTrs[1]);
const gapNote = els['pr-gap-note'].textContent;
assert(els['pr-gap-note'].hidden === false && gapNote.includes('Epoch 9 is not missing') && gapNote.includes('together with the epoch 10 root'), 'gap note: ' + gapNote);
assert(!gapNote.includes('Epoch 8') && !gapNote.includes('Epoch 7'), 'note must name only the unlisted epoch: ' + gapNote);
/* the epochs outside the listed range never get a row */
rwData.epochs.push({epoch: 11, state: 'window_open', due_block: 1, blocks_left: 900}, {epoch: 1, state: 'committed', due_block: 1});
assert(prRows(D).map(r => r.epoch).join() === '10,9,8,7', 'epochs outside the range got a row');

/* the combined pending alpha shows once, in yellow, in the finalizing epoch's Alpha cell */
D = {
  served: {pending: {epoch: 10, bytes: 3620000000000, startMillis: 1700000000000, endMillis: 1700604800000, asOfMillis: 1700604800000}},
  epochs: [
    {epoch: 8, points: 1204, shareBps: 62, alpha: 12.8, settlement: 'v2', servedBytes: 2000, finalized: 1},
    {epoch: 7, points: 1150, shareBps: 60, alpha: 1.05, settlement: 'v2', servedBytes: 1800, finalized: 1}
  ],
  points: {total: 2354, epochsFinalized: 2}
};
rwData = null;
const pendCell = () => (els['pr-table'].innerHTML.match(/<tr[^>]*>.*?<\/tr>/g) || [])[0];
renderPayoutReport();
assert(!pendCell().includes('pending</span>'), 'no pending amount before the relay answered: ' + pendCell());
globalThis.pendingAmountNow = () => (globalThis.pendingPayout > 0 && Date.now() - globalThis.pendingPayoutAt <= 1800000) ? globalThis.pendingPayout : null;
globalThis.pendingPayout = 549.4934; globalThis.pendingPayoutAt = Date.now();
renderPayoutReport();
assert(pendCell().includes('<td>10</td>') && pendCell().includes('class="text-yellow"') && pendCell().includes('+549.4934 א pending') && pendCell().includes('does not split it by epoch'), 'pending cell: ' + pendCell());
assert((els['pr-table'].innerHTML.match(/pending<\/span>/g) || []).length === 1, 'pending amount must appear once');
assert(!prCsv(prRows(D)).includes('549'), 'exports must not carry the combined pending amount');
globalThis.hideBal = true; renderPayoutReport();
assert(pendCell().includes('••••') && !pendCell().includes('549'), 'hide balances masks it: ' + pendCell());
globalThis.hideBal = false; globalThis.pendingPayoutAt = Date.now() - 1800001; renderPayoutReport();
assert(!pendCell().includes('pending</span>'), 'stale pending amount must be hidden: ' + pendCell());

/* the Pool column: pool-wide funds per epoch from D.poolNotices, a dash when unknown */
globalThis.hideBal = false; globalThis.pendingPayout = 0; globalThis.pendingPayoutAt = 0;
D = {
  served: {pending: null},
  epochs: [
    {epoch: 10, points: 50, shareBps: 10, alpha: 4, settlement: 'v2', servedBytes: 100, finalized: 1},
    {epoch: 9, points: 60, shareBps: 11, alpha: 5, settlement: 'v2', servedBytes: 200, finalized: 1},
    {epoch: 8, points: 1204, shareBps: 62, alpha: 12.8, settlement: 'v2', servedBytes: 2000, finalized: 1},
    {epoch: 7, points: 1150, shareBps: 60, alpha: 1.05, settlement: 'v2', servedBytes: 1800, finalized: 1},
    {epoch: 6, points: 900, shareBps: 50, alpha: 1.0, settlement: 'v2', servedBytes: 1500, finalized: 1}
  ],
  points: {total: 4000, epochsFinalized: 5},
  poolNotices: {epochs: [
    {epoch: 10, capture_alpha: null, assignment_state: 'scheduled', assigned_alpha: '4442.89', components: [
      {kind: 'make-up for epoch 10', alpha: '3000'}, {kind: 'share', alpha: '725.60'}, {kind: 'epoch 8 share', alpha: '717.29'}], note: 'Scheduled by the operator.'},
    {epoch: 9, capture_alpha: null, assignment_state: 'none', assigned_alpha: '0', components: [], locked_deposit_alpha: '3000', note: 'Epoch 9 note.'},
    {epoch: 8, capture_alpha: '750.65', assignment_state: 'confirmed', assigned_alpha: '15406.57', components: [
      {kind: 'make-up for epoch 7', alpha: '3000'}, {kind: 'epoch 3 funding', alpha: '4132.72'}], note: 'Epoch 8 note.'},
    {epoch: 7, capture_alpha: '175.65', assignment_state: 'none', assigned_alpha: '0', components: [], note: ''}
  ]}
};
renderPayoutReport();
const poolRow = n => (els['pr-table'].innerHTML.match(/<tr[^>]*>[\s\S]*?<\/tr>/g) || []).find(t => t.includes('<td>' + n + '</td>')) || '';
/* the Pool cell is the seventh cell, right after Alpha */
const poolCellOf = n => (poolRow(n).match(/<td[^>]*>[\s\S]*?<\/td>/g) || [])[6] || '';
assert((poolRow(8).match(/<td[^>]*>[\s\S]*?<\/td>/g) || []).length === 12, 'rows must have 12 cells: ' + poolRow(8));
assert(poolCellOf(8).includes('16,157.22') && poolCellOf(8).includes('<div class="text-yellow">includes 15,406.57</div>'), 'epoch 8 pool cell: ' + poolCellOf(8));
assert(poolCellOf(8).includes('text-right') && poolCellOf(8).includes('Captured at close: 750.65'), 'epoch 8 pool cell tooltip: ' + poolCellOf(8));
assert(poolCellOf(7).includes('175.65') && !poolCellOf(7).includes('text-yellow'), 'epoch 7 pool cell: ' + poolCellOf(7));
assert(poolCellOf(9).includes('<span class="text-gray">—</span>') && !poolCellOf(9).includes('text-yellow') && poolCellOf(9).includes('locked as conviction'), 'epoch 9 pool cell: ' + poolCellOf(9));
assert(poolCellOf(10).includes('<span class="text-gray">—</span>') && poolCellOf(10).includes('<div class="text-yellow">Scheduled +4,442.89</div>'), 'epoch 10 pool cell: ' + poolCellOf(10));
assert(poolCellOf(10).includes('Scheduled, not confirmed: Added: make-up for epoch 10: 3,000.00'), 'scheduled tooltip prefix: ' + poolCellOf(10));
assert(poolCellOf(6).includes('<span class="text-gray">—</span>') && !poolCellOf(6).includes('title='), 'epoch without an entry must be a bare dash: ' + poolCellOf(6));
/* Hide balances does not mask the pool figures */
const poolBefore = [8, 7, 9, 10].map(poolCellOf).join('|');
globalThis.hideBal = true; renderPayoutReport();
assert([8, 7, 9, 10].map(poolCellOf).join('|') === poolBefore, 'hide balances must not change the pool cells');
globalThis.hideBal = false; renderPayoutReport();
/* exports carry no pool figures */
const poolCsv = prCsv(prRows(D)), poolJson = prJson(prRows(D));
for (const v of ['16157', '15406', '4442', '175.65', 'locked as conviction', 'Captured at close']) {
  assert(!poolCsv.includes(v) && !poolJson.includes(v), 'exports must not carry pool figure ' + v);
}
/* the chain figure wins as the total; the notice keeps its breakdown */
const chainFund = (ep, extra) => ({epochs: ep, source: 'chain', block: 9650999, readAt: Date.now(), ...(extra || {})});
const chainRows = [
  {epoch: 8, cumulative: '17582870000000', added: '16157220000000', addedAlpha: '16157.2200'},
  {epoch: 7, cumulative: '1425650000000', added: '175650000000', addedAlpha: '175.6500'},
  {epoch: 10, cumulative: '1', added: '100000000000', addedAlpha: '100.0000'},
  {epoch: 9, cumulative: '2', added: null, addedAlpha: null},
  {epoch: 6, cumulative: '3', added: '1500000000', addedAlpha: '1.5000'}
];
rwData = {epochs: [], poolFunding: chainFund(chainRows)};
renderPayoutReport();
assert(poolCellOf(8).includes('16,157.22') && poolCellOf(8).includes('<div class="text-yellow">includes 15,406.57</div>'), 'chain total with the notice breakdown: ' + poolCellOf(8));
assert(poolCellOf(8).includes('From the settlement vault, read at block 9650999') && !poolCellOf(8).includes('differs'), 'chain tooltip source line: ' + poolCellOf(8));
assert(poolCellOf(8).includes('Captured at close: 750.65'), 'notice tooltip keeps the capture line: ' + poolCellOf(8));
assert(!poolCellOf(8).includes('chain read') , 'a fresh chain read has no age label: ' + poolCellOf(8));
assert(poolCellOf(7).includes('175.65') && !poolCellOf(7).includes('text-yellow'), 'chain figure for epoch 7: ' + poolCellOf(7));
assert(poolCellOf(10).includes('100.00') && poolCellOf(10).includes('<div class="text-yellow">Scheduled +4,442.89</div>'), 'chain total keeps the scheduled line: ' + poolCellOf(10));
assert(poolCellOf(10).includes('Scheduled, not confirmed: Added: make-up for epoch 10: 3,000.00'), 'scheduled tooltip stays: ' + poolCellOf(10));
assert(poolCellOf(9).includes('<span class="text-gray">—</span>') && poolCellOf(9).includes('locked as conviction') && poolCellOf(9).includes('From the operator&#39;s notices'), 'null added falls back to the notice: ' + poolCellOf(9));
assert(poolCellOf(6).includes('1.50') && poolCellOf(6).includes('From the settlement vault') && !poolCellOf(6).includes('Captured at close'), 'chain-only epoch: ' + poolCellOf(6));
assert(poolCellOf(8).includes('text-right') && poolCellOf(8).includes('<div>'), 'chain cell keeps the cell layout: ' + poolCellOf(8));
/* a chain figure that differs from the notice total keeps the chain figure and says so */
rwData = {epochs: [], poolFunding: chainFund([{epoch: 8, cumulative: '1', added: '16200000000000', addedAlpha: '16200.0000'}])};
renderPayoutReport();
assert(poolCellOf(8).includes('16,200.00') && !poolCellOf(8).includes('16,157.22'), 'mismatch shows the chain total: ' + poolCellOf(8));
assert(poolCellOf(8).includes('The chain read differs from the notice by 42.78'), 'mismatch tooltip line: ' + poolCellOf(8));
/* within 0.02 alpha there is no mismatch line */
rwData = {epochs: [], poolFunding: chainFund([{epoch: 8, cumulative: '1', added: '16157210000000', addedAlpha: '16157.2100'}])};
renderPayoutReport();
assert(!poolCellOf(8).includes('differs'), 'a difference within 0.02 is not shown: ' + poolCellOf(8));
/* a chain read older than 10 minutes is labelled and still shown */
rwData = {epochs: [], poolFunding: chainFund([{epoch: 8, cumulative: '1', added: '16157220000000', addedAlpha: '16157.2200'}], {readAt: Date.now() - 14 * 60000})};
renderPayoutReport();
assert(poolCellOf(8).includes('16,157.22') && poolCellOf(8).includes('chain read 14 min ago'), 'stale chain read labelled: ' + poolCellOf(8));
rwData = {epochs: [], poolFunding: chainFund([{epoch: 8, cumulative: '1', added: '16157220000000', addedAlpha: '16157.2200'}], {stale: true})};
renderPayoutReport();
assert(poolCellOf(8).includes('chain read 0 min ago') && poolCellOf(8).includes('chain read 0 min ago</'), 'server-stale block is labelled: ' + poolCellOf(8));
/* no chain block: the notice-only cells are unchanged */
rwData = null;
renderPayoutReport();
assert(poolCellOf(8).includes('16,157.22') && !poolCellOf(8).includes('settlement vault') && poolCellOf(8).includes('From the operator&#39;s notices'), 'no chain block keeps the notice: ' + poolCellOf(8));
/* Hide balances does not change the chain cells */
rwData = {epochs: [], poolFunding: chainFund(chainRows)};
renderPayoutReport();
const chainBefore = [8, 7, 9, 10, 6].map(poolCellOf).join('|');
globalThis.hideBal = true; renderPayoutReport();
assert([8, 7, 9, 10, 6].map(poolCellOf).join('|') === chainBefore, 'hide balances must not change the chain cells');
globalThis.hideBal = false; renderPayoutReport();
/* exports carry no chain figures either */
const chainCsv = prCsv(prRows(D)), chainJson = prJson(prRows(D));
for (const v of ['16157', '16,157', '15406', '175.65', '4442', '1.50', 'settlement vault', 'chain read']) {
  assert(!chainCsv.includes(v) && !chainJson.includes(v), 'exports must not carry chain figure ' + v);
}
rwData = null;
`)
}

func TestIndexHTML_PayoutReportFitsWithoutScroll(t *testing.T) {
	b, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(b)
	for _, want := range []string{
		`<table class="pr-fit">`,
		`.pr-fit th{white-space:normal;`,
		`#pr-table td:nth-child(2),#pr-table td:last-child{white-space:normal}`,
		`.pr-fit .rw-pill{white-space:normal;`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("index.html lacks %q", want)
		}
	}
}
