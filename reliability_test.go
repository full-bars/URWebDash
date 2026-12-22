package main

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var relNow = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

func relDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "rel.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := ensureReliabilitySchema(db); err != nil {
		t.Fatalf("schema: %v", err)
	}
	if err := ensureReliabilitySchema(db); err != nil {
		t.Fatalf("schema again: %v", err)
	}
	return db
}

// relWin builds a window of n buckets that ends at end, one value per bucket.
func relWin(n int, end time.Time, weight func(i int) float64) *reliabilityWindow {
	start := end.Add(-time.Duration(n) * 900 * time.Second)
	w := &reliabilityWindow{
		MinTimeUnixMilli:      start.UnixMilli(),
		MinBucketNumber:       start.Unix() / 900,
		BucketDurationSeconds: 900,
	}
	for i := 0; i < n; i++ {
		w.ReliabilityWeights = append(w.ReliabilityWeights, weight(i))
		w.ClientCounts = append(w.ClientCounts, 10+i%3)
		w.TotalClientCounts = append(w.TotalClientCounts, 20+i%3)
	}
	return w
}

func relRaw(t *testing.T, w *reliabilityWindow) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{"reliability_window": w})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func relCount(t *testing.T, db *sql.DB, user string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM reliability_buckets WHERE user_key=?`, user).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestParseReliability(t *testing.T) {
	good := relWin(3, relNow, func(i int) float64 { return 0.5 })
	if _, err := parseReliability(relRaw(t, good)); err != nil {
		t.Fatalf("good window rejected: %v", err)
	}
	cases := map[string]string{
		"error body":    `{"error":{"message":"nope"}}`,
		"no window":     `{}`,
		"empty weights": `{"reliability_window":{"bucket_duration_seconds":900,"reliability_weights":[],"client_counts":[],"total_client_counts":[]}}`,
		"short counts":  `{"reliability_window":{"bucket_duration_seconds":900,"reliability_weights":[1,2],"client_counts":[1],"total_client_counts":[1,2]}}`,
		"zero duration": `{"reliability_window":{"bucket_duration_seconds":0,"reliability_weights":[1],"client_counts":[1],"total_client_counts":[1]}}`,
		"short excused": `{"reliability_window":{"bucket_duration_seconds":900,"reliability_weights":[1,2],"client_counts":[1,1],"total_client_counts":[1,1],"excused":[true]}}`,
		"not json":      `<html>`,
	}
	for name, body := range cases {
		if _, err := parseReliability([]byte(body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := parseReliability([]byte(`{"error":{"message":"nope"}}`)); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("the API message should reach the error, got %v", err)
	}
}

func TestStoreReliabilityUpsertLaterWins(t *testing.T) {
	db := relDB(t)
	a := relWin(4, relNow, func(i int) float64 { return 0.1 })
	if _, err := storeReliability(db, "u", a, relRaw(t, a), relNow); err != nil {
		t.Fatal(err)
	}
	b := relWin(4, relNow, func(i int) float64 { return 0.9 })
	if _, err := storeReliability(db, "u", b, relRaw(t, b), relNow.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n := relCount(t, db, "u"); n != 4 {
		t.Fatalf("same buckets must not duplicate: %d rows", n)
	}
	var w float64
	db.QueryRow(`SELECT MIN(weight) FROM reliability_buckets WHERE user_key='u'`).Scan(&w)
	if w != 0.9 {
		t.Fatalf("the later fetch must win, got %v", w)
	}
	/* a window that moved on by two buckets adds only the new ones */
	c := relWin(4, relNow.Add(2*900*time.Second), func(i int) float64 { return 0.5 })
	storeReliability(db, "u", c, relRaw(t, c), relNow.Add(2*time.Minute))
	if n := relCount(t, db, "u"); n != 6 {
		t.Fatalf("a shifted window should add two rows, got %d", n)
	}
}

func TestStoreReliabilitySkipsExcused(t *testing.T) {
	db := relDB(t)
	w := relWin(5, relNow, func(i int) float64 { return 0.7 })
	w.Excused = []bool{false, true, true, false, false}
	n, err := storeReliability(db, "u", w, relRaw(t, w), relNow)
	if err != nil || n != 3 {
		t.Fatalf("want 3 saved, got %d err %v", n, err)
	}
	var skipped int
	db.QueryRow(`SELECT COUNT(*) FROM reliability_buckets WHERE time_ms IN (?,?)`,
		w.MinTimeUnixMilli+900000, w.MinTimeUnixMilli+1800000).Scan(&skipped)
	if skipped != 0 {
		t.Fatalf("excused buckets were saved as real values")
	}
}

func TestExcusedRemovesPreviouslySavedBucket(t *testing.T) {
	db := relDB(t)
	w := relWin(3, relNow, func(int) float64 { return 0.7 })
	if _, err := storeReliability(db, "u", w, relRaw(t, w), relNow); err != nil {
		t.Fatal(err)
	}
	if _, err := storeReliability(db, "other", w, relRaw(t, w), relNow); err != nil {
		t.Fatal(err)
	}
	w.Excused = []bool{false, true, false}
	if _, err := storeReliability(db, "u", w, relRaw(t, w), relNow); err != nil {
		t.Fatal(err)
	}
	if relCount(t, db, "u") != 2 || relCount(t, db, "other") != 3 {
		t.Fatal("excused bucket or other user incorrect")
	}
}

func TestStoreReliabilityRetentionAndUsers(t *testing.T) {
	db := relDB(t)
	old := relWin(3, relNow.Add(-100*24*time.Hour), func(i int) float64 { return 0.3 })
	storeReliability(db, "u", old, relRaw(t, old), relNow.Add(-100*24*time.Hour))
	if relCount(t, db, "u") != 3 {
		t.Fatal("setup: old rows missing")
	}
	fresh := relWin(2, relNow, func(i int) float64 { return 0.6 })
	storeReliability(db, "u", fresh, relRaw(t, fresh), relNow)
	storeReliability(db, "other", fresh, relRaw(t, fresh), relNow)
	if n := relCount(t, db, "u"); n != 2 {
		t.Fatalf("rows older than 90 days must go, %d left", n)
	}
	if n := relCount(t, db, "other"); n != 2 {
		t.Fatalf("users are keyed apart, other has %d", n)
	}
	edge := relWin(1, relNow.Add(-89*24*time.Hour), func(i int) float64 { return 0.2 })
	storeReliability(db, "u", edge, relRaw(t, edge), relNow)
	if n := relCount(t, db, "u"); n != 3 {
		t.Fatalf("a row 89 days old must stay, %d rows", n)
	}
}

func TestPollReliabilityFailureKeepsData(t *testing.T) {
	db := relDB(t)
	token := "a.b.c"
	good := relWin(4, relNow, func(i int) float64 { return 0.8 })
	if err := pollReliability(db, token, func(string) (*reliabilityWindow, []byte, error) {
		return good, relRaw(t, good), nil
	}, relNow); err != nil {
		t.Fatal(err)
	}
	later := relNow.Add(30 * time.Minute)
	for _, fail := range []error{errors.New("API 502"), errors.New("empty reliability window")} {
		err := pollReliability(db, token, func(string) (*reliabilityWindow, []byte, error) { return nil, nil, fail }, later)
		if err == nil {
			t.Fatal("the failure must be returned")
		}
	}
	if n := relCount(t, db, "default"); n != 4 {
		t.Fatalf("a failed fetch must keep saved rows, %d left", n)
	}
	p, err := buildReliabilityPayload(db, "default", 15, later)
	if err != nil {
		t.Fatal(err)
	}
	if p.Window == nil || !p.Available {
		t.Fatal("the saved window must still be served after a failure")
	}
	if p.LastError == "" || p.AttemptMs != later.UnixMilli() || p.FetchedMs != relNow.UnixMilli() {
		t.Fatalf("failure not recorded: %+v", p)
	}
	if p.Stale {
		t.Fatal("a window saved 30 minutes ago is not stale yet")
	}
	if p, _ = buildReliabilityPayload(db, token2key(token), 15, relNow.Add(2*time.Hour)); !p.Stale {
		t.Fatal("after two hours with no good fetch the page must call the data old")
	}
}

func token2key(token string) string { return reliabilityUserKey(token) }

func TestReliabilityStaleFlag(t *testing.T) {
	db := relDB(t)
	p, _ := buildReliabilityPayload(db, "u", 30, relNow)
	if p.Available || !p.Stale || p.History == nil || len(p.History.Groups) == 0 {
		t.Fatalf("empty store: %+v", p)
	}
	w := relWin(4, relNow, func(i int) float64 { return 0.8 })
	storeReliability(db, "u", w, relRaw(t, w), relNow)
	if p, _ = buildReliabilityPayload(db, "u", 30, relNow.Add(30*time.Minute)); p.Stale {
		t.Fatal("30 minutes old is fresh")
	}
	if p, _ = buildReliabilityPayload(db, "u", 30, relNow.Add(61*time.Minute)); !p.Stale {
		t.Fatal("61 minutes old is stale")
	}
}

func TestThinReliabilityKeepsSpikesAndGaps(t *testing.T) {
	from := relNow.Add(-24 * time.Hour).UnixMilli()
	to := relNow.UnixMilli()
	step := int64(900000)
	var rows []reliabilityRow
	for i := int64(0); i < 96; i++ {
		/* a hole from bucket 30 to 49, and one short dip at bucket 70 */
		if i >= 30 && i < 50 {
			continue
		}
		w := 1.0
		if i == 70 {
			w = 0.05
		}
		rows = append(rows, reliabilityRow{timeMs: from + i*step, weight: w, clients: 10, total: 12})
	}
	g := thinReliability(rows, from, to, 900, 4)
	if len(g) != 24 {
		t.Fatalf("want 24 groups, got %d", len(g))
	}
	/* group 17 holds bucket 70: the mean hides the dip, the min must show it */
	if g[17].WMin == nil || *g[17].WMin != 0.05 {
		t.Fatalf("the dip must stay visible, got %+v", g[17])
	}
	if *g[17].W <= 0.05 {
		t.Fatal("the mean should be above the dip")
	}
	/* groups 8 to 11 hold buckets 32..47 only: no rows, so they are gaps */
	for i := 8; i <= 11; i++ {
		if g[i].N != 0 || g[i].W != nil || g[i].WMin != nil || g[i].C != nil {
			t.Fatalf("group %d must be a gap, not zero: %+v", i, g[i])
		}
	}
	raw, _ := json.Marshal(g[9])
	if !strings.Contains(string(raw), `"w":null`) {
		t.Fatalf("a gap must serialise as null: %s", raw)
	}
	if g[0].N != 4 || g[7].N != 2 {
		t.Fatalf("counts per group wrong: %d %d", g[0].N, g[7].N)
	}
}

func TestReliabilityGroupSize(t *testing.T) {
	want := map[int]int{15: 4, 30: 8, 60: 16, 90: 24}
	for days, g := range want {
		got := reliabilityGroupSize(days, 900)
		if got != g {
			t.Errorf("%d days: group %d, want %d", days, got, g)
		}
		if days*86400/900/got > reliabilityMaxGroups {
			t.Errorf("%d days draw too many points", days)
		}
	}
}

func TestReliabilityRangeBounds(t *testing.T) {
	db := relDB(t)
	w := relWin(96*40, relNow, func(i int) float64 { return 0.5 })
	storeReliability(db, "u", w, relRaw(t, w), relNow)
	p15, _ := buildReliabilityPayload(db, "u", 15, relNow)
	p30, _ := buildReliabilityPayload(db, "u", 30, relNow)
	if p15.History.Saved != 96*15 || p30.History.Saved != 96*30 {
		t.Fatalf("range filter wrong: %d %d", p15.History.Saved, p30.History.Saved)
	}
	if len(p30.History.Groups) > reliabilityMaxGroups {
		t.Fatalf("too many groups: %d", len(p30.History.Groups))
	}
}

func TestHandleReliability(t *testing.T) {
	db := relDB(t)
	w := relWin(8, relNow, func(i int) float64 { return 0.5 })
	storeReliability(db, "default", w, relRaw(t, w), relNow)
	h := handleReliability(db, "a.b.c", func() time.Time { return relNow })
	get := func(url, method string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(method, url, nil))
		return rec
	}
	rec := get("/api/reliability?days=60", "GET")
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	var p reliabilityPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || p.History.Days != 60 || p.Window == nil {
		t.Fatalf("payload: %v %+v", err, p)
	}
	if rec.Header().Get("Content-Type") != "application/json" {
		t.Error("content type")
	}
	if get("/api/reliability", "GET").Code != 200 {
		t.Error("default range must work")
	}
	for _, bad := range []string{"days=7", "days=abc", "days=0", "days=999"} {
		if c := get("/api/reliability?"+bad, "GET").Code; c != http.StatusBadRequest {
			t.Errorf("%s: status %d", bad, c)
		}
	}
	if get("/api/reliability", "POST").Code != 405 {
		t.Error("POST must be refused")
	}
}

func TestReliabilityUserKey(t *testing.T) {
	tok := func(claims string) string {
		return "h." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".s"
	}
	cases := map[string]string{
		tok(`{"user_id":"U1","network_name":"n"}`): "U1",
		tok(`{"network_name":"n"}`):                "n",
		tok(`{}`):                                  "default",
		"garbage":                                  "default",
	}
	for in, want := range cases {
		if got := reliabilityUserKey(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

// The poller process saves the data, so a poller-only install keeps history.
func TestReliabilityIsWiredIntoPollerAndServe(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	run := s[strings.Index(s, "func runPolling()"):strings.Index(s, "func importJSON(")]
	if !strings.Contains(run, "func() { runReliabilityPoller(db, token) }") {
		t.Error("runPolling must start the reliability poller")
	}
	serve := s[strings.Index(s, "func serveHTTP("):strings.Index(s, "func handleWalletStats(")]
	if !strings.Contains(serve, `"/api/reliability"`) {
		t.Error("serve must expose /api/reliability")
	}
	if strings.Contains(serve, "runReliabilityPoller") {
		t.Error("serve only reads, it must not poll")
	}
	if !strings.Contains(s, "ensureReliabilitySchema(db)") {
		t.Error("openDB must create the schema")
	}
}

// The token stays on the server: the page reads only its own endpoint.
func TestReliabilityPageNeverCallsTheAPI(t *testing.T) {
	if strings.Contains(indexHTML, "network/reliability") {
		t.Error("the page must not name the upstream endpoint")
	}
	if !strings.Contains(indexHTML, "fetch('/api/reliability?days='") {
		t.Error("the page must read /api/reliability")
	}
	for _, id := range []string{`id="rel-root"`, "function relPaint", "REL_COLORS={w:'#d6e6f4',c:'#87fb67',t:'#eff7bb'}"} {
		if !strings.Contains(indexHTML, id) {
			t.Errorf("index.html is missing %s", id)
		}
	}
}

func TestReliabilityPageLogic(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	helpers := sliceBetween(t, indexHTML, "/* the same spline Chart.js draws", "function relTick")
	runNode(t, node, helpers+`
const eq=(a,b,m)=>{ if(a!==b) throw Error('FAIL '+m+': '+a+' vs '+b); };
/* a gap splits the line, it never joins across or drops to zero */
let d=relPath([[0,10],[10,20],null,[30,5],[40,6]],0);
eq(d,'M0.00 10.00L10.00 20.00M30.00 5.00L40.00 6.00','straight gap path');
eq((relPath([[0,1],[10,2],null,[30,3]],.4).match(/M/g)||[]).length,2,'smooth gap path has two runs');
eq(relPath([null,null],.4),'','all gaps draw nothing');
eq(relPath([[5,5]],0),'M5.00 5.00h.01','a lone point still shows');
/* the smooth path ends exactly on the last point */
const sm=relPath([[0,0],[10,10],[20,0]],.4);
eq(sm.endsWith('20.00 0.00'),true,'smooth path reaches the last point');
/* scale: round steps, covers the data, not forced to zero */
const extreme=relScale(1e16,1e16+2); eq(extreme.ticks.length<=100,true,'extreme scale terminates');
const s=relScale(0.62,0.97);
eq(s.lo<=0.62&&s.hi>=0.97,true,'scale covers data');
eq(s.lo>0,true,'scale is not pinned to zero');
const f=relScale(3,3); eq(f.lo<3&&f.hi>3,true,'flat data gets a range');
const e=relScale(NaN,1); eq(e.ticks.length,2,'bad range falls back');
console.log('ok');
console.log('`+nodeDoneMarker+`');
`)
}

func TestReliabilityChartRenders(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	code := sliceBetween(t, indexHTML, "const REL_COLORS=", "/* hover and touch")
	runNode(t, node, "const esc=s=>String(s==null?'':s);\n"+code+`
const eq=(a,b,m)=>{ if(a!==b) throw Error('FAIL '+m+': '+a+' vs '+b); };
const times=[0,900000,1800000,2700000];
const fmt={axis:String,aria:'x'};
const mk=()=>[{key:'w',color:'#d6e6f4',axis:'l',vals:[.5,.6,null,.7],lo:[.4,.5,null,.6],hi:[.6,.7,null,.8],tension:0},
 {key:'c',color:'#87fb67',axis:'r',vals:[1,2,3,4],tension:.4},{key:'t',color:'#eff7bb',axis:'r',vals:[2,3,4,5],tension:.4}];
let h=relChart('g',times,mk(),fmt);
eq((h.match(/class="rel-line"/g)||[]).length,3,'three lines');
eq((h.match(/class="rel-band"/g)||[]).length,2,'one band per unbroken run');
REL.show.w=false; REL.show.c=false; REL.show.t=false;
eq(relChart('g',times,mk(),fmt).includes('Select at least one data series'),true,'empty selection message');
REL.show.w=true;
h=relChart('g',times,mk(),fmt);
eq((h.match(/class="rel-line"/g)||[]).length,1,'only the weight line');
eq(h.includes('class="rel-yr"></div>'),true,'no right axis labels when only the left series shows');
console.log('ok');
console.log('`+nodeDoneMarker+`');
`)
}
