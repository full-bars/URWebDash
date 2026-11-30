package main

// fetchOHLCV must take part in the shared REST cooldown registry: a host
// already cooling down is not dialled again, and a rate limit this call sees
// starts the cooldown the rest of the process reads. The warmer reaches the
// network only through this function, so these checks cover its dialling too.
// Every answer here comes from a local fixture server.

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

/* point the OHLCV endpoint at a local server and count the requests it gets */
func ohlcvRateLimitServer(t *testing.T, answer http.HandlerFunc) *int32 {
	t.Helper()
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		answer(w, r)
	}))
	t.Cleanup(srv.Close)
	old := ohlcvBaseURL
	ohlcvBaseURL = srv.URL + "/"
	t.Cleanup(func() { ohlcvBaseURL = old })
	return &calls
}

/* one closed hourly candle in the shape the pool endpoint returns */
const ohlcvOnePoint = `{"data":{"attributes":{"ohlcv_list":[[1800000000,0.5,0.6,0.4,0.55,10]]}}}`

// A 429 starts the shared cooldown, and the warmer's next range is skipped
// without a request while the host cools down.
func TestFetchOHLCVRespectsAndFeedsCooldown(t *testing.T) {
	restCooldowns.reset()
	t.Cleanup(restCooldowns.reset)
	sourceTelemetry.reset()
	t.Cleanup(sourceTelemetry.reset)
	calls := ohlcvRateLimitServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(http.StatusTooManyRequests)
	})

	_, err := fetchOHLCV(nil, ohlcvRanges["24h"])
	var rl *restRateLimitedError
	if !errors.As(err, &rl) || !rl.Fresh {
		t.Fatalf("err = %v, want a fresh rate limit", err)
	}
	if d := time.Until(rl.Until); d < 110*time.Second || d > 121*time.Second {
		t.Fatalf("cooldown %s, want the 120s Retry-After", d)
	}

	/* the next range in the warmer's order: no request, just the skip */
	_, err = fetchOHLCV(nil, ohlcvRanges["7d"])
	if !errors.As(err, &rl) || rl.Fresh || atomic.LoadInt32(calls) != 1 {
		t.Fatalf("second range: err %v, calls %d; want a skip with no request", err, atomic.LoadInt32(calls))
	}

	rec, ok := sourceTelemetry.get("rest:geckoterminal")
	if !ok || rec.LatencyKind != "api" || rec.OK || !rec.RateLimited || rec.Host == "" {
		t.Fatalf("telemetry: %+v ok=%v", rec, ok)
	}
}

// A 200 carrying a rate-limit error object (GeckoTerminal does this) also
// feeds the shared cooldown, and its short body hint is floored like a header.
func TestFetchOHLCVBodyRateLimitFeedsCooldown(t *testing.T) {
	restCooldowns.reset()
	t.Cleanup(restCooldowns.reset)
	calls := ohlcvRateLimitServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"error":{"code":"RATE_LIMITED","retry_after":2}}`))
	})

	_, err := fetchOHLCV(nil, ohlcvRanges["30d"])
	var rl *restRateLimitedError
	if !errors.As(err, &rl) || !rl.Fresh {
		t.Fatalf("err = %v, want a fresh rate limit", err)
	}
	if d := time.Until(rl.Until); d < restRetryFloor-5*time.Second || d > restRetryFloor {
		t.Fatalf("cooldown %s, want the %s floor from the short body hint", d, restRetryFloor)
	}
	until, blocked := restCooldowns.blocked(restHost(ohlcvBaseURL), time.Now())
	if !blocked || until.Before(rl.Until.Add(-time.Second)) {
		t.Fatalf("cooldown %v blocked %v, want the registry fed to %v", until, blocked, rl.Until)
	}

	_, err = fetchOHLCV(nil, ohlcvRanges["24h"])
	if !errors.As(err, &rl) || rl.Fresh || atomic.LoadInt32(calls) != 1 {
		t.Fatalf("after body limit: err %v, calls %d; want a skip with no request", err, atomic.LoadInt32(calls))
	}
}

// A good answer still returns the points, sets no cooldown and keeps the real
// latency under the geckoterminal label.
func TestFetchOHLCVSuccessSetsNoCooldown(t *testing.T) {
	restCooldowns.reset()
	t.Cleanup(restCooldowns.reset)
	sourceTelemetry.reset()
	t.Cleanup(sourceTelemetry.reset)
	calls := ohlcvRateLimitServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(ohlcvOnePoint))
	})

	pts, err := fetchOHLCV(nil, ohlcvRanges["24h"])
	if err != nil || len(pts) != 1 || pts[0].Close != 0.55 || pts[0].T != 1800000000 {
		t.Fatalf("pts %v err %v", pts, err)
	}
	if atomic.LoadInt32(calls) != 1 {
		t.Fatalf("calls = %d, want 1", atomic.LoadInt32(calls))
	}
	if _, blocked := restCooldowns.blocked(restHost(ohlcvBaseURL), time.Now()); blocked {
		t.Fatal("a good answer must not start a cooldown")
	}
	rec, ok := sourceTelemetry.get("rest:geckoterminal")
	if !ok || !rec.OK || rec.LatencyKind != "api" || rec.Host == "" || !rec.HasLatency {
		t.Fatalf("telemetry: %+v ok=%v", rec, ok)
	}
}

// The cooldown starts when the answer arrived: a slow 429 must not spend its
// own Retry-After seconds on the wire.
func TestFetchOHLCVCooldownStartsAtAnswerArrival(t *testing.T) {
	restCooldowns.reset()
	t.Cleanup(restCooldowns.reset)
	const delay = 400 * time.Millisecond
	ohlcvRateLimitServer(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	start := time.Now()
	_, err := fetchOHLCV(nil, ohlcvRanges["24h"])
	var rl *restRateLimitedError
	if !errors.As(err, &rl) || !rl.Fresh {
		t.Fatalf("err = %v, want a fresh rate limit", err)
	}
	if d := rl.Until.Sub(start); d < 60*time.Second+delay/2 {
		t.Fatalf("cooldown starts %v after the request, before the %v answer", d, delay)
	}
}

// The gap filler's GeckoTerminal read joins the one cooldown registry in both
// directions: a host the live poller parked is not dialled, and a 429 seen here
// parks the live poller too. A skipped request is a closed gate, not a failure
// of the source.
func TestFetchGeckoWindowJoinsSharedCooldown(t *testing.T) {
	restCooldowns.reset()
	t.Cleanup(restCooldowns.reset)
	window := fillWindow{TF: "1h", Step: 3600, From: 1800000000 - 3*3600, To: 1800000000 - 3*3600}

	calls := ohlcvRateLimitServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"attributes":{"ohlcv_list":[]}}}`))
	})
	var asked int32
	ask := func() error { atomic.AddInt32(&asked, 1); return nil }

	host := restHost(ohlcvBaseURL)
	restCooldowns.set(host, time.Now().Add(5*time.Minute))
	_, err := fetchGeckoWindow(&http.Client{Timeout: 5 * time.Second}, window, ask, time.Now())
	if !errors.Is(err, errGateClosed) {
		t.Fatalf("err = %v, want a closed gate for a cooling host", err)
	}
	if atomic.LoadInt32(calls) != 0 || atomic.LoadInt32(&asked) != 0 {
		t.Fatalf("cooling host dialled: calls=%d ask=%d", atomic.LoadInt32(calls), asked)
	}

	restCooldowns.reset()
	const delay = 400 * time.Millisecond
	rlCalls := ohlcvRateLimitServer(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		w.Header().Set("Retry-After", "90")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	start := time.Now()
	_, err = fetchGeckoWindow(&http.Client{Timeout: 5 * time.Second}, window, func() error { return nil }, time.Now())
	var fe *sourceFetchError
	if !errors.As(err, &fe) || fe.RetryAfter <= 0 {
		t.Fatalf("err = %v, want the 429 as a source fetch error", err)
	}
	if atomic.LoadInt32(rlCalls) != 1 {
		t.Fatalf("calls = %d, want 1", atomic.LoadInt32(rlCalls))
	}
	until, blocked := restCooldowns.blocked(restHost(ohlcvBaseURL), time.Now())
	if !blocked || until.Sub(start) < 90*time.Second+delay/2 {
		t.Fatalf("cooldown %v blocked=%v, want 90s from the %v answer", until, blocked, delay)
	}
}
