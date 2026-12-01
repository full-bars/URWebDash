package main

import (
	"bytes"
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Taostats allows 5 requests per minute. These tests check the per-install
// rolling minute budget against local fixtures only.

const tsKey = "tao-key:sig"

/* raiseDailyBudget lifts the daily budget so only the minute budget is tested */
func raiseDailyBudget(t *testing.T) {
	t.Helper()
	setDailyCap(t, sourceBittensorAI, 1000)
	setDailyCap(t, sourceTaostats, 1000)
}

/*
setDailyCap overrides one source's daily allowance for a test, and restores

	it when the test ends
*/
func setDailyCap(t *testing.T, source string, n int) {
	t.Helper()
	old, had := sourceDailyBudget[source]
	sourceDailyBudget[source] = n
	t.Cleanup(func() {
		if had {
			sourceDailyBudget[source] = old
			return
		}
		delete(sourceDailyBudget, source)
	})
}

func logRequests(t *testing.T, db *sql.DB, source string, at time.Time, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if err := recordSourceRequest(db, source, at); err != nil {
			t.Fatal(err)
		}
	}
}

/* geckoHourReply serves one hourly GeckoTerminal row for the asked interval */
func geckoHourReply(r *http.Request) (int, http.Header, []byte) {
	var before int64
	fmt.Sscan(r.URL.Query().Get("before_timestamp"), &before)
	return 0, nil, []byte(fmt.Sprintf(`{"data":{"attributes":{"ohlcv_list":[[%d,0.61,0.62,0.6,0.615,42]]}}}`, before-3600))
}

// Four requests in the last minute leave room for one more. A Taostats fill
// needs two, so the pool request is the fifth and the TAO/USD request, the
// sixth, is not sent. The run falls through to GeckoTerminal at once.
func TestTaostatsSixthRequestInMinuteSkipped(t *testing.T) {
	hourlyWindow(t)
	raiseDailyBudget(t)
	db := priceArchiveDB(t)
	srv := &sourceServer{ts: taostatsReply(t, "0.002", "400"), gk: geckoHourReply}
	startSourceServer(t, srv)
	storeHours(t, db, allButHours(7)...)
	logRequests(t, db, sourceTaostats, keysNow.Add(-10*time.Second), 4)
	slept := 0
	run, _ := runGapFill(db, priceGapSources(http.DefaultClient, envOf(map[string]string{"TAOSTATS_API_KEY": tsKey}), (&clock{keysNow}).now),
		(&clock{keysNow}).now, func(time.Duration) { slept++ })
	if srv.countPrefix("/ts/v1/subnets/pools/") != 1 || srv.countPrefix("/ts/v1/price/") != 0 || srv.countPrefix("/gk/") != 1 {
		t.Fatalf("requests: %v", srv.paths())
	}
	if !strings.Contains(run.Disabled[sourceTaostats], "per-minute limit of 5") {
		t.Errorf("disabled: %v", run.Disabled)
	}
	if n := sourceRequestsSince(db, sourceTaostats, keysNow.Add(-time.Minute)); n != 5 {
		t.Errorf("%d Taostats requests logged in the minute, want 5", n)
	}
	if p := archiveOf(t, db, map[string]string{"TAOSTATS_API_KEY": tsKey}, "1h"); p.Candles[7].Source != sourceGecko {
		t.Errorf("gap row: %+v", p.Candles[7])
	}
	/* the spacing wait may be paid before a request that the gate then refuses,
	   because the wait must not happen while the shared budget lock is held: one
	   wait per attempted request, and no retry loop */
	if slept > 2 {
		t.Errorf("slept %d times", slept)
	}
}

// The budget is a rolling window: five requests close it for 60 seconds, and
// a request exactly 60 seconds old no longer counts.
func TestTaostatsMinuteBudgetRecovers(t *testing.T) {
	hourlyWindow(t)
	raiseDailyBudget(t)
	db := priceArchiveDB(t)
	logRequests(t, db, sourceTaostats, keysNow, 5)
	for _, c := range []struct {
		after time.Duration
		open  bool
	}{{0, false}, {59 * time.Second, false}, {60 * time.Second, true}} {
		if ok, why := sourceGate(db, sourceTaostats, false, keysNow.Add(c.after)); ok != c.open {
			t.Errorf("+%s: open %v (%s), want %v", c.after, ok, why, c.open)
		}
	}
	/* a refresh does not bypass the minute budget */
	if ok, _ := sourceGate(db, sourceTaostats, true, keysNow.Add(30*time.Second)); ok {
		t.Error("refresh bypassed the minute budget")
	}
	srv := &sourceServer{ts: taostatsReply(t, "0.002", "400")}
	startSourceServer(t, srv)
	storeHours(t, db, allButHours(7)...)
	env := map[string]string{"TAOSTATS_API_KEY": tsKey}
	fillWith(t, db, env, &clock{keysNow.Add(30 * time.Second)})
	if srv.countPrefix("/ts/") != 0 {
		t.Fatalf("asked inside the spent minute: %v", srv.paths())
	}
	fillWith(t, db, env, &clock{keysNow.Add(time.Minute)})
	if srv.countPrefix("/ts/") != 2 {
		t.Fatalf("not asked after the minute: %v", srv.paths())
	}
	if p := archiveOf(t, db, env, "1h"); p.Candles[7].Source != sourceTaostats {
		t.Errorf("gap row: %+v", p.Candles[7])
	}
}

// A 429 from Taostats makes it unavailable for the run: no retry, the
// Retry-After is stored, and GeckoTerminal fills the gap. GeckoTerminal runs on
// its own host here: a Taostats 429 parks the Taostats host in the shared
// registry, and the fixture's one server would otherwise be that same host.
func TestTaostats429FallsThrough(t *testing.T) {
	hourlyWindow(t)
	db := priceArchiveDB(t)
	srv := &sourceServer{
		ts: func(*http.Request) (int, http.Header, []byte) {
			return 429, http.Header{"Retry-After": {"30"}}, []byte(`{"message":"Too Many Requests"}`)
		},
	}
	startSourceServer(t, srv)
	gkHits := atomic.Int32{}
	gk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gkHits.Add(1)
		status, h, body := geckoHourReply(r)
		for k, v := range h {
			w.Header()[k] = v
		}
		if status != 0 {
			w.WriteHeader(status)
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(gk.Close)
	oldGK := ohlcvBaseURL
	ohlcvBaseURL = gk.URL + "/gk/ohlcv/"
	t.Cleanup(func() { ohlcvBaseURL = oldGK })
	storeHours(t, db, allButHours(7, 9)...)
	run := fillWith(t, db, map[string]string{"TAOSTATS_API_KEY": tsKey}, &clock{keysNow})
	if srv.countPrefix("/ts/") != 1 || gkHits.Load() != 2 {
		t.Fatalf("requests: %v gecko=%d", srv.paths(), gkHits.Load())
	}
	if _, off := run.Disabled[sourceTaostats]; !off {
		t.Errorf("taostats not skipped for the run: %v", run.Disabled)
	}
	if st := stateOf(t, db, sourceTaostats); st.State != stateRateLimited || st.Until != keysNow.Unix()+30 {
		t.Errorf("state: %+v", st)
	}
}

// Each install counts only its own requests: a spent budget in one database
// does not close Taostats for another install on the same box.
func TestTaostatsMinuteBudgetPerInstall(t *testing.T) {
	hourlyWindow(t)
	raiseDailyBudget(t)
	dbA, dbB := priceArchiveDB(t), priceArchiveDB(t)
	logRequests(t, dbA, sourceTaostats, keysNow, 5)
	if ok, _ := sourceGate(dbA, sourceTaostats, false, keysNow); ok {
		t.Fatal("install A: budget not spent")
	}
	if ok, why := sourceGate(dbB, sourceTaostats, false, keysNow); !ok {
		t.Fatalf("install B closed by A's requests: %s", why)
	}
	srv := &sourceServer{ts: taostatsReply(t, "0.002", "400")}
	startSourceServer(t, srv)
	storeHours(t, dbB, allButHours(7)...)
	fillWith(t, dbB, map[string]string{"TAOSTATS_API_KEY": tsKey}, &clock{keysNow})
	if srv.countPrefix("/ts/") != 2 {
		t.Errorf("install B requests: %v", srv.paths())
	}
	if n := sourceRequestsSince(dbA, sourceTaostats, keysNow.Add(-time.Minute)); n != 5 {
		t.Errorf("install A log changed: %d", n)
	}
}

// The run log line and the stored state name the limit and the 429, never
// the key.
func TestTaostatsLimitsKeepKeyOutOfLogs(t *testing.T) {
	hourlyWindow(t)
	raiseDailyBudget(t)
	var buf bytes.Buffer
	oldOut, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(oldOut); log.SetFlags(oldFlags) })
	env := map[string]string{"TAOSTATS_API_KEY": tsKey}

	db := priceArchiveDB(t)
	srv := &sourceServer{ts: taostatsReply(t, "0.002", "400"), gk: geckoHourReply}
	startSourceServer(t, srv)
	storeHours(t, db, allButHours(7)...)
	logRequests(t, db, sourceTaostats, keysNow, 4)
	c := &clock{keysNow}
	run, err := runGapFill(db, priceGapSources(http.DefaultClient, envOf(env), c.now), c.now, noSleep)
	logGapFill(run, err)

	db2 := priceArchiveDB(t)
	srv2 := &sourceServer{
		ts: func(*http.Request) (int, http.Header, []byte) {
			return 429, http.Header{"Retry-After": {"30"}}, []byte(`{"message":"Too Many Requests"}`)
		},
		gk: geckoHourReply,
	}
	startSourceServer(t, srv2)
	storeHours(t, db2, allButHours(7)...)
	run, err = runGapFill(db2, priceGapSources(http.DefaultClient, envOf(env), c.now), c.now, noSleep)
	logGapFill(run, err)

	out := buf.String()
	if !strings.Contains(out, "per-minute limit of 5") || !strings.Contains(out, "HTTP 429") {
		t.Errorf("log does not name the limits: %q", out)
	}
	if strings.Contains(out, tsKey) || strings.Contains(out, "tao-key") {
		t.Errorf("key in log: %q", out)
	}
	for _, d := range []*sql.DB{db, db2} {
		var n int
		if err := d.QueryRow(`SELECT count(*) FROM price_source_state WHERE detail LIKE '%tao-key%'`).Scan(&n); err != nil || n != 0 {
			t.Errorf("key stored: %d %v", n, err)
		}
	}
}

// A code or message that merely contains the digits of 429 is not a rate
// limit: a block height or a tx id must not park a healthy host for five
// minutes, and the WebSocket path must not mislabel it either.
func TestRateLimitTokenDoesNotMatchBareDigits(t *testing.T) {
	for _, s := range []string{"429", "http 429", "HTTP 429 Too Many Requests", "code:429", "code429"} {
		if !textIsRateLimit(s) {
			t.Errorf("%q is not recognised as a rate limit", s)
		}
	}
	for _, s := range []string{"4291837", "tx 4291837 not found", "block height 42900000", "orders 4291 sealed", "epoch 142900"} {
		if textIsRateLimit(s) {
			t.Errorf("%q was read as a rate limit", s)
		}
	}

	/* the body classifier reads the same tokens */
	if limited, _, _ := jsonRateLimit([]byte(`{"error":{"message":"tx 4291837 not found"}}`)); limited {
		t.Error("a JSON body naming a tx id was classified as rate limited")
	}
	if limited, _, _ := jsonRateLimit([]byte(`{"errors":[{"status":"429"}]}`)); !limited {
		t.Error("a body carrying status 429 is not rate limited")
	}
	if limited, _, _ := jsonRateLimit([]byte(`{"code":429}`)); !limited {
		t.Error("a numeric 429 code is not rate limited")
	}
	if limited, _, _ := jsonRateLimit([]byte(`{"message":"429 Too Many Requests"}`)); !limited {
		t.Error("a body carrying a 429 message is not rate limited")
	}

	/* and so does the JSON-RPC path */
	if limited, _ := rpcErrorRateLimit(&rpcError{Code: -32000, Message: "block 42900000 is not in the chain"}); limited {
		t.Error("an RPC error naming a block height was classified as rate limited")
	}
	if limited, _ := rpcErrorRateLimit(&rpcError{Code: -32005, Message: "429 Too Many Requests"}); !limited {
		t.Error("an RPC 429 message is not rate limited")
	}
}

// A gap fill must recheck coverage before spending a request: when the history
// warmer stores the whole window during the spacing wait, nothing is sent and
// no budget is charged.
func TestGapFillSkipsWindowFilledDuringTheWait(t *testing.T) {
	db := priceArchiveDB(t)
	hourlyWindow(t)
	now := func() time.Time { return keysNow }
	storeHours(t, db, allButHours(8, 9)...)
	sent := 0
	s := gapSource{name: sourceGecko, refresh: true, maxSlots: 10,
		timeframes: map[string]bool{"1h": true},
		fetch: func(w fillWindow, ask func() error) (fillResult, error) {
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			sent++
			return fillResult{}, nil
		}}
	run := &gapFillRun{Stored: map[string]int{}, Disabled: map[string]string{}, Requests: 1}
	sleep := func(time.Duration) {
		if _, err := storeCandles(db, "1h", 3600, []priceCandle{
			{T: slotH(8), Open: 1, High: 1, Low: 1, Close: 1},
			{T: slotH(9), Open: 1, High: 1, Low: 1, Close: 1},
		}, keysNow); err != nil {
			t.Fatalf("seed during the wait: %v", err)
		}
	}
	if err := fillSourceGaps(db, s, now, sleep, run); err != nil {
		t.Fatal(err)
	}
	if sent != 0 || run.Requests != 1 {
		t.Fatalf("sent=%d requests=%d, want no request for a filled window", sent, run.Requests)
	}
}

// A partly filled window is reranked: the plan is rebuilt from the live gaps,
// so the request asks only for the start still missing and the source's budget
// is not spent on rows the archive holds.
func TestGapFillSplitsPartlyFilledWindow(t *testing.T) {
	db := priceArchiveDB(t)
	hourlyWindow(t)
	now := func() time.Time { return keysNow }
	storeHours(t, db, allButHours(8, 9)...)
	var asked []fillWindow
	s := gapSource{name: sourceGecko, refresh: true, maxSlots: 10,
		timeframes: map[string]bool{"1h": true},
		fetch: func(w fillWindow, ask func() error) (fillResult, error) {
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			asked = append(asked, w)
			return fillResult{Candles: []priceCandle{{T: w.From, Open: 2, High: 2, Low: 2, Close: 2}}}, nil
		}}
	run := &gapFillRun{Stored: map[string]int{}, Disabled: map[string]string{}, Requests: 1}
	seeded := false
	sleep := func(time.Duration) {
		if seeded {
			return
		}
		seeded = true
		if _, err := storeCandles(db, "1h", 3600, []priceCandle{
			{T: slotH(8), Open: 1, High: 1, Low: 1, Close: 1},
		}, keysNow); err != nil {
			t.Fatalf("seed during the wait: %v", err)
		}
	}
	if err := fillSourceGaps(db, s, now, sleep, run); err != nil {
		t.Fatal(err)
	}
	if len(asked) != 1 || asked[0].From != slotH(9) || asked[0].To != slotH(9) {
		t.Fatalf("asked windows %+v, want only the start still missing", asked)
	}
	if n := countCandles(t, db, "1h"); n != 24 {
		t.Fatalf("archive holds %d rows, want the seeded ones and the new one", n)
	}
}
