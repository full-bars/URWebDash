package main

// The payout cache and its endpoints: a failed points endpoint carries the last
// known figures forward, an older response never replaces a newer one, and
// /api/payout-stats refreshes through the same gate as the startup primer.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

/* clear the cache and the primer gate; put both back afterwards */
func resetPayoutState(t *testing.T) {
	t.Helper()
	clear := func() {
		payoutCacheMu.Lock()
		payoutCache = nil
		payoutCacheTime = time.Time{}
		payoutCacheFetchAt = time.Time{}
		payoutLastError = ""
		payoutLastUpdate = ""
		payoutLastPoints = 0
		payoutCacheMu.Unlock()
		payoutPrimeMu.Lock()
		payoutPrimeLast = time.Time{}
		payoutPrimeInFlight = false
		payoutPrimeMu.Unlock()
	}
	clear()
	t.Cleanup(clear)
}

/* payoutResp builds the fake answer the coordinator would send */
func payoutResp(req *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

/* stubPayoutTransport answers both endpoints of one fetch; h gets the request */
func stubPayoutTransport(t *testing.T, h func(*http.Request) (int, string)) *int32 {
	t.Helper()
	var calls int32
	orig := httpClient.Transport
	t.Cleanup(func() { httpClient.Transport = orig })
	httpClient.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		atomic.AddInt32(&calls, 1)
		status, body := h(req)
		return payoutResp(req, status, body), nil
	})
	return &calls
}

// A failed points endpoint must not turn points and reliability that were
// already correct into zeros: the previous figures are carried forward.
func TestPayoutPointsCarryForwardWhenThePointsEndpointFails(t *testing.T) {
	resetPayoutState(t)
	payoutCacheMu.Lock()
	payoutCache = []payoutRecord{{PaymentID: "p1", TokenAmount: 1, PointsEarned: 2.5, ReliabilityPts: 1.25}}
	payoutCacheTime = time.Now().Add(-10 * time.Minute)
	payoutLastPoints = 2.5
	payoutCacheMu.Unlock()

	stubPayoutTransport(t, func(req *http.Request) (int, string) {
		if strings.HasSuffix(req.URL.Path, "/points") {
			return http.StatusInternalServerError, `{"error":"upstream down"}`
		}
		return http.StatusOK, `{"account_payments":[{"payment_id":"p1","token_amount":2}]}`
	})

	w := httptest.NewRecorder()
	handlePayoutStats("jwt")(w, httptest.NewRequest("GET", "/api/payout-stats", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", w.Code, w.Body.String())
	}
	payoutCacheMu.RLock()
	got := payoutCache
	points := payoutLastPoints
	lastErr := payoutLastError
	payoutCacheMu.RUnlock()
	if len(got) != 1 {
		t.Fatalf("cache = %+v, want the refreshed list", got)
	}
	if got[0].TokenAmount != 2 {
		t.Fatalf("the payment list was not refreshed: %+v", got[0])
	}
	if got[0].PointsEarned != 2.5 || got[0].ReliabilityPts != 1.25 {
		t.Fatalf("points zeroed by a failed points endpoint: %+v", got[0])
	}
	if points != 2.5 {
		t.Fatalf("last points = %v, want the carried 2.5", points)
	}
	/* the points failure is not the payment fetch: the list is fresh and the
	   section says nothing failed */
	if lastErr != "" {
		t.Fatalf("last error = %q, want none", lastErr)
	}
}

// /api/payout-stats refreshes through the primer gate: a stale cache does not
// run one upstream fetch per request, and two requests make one fetch.
func TestPayoutStatsUsesThePrimeGate(t *testing.T) {
	resetPayoutState(t)
	calls := stubPayoutTransport(t, func(req *http.Request) (int, string) {
		if strings.HasSuffix(req.URL.Path, "/points") {
			return http.StatusOK, `{"account_points":[]}`
		}
		return http.StatusOK, `{"account_payments":[{"payment_id":"p1","token_amount":1}]}`
	})

	/* a cold cache fetches once, payments and points */
	handlePayoutStats("jwt")(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/payout-stats", nil))
	if got := atomic.LoadInt32(calls); got != 2 {
		t.Fatalf("cold page load made %d calls, want 2", got)
	}

	/* stale again, inside the primer's 30-second floor: no second fetch */
	payoutCacheMu.Lock()
	payoutCacheTime = time.Now().Add(-10 * time.Minute)
	payoutCacheMu.Unlock()
	handlePayoutStats("jwt")(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/payout-stats", nil))
	if got := atomic.LoadInt32(calls); got != 2 {
		t.Fatalf("a second page load inside the floor made %d calls, want 2", got)
	}

	/* past the floor, the next page load does fetch */
	payoutPrimeMu.Lock()
	payoutPrimeLast = time.Now().Add(-time.Minute)
	payoutPrimeMu.Unlock()
	handlePayoutStats("jwt")(httptest.NewRecorder(), httptest.NewRequest("GET", "/api/payout-stats", nil))
	if got := atomic.LoadInt32(calls); got != 4 {
		t.Fatalf("past the floor the page made %d calls, want 4", got)
	}
}

// payoutCacheID snapshots the first cached payment id. The cache is copied
// under the lock and inspected after it is released: a response that wrongly
// cleared the cache must fail the ordering assertion, not panic while holding
// the read lock and then deadlock the cleanup waiting for the write lock.
func payoutCacheID() string {
	payoutCacheMu.RLock()
	cache := append([]payoutRecord(nil), payoutCache...)
	payoutCacheMu.RUnlock()
	if len(cache) == 0 {
		return ""
	}
	return cache[0].PaymentID
}

// A slow fetch that began earlier must not replace a newer list when it lands.
func TestPayoutCacheKeepsTheNewerResponse(t *testing.T) {
	resetPayoutState(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var openBarrier sync.Once
	releasePrimer := func() { openBarrier.Do(func() { close(release) }) }
	var calls int32
	orig := httpClient.Transport
	t.Cleanup(func() { httpClient.Transport = orig })
	httpClient.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
		n := atomic.AddInt32(&calls, 1)
		if strings.HasSuffix(req.URL.Path, "/points") {
			return payoutResp(req, http.StatusOK, `{"account_points":[]}`), nil
		}
		if n == 1 {
			/* the older fetch: started first, answered last */
			close(entered)
			<-release
			return payoutResp(req, http.StatusOK, `{"account_payments":[{"payment_id":"old","token_amount":1}]}`), nil
		}
		return payoutResp(req, http.StatusOK, `{"account_payments":[{"payment_id":"new","token_amount":2}]}`), nil
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := primePayoutCache("jwt"); err != nil {
			t.Errorf("prime: %v", err)
		}
	}()
	/* the barrier is released once, on every exit path, and the worker is
	   joined before the shared transport is restored: a primer that fails
	   before its first call or an assertion below must not leave it blocked */
	t.Cleanup(func() {
		releasePrimer()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("the primer did not finish after the barrier was released")
		}
	})
	select {
	case <-entered:
	case <-done:
		t.Fatal("the primer finished before its first payment call")
	case <-time.After(5 * time.Second):
		t.Fatal("the primer never reached its first payment call")
	}

	w := httptest.NewRecorder()
	handleRefreshPayout("jwt")(w, httptest.NewRequest("POST", "/api/refresh-payout", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("refresh status = %d: %s", w.Code, w.Body.String())
	}
	if got := payoutCacheID(); got != "new" {
		t.Fatalf("cache = %q after the manual refresh, want new", got)
	}

	releasePrimer()
	<-done
	if got := payoutCacheID(); got != "new" {
		t.Fatalf("the older response replaced the newer list: %q", got)
	}

	/* the other order: the newer fetch started later and lands after the older
	   one, so it must still win */
	payoutCacheMu.Lock()
	payoutCache = nil
	payoutCacheTime = time.Time{}
	payoutCacheFetchAt = time.Time{}
	payoutCacheMu.Unlock()
	base := time.Now().Add(-time.Minute)
	if !storePayoutCache([]payoutRecord{{PaymentID: "a"}}, 1, true, base) {
		t.Fatal("the first fetch was refused")
	}
	if !storePayoutCache([]payoutRecord{{PaymentID: "b"}}, 2, true, base.Add(time.Second)) {
		t.Fatal("a fetch that began later was refused after an earlier one landed")
	}
	if got := payoutCacheID(); got != "b" {
		t.Fatalf("cache = %q, want the later fetch", got)
	}
	if storePayoutCache([]payoutRecord{{PaymentID: "a2"}}, 1, true, base.Add(500*time.Millisecond)) {
		t.Fatal("a fetch that began earlier replaced the newer list")
	}
}

// A fetch whose points call failed carries the figures the cache holds when it
// commits, not the ones it saw when it started: an older refresh that stored a
// real total must not be overwritten by the newer failure's stale snapshot.
func TestPayoutPointsFailureCarriesTheFiguresAtCommit(t *testing.T) {
	resetPayoutState(t)
	base := time.Now().Add(-time.Minute)
	/* the newer fetch started after the older one and aggregates its failed
	   points call before that older fetch has committed its real total */
	failed := []payoutRecord{{PaymentID: "p1"}}
	failedPoints := applyPoints(failed, nil)
	if failedPoints != 0 {
		t.Fatalf("a failed points call aggregated %v", failedPoints)
	}
	if !storePayoutCache([]payoutRecord{{PaymentID: "p1", PointsEarned: 10, ReliabilityPts: 2}}, 10, true, base) {
		t.Fatal("the successful fetch was refused")
	}
	/* now the newer fetch commits; it must carry what the cache holds now */
	if !storePayoutCache(failed, failedPoints, false, base.Add(time.Second)) {
		t.Fatal("the newer fetch was refused")
	}
	payoutCacheMu.RLock()
	got := payoutCache
	points := payoutLastPoints
	payoutCacheMu.RUnlock()
	if len(got) != 1 || got[0].PointsEarned != 10 || got[0].ReliabilityPts != 2 {
		t.Fatalf("points replaced by the failure's stale snapshot: %+v", got)
	}
	if points != 10 {
		t.Fatalf("last points = %v, want the committed 10", points)
	}
}
