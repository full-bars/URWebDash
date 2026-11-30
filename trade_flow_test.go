package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func tradeFlowDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	for i := 0; i < 2; i++ {
		if err := ensureTradeFlowSchema(db); err != nil {
			t.Fatalf("schema run %d: %v", i+1, err)
		}
	}
	return db
}

func tradeFlowFixture(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/pool_trade_flow.json")
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

/* the fixture's own numbers, read without the code under test */
type fixtureWindow struct {
	Buys, Sells, Buyers, Sellers, UniqueTraders int64
	Volume                                      float64
}

func tradeFlowFixtureValues(t *testing.T) map[string]fixtureWindow {
	t.Helper()
	var doc struct {
		Data struct {
			Attributes struct {
				Transactions map[string]struct {
					Buys          int64 `json:"buys"`
					Sells         int64 `json:"sells"`
					Buyers        int64 `json:"buyers"`
					Sellers       int64 `json:"sellers"`
					UniqueTraders int64 `json:"unique_traders"`
				} `json:"transactions"`
				Volume map[string]string `json:"volume_usd"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(tradeFlowFixture(t), &doc); err != nil {
		t.Fatal(err)
	}
	out := map[string]fixtureWindow{}
	for k, v := range doc.Data.Attributes.Transactions {
		f, err := strconv.ParseFloat(doc.Data.Attributes.Volume[k], 64)
		if err != nil {
			t.Fatalf("fixture volume %s: %v", k, err)
		}
		out[k] = fixtureWindow{v.Buys, v.Sells, v.Buyers, v.Sellers, v.UniqueTraders, f}
	}
	if len(out) != len(tradeFlowWindows) {
		t.Fatalf("fixture has %d windows, want %d", len(out), len(tradeFlowWindows))
	}
	return out
}

func i64(p *int64) int64 {
	if p == nil {
		return -1
	}
	return *p
}

func TestParseTradeFlowFixture(t *testing.T) {
	now := time.Date(2026, 11, 28, 11, 42, 37, 0, time.UTC)
	snap, err := parseTradeFlow(tradeFlowFixture(t), now)
	if err != nil {
		t.Fatal(err)
	}
	if snap.T != time.Date(2026, 11, 28, 11, 42, 0, 0, time.UTC).Unix() || snap.FetchedAt != now.Unix() {
		t.Fatalf("snapshot time %d fetched %d: want the UTC minute and the fetch second", snap.T, snap.FetchedAt)
	}
	want := tradeFlowFixtureValues(t)
	if len(snap.Windows) != len(tradeFlowWindows) {
		t.Fatalf("windows: %d", len(snap.Windows))
	}
	for i, w := range snap.Windows {
		if w.Window != tradeFlowWindows[i] {
			t.Fatalf("window %d is %s, want %s (shortest first)", i, w.Window, tradeFlowWindows[i])
		}
		f := want[w.Window]
		got := fixtureWindow{i64(w.Buys), i64(w.Sells), i64(w.Buyers), i64(w.Sellers), i64(w.UniqueTraders), -1}
		if w.VolumeUSD != nil {
			got.Volume = *w.VolumeUSD
		}
		if got != f {
			t.Errorf("%s: got %+v want %+v", w.Window, got, f)
		}
	}
}

// A field or window the feed leaves out stays unknown. A response with no
// window at all is an error, so it never becomes an empty snapshot.
func TestParseTradeFlowMissingValues(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	snap, err := parseTradeFlow([]byte(`{"data":{"attributes":{
		"transactions":{"h24":{"buys":4,"sells":"6","buyers":null,"unique_traders":-1},"bogus":{"buys":1}},
		"volume_usd":{"h24":"12.5","h6":null,"m5":"NaN"}}}}`), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Windows) != 1 {
		t.Fatalf("want only h24, got %+v", snap.Windows)
	}
	w := snap.Windows[0]
	if w.Window != "h24" || i64(w.Buys) != 4 || i64(w.Sells) != 6 || w.Buyers != nil || w.Sellers != nil || w.UniqueTraders != nil || w.VolumeUSD == nil || *w.VolumeUSD != 12.5 {
		t.Fatalf("h24: %+v", w)
	}
	for _, body := range []string{`{}`, `{"data":{"attributes":{"transactions":{},"volume_usd":{}}}}`, `not json`} {
		if _, err := parseTradeFlow([]byte(body), now); err == nil {
			t.Errorf("%s: want an error", body)
		}
	}
}

func tradeFlowServer(t *testing.T, status *int32, calls *int32) {
	t.Helper()
	raw := tradeFlowFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(calls, 1)
		if r.URL.Query().Get("include") != "base_token,quote_token" {
			t.Errorf("query: %s", r.URL.RawQuery)
		}
		if s := atomic.LoadInt32(status); s != 200 {
			w.WriteHeader(int(s))
			return
		}
		_, _ = w.Write(raw)
	}))
	t.Cleanup(srv.Close)
	old := tradeFlowURL
	tradeFlowURL = srv.URL + "/pools/0-25?include=base_token,quote_token"
	t.Cleanup(func() { tradeFlowURL = old })
}

func countTradeFlow(t *testing.T, db *sql.DB) (snaps, rows int) {
	t.Helper()
	if err := db.QueryRow(`SELECT count(DISTINCT ts), count(*) FROM trade_flow`).Scan(&snaps, &rows); err != nil {
		t.Fatal(err)
	}
	return
}

// One snapshot per minute: a second fetch in the same minute is dropped and
// does not change the first, and a failed fetch stores nothing.
func TestFetchTradeFlowDedupe(t *testing.T) {
	db := tradeFlowDB(t)
	var status, calls int32 = 200, 0
	tradeFlowServer(t, &status, &calls)
	base := time.Date(2026, 11, 28, 12, 0, 5, 0, time.UTC)

	if ok, err := fetchTradeFlow(db, base); err != nil || !ok {
		t.Fatalf("first fetch: ok=%v err=%v", ok, err)
	}
	if ok, err := fetchTradeFlow(db, base.Add(50*time.Second)); err != nil || ok {
		t.Fatalf("same minute: ok=%v err=%v, want dropped", ok, err)
	}
	if s, r := countTradeFlow(t, db); s != 1 || r != len(tradeFlowWindows) {
		t.Fatalf("after dedupe: %d snapshots %d rows", s, r)
	}
	var fetched int64
	if err := db.QueryRow(`SELECT DISTINCT fetched_at FROM trade_flow`).Scan(&fetched); err != nil || fetched != base.Unix() {
		t.Fatalf("the first fetch must be kept: %d %v", fetched, err)
	}
	if ok, err := fetchTradeFlow(db, base.Add(time.Minute)); err != nil || !ok {
		t.Fatalf("next minute: ok=%v err=%v", ok, err)
	}
	atomic.StoreInt32(&status, 503)
	if ok, err := fetchTradeFlow(db, base.Add(2*time.Minute)); err == nil || ok {
		t.Fatalf("503: ok=%v err=%v", ok, err)
	}
	tradeFlowState.mu.Lock()
	fail, at := tradeFlowState.fail, tradeFlowState.attempt
	tradeFlowState.mu.Unlock()
	if !strings.Contains(fail, "503") || !at.Equal(base.Add(2*time.Minute)) {
		t.Fatalf("failure state: %q at %v", fail, at)
	}
	/* the handler counts with atomic.AddInt32: read it the same way, once,
	   so the assertion and the diagnostic share a synchronized load */
	n := atomic.LoadInt32(&calls)
	if s, _ := countTradeFlow(t, db); s != 2 || n != 4 {
		t.Fatalf("after failure: %d snapshots, %d calls", s, n)
	}
	/* a good fetch clears the failure */
	atomic.StoreInt32(&status, 200)
	if _, err := fetchTradeFlow(db, base.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	tradeFlowState.mu.Lock()
	fail = tradeFlowState.fail
	tradeFlowState.mu.Unlock()
	if fail != "" {
		t.Fatalf("failure not cleared: %q", fail)
	}
}

func tradeFlowGet(t *testing.T, db *sql.DB, now time.Time, query string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	handleTradeFlow(db, func() time.Time { return now })(rec, httptest.NewRequest("GET", "/api/trade-flow"+query, nil))
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func storeFlow(t *testing.T, db *sql.DB, ts int64, buys, sells int64) {
	t.Helper()
	snap := tradeFlowSnapshot{T: ts, FetchedAt: ts + 3}
	for _, name := range tradeFlowWindows {
		b, s := buys, sells
		snap.Windows = append(snap.Windows, tradeFlowWindow{Window: name, Buys: &b, Sells: &s})
	}
	if ok, err := storeTradeFlow(db, snap); err != nil || !ok {
		t.Fatalf("store %d: %v %v", ts, ok, err)
	}
}

func TestTradeFlowEndpoint(t *testing.T) {
	db := tradeFlowDB(t)
	now := time.Unix(1_800_000_000, 0).UTC().Truncate(time.Minute)

	/* nothing stored: an explicit empty state, never null lists */
	code, body := tradeFlowGet(t, db, now, "")
	if code != 200 {
		t.Fatalf("empty: HTTP %d %s", code, body)
	}
	for _, want := range []string{`"latest":null`, `"count":0`, `"history":[]`, `"window":"h1"`, `"hours":24`, `"intervalSeconds":60`,
		`"windows":["m5","m15","m30","h1","h6","h24"]`} {
		if !strings.Contains(body, want) {
			t.Errorf("empty payload misses %s: %s", want, body)
		}
	}

	/* stored out of order; one is older than the default day */
	old := now.Unix() - 25*3600
	for _, ts := range []int64{now.Unix() - 60, old, now.Unix() - 180, now.Unix() - 120} {
		storeFlow(t, db, ts, ts%7, ts%5)
	}
	var p tradeFlowPayload
	code, body = tradeFlowGet(t, db, now, "?window=h6")
	if code != 200 || json.Unmarshal([]byte(body), &p) != nil {
		t.Fatalf("h6: HTTP %d %s", code, body)
	}
	if p.Count != 3 || len(p.History) != 3 {
		t.Fatalf("h6 history: %d rows, want 3 inside the day", len(p.History))
	}
	for i, want := range []int64{now.Unix() - 180, now.Unix() - 120, now.Unix() - 60} {
		h := p.History[i]
		if h.T != want || h.Window != "h6" || i64(h.Buys) != want%7 || i64(h.Sells) != want%5 {
			t.Errorf("history %d: %+v, want t=%d oldest first", i, h, want)
		}
	}
	if p.Latest == nil || p.Latest.T != now.Unix()-60 || p.Latest.FetchedAt != now.Unix()-57 || len(p.Latest.Windows) != len(tradeFlowWindows) {
		t.Fatalf("latest: %+v", p.Latest)
	}
	for i, w := range p.Latest.Windows {
		if w.Window != tradeFlowWindows[i] {
			t.Fatalf("latest window order: %s at %d", w.Window, i)
		}
	}
	/* a longer span reaches the older snapshot */
	code, body = tradeFlowGet(t, db, now, "?hours=168")
	if code != 200 || json.Unmarshal([]byte(body), &p) != nil || p.Count != 4 || p.History[0].T != old || p.Hours != 168 {
		t.Fatalf("week: HTTP %d %s", code, body)
	}
	for _, q := range []string{"?window=d1", "?window=H1", "?hours=0", "?hours=169", "?hours=x"} {
		if code, body := tradeFlowGet(t, db, now, q); code != 400 || !strings.Contains(body, `"error"`) {
			t.Errorf("%s: HTTP %d %s, want 400", q, code, body)
		}
	}
}

// A stored unknown value comes back as null, never as zero.
func TestTradeFlowNullRoundTrip(t *testing.T) {
	db := tradeFlowDB(t)
	snap, err := parseTradeFlow([]byte(`{"data":{"attributes":{"transactions":{"h1":{"buys":3}},"volume_usd":{}}}}`), time.Unix(1_800_000_000, 0))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := storeTradeFlow(db, snap); err != nil {
		t.Fatal(err)
	}
	code, body := tradeFlowGet(t, db, time.Unix(1_800_000_060, 0), "")
	if code != 200 || !strings.Contains(body, `"window":"h1","buys":3,"sells":null,"buyers":null,"sellers":null,"uniqueTraders":null,"volumeUsd":null`) {
		t.Fatalf("null round trip: %s", body)
	}
}

/* a busy-database error shaped like the one modernc sqlite returns (code 5) */
type fakeBusyError struct{ code int }

func (e fakeBusyError) Error() string { return "database is locked (5) (SQLITE_BUSY)" }
func (e fakeBusyError) Code() int     { return e.code }

// A busy write is retried and the retry can land: one attempt plus one per
// delay, no more.
func TestRetryBusyWriteRetriesBusyThenSucceeds(t *testing.T) {
	calls := 0
	stored, err := retryBusyWrite([]time.Duration{time.Millisecond, time.Millisecond}, func() (bool, error) {
		calls++
		if calls < 3 {
			return false, fakeBusyError{5}
		}
		return true, nil
	})
	if err != nil || !stored || calls != 3 {
		t.Fatalf("stored %v err %v calls %d, want a third-try success", stored, err, calls)
	}
}

// Any failure that is not SQLite being busy is returned at once, untouched.
func TestRetryBusyWriteDoesNotRetryOtherFailures(t *testing.T) {
	want := errors.New("no such table: trade_flow")
	calls := 0
	stored, err := retryBusyWrite([]time.Duration{time.Millisecond, time.Millisecond}, func() (bool, error) {
		calls++
		return false, want
	})
	if !errors.Is(err, want) || stored || calls != 1 {
		t.Fatalf("stored %v err %v calls %d, want the first error at once", stored, err, calls)
	}
}

// A lock that never clears is a returned error after the bounded attempts,
// never a silent drop and never an endless loop.
func TestRetryBusyWriteGivesUpBounded(t *testing.T) {
	calls := 0
	start := time.Now()
	stored, err := retryBusyWrite([]time.Duration{time.Millisecond, time.Millisecond}, func() (bool, error) {
		calls++
		return false, fakeBusyError{6}
	})
	if err == nil || stored || calls != 3 {
		t.Fatalf("stored %v err %v calls %d, want the busy error after 3 attempts", stored, err, calls)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("took %s, want a bounded wait", d)
	}
}

// A cold boot has several writers on one SQLite file, and SQLite refuses a
// write that upgrades a read transaction after another writer committed. The
// first snapshot must wait that out instead of losing the minute.
func TestStoreTradeFlowRetryWaitsOutConcurrentWriter(t *testing.T) {
	old := tradeFlowStoreRetryDelays
	tradeFlowStoreRetryDelays = []time.Duration{300 * time.Millisecond}
	t.Cleanup(func() { tradeFlowStoreRetryDelays = old })

	path := filepath.Join(t.TempDir(), "flow.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := ensureTradeFlowSchema(db); err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	held, err := other.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := held.Exec(`INSERT INTO trade_flow (ts, win, fetched_at) VALUES (1, 'h1', 1)`); err != nil {
		t.Fatal(err)
	}

	now := time.Unix(1_800_000_000, 0)
	snap := tradeFlowSnapshot{T: now.Unix(), FetchedAt: now.Unix()}
	for _, name := range tradeFlowWindows {
		snap.Windows = append(snap.Windows, tradeFlowWindow{Window: name})
	}
	/* the setup reproduces the lost write: without the retry the store fails */
	if _, err := storeTradeFlow(db, snap); err == nil || !isBusyDB(err) {
		t.Fatalf("store while the file is held: err %v, want a busy error", err)
	}
	type result struct {
		stored bool
		err    error
	}
	done := make(chan result, 1)
	go func() {
		stored, err := storeTradeFlowRetry(db, snap)
		done <- result{stored, err}
	}()
	/* let the first attempt meet the held file, then let the writer finish */
	time.Sleep(100 * time.Millisecond)
	if err := held.Rollback(); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if r.err != nil || !r.stored {
			t.Fatalf("stored %v err %v, want the snapshot kept after the retry", r.stored, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("storeTradeFlowRetry did not finish")
	}
	if snaps, rows := countTradeFlow(t, db); snaps != 1 || rows != len(tradeFlowWindows) {
		t.Fatalf("stored %d snapshots %d rows, want 1 and %d", snaps, rows, len(tradeFlowWindows))
	}
}

// Both trade-flow callers start their cooldown when the answer arrived: a slow
// 429 must not shorten its own Retry-After by the response time.
func TestTradeFlowCooldownsStartAtAnswerArrival(t *testing.T) {
	restCooldowns.reset()
	t.Cleanup(restCooldowns.reset)
	const delay = 300 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"rate limited"}`))
	}))
	t.Cleanup(srv.Close)
	oldFlow, oldTrades := tradeFlowURL, tradeFlowTradesURL
	tradeFlowURL = srv.URL + "/flow"
	tradeFlowTradesURL = srv.URL + "/trades"
	t.Cleanup(func() { tradeFlowURL, tradeFlowTradesURL = oldFlow, oldTrades })

	fillStart := time.Unix(1_700_100_000, 0)

	start := time.Now()
	err := fetchPoolTrades(fillStart)
	var rl *restRateLimitedError
	if !errors.As(err, &rl) || !rl.Fresh {
		t.Fatalf("pool trades: err = %v, want a fresh rate limit", err)
	}
	if d := rl.Until.Sub(start); d < 60*time.Second+delay/2 {
		t.Fatalf("pool trades cooldown starts %v after the request, before the %v answer", d, delay)
	}

	restCooldowns.reset()
	db := tradeFlowDB(t)
	start = time.Now()
	var rl2 *restRateLimitedError
	if _, err := fetchTradeFlow(db, fillStart); !errors.As(err, &rl2) || !rl2.Fresh {
		t.Fatalf("trade flow: err = %v, want a fresh rate limit", err)
	}
	if d := rl2.Until.Sub(start); d < 60*time.Second+delay/2 {
		t.Fatalf("trade flow cooldown starts %v after the request, before the %v answer", d, delay)
	}
}
