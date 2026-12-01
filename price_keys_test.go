package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests never reach bittensor.ai, Taostats or GeckoTerminal. Every
// request goes to a local httptest server that serves the trimmed captures in
// testdata or canned replies.

/*
the clock of the captured fixtures: with a 24-slot hourly window the expected

	starts are 2026-11-27 23:00 to 2026-11-28 22:00, the span of the capture
*/
var keysNow = time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

/* hourly interval start n of the test window (0 = 2026-11-27 23:00) */
func slotH(n int) int64 { return keysNow.Add(time.Duration(n-25) * time.Hour).Unix() }

/* sourceServer answers like the three APIs, one handler per source */
type sourceServer struct {
	mu   sync.Mutex
	reqs []*http.Request
	bt   func(r *http.Request) (int, http.Header, []byte)
	ts   func(r *http.Request) (int, http.Header, []byte)
	gk   func(r *http.Request) (int, http.Header, []byte)
}

func (s *sourceServer) count() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.reqs) }

/* paths lists the requests made so far, as path?query */
func (s *sourceServer) paths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []string{}
	for _, r := range s.reqs {
		out = append(out, r.URL.RequestURI())
	}
	return out
}

func (s *sourceServer) countPrefix(prefix string) int {
	n := 0
	for _, p := range s.paths() {
		if strings.HasPrefix(p, prefix) {
			n++
		}
	}
	return n
}

func emptyReply(*http.Request) (int, http.Header, []byte) { return 0, nil, []byte(`{"data":[]}`) }

func startSourceServer(t *testing.T, s *sourceServer) {
	t.Helper()
	if s.bt == nil {
		s.bt = emptyReply
	}
	if s.ts == nil {
		s.ts = emptyReply
	}
	if s.gk == nil {
		s.gk = func(*http.Request) (int, http.Header, []byte) {
			return 0, nil, []byte(`{"data":{"attributes":{"ohlcv_list":[]}}}`)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.reqs = append(s.reqs, r.Clone(r.Context()))
		s.mu.Unlock()
		var status int
		var h http.Header
		var body []byte
		switch {
		case strings.HasPrefix(r.URL.Path, "/bt/"):
			status, h, body = s.bt(r)
		case strings.HasPrefix(r.URL.Path, "/ts/"):
			status, h, body = s.ts(r)
		default:
			status, h, body = s.gk(r)
		}
		for k, v := range h {
			w.Header()[k] = v
		}
		if status != 0 {
			w.WriteHeader(status)
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	ob, op, opr, og, osp := bittensorAIBaseURL, taostatsPoolsURL, taostatsPriceURL, ohlcvBaseURL, gapFillSpacing
	bittensorAIBaseURL = srv.URL + "/bt/candles"
	taostatsPoolsURL = srv.URL + "/ts/v1/subnets/pools/history"
	taostatsPriceURL = srv.URL + "/ts/v1/price/history"
	ohlcvBaseURL = srv.URL + "/gk/ohlcv/"
	gapFillSpacing = 0
	t.Cleanup(func() {
		bittensorAIBaseURL, taostatsPoolsURL, taostatsPriceURL, ohlcvBaseURL, gapFillSpacing = ob, op, opr, og, osp
	})
}

/* hourlyWindow limits the expected window to the 24 hourly starts of the capture */
func hourlyWindow(t *testing.T) {
	t.Helper()
	os, oo := coverageSlots, coverageOrder
	coverageSlots, coverageOrder = map[string]int{"1h": 24}, []string{"1h"}
	t.Cleanup(func() { coverageSlots, coverageOrder = os, oo })
}

/*
capturedReply serves the trimmed bittensor.ai capture of the asked interval,

	cut to the asked from_time and to_time like the real API
*/
func capturedReply(t *testing.T) func(r *http.Request) (int, http.Header, []byte) {
	files := map[string][]map[string]any{}
	for _, tf := range []string{"5m", "1h", "4h", "1d"} {
		var body struct {
			Data []map[string]any `json:"data"`
		}
		if err := json.Unmarshal(readFixture(t, "bittensor_ai_"+tf+"_1127.json"), &body); err != nil {
			t.Fatal(err)
		}
		files[tf] = body.Data
	}
	return func(r *http.Request) (int, http.Header, []byte) {
		q := r.URL.Query()
		from, err1 := time.Parse(time.RFC3339, q.Get("from_time"))
		to, err2 := time.Parse(time.RFC3339, q.Get("to_time"))
		if err1 != nil || err2 != nil {
			t.Errorf("bittensor.ai request without a window: %s", r.URL.RawQuery)
			return 400, nil, nil
		}
		rows := []map[string]any{}
		for _, row := range files[q.Get("interval")] {
			at, _ := time.Parse(time.RFC3339, row["open_at"].(string))
			if !at.Before(from) && at.Before(to) {
				rows = append(rows, row)
			}
		}
		b, _ := json.Marshal(map[string]any{"data": rows})
		return 0, nil, b
	}
}

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func stateOf(t *testing.T, db *sql.DB, source string) sourceState {
	t.Helper()
	st, _, _ := getSourceState(db, source)
	return st
}

func fillWith(t *testing.T, db *sql.DB, env map[string]string, c *clock) gapFillRun {
	t.Helper()
	run, _ := runGapFill(db, priceGapSources(http.DefaultClient, envOf(env), c.now), c.now, noSleep)
	return run
}

/* storeHours stores hourly GeckoTerminal rows at the given window slots */
func storeHours(t *testing.T, db *sql.DB, slots ...int) {
	t.Helper()
	var cs []priceCandle
	for _, n := range slots {
		cs = append(cs, priceCandle{T: slotH(n), Open: 0.5, High: 0.5, Low: 0.5, Close: 0.5, Volume: 1})
	}
	if _, err := storeCandles(db, "1h", 3600, cs, keysNow); err != nil {
		t.Fatal(err)
	}
}

func allButHours(skip ...int) []int {
	out := []int{}
	for n := 0; n < 24; n++ {
		keep := true
		for _, s := range skip {
			if s == n {
				keep = false
			}
		}
		if keep {
			out = append(out, n)
		}
	}
	return out
}

func archiveOf(t *testing.T, db *sql.DB, env map[string]string, tf string) priceArchivePayload {
	t.Helper()
	rec := httptest.NewRecorder()
	handlePriceArchiveFill(db, envOf(env), nil, func() time.Time { return keysNow })(rec, httptest.NewRequest("GET", "/api/price-archive?timeframe="+tf, nil))
	if rec.Code != 200 {
		t.Fatalf("archive: %d %s", rec.Code, rec.Body.String())
	}
	var p priceArchivePayload
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

var allKeys = map[string]string{"BITTENSOR_AI_API_KEY": "bt-key", "TAOSTATS_API_KEY": "tao-key:sig"}

// When every expected interval start is stored, a run with every key set
// makes no request at all, and the page shows no gap.
func TestGapFillCompleteCoverageMakesNoRequest(t *testing.T) {
	hourlyWindow(t)
	db := priceArchiveDB(t)
	srv := &sourceServer{}
	startSourceServer(t, srv)
	storeHours(t, db, allButHours()...)
	c := &clock{keysNow}
	if run := fillWith(t, db, allKeys, c); run.Requests != 0 || srv.count() != 0 {
		t.Fatalf("complete coverage asked: %+v %v", run, srv.paths())
	}
	p := archiveOf(t, db, allKeys, "1h")
	if len(p.Gaps) != 0 || p.Count != 24 || p.WindowFrom != slotH(0) || p.WindowTo != slotH(23) {
		t.Errorf("gaps %+v, count %d, window %d-%d", p.Gaps, p.Count, p.WindowFrom, p.WindowTo)
	}
	if len(p.Coverage) != 1 || p.Coverage[0].Source != sourceGecko || p.Coverage[0].Rows != 24 ||
		p.Coverage[0].FirstTs != slotH(0) || p.Coverage[0].LastTs != slotH(23) {
		t.Errorf("coverage: %+v", p.Coverage)
	}
}

// One missing hour leads to exactly one bittensor.ai request for that hour
// only, and the row it returns is stored under its own source. A second run
// asks nothing.
func TestGapFillOneGapOneNarrowRequest(t *testing.T) {
	hourlyWindow(t)
	db := priceArchiveDB(t)
	srv := &sourceServer{bt: capturedReply(t)}
	startSourceServer(t, srv)
	storeHours(t, db, allButHours(5)...)
	c := &clock{keysNow}
	run := fillWith(t, db, allKeys, c)
	if run.Requests != 1 || srv.count() != 1 {
		t.Fatalf("one gap: %+v %v", run, srv.paths())
	}
	q := srv.reqs[0].URL.Query()
	from, to := time.Unix(slotH(5), 0).UTC().Format(time.RFC3339), time.Unix(slotH(6), 0).UTC().Format(time.RFC3339)
	if q.Get("interval") != "1h" || q.Get("from_time") != from || q.Get("to_time") != to || q.Get("limit") != "1" ||
		q.Get("countback") != "" {
		t.Errorf("request is not the one missing hour: %s", srv.reqs[0].URL.RawQuery)
	}
	if got := srv.reqs[0].Header.Get("Authorization"); got != "Bearer bt-key" {
		t.Errorf("bittensor.ai auth %q", got)
	}
	p := archiveOf(t, db, allKeys, "1h")
	if len(p.Gaps) != 0 || p.Count != 24 || p.Candles[5].Source != sourceBittensorAI || p.Candles[5].T != slotH(5) {
		t.Fatalf("after the fill: gaps %+v, row 5 %+v", p.Gaps, p.Candles[5])
	}
	if p.Candles[4].Source != sourceGecko || p.Candles[4].Close != 0.5 {
		t.Errorf("a neighbouring row changed: %+v", p.Candles[4])
	}
	if run := fillWith(t, db, allKeys, c); run.Requests != 0 {
		t.Fatalf("second run asked again: %+v", run)
	}
	var cov coverageRow
	for _, r := range p.Coverage {
		if r.Source == sourceBittensorAI {
			cov = r
		}
	}
	if cov.Rows != 1 || cov.FirstTs != slotH(5) || cov.LastTs != slotH(5) || cov.LastSuccess != keysNow.Unix() {
		t.Errorf("bittensor.ai coverage: %+v", cov)
	}
}

// Two separate gaps make two narrow requests, never one request over the
// stored hours between them.
func TestGapFillNeverAsksForStoredRange(t *testing.T) {
	hourlyWindow(t)
	db := priceArchiveDB(t)
	srv := &sourceServer{bt: capturedReply(t)}
	startSourceServer(t, srv)
	storeHours(t, db, allButHours(3, 4, 10)...)
	c := &clock{keysNow}
	if run := fillWith(t, db, allKeys, c); run.Requests != 2 {
		t.Fatalf("two gaps: %+v %v", run, srv.paths())
	}
	want := [][2]int{{3, 5}, {10, 11}}
	for i, w := range want {
		q := srv.reqs[i].URL.Query()
		if q.Get("from_time") != time.Unix(slotH(w[0]), 0).UTC().Format(time.RFC3339) ||
			q.Get("to_time") != time.Unix(slotH(w[1]), 0).UTC().Format(time.RFC3339) {
			t.Errorf("request %d: %s", i, srv.reqs[i].URL.RawQuery)
		}
	}
}

/* taostatsReply serves one pool sample per asked hour at a given TAO price, and a TAO/USD point per hour */
func taostatsReply(t *testing.T, taoPerAlpha, taoUSD string) func(r *http.Request) (int, http.Header, []byte) {
	return func(r *http.Request) (int, http.Header, []byte) {
		if got := r.Header.Get("Authorization"); got != "tao-key:sig" {
			t.Errorf("taostats auth header %q: the key goes whole, with no Bearer prefix", got)
		}
		if !strings.HasPrefix(r.Header.Get("User-Agent"), "Mozilla/5.0") {
			t.Errorf("taostats user agent %q", r.Header.Get("User-Agent"))
		}
		if strings.Contains(r.URL.Path, "/price/ohlc") {
			t.Errorf("/v1/price/ohlc must not be used: %s", r.URL.Path)
		}
		q := r.URL.Query()
		start, _ := strconv.ParseInt(q.Get("timestamp_start"), 10, 64)
		end, _ := strconv.ParseInt(q.Get("timestamp_end"), 10, 64)
		var rows []string
		for h := start - start%3600; h <= end; h += 3600 {
			/* samples land a few minutes into the hour, like block-based buckets */
			at := time.Unix(h+420, 0).UTC().Format("2006-01-02T15:04:05.000Z")
			if strings.HasSuffix(r.URL.Path, "/pools/history") {
				if q.Get("netuid") != "25" || q.Get("frequency") != "by_hour" {
					t.Errorf("pools query: %s", r.URL.RawQuery)
				}
				rows = append(rows, `{"netuid":25,"timestamp":"`+at+`","price":"`+taoPerAlpha+`"}`)
			} else {
				if q.Get("asset") != "TAO" {
					t.Errorf("price query: %s", r.URL.RawQuery)
				}
				rows = append(rows, `{"created_at":"`+at+`","price":"`+taoUSD+`"}`)
			}
		}
		return 0, nil, []byte(`{"pagination":{},"data":[` + strings.Join(rows, ",") + `]}`)
	}
}

// A 429 from bittensor.ai is recorded with its Retry-After and the run falls
// through to Taostats in the same run, with no retry. Taostats prices the
// pool sample with TAO/USD and its row is labelled as its own. Inside the
// Retry-After wait the next gap skips bittensor.ai without a request.
func TestGapFillRateLimitFallsThrough(t *testing.T) {
	hourlyWindow(t)
	db := priceArchiveDB(t)
	srv := &sourceServer{
		bt: func(*http.Request) (int, http.Header, []byte) {
			return 429, http.Header{"Retry-After": {"120"}}, []byte(`{"title":"Too Many Requests"}`)
		},
		ts: taostatsReply(t, "0.002", "400"),
	}
	startSourceServer(t, srv)
	storeHours(t, db, allButHours(7)...)
	c := &clock{keysNow}
	run := fillWith(t, db, allKeys, c)
	if srv.countPrefix("/bt/") != 1 || srv.countPrefix("/ts/") != 2 || srv.countPrefix("/gk/") != 0 {
		t.Fatalf("fall-through: %+v %v", run, srv.paths())
	}
	if st := stateOf(t, db, sourceBittensorAI); st.State != stateRateLimited || st.Until != keysNow.Unix()+120 {
		t.Errorf("state after 429: %+v", st)
	}
	q := srv.reqs[1].URL.Query()
	if q.Get("timestamp_start") != strconv.FormatInt(slotH(7), 10) || q.Get("timestamp_end") != strconv.FormatInt(slotH(8)-1, 10) {
		t.Errorf("taostats window: %s", srv.reqs[1].URL.RawQuery)
	}
	p := archiveOf(t, db, allKeys, "1h")
	r := p.Candles[7]
	if r.Source != sourceTaostats || r.Close != 0.8 || r.Open != 0.8 || r.Volume != 0 || r.Trades != nil || r.Carried {
		t.Errorf("taostats row: %+v", r)
	}
	/* a new gap inside the Retry-After wait: no bittensor.ai request */
	if _, err := db.Exec(`DELETE FROM price_candles WHERE ts = ?`, slotH(9)); err != nil {
		t.Fatal(err)
	}
	c.t = keysNow.Add(time.Minute)
	fillWith(t, db, allKeys, c)
	if srv.countPrefix("/bt/") != 1 || srv.countPrefix("/ts/") != 4 {
		t.Errorf("inside Retry-After: %v", srv.paths())
	}
}

// A Cloudflare 1010 from Taostats marks it unavailable for this install, the
// run falls through to GeckoTerminal with a narrow before_timestamp window,
// and the archive page still loads and names the state.
func TestGapFillTaostatsBlockFallsToGecko(t *testing.T) {
	hourlyWindow(t)
	db := priceArchiveDB(t)
	env := map[string]string{"TAOSTATS_API_KEY": "tao-key:sig"}
	srv := &sourceServer{
		ts: func(*http.Request) (int, http.Header, []byte) { return 403, nil, []byte(`error code: 1010`) },
		gk: func(r *http.Request) (int, http.Header, []byte) {
			before, _ := strconv.ParseInt(r.URL.Query().Get("before_timestamp"), 10, 64)
			return 0, nil, []byte(fmt.Sprintf(`{"data":{"attributes":{"ohlcv_list":[[%d,0.61,0.62,0.6,0.615,42]]}}}`, before-3600))
		},
	}
	startSourceServer(t, srv)
	storeHours(t, db, allButHours(12)...)
	c := &clock{keysNow}
	fillWith(t, db, env, c)
	if srv.countPrefix("/bt/") != 0 || srv.countPrefix("/ts/") != 1 || srv.countPrefix("/gk/") != 1 {
		t.Fatalf("requests: %v", srv.paths())
	}
	q := srv.reqs[1].URL.Query()
	if srv.reqs[1].URL.Path != "/gk/ohlcv/hour" || q.Get("aggregate") != "1" || q.Get("limit") != "1" ||
		q.Get("before_timestamp") != strconv.FormatInt(slotH(13), 10) {
		t.Errorf("gecko request: %s", srv.reqs[1].URL.RequestURI())
	}
	if st := stateOf(t, db, sourceTaostats); st.State != stateUnavailable {
		t.Errorf("taostats state: %+v", st)
	}
	p := archiveOf(t, db, env, "1h")
	if p.Candles[12].Source != sourceGecko || p.Candles[12].Close != 0.615 {
		t.Errorf("gecko row: %+v", p.Candles[12])
	}
	var names []string
	for _, s := range p.SourceStates {
		names = append(names, s.Source+" "+s.State)
	}
	if strings.Join(names, ",") != "bittensor.ai no key,taostats unavailable,geckoterminal ok,bittensor-rpc ok" {
		t.Errorf("states: %v", names)
	}
	/* the block holds on the next run: Taostats is not asked again */
	if _, err := db.Exec(`DELETE FROM price_candles WHERE ts = ?`, slotH(15)); err != nil {
		t.Fatal(err)
	}
	c.t = keysNow.Add(time.Hour)
	fillWith(t, db, env, c)
	if srv.countPrefix("/ts/") != 1 {
		t.Errorf("a blocked source was asked again: %v", srv.paths())
	}
}

// A gap that no source has a row for is asked once from each source, the
// answers are stored, and a restart on the reopened database asks nothing.
// The page names the gap and the sources that were checked.
func TestGapFillNoDuplicateOnRestart(t *testing.T) {
	hourlyWindow(t)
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
	srv := &sourceServer{}
	startSourceServer(t, srv)
	db := open()
	storeHours(t, db, allButHours(2, 3)...)
	c := &clock{keysNow}
	run := fillWith(t, db, allKeys, c)
	/* bittensor.ai once, Taostats once (pools only: no samples, so no TAO/USD request), GeckoTerminal once */
	if run.Requests != 3 || srv.countPrefix("/bt/") != 1 || srv.countPrefix("/ts/") != 1 || srv.countPrefix("/gk/") != 1 {
		t.Fatalf("first run: %+v %v", run, srv.paths())
	}
	for i := 0; i < 3; i++ {
		db.Close()
		db = open()
		c.t = c.t.Add(time.Hour)
		/* the window moved on by one hour: keep it full with a complete
		   candle, so a stricter archive write cannot turn the new hour into
		   a gap the fill would legitimately ask for */
		n, err := storeCandles(db, "1h", 3600, []priceCandle{{T: slotH(24 + i), Open: 1, High: 1, Low: 1, Close: 1}}, c.t)
		if err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("restart %d: stored %d candles for the new hour, want 1", i, n)
		}
		if run := fillWith(t, db, allKeys, c); run.Requests != 0 {
			t.Fatalf("restart %d asked again: %+v %v", i, run, srv.paths())
		}
	}
	p := archiveOf(t, db, allKeys, "1h")
	if len(p.Gaps) != 1 {
		t.Fatalf("gaps: %+v", p.Gaps)
	}
	g := p.Gaps[0]
	if g.From != slotH(2) || g.To != slotH(3) || g.End != slotH(4) || g.Slots != 2 ||
		strings.Join(g.Checked, ",") != "bittensor.ai,taostats,geckoterminal" {
		t.Errorf("gap: %+v", g)
	}
}

// A carried row keeps its flag and its source, counts as an answer (it is
// not asked again), and is never served as a traded row. A partial row is
// not stored and is not recorded as "no row" either.
func TestGapFillCarriedAndPartialRows(t *testing.T) {
	hourlyWindow(t)
	db := priceArchiveDB(t)
	row := func(n int, carried, partial bool) string {
		return fmt.Sprintf(`{"open_at":%q,"open_price_usd":"0.7","high_price_usd":"0.7","low_price_usd":"0.7","close_price_usd":"0.7",
			"volume_usd":"0","trades":0,"carried":%v,"partial":%v,"final":%v,"closed":true}`,
			time.Unix(slotH(n), 0).UTC().Format(time.RFC3339), carried, partial, !partial)
	}
	srv := &sourceServer{bt: func(*http.Request) (int, http.Header, []byte) {
		return 0, nil, []byte(`{"data":[` + row(4, true, false) + `,` + row(5, false, true) + `]}`)
	}}
	startSourceServer(t, srv)
	storeHours(t, db, allButHours(4, 5)...)
	c := &clock{keysNow}
	env := map[string]string{"BITTENSOR_AI_API_KEY": "bt-key"}
	fillWith(t, db, env, c)
	/* bittensor.ai once for 04:00-05:59, then GeckoTerminal for the partial hour */
	if srv.countPrefix("/bt/") != 1 || srv.countPrefix("/gk/") != 1 {
		t.Fatalf("requests: %v", srv.paths())
	}
	p := archiveOf(t, db, env, "1h")
	if c4 := p.Candles[4]; c4.T != slotH(4) || !c4.Carried || c4.Source != sourceBittensorAI {
		t.Errorf("carried row: %+v", c4)
	}
	gaps, _ := findGaps(db, "1h", keysNow)
	if len(gaps) != 1 || gaps[0].From != slotH(5) || strings.Join(gaps[0].Checked, ",") != "geckoterminal" {
		t.Errorf("the partial hour must stay open for bittensor.ai: %+v", gaps)
	}
	var n int
	_ = db.QueryRow(`SELECT count(*) FROM price_slot_checks WHERE source = ?`, sourceBittensorAI).Scan(&n)
	if n != 0 {
		t.Errorf("%d bittensor.ai slot checks, want 0", n)
	}
}

// With no key, the keyed sources are never asked: only GeckoTerminal fills
// a gap, and the page names both keyed sources as "no key".
func TestPriceSourcesMissingKey(t *testing.T) {
	hourlyWindow(t)
	db := priceArchiveDB(t)
	srv := &sourceServer{}
	startSourceServer(t, srv)
	storeHours(t, db, allButHours(1)...)
	c := &clock{keysNow}
	run := fillWith(t, db, map[string]string{"BITTENSOR_AI_API_KEY": "  "}, c)
	if srv.countPrefix("/bt/") != 0 || srv.countPrefix("/ts/") != 0 || srv.countPrefix("/gk/") != 1 {
		t.Fatalf("no key: %v", srv.paths())
	}
	if run.Disabled[sourceBittensorAI] != stateNoKey || run.Disabled[sourceTaostats] != stateNoKey {
		t.Errorf("disabled: %+v", run.Disabled)
	}
	p := archiveOf(t, db, map[string]string{"BITTENSOR_AI_API_KEY": "  "}, "1h")
	want := []string{sourceBittensorAI + " " + stateNoKey, sourceTaostats + " " + stateNoKey, sourceGecko + " " + stateOK}
	for i, w := range want {
		if got := p.SourceStates[i].Source + " " + p.SourceStates[i].State; got != w {
			t.Errorf("state %d: %q, want %q", i, got, w)
		}
	}
}

// A fresh install with an empty archive asks bittensor.ai once for the whole
// window and stores the captured rows. The non-final newest row is not
// stored and not marked as checked.
func TestGapFillFreshInstallFromCapture(t *testing.T) {
	hourlyWindow(t)
	db := priceArchiveDB(t)
	srv := &sourceServer{bt: capturedReply(t)}
	startSourceServer(t, srv)
	c := &clock{keysNow}
	run := fillWith(t, db, map[string]string{"BITTENSOR_AI_API_KEY": "k"}, c)
	if srv.countPrefix("/bt/") != 1 || run.Stored[sourceBittensorAI+" 1h"] != 23 {
		t.Fatalf("fresh install: %+v %v", run, srv.paths())
	}
	if q := srv.reqs[0].URL.Query(); q.Get("limit") != "24" {
		t.Errorf("window size: %s", srv.reqs[0].URL.RawQuery)
	}
}

// Two installs on one box keep their own keys and their own budgets.
func TestPerInstallKeysStayApart(t *testing.T) {
	hourlyWindow(t)
	dbA, dbB := priceArchiveDB(t), priceArchiveDB(t)
	srv := &sourceServer{bt: capturedReply(t)}
	startSourceServer(t, srv)
	c := &clock{keysNow}
	fillWith(t, dbA, map[string]string{"BITTENSOR_AI_API_KEY": "key-A"}, c)
	fillWith(t, dbB, map[string]string{"BITTENSOR_AI_API_KEY": "key-B"}, c)
	var auth []string
	for _, r := range srv.reqs {
		if strings.HasPrefix(r.URL.Path, "/bt/") {
			auth = append(auth, r.Header.Get("Authorization"))
		}
	}
	if strings.Join(auth, ",") != "Bearer key-A,Bearer key-B" {
		t.Errorf("auth headers: %v", auth)
	}
	for _, db := range []*sql.DB{dbA, dbB} {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM price_source_state WHERE detail LIKE '%key-%'`).Scan(&n); err != nil || n != 0 {
			t.Errorf("a key was stored: %d %v", n, err)
		}
	}
}

// The daily budget holds across runs: once spent, a source is skipped
// without a request and the run moves on to the next source.
func TestGapFillBudgetFallsThrough(t *testing.T) {
	hourlyWindow(t)
	db := priceArchiveDB(t)
	srv := &sourceServer{}
	startSourceServer(t, srv)
	for i := 0; i < sourceDailyCap(sourceBittensorAI); i++ {
		if err := recordSourceRequest(db, sourceBittensorAI, keysNow.Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	storeHours(t, db, allButHours(20)...)
	run := fillWith(t, db, map[string]string{"BITTENSOR_AI_API_KEY": "k"}, &clock{keysNow})
	if srv.countPrefix("/bt/") != 0 || srv.countPrefix("/gk/") != 1 || !strings.Contains(run.Disabled[sourceBittensorAI], "daily limit") {
		t.Errorf("budget: %+v %v", run, srv.paths())
	}
}

// The page-load trigger never runs two fills at once and starts at most one
// per gapFillMinInterval.
func TestGapFillerKick(t *testing.T) {
	block := make(chan struct{})
	var runs int
	var mu sync.Mutex
	f := &gapFiller{run: func() { mu.Lock(); runs++; mu.Unlock(); <-block }}
	if !f.kick(keysNow, true) || f.kick(keysNow, true) {
		t.Fatal("a second run started while one was running")
	}
	close(block)
	for i := 0; i < 100; i++ {
		f.mu.Lock()
		r := f.running
		f.mu.Unlock()
		if !r {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if f.kick(keysNow.Add(time.Minute), false) {
		t.Error("a page load started a run within the minimum interval")
	}
	if !f.kick(keysNow.Add(gapFillMinInterval), false) {
		t.Error("a page load after the interval did not start a run")
	}
	var nilFiller *gapFiller
	if nilFiller.kick(keysNow, true) {
		t.Error("a nil filler ran")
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
	for _, tf := range []string{"5m", "1h", "4h", "1d"} {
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

// Per interval the order is bittensor.ai, taostats, geckoterminal. A carried
// row loses to any real closed row.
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
