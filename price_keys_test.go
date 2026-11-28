package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests never reach bittensor.ai or Taostats. Every request goes to a
// local httptest server that serves the trimmed captures in testdata.

/* the clock of the captured fixtures: just after their newest final row */
var keysNow = time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

/* sourceServer answers like the two keyed APIs, one canned reply per query */
type sourceServer struct {
	mu   sync.Mutex
	reqs []*http.Request
	/* a reply for a query substring, e.g. "interval=1h" or "period=1d" */
	reply func(r *http.Request) (status int, header http.Header, body []byte)
}

func (s *sourceServer) count() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.reqs) }

func startSourceServer(t *testing.T, s *sourceServer) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.reqs = append(s.reqs, r.Clone(r.Context()))
		s.mu.Unlock()
		status, h, body := s.reply(r)
		for k, v := range h {
			w.Header()[k] = v
		}
		if status != 0 {
			w.WriteHeader(status)
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	ob, ot, obs, ots := bittensorAIBaseURL, taostatsBaseURL, bittensorAISpacing, taostatsSpacing
	bittensorAIBaseURL = srv.URL + "/bt/candles"
	taostatsBaseURL = srv.URL + "/ts/ohlc"
	t.Cleanup(func() { bittensorAIBaseURL, taostatsBaseURL, bittensorAISpacing, taostatsSpacing = ob, ot, obs, ots })
}

/* capturedReply serves the trimmed bittensor.ai capture for the asked interval */
func capturedReply(t *testing.T) func(r *http.Request) (int, http.Header, []byte) {
	files := map[string][]byte{}
	for _, tf := range bittensorAIIntervals {
		files[tf] = readFixture(t, "bittensor_ai_"+tf+"_1127.json")
	}
	return func(r *http.Request) (int, http.Header, []byte) {
		return 0, nil, files[r.URL.Query().Get("interval")]
	}
}

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func stateOf(t *testing.T, db *sql.DB, source string) sourceState {
	t.Helper()
	st, _ := getSourceState(db, source)
	return st
}

// With no keys nothing is asked, the page names both keyed sources as "no
// key", and GeckoTerminal stays the last-resort source.
func TestPriceSourcesMissingKey(t *testing.T) {
	db := priceArchiveDB(t)
	srv := &sourceServer{reply: func(*http.Request) (int, http.Header, []byte) { return 500, nil, nil }}
	startSourceServer(t, srv)
	c := &clock{keysNow}
	for _, run := range []func() (sourceRun, error){
		func() (sourceRun, error) {
			return runBittensorAIBackfill(db, http.DefaultClient, "", true, c.now, noSleep)
		},
		func() (sourceRun, error) {
			return runTaostatsBackfill(db, http.DefaultClient, "", true, c.now, noSleep)
		},
	} {
		if r, err := run(); err != nil || r.Requests != 0 {
			t.Fatalf("no key: %d requests, err %v", r.Requests, err)
		}
	}
	startPriceSourceBackfill(db, envOf(nil)) /* returns at once with no key */
	if srv.count() != 0 {
		t.Fatalf("%d requests without a key", srv.count())
	}
	rec := httptest.NewRecorder()
	handlePriceArchiveEnv(db, envOf(map[string]string{"BITTENSOR_AI_API_KEY": "  "}))(rec, httptest.NewRequest("GET", "/api/price-archive?timeframe=1h", nil))
	var p priceArchivePayload
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil || rec.Code != 200 {
		t.Fatalf("%d %v", rec.Code, err)
	}
	want := []string{sourceBittensorAI + " " + stateNoKey, sourceTaostats + " " + stateNoKey, sourceGecko + " " + stateOK}
	if len(p.SourceStates) != 3 {
		t.Fatalf("states: %+v", p.SourceStates)
	}
	for i, w := range want {
		if got := p.SourceStates[i].Source + " " + p.SourceStates[i].State; got != w {
			t.Errorf("state %d: %q, want %q", i, got, w)
		}
	}
}

// Taostats fills the hourly interval that bittensor.ai holds only as a carried
// row and the one it does not hold at all. GeckoTerminal is used only where
// neither keyed source has a real closed interval. Every served row keeps the
// values of its own source.
func TestTaostatsGapFillAndSourceLabels(t *testing.T) {
	db := priceArchiveDB(t)
	h := func(n int) int64 { return keysNow.Add(time.Duration(n-24) * time.Hour).Unix() }
	ts := func(n int) string { return time.Unix(h(n), 0).UTC().Format(time.RFC3339) }
	srv := &sourceServer{reply: func(r *http.Request) (int, http.Header, []byte) {
		if got := r.Header.Get("Authorization"); got != "tao-key:sig" {
			t.Errorf("taostats auth header %q: the key goes whole, with no Bearer prefix", got)
		}
		if r.URL.Query().Get("asset") != "SN25" {
			t.Errorf("asset: %s", r.URL.RawQuery)
		}
		if r.URL.Query().Get("period") == "1d" {
			return 0, nil, []byte(`{"pagination":{},"data":[]}`)
		}
		/* newest first; the newest row is still open and must be dropped */
		return 0, nil, []byte(`{"pagination":{},"data":[
			{"asset":"SN25","period":"1h","timestamp":"` + ts(24) + `","open":"9","high":"9","low":"9","close":"9","volume_24h":"1"},
			{"asset":"SN25","period":"1h","timestamp":"` + ts(21) + `","open":"0.61","high":"0.62","low":"0.60","close":"0.615","volume_24h":"5000.0000"},
			{"asset":"SN25","period":"1h","timestamp":"` + ts(20) + `","open":"0.71","high":"0.72","low":"0.70","close":"0.715","volume_24h":"5000.0000"},
			{"asset":"SN25","period":"1h","timestamp":"` + ts(19) + `","open":"0.81","high":"0.82","low":"0.80","close":"0.815","volume_24h":"5000.0000"}]}`)
	}}
	startSourceServer(t, srv)
	tr := int64(2)
	if _, err := storeSourceCandles(db, sourceBittensorAI, "1h", 3600, []priceCandle{
		{T: h(19), Close: 0.5, Trades: &tr},
		{T: h(20), Close: 0.5, Carried: true}, /* no trade: filled by taostats */
		/* 21:00 missing: filled by taostats */
	}, keysNow); err != nil {
		t.Fatal(err)
	}
	if _, err := storeCandles(db, "1h", 3600, []priceCandle{{T: h(21), Close: 0.3}, {T: h(22), Close: 0.4, Volume: 7}}, keysNow); err != nil {
		t.Fatal(err)
	}
	c := &clock{keysNow}
	run, err := runTaostatsBackfill(db, http.DefaultClient, "tao-key:sig", false, c.now, noSleep)
	if err != nil || run.Requests != 3 || run.Stored["1h"] != 3 {
		t.Fatalf("taostats run: %+v err %v", run, err)
	}
	if q := srv.reqs[0].URL.Query(); q.Get("period") != "1h" || q.Get("limit") != "5" {
		t.Errorf("the first request must be the 5-row hourly probe: %s", srv.reqs[0].URL.RawQuery)
	}
	/* a restart with both periods stored sends no probe and no request */
	c.t = keysNow.Add(48 * time.Hour)
	if run, err := runTaostatsBackfill(db, http.DefaultClient, "tao-key:sig", false, c.now, noSleep); err != nil || run.Requests != 0 || srv.count() != 3 {
		t.Fatalf("restart with a full cache: %+v, %d requests in total, err %v", run, srv.count(), err)
	}
	rec := httptest.NewRecorder()
	handlePriceArchiveEnv(db, envOf(nil))(rec, httptest.NewRequest("GET", "/api/price-archive?timeframe=1h", nil))
	var p priceArchivePayload
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	want := []struct {
		t      int64
		source string
		close  float64
		choice string
	}{
		{h(19), sourceBittensorAI, 0.5, choicePriority},
		{h(20), sourceTaostats, 0.715, choiceTraded},
		{h(21), sourceTaostats, 0.615, choicePriority},
		{h(22), sourceGecko, 0.4, choiceOnly},
	}
	if len(p.Candles) != len(want) {
		t.Fatalf("got %d rows: %+v", len(p.Candles), p.Candles)
	}
	for i, w := range want {
		g := p.Candles[i]
		if g.T != w.t || g.Source != w.source || g.Close != w.close || g.Choice != w.choice {
			t.Errorf("row %d: got %d %s %v %q, want %+v", i, g.T, g.Source, g.Close, g.Choice, w)
		}
	}
	/* fields come from one row only: the taostats row has its own open and no volume */
	if g := p.Candles[1]; g.Open != 0.71 || g.Volume != 0 || g.Trades != nil || g.Carried {
		t.Errorf("mixed fields in the filled row: %+v", g)
	}
}

// Per interval the order is bittensor.ai, taostats, geckoterminal, whichever
// source is the newest. A carried row loses to any real closed row.
func TestPerIntervalSourcePriority(t *testing.T) {
	rows := []priceCandle{
		{T: 1, Source: sourceBittensorAI, Close: 1}, {T: 1, Source: sourceGecko, Close: 9}, {T: 1, Source: sourceTaostats, Close: 5},
		{T: 2, Source: sourceGecko, Close: 9}, {T: 2, Source: sourceTaostats, Close: 5},
		{T: 3, Source: sourceBittensorAI, Close: 1, Carried: true}, {T: 3, Source: sourceGecko, Close: 9}, {T: 3, Source: sourceTaostats, Close: 5},
		{T: 4, Source: sourceBittensorAI, Close: 1, Carried: true}, {T: 4, Source: sourceGecko, Close: 9},
		{T: 5, Source: sourceBittensorAI, Close: 1, Carried: true},
	}
	want := []string{sourceBittensorAI, sourceTaostats, sourceTaostats, sourceGecko, sourceBittensorAI}
	got := mergeSources(rows)
	if len(got) != len(want) {
		t.Fatalf("%d rows", len(got))
	}
	for i, w := range want {
		if got[i].Source != w {
			t.Errorf("interval %d: %s, want %s", i+1, got[i].Source, w)
		}
	}
	if got[4].Choice != choiceOnly || !got[4].Carried {
		t.Errorf("a carried row with no other source stays a carried gap: %+v", got[4])
	}
	if got[1].Choice != choicePriority || got[2].Choice != choiceTraded {
		t.Errorf("choices: %q %q", got[1].Choice, got[2].Choice)
	}
}

// A 429 is asked once, with no retry, and its Retry-After holds across
// restarts and refreshes. A Cloudflare 1010 marks Taostats unavailable for
// this install: restarts do not ask again, an explicit refresh does, and the
// archive page still loads and names the state.
func TestPriceSourceRateLimitAndBlock(t *testing.T) {
	db := priceArchiveDB(t)
	var mode string
	srv := &sourceServer{reply: func(r *http.Request) (int, http.Header, []byte) {
		switch mode {
		case "429":
			return 429, http.Header{"Retry-After": {"120"}}, []byte(`{"title":"Too Many Requests"}`)
		case "1010":
			return 403, nil, []byte(`error code: 1010`)
		}
		return 0, nil, []byte(`{"data":[]}`)
	}}
	startSourceServer(t, srv)
	c := &clock{keysNow}

	mode = "429"
	run, err := runBittensorAIBackfill(db, http.DefaultClient, "k", false, c.now, noSleep)
	if err == nil || run.Requests != 1 || srv.count() != 1 {
		t.Fatalf("429: %+v err %v", run, err)
	}
	st := stateOf(t, db, sourceBittensorAI)
	if st.State != stateRateLimited || st.Until != keysNow.Unix()+120 {
		t.Fatalf("state after 429: %+v", st)
	}
	c.t = keysNow.Add(time.Minute)
	if run, _ := runBittensorAIBackfill(db, http.DefaultClient, "k", true, c.now, noSleep); run.Requests != 0 ||
		!strings.Contains(run.Stopped, "Retry-After") {
		t.Fatalf("a refresh inside Retry-After asked: %+v", run)
	}
	mode = ""
	c.t = keysNow.Add(121 * time.Second)
	if run, err := runBittensorAIBackfill(db, http.DefaultClient, "k", false, c.now, noSleep); err != nil || run.Requests != 3 ||
		!strings.Contains(run.Stopped, "daily limit") {
		t.Fatalf("after Retry-After, 3 of the 4 daily requests remain: %+v err %v", run, err)
	}
	if stateOf(t, db, sourceBittensorAI).State != stateOK {
		t.Error("a later success must clear the rate-limit state")
	}

	srv.mu.Lock()
	srv.reqs = nil
	srv.mu.Unlock()
	mode = "1010"
	run, err = runTaostatsBackfill(db, http.DefaultClient, "tk", false, c.now, noSleep)
	if err == nil || run.Requests != 1 || !strings.Contains(err.Error(), "1010") {
		t.Fatalf("1010 probe: %+v err %v", run, err)
	}
	if st := stateOf(t, db, sourceTaostats); st.State != stateUnavailable {
		t.Fatalf("state after 1010: %+v", st)
	}
	c.t = c.t.Add(time.Hour)
	if run, _ := runTaostatsBackfill(db, http.DefaultClient, "tk", false, c.now, noSleep); run.Requests != 0 {
		t.Fatalf("a restart asked a blocked source again: %+v", run)
	}
	if run, _ := runTaostatsBackfill(db, http.DefaultClient, "tk", true, c.now, noSleep); run.Requests != 1 {
		t.Fatalf("an explicit refresh must try the blocked source once: %+v", run)
	}
	rec := httptest.NewRecorder()
	handlePriceArchiveEnv(db, envOf(map[string]string{"BITTENSOR_AI_API_KEY": "k", "TAOSTATS_API_KEY": "tk"}))(rec,
		httptest.NewRequest("GET", "/api/price-archive?timeframe=1h", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"source":"taostats","state":"unavailable"`) ||
		strings.Contains(rec.Body.String(), `"tk"`) || strings.Contains(rec.Body.String(), `"k"`) {
		t.Errorf("archive page with a blocked source: %d %s", rec.Code, rec.Body.String())
	}
}

// A fresh install asks bittensor.ai four times (5m, 1h, 4h, 1d) from the
// captured fixtures and stores them. Restarts on a reopened database never
// ask again, and a refresh flag left on is held to four requests a day.
func TestNoDuplicateBackfillOnRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.db")
	open := func() *sql.DB {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if err := ensurePriceArchiveSchema(db); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	srv := &sourceServer{reply: capturedReply(t)}
	startSourceServer(t, srv)
	c := &clock{keysNow}

	db := open()
	run, err := runBittensorAIBackfill(db, http.DefaultClient, "k", false, c.now, noSleep)
	if err != nil || run.Requests != 4 {
		t.Fatalf("fresh install: %+v err %v", run, err)
	}
	for _, tf := range bittensorAIIntervals {
		if run.Stored[tf] < 20 {
			t.Errorf("%s: only %d rows stored from the capture", tf, run.Stored[tf])
		}
	}
	for i := 0; i < 3; i++ {
		db.Close()
		db = open()
		c.t = c.t.Add(time.Hour)
		if run, err := runBittensorAIBackfill(db, http.DefaultClient, "k", false, c.now, noSleep); err != nil || run.Requests != 0 {
			t.Fatalf("restart %d asked again: %+v err %v", i, run, err)
		}
	}
	/* BITTENSOR_AI_REFRESH=1 left in the environment: still at most 4 a day */
	if run, _ := runBittensorAIBackfill(db, http.DefaultClient, "k", true, c.now, noSleep); run.Requests != 0 {
		t.Fatalf("a refresh within the same day asked again: %+v", run)
	}
	c.t = keysNow.Add(25 * time.Hour)
	if run, _ := runBittensorAIBackfill(db, http.DefaultClient, "k", true, c.now, noSleep); run.Requests != 4 {
		t.Fatalf("a refresh the next day: %+v", run)
	}
	if run, _ := runBittensorAIBackfill(db, http.DefaultClient, "k", true, c.now, noSleep); run.Requests != 0 {
		t.Fatalf("a second refresh that day: %+v", run)
	}
	if srv.count() != 8 {
		t.Errorf("%d requests in total, want 8", srv.count())
	}
}

// Two installs on one box keep their own keys and their own budgets: each
// key reaches the API only from its own environment, and the state lives in
// each install's own database.
func TestPerInstallKeysStayApart(t *testing.T) {
	dbA, dbB := priceArchiveDB(t), priceArchiveDB(t)
	srv := &sourceServer{reply: capturedReply(t)}
	startSourceServer(t, srv)
	c := &clock{keysNow}
	if run, _ := runBittensorAIBackfill(dbA, http.DefaultClient, "key-A", false, c.now, noSleep); run.Requests != 4 {
		t.Fatalf("install A: %+v", run)
	}
	if run, _ := runBittensorAIBackfill(dbB, http.DefaultClient, "key-B", false, c.now, noSleep); run.Requests != 4 {
		t.Fatalf("install B is not limited by install A's budget: %+v", run)
	}
	for i, r := range srv.reqs {
		want := "Bearer key-A"
		if i >= 4 {
			want = "Bearer key-B"
		}
		if r.Header.Get("Authorization") != want {
			t.Errorf("request %d sent %q", i, r.Header.Get("Authorization"))
		}
	}
	/* no key is written to the database */
	for _, db := range []*sql.DB{dbA, dbB} {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM price_source_state WHERE detail LIKE '%key-%'`).Scan(&n); err != nil || n != 0 {
			t.Errorf("a key was stored: %d %v", n, err)
		}
	}
}

// Full 500-row captures parse when BITTENSOR_AI_CAPTURE_DIR points at them
// (files bittensor-ai-<interval>-1127.json). They are development data only,
// so the test is skipped without them.
func TestFullBittensorAICapturesParse(t *testing.T) {
	dir := os.Getenv("BITTENSOR_AI_CAPTURE_DIR")
	if dir == "" {
		t.Skip("BITTENSOR_AI_CAPTURE_DIR not set")
	}
	for _, tf := range bittensorAIIntervals {
		raw, err := os.ReadFile(filepath.Join(dir, "bittensor-ai-"+tf+"-1127.json"))
		if err != nil {
			t.Fatal(err)
		}
		p, err := parseBittensorAICandles(raw, candleSteps[tf], keysNow)
		if err != nil || len(p.Candles) < 300 {
			t.Errorf("%s: %d rows, %d skipped, err %v", tf, len(p.Candles), p.Skipped, err)
		}
	}
}
