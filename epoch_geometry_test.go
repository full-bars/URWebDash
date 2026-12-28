package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Epoch 12's geometry as the coordinator reports it: FinalizeBlock equals
// CommitDeadlineBlock because both are closeBlock plus the same offset. Equal
// is valid; a finalize before the commit deadline is not.
func TestFetchSNEpochAcceptsFinalizeAtCommit(t *testing.T) {
	body := `{"epoch":12,"start_block":9801628,"commit_deadline_block":9866428,"finalize_block":9866428,"t_epoch_blocks":63600,"chain_id":964,"netuid":25}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(body))
	}))
	defer srv.Close()
	old := coordBaseURL
	coordBaseURL = srv.URL
	defer func() { coordBaseURL = old }()

	e, err := fetchSNEpoch("tok")
	if err != nil {
		t.Fatalf("equal finalize and commit rejected: %v", err)
	}
	if e.Epoch != 12 || e.Finalize != e.CommitBlock {
		t.Fatalf("geometry = %+v, want equal finalize and commit", e)
	}
}

func TestFetchSNEpochRejectsFinalizeBeforeCommit(t *testing.T) {
	body := `{"epoch":12,"start_block":9801628,"commit_deadline_block":9866428,"finalize_block":9860000,"t_epoch_blocks":63600,"chain_id":964,"netuid":25}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(body))
	}))
	defer srv.Close()
	old := coordBaseURL
	coordBaseURL = srv.URL
	defer func() { coordBaseURL = old }()

	if _, err := fetchSNEpoch("tok"); err == nil {
		t.Fatal("finalize before commit was accepted")
	}
}

func epochPollServer(t *testing.T, geom string, now time.Time) {
	t.Helper()
	asOf := now.UnixMilli()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/account/epochs":
			json.NewEncoder(w).Encode(map[string]interface{}{
				"epochs": []map[string]interface{}{{
					"epoch": 12, "start_millis": now.Add(-7 * 24 * time.Hour).UnixMilli(),
					"end_millis": now.Add(-time.Hour).UnixMilli(), "points": 5, "share_bps": 100,
				}},
				"current_block": map[string]interface{}{
					"block_number": 9810000, "start_millis": asOf - 60000,
					"end_millis": asOf, "served_byte_count": 1234, "as_of_millis": asOf, "epoch": 12,
				},
			})
		case "/sn/epoch":
			w.Write([]byte(geom))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	old := coordBaseURL
	coordBaseURL = srv.URL
	t.Cleanup(func() { coordBaseURL = old })
}

func TestEpochPollStoresEqualFinalizeGeometry(t *testing.T) {
	db := testDB(t)
	now := time.Now()
	epochPollServer(t, `{"epoch":12,"start_block":9801628,"commit_deadline_block":9866428,"finalize_block":9866428,"t_epoch_blocks":63600}`, now)

	if err := pollEpochs(db, "tok", 4); err != nil {
		t.Fatalf("poll with equal finalize and commit failed: %v", err)
	}
	got, _, err := readSNEpoch(db)
	if err != nil {
		t.Fatalf("read geometry: %v", err)
	}
	if got.Epoch != 12 || got.CommitBlock != 9866428 || got.Finalize != 9866428 {
		t.Fatalf("geometry = %+v", got)
	}
	rows, err := readEpochs(db, 10)
	if err != nil || len(rows) != 1 || rows[0].Epoch != 12 {
		t.Fatalf("epochs = %+v, err = %v", rows, err)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM block_samples`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("block samples = %d, want 1", n)
	}
}

// A geometry value the dashboard cannot trust must not throw away the history
// and served-block sample from the same poll. It is still reported so the poll
// status names the geometry fault, and the last good geometry stays.
func TestEpochPollStoresHistoryWhenGeometryRejected(t *testing.T) {
	db := testDB(t)
	now := time.Now()
	prev := snEpoch{Epoch: 11, StartBlock: 9700000, CommitBlock: 9750000, Finalize: 9751200, TEpochBlock: 58800}
	if err := storeSNEpoch(db, prev, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	epochPollServer(t, `{"epoch":12,"start_block":9801628,"commit_deadline_block":9866428,"finalize_block":9860000,"t_epoch_blocks":63600}`, now)

	err := pollEpochs(db, "tok", 4)
	if err == nil || !strings.Contains(err.Error(), "geometry") {
		t.Fatalf("poll error = %v, want the geometry rejection", err)
	}
	rows, rerr := readEpochs(db, 10)
	if rerr != nil || len(rows) != 1 || rows[0].Epoch != 12 {
		t.Fatalf("history was dropped with the bad geometry: rows = %+v, err = %v", rows, rerr)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM block_samples`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("block samples = %d, want 1", n)
	}
	got, _, err := readSNEpoch(db)
	if err != nil {
		t.Fatalf("read geometry: %v", err)
	}
	if got.Epoch != 11 || got.Finalize != 9751200 {
		t.Fatalf("last good geometry was overwritten: %+v", got)
	}
}

func TestEqualFinalizeGeometryStages(t *testing.T) {
	db := testDB(t)
	now := time.Now()
	sn := snEpoch{Epoch: 12, StartBlock: 9801628, CommitBlock: 9866428, Finalize: 9866428, TEpochBlock: 63600, ChainID: 964, Netuid: 25}
	if err := storeSNEpoch(db, sn, now); err != nil {
		t.Fatal(err)
	}
	priceCache.mu.Lock()
	oldDoc, oldAt := priceCache.doc, priceCache.at
	priceCache.mu.Unlock()
	t.Cleanup(func() {
		priceCache.mu.Lock()
		priceCache.doc, priceCache.at = oldDoc, oldAt
		priceCache.mu.Unlock()
	})
	setBlock := func(b int64) {
		priceCache.mu.Lock()
		priceCache.doc = priceDoc{AlphaUSD: 1, Block: b}
		priceCache.at = time.Now()
		priceCache.mu.Unlock()
	}

	/* inside the earning window, before the commit deadline: root posting */
	setBlock(sn.CommitBlock - 1)
	d, _, _ := buildDashData(db, "")
	if d.Epoch.Phase != "root posting" {
		t.Fatalf("phase before the commit deadline = %q, want root posting", d.Epoch.Phase)
	}
	if d.Epoch.CommitIn == "" || d.Epoch.CommitIn != d.Epoch.FinalizeIn {
		t.Fatalf("countdowns = %q / %q, want the same finite countdown", d.Epoch.CommitIn, d.Epoch.FinalizeIn)
	}

	/* at the shared deadline the epoch is finalized, not stuck committing */
	setBlock(sn.CommitBlock)
	d, _, _ = buildDashData(db, "")
	if d.Epoch.Phase != "finalized" {
		t.Fatalf("phase at the shared deadline = %q, want finalized", d.Epoch.Phase)
	}
	if d.Epoch.FinalizeIn != "0m" || d.Epoch.CommitIn != "0m" {
		t.Fatalf("countdowns at the deadline = %q / %q, want 0m", d.Epoch.CommitIn, d.Epoch.FinalizeIn)
	}
}

// A poll whose geometry fetch fails stores the new history without the older
// geometry. The open-epoch card must not present the stale geometry as the
// open epoch or derive its phase, head or close time from it.
func TestStaleGeometryShowsUnknownPosition(t *testing.T) {
	db := testDB(t)
	now := time.Now()
	sn := snEpoch{Epoch: 11, StartBlock: 1000, CommitBlock: 6000, Finalize: 7000, TEpochBlock: 58800, ChainID: 964, Netuid: 25}
	if err := storeSNEpoch(db, sn, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := storeEpochs(db, []epochRow{
		{Epoch: 12, Points: 5, ShareBps: 100, StartMillis: now.Add(-time.Hour).UnixMilli(), EndMillis: now.Add(6 * 24 * time.Hour).UnixMilli()},
		{Epoch: 11, Points: 10, ShareBps: 100, StartMillis: now.Add(-7 * 24 * time.Hour).UnixMilli(), EndMillis: now.Add(-time.Hour).UnixMilli()},
	}, now); err != nil {
		t.Fatal(err)
	}
	priceCache.mu.Lock()
	oldDoc, oldAt := priceCache.doc, priceCache.at
	priceCache.doc = priceDoc{AlphaUSD: 1, Block: 6500}
	priceCache.at = time.Now()
	priceCache.mu.Unlock()
	t.Cleanup(func() {
		priceCache.mu.Lock()
		priceCache.doc, priceCache.at = oldDoc, oldAt
		priceCache.mu.Unlock()
	})

	d, _, _ := buildDashData(db, "")
	if d.Epoch.N != 12 {
		t.Fatalf("open epoch = %d, want the newest stored epoch 12", d.Epoch.N)
	}
	if d.Epoch.HeadKnown {
		t.Fatalf("head known from stale geometry: %+v", d.Epoch)
	}
	if d.Epoch.Phase != "unknown" {
		t.Fatalf("phase = %q, want unknown", d.Epoch.Phase)
	}
	if d.Epoch.CloseAt != "" {
		t.Fatalf("close time derived from stale geometry: %q", d.Epoch.CloseAt)
	}
	if d.Alpha.ThisEpoch == "finalized" || d.Alpha.ThisEpoch == "pending finalize" {
		t.Fatalf("alpha state derived from stale geometry: %q", d.Alpha.ThisEpoch)
	}
	if d.Epoch.Note == "" {
		t.Fatal("stale geometry has no note")
	}
}

// Every theme draws the equal-finalize geometry without a broken value: the
// zero-length finalize segment must not make a negative arc or a duplicate
// tick stacked on the commit mark.
func TestIndexHTML_EqualFinalizeGeometryThemesRender(t *testing.T) {
	db := testDB(t)
	now := time.Now()
	sn := snEpoch{Epoch: 12, StartBlock: 9801628, CommitBlock: 9866428, Finalize: 9866428, TEpochBlock: 63600, ChainID: 964, Netuid: 25}
	if err := storeSNEpoch(db, sn, now); err != nil {
		t.Fatal(err)
	}
	closed := epochRow{Epoch: 11, Points: 10, ShareBps: 100, Settlement: "v2",
		StartMillis: now.Add(-14 * 24 * time.Hour).UnixMilli(), EndMillis: now.Add(-7 * 24 * time.Hour).UnixMilli()}
	alpha := int64(1_000_000_000)
	closed.AlphaRao = &alpha
	if err := storeEpochs(db, []epochRow{closed}, now); err != nil {
		t.Fatal(err)
	}
	priceCache.mu.Lock()
	oldDoc, oldAt := priceCache.doc, priceCache.at
	priceCache.doc = priceDoc{AlphaUSD: 1, Block: sn.CommitBlock - 1000}
	priceCache.at = time.Now()
	priceCache.mu.Unlock()
	t.Cleanup(func() {
		priceCache.mu.Lock()
		priceCache.doc, priceCache.at = oldDoc, oldAt
		priceCache.mu.Unlock()
	})
	d, _, _ := buildDashData(db, "")
	payload, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}

	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	page := readPage(t)
	themes := sliceBetween(t, page, "/* ---- theme set ---- */", "/* ---- format set ---- */")
	helper := sliceBetween(t, page, "function EPR(e){", "function svSparkline(")
	escFn := sliceBetween(t, page, "const esc=s=>", "\n")
	runNode(t, node, `var window = {};
function clockFormat(d, l, o){ return d.toLocaleString(l || 'en-US', o); }
function walletExtra(){ return ''; }
function money(v){ return '$' + Number(v).toFixed(2); }
`+escFn+`
let D = `+string(payload)+`;
`+helper+themes+`
const full = JSON.parse(JSON.stringify(D));
for (const id of Object.keys(window.URTHEMES)) {
  D = JSON.parse(JSON.stringify(full));
  const out = window.URTHEMES[id].render(D);
  if (/NaN|undefined/.test(out)) throw Error(id + ': rendered NaN or undefined');
  if (/14,?400 blocks/.test(out)) throw Error(id + ': hardcoded 14400-block finalize phase with equal geometry');
  if (id === 'legacy' || id === 'console') {
    if (!/same block as commit/.test(out)) throw Error(id + ': equal finalize not named in the phase copy');
  }
  if (id === 'urnetwork' && !/finalizes with commit/.test(out)) throw Error(id + ': equal finalize not named in the footer');
  if (id === 'orbit') {
    for (const m of out.matchAll(/stroke-dasharray="([^"]+)"/g)) {
      for (const n of m[1].trim().split(/\s+/)) {
        if (Number(n) < 0) throw Error(id + ': negative dasharray ' + m[1]);
      }
    }
  }
  if (id === 'timeline') {
    const ticks = (out.match(/class="tk[^"]*" style="left:100/g) || []).length;
    if (ticks > 1) throw Error(id + ': ' + ticks + ' ticks stacked at the finalize boundary');
    const labels = (out.match(/>finalize</g) || []).length;
    if (labels > 1) throw Error(id + ': duplicate finalize tick');
  }
}
console.log('ok');
`)
}
