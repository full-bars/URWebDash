package main

// Warm pool and rate-limit tests. Every connection here is an in-memory fake:
// no socket is opened and no live endpoint is reached. REST answers come from
// local httptest servers.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

/* fakeConn answers JSON-RPC calls from a table, per method */
type fakeConn struct {
	mu      sync.Mutex
	replies map[string]rpcReply
	calls   []string
	pings   int
	closed  bool
	pingErr error
}

func (c *fakeConn) call(method string, params []any, out any) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("use of closed connection")
	}
	c.calls = append(c.calls, method)
	r, ok := c.replies[method]
	if !ok {
		return errors.New("no reply for " + method)
	}
	if r.err != nil {
		e := *r.err
		return &e
	}
	if out == nil {
		return nil
	}
	b, _ := json.Marshal(r.result)
	return json.Unmarshal(b, out)
}

func (c *fakeConn) ping() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pings++
	return c.pingErr
}

func (c *fakeConn) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
}

func (c *fakeConn) count(method string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, m := range c.calls {
		if m == method {
			n++
		}
	}
	return n
}

/* fakeNet hands out one fakeConn per dial and counts the dials per endpoint */
type fakeNet struct {
	mu      sync.Mutex
	dials   map[string]int
	conns   map[string][]*fakeConn
	replies map[string]func() map[string]rpcReply
	refuse  map[string]error
}

func newFakeNet() *fakeNet {
	return &fakeNet{dials: map[string]int{}, conns: map[string][]*fakeConn{},
		replies: map[string]func() map[string]rpcReply{}, refuse: map[string]error{}}
}

func (n *fakeNet) dial(_ context.Context, ep rpcEndpoint) (rpcConn, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.dials[ep.URL]++
	if err := n.refuse[ep.URL]; err != nil {
		return nil, err
	}
	r := healthyReplies()
	if f := n.replies[ep.URL]; f != nil {
		r = f()
	}
	c := &fakeConn{replies: r}
	n.conns[ep.URL] = append(n.conns[ep.URL], c)
	return c, nil
}

func (n *fakeNet) dialCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	t := 0
	for _, d := range n.dials {
		t += d
	}
	return t
}

func (n *fakeNet) last(url string) *fakeConn {
	n.mu.Lock()
	defer n.mu.Unlock()
	cs := n.conns[url]
	if len(cs) == 0 {
		return nil
	}
	return cs[len(cs)-1]
}

/*
poolHarness is a pool on fake endpoints with a fake clock. Background

	refills are queued, not run, until the test calls runBG.
*/
type poolHarness struct {
	pool *rpcPool
	net  *fakeNet
	sel  *rpcSelector
	clk  *fakeClock
	eps  []rpcEndpoint
	bgQ  []func()
	logs []string
}

func newPoolHarness(t *testing.T, labels ...string) *poolHarness {
	t.Helper()
	h := &poolHarness{net: newFakeNet(), sel: &rpcSelector{}, clk: newClock()}
	for _, l := range labels {
		h.eps = append(h.eps, ep(l, "fake://"+strings.ReplaceAll(l, " ", "-"), true))
	}
	var mu sync.Mutex
	h.pool = &rpcPool{
		sel:  func() *rpcSelector { return h.sel },
		eps:  func() []rpcEndpoint { return h.eps },
		dial: h.net.dial,
		now:  h.clk.now,
		bg:   func(f func()) { mu.Lock(); h.bgQ = append(h.bgQ, f); mu.Unlock() },
		logf: func(format string, a ...any) {
			mu.Lock()
			defer mu.Unlock()
			h.logs = append(h.logs, strings.TrimSpace(fmt.Sprintf(format, a...)))
		},
	}
	t.Cleanup(h.pool.closeAll)
	return h
}

func (h *poolHarness) runBG() {
	for len(h.bgQ) > 0 {
		f := h.bgQ[0]
		h.bgQ = h.bgQ[1:]
		f()
	}
}

/* warm fills the pool to two and checks it */
func (h *poolHarness) warm(t *testing.T) {
	t.Helper()
	if _, err := h.pool.quote(context.Background()); err != nil {
		t.Fatalf("first quote: %v", err)
	}
	h.runBG()
	st := h.pool.status()
	if st.Active == "" || st.Standby == "" || st.Active == st.Standby || st.Degraded {
		t.Fatalf("pool not warm: %+v", st)
	}
	// Start promotion tests with the ranked endpoint next.
	h.pool.mu.Lock()
	h.pool.lastURL = ""
	h.pool.mu.Unlock()
}

func TestPoolRoundRobinUsesBothWarmConnections(t *testing.T) {
	h := newPoolHarness(t, "A", "B")
	h.warm(t)
	before := h.net.dialCount()
	for _, want := range []string{"A", "B", "A", "B"} {
		q, err := h.pool.quote(context.Background())
		if err != nil || q.Endpoint.Label != want {
			t.Fatalf("quote = %s, %v; want %s", q.Endpoint.Label, err, want)
		}
	}
	if h.net.dialCount() != before {
		t.Fatal("round-robin must reuse both connections")
	}
}

func TestPoolConcurrentRefillAndQuoteKeepDistinctSlots(t *testing.T) {
	h := newPoolHarness(t, "A", "B")
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	h.pool.dial = func(ctx context.Context, e rpcEndpoint) (rpcConn, error) {
		once.Do(func() { close(started); <-release })
		return h.net.dial(ctx, e)
	}
	refilled := make(chan struct{})
	go func() { defer close(refilled); h.pool.refill(context.Background()) }()
	<-started
	quoted := make(chan error, 1)
	go func() { _, err := h.pool.quote(context.Background()); quoted <- err }()
	close(release)
	if err := <-quoted; err != nil {
		t.Fatal(err)
	}
	<-refilled
	st := h.pool.status()
	if st.Active == "" || st.Standby == "" || st.Active == st.Standby || h.net.dialCount() != 2 {
		t.Fatalf("pool = %+v, dials = %d", st, h.net.dialCount())
	}
}

func TestRPCErrorNeverIncludesServerText(t *testing.T) {
	for _, e := range []rpcError{
		{Code: -32000, Message: "synthetic-secret"},
		{Code: 429, Message: "rate limit synthetic-secret"},
	} {
		if strings.Contains(e.Error(), "synthetic-secret") {
			t.Fatal("RPC error exposed server text")
		}
	}
}

func rateLimitedReplies(err *rpcError) func() map[string]rpcReply {
	return func() map[string]rpcReply {
		r := healthyReplies()
		r["state_call"] = rpcReply{err: err}
		return r
	}
}

/* ---------- promotion ---------- */

func TestPoolPrimary429PromotesStandbyWithoutReconnect(t *testing.T) {
	h := newPoolHarness(t, "A", "B", "C")
	h.warm(t)
	st := h.pool.status()
	if st.Active != "A" || st.Standby != "B" {
		t.Fatalf("ranking = %+v, want A active and B standby", st)
	}
	/* the active endpoint now answers with a JSON-RPC rate-limit error */
	h.net.last(h.eps[0].URL).replies["state_call"] = rpcReply{err: &rpcError{Code: -32029, Message: "Too Many Requests"}}
	dialsBefore := h.net.dialCount()
	start := time.Now()
	q, err := h.pool.quote(context.Background())
	took := time.Since(start)
	if err != nil || q.Endpoint.Label != "B" {
		t.Fatalf("quote = %+v, %v; want B", q, err)
	}
	if h.net.dialCount() != dialsBefore {
		t.Fatalf("promotion opened %d new connections, want 0", h.net.dialCount()-dialsBefore)
	}
	if took > 200*time.Millisecond {
		t.Fatalf("promotion took %s, want no delay", took)
	}
	h.sel.mu.Lock()
	ha := *h.sel.health[h.eps[0].URL]
	h.sel.mu.Unlock()
	if !ha.RateLimited || !ha.Down.Equal(h.clk.now().Add(wsRateLimitCooldown)) {
		t.Fatalf("A health = %+v, want rate limited for %s", ha, wsRateLimitCooldown)
	}
	if !h.net.last(h.eps[0].URL).closed {
		t.Fatal("the rate-limited connection must be closed")
	}
	if st := h.pool.status(); st.Active != "B" || st.Standby != "" || !st.Degraded {
		t.Fatalf("after promotion = %+v", st)
	}
	logs := strings.Join(h.logs, "\n")
	if !strings.Contains(logs, "active A rate limited") || !strings.Contains(logs, "promoted standby B") {
		t.Fatalf("promotion not logged as endpoint state:\n%s", logs)
	}
	if strings.Contains(logs, "Too Many Requests") {
		t.Fatalf("log carries the server's response text:\n%s", logs)
	}
}

func TestPoolRefillsToTwoDistinctEndpoints(t *testing.T) {
	h := newPoolHarness(t, "A", "B", "C")
	h.warm(t)
	h.net.last(h.eps[0].URL).replies["state_call"] = rpcReply{err: &rpcError{Code: 429, Message: "rate limit"}}
	if _, err := h.pool.quote(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(h.bgQ) == 0 {
		t.Fatal("a promotion must start a background refill")
	}
	h.runBG()
	st := h.pool.status()
	if st.Active != "B" || st.Standby != "C" || st.Degraded {
		t.Fatalf("after refill = %+v, want B active and C standby", st)
	}
	/* A is in cooldown, so it was not dialled again */
	if h.net.dials[h.eps[0].URL] != 1 {
		t.Fatalf("A dialled %d times, want 1", h.net.dials[h.eps[0].URL])
	}
	/* after A's cooldown, a refill would take it, but the pool is full: no dial */
	h.clk.add(wsRateLimitCooldown + time.Second)
	h.pool.kickRefill()
	h.runBG()
	if h.net.dials[h.eps[0].URL] != 1 {
		t.Fatal("a full pool must not connect another endpoint")
	}
}

func TestPoolBothRateLimitedFallsThroughToREST(t *testing.T) {
	hits := stubFeeds(t, false)
	h := newPoolHarness(t, "A", "B")
	old, oldPool := rpcEndpoints, rpcLivePool
	rpcEndpoints, rpcLivePool = h.eps, h.pool
	t.Cleanup(func() { rpcEndpoints, rpcLivePool = old, oldPool })
	restCooldowns.reset()
	t.Cleanup(restCooldowns.reset)
	h.warm(t)
	for _, e := range h.eps {
		h.net.last(e.URL).replies["state_call"] = rpcReply{err: &rpcError{Code: -32000, Message: "RATE_LIMITED", Data: json.RawMessage(`{"retry_after":17}`)}}
	}
	dialsBefore := h.net.dialCount()
	hitsBefore := *hits
	doc, err := fetchPrice()
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if doc.SourceFamily != sourceGecko || doc.AlphaUSD != 0.98 {
		t.Fatalf("doc = %+v, want the GeckoTerminal quote", doc)
	}
	if !strings.Contains(doc.Fallback, "rate limited") || !strings.Contains(doc.Fallback, "A") || !strings.Contains(doc.Fallback, "B") {
		t.Fatalf("fallback = %q", doc.Fallback)
	}
	if doc.PoolState != "no warm endpoint" {
		t.Fatalf("pool state = %q", doc.PoolState)
	}
	if h.net.dialCount() != dialsBefore {
		t.Fatal("the fall-through must not wait on a new connection")
	}
	/* one CoinGecko answer and one pool quote, each asked once, no retry */
	if *hits-hitsBefore != 2 {
		t.Fatalf("REST requests = %d, want 2", *hits-hitsBefore)
	}
	/* the retry_after in the error data is the cooldown */
	h.sel.mu.Lock()
	for _, e := range h.eps {
		if hh := h.sel.health[e.URL]; !hh.RateLimited || !hh.Down.Equal(h.clk.now().Add(17*time.Second)) {
			t.Errorf("%s health = %+v, want 17s cooldown", e.Label, *hh)
		}
	}
	h.sel.mu.Unlock()
	/* both in cooldown: the background refill finds no candidate and does not wait */
	h.runBG()
	if st := h.pool.status(); st.Active != "" {
		t.Fatalf("pool = %+v, want empty", st)
	}
}

func TestPoolSingleEndpointIsLabelled(t *testing.T) {
	h := newPoolHarness(t, "A", "B")
	h.net.refuse[h.eps[1].URL] = &rpcHandshakeError{Status: 429, RetryAfter: "42"}
	if _, err := h.pool.quote(context.Background()); err != nil {
		t.Fatal(err)
	}
	h.runBG()
	st := h.pool.status()
	if st.Active != "A" || st.Standby != "" || !st.Degraded {
		t.Fatalf("status = %+v", st)
	}
	if got := st.text(); got != "single endpoint A, no warm standby" {
		t.Fatalf("label = %q", got)
	}
	h.sel.mu.Lock()
	hb := *h.sel.health[h.eps[1].URL]
	h.sel.mu.Unlock()
	if !hb.RateLimited || !hb.Down.Equal(h.clk.now().Add(42*time.Second)) {
		t.Fatalf("B health = %+v, want the 42s Retry-After of the refused upgrade", hb)
	}
}

func TestPoolStandbyPingThenLookupEveryFiveMinutes(t *testing.T) {
	h := newPoolHarness(t, "A", "B")
	h.warm(t)
	b := h.net.last(h.eps[1].URL)
	h.pool.tendStandby()
	if b.pings != 1 || b.count("state_call") != 0 {
		t.Fatalf("early tend: pings %d, lookups %d; want a ping only", b.pings, b.count("state_call"))
	}
	h.clk.add(rpcStandbyEvery)
	h.pool.tendStandby()
	if b.count("state_call") != 1 {
		t.Fatalf("after %s the standby must get one real lookup", rpcStandbyEvery)
	}
	h.pool.tendStandby()
	if b.count("state_call") != 1 || b.pings != 2 {
		t.Fatal("the next tend inside five minutes must be a ping again")
	}
	/* a dead standby is dropped and refilled */
	b.pingErr = errors.New("broken pipe")
	h.pool.tendStandby()
	if st := h.pool.status(); st.Standby != "" {
		t.Fatalf("dead standby kept: %+v", st)
	}
	if len(h.bgQ) == 0 {
		t.Fatal("dropping the standby must start a refill")
	}
}

func TestPoolNonRateLimitErrorUsesNormalCooldown(t *testing.T) {
	h := newPoolHarness(t, "A", "B")
	h.warm(t)
	h.net.last(h.eps[0].URL).replies["state_call"] = rpcReply{err: &rpcError{Code: -32000, Message: "Exported method is not found"}}
	q, err := h.pool.quote(context.Background())
	if err != nil || q.Endpoint.Label != "B" {
		t.Fatalf("%+v %v", q, err)
	}
	h.sel.mu.Lock()
	ha := *h.sel.health[h.eps[0].URL]
	h.sel.mu.Unlock()
	if ha.RateLimited || !ha.Down.Equal(h.clk.now().Add(rpcCooldown)) {
		t.Fatalf("A health = %+v, want a plain failure", ha)
	}
}

/* ---------- 429 classification ---------- */

func TestRPCErrorRateLimitDetection(t *testing.T) {
	cases := []struct {
		e    rpcError
		want bool
		cool time.Duration
	}{
		{rpcError{Code: 429, Message: "x"}, true, wsRateLimitCooldown},
		{rpcError{Code: -32005, Message: "Rate limit exceeded"}, true, wsRateLimitCooldown},
		{rpcError{Code: -32000, Message: "RATE_LIMITED"}, true, wsRateLimitCooldown},
		{rpcError{Code: -32000, Message: "server error", Data: json.RawMessage(`"Too many requests, slow down"`)}, true, wsRateLimitCooldown},
		{rpcError{Code: -32000, Message: "busy", Data: json.RawMessage(`{"code":"RATE_LIMITED","retryAfter":9}`)}, true, 9 * time.Second},
		{rpcError{Code: -32000, Message: "State already discarded"}, false, 0},
		{rpcError{Code: -32601, Message: "Method not found"}, false, 0},
	}
	for _, c := range cases {
		got, cool := rpcErrorRateLimit(&c.e)
		if got != c.want || cool != c.cool {
			t.Errorf("%+v: limited %v cool %s, want %v %s", c.e, got, cool, c.want, c.cool)
		}
	}
	/* a rate-limit error is named as such, never as a malformed reply */
	if s := (&rpcError{Code: -32000, Message: "RATE_LIMITED"}).Error(); !strings.Contains(s, "rate limited") {
		t.Fatalf("error text = %q", s)
	}
}

func TestRESTRateLimitDetection(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	hdr := func(v string) http.Header {
		h := http.Header{}
		if v != "" {
			h.Set("Retry-After", v)
		}
		return h
	}
	cases := []struct {
		name   string
		status int
		h      http.Header
		body   string
		want   bool
		cool   time.Duration
	}{
		{"429 bare", 429, hdr(""), "", true, restRateLimitCooldown},
		{"429 seconds", 429, hdr("120"), "", true, 120 * time.Second},
		{"429 http date", 429, hdr(now.Add(90 * time.Second).Format(http.TimeFormat)), "", true, 90 * time.Second},
		{"429 bad header", 429, hdr("soon"), "", true, restRateLimitCooldown},
		/* a hint shorter than one rate window is raised to the floor */
		{"429 one second", 429, hdr("1"), "", true, restRetryFloor},
		{"429 zero seconds", 429, hdr("0"), "", true, restRetryFloor},
		{"429 past date", 429, hdr(now.Add(-time.Minute).Format(http.TimeFormat)), "", true, restRetryFloor},
		{"429 body hint", 429, hdr(""), `{"error":{"code":"RATE_LIMITED","retry_after":3}}`, true, restRetryFloor},
		{"429 at floor", 429, hdr("30"), "", true, 30 * time.Second},
		{"429 above floor", 429, hdr("31"), "", true, 31 * time.Second},
		{"400 RATE_LIMITED", 400, hdr(""), `{"error":{"code":"RATE_LIMITED","message":"slow down"}}`, true, restRateLimitCooldown},
		{"200 coingecko", 200, hdr(""), `{"status":{"error_code":429,"error_message":"You've exceeded the Rate Limit"}}`, true, restRateLimitCooldown},
		{"403 body retry", 403, hdr(""), `{"code":"rate_limited","retry_after":30}`, true, 30 * time.Second},
		{"403 body retry short", 403, hdr(""), `{"code":"rate_limited","retry_after":2}`, true, restRetryFloor},
		{"500 plain", 500, hdr("60"), `{"error":"internal"}`, false, 0},
		{"200 normal", 200, hdr(""), `{"data":{"attributes":{"name":"SN25 / TAO"}}}`, false, 0},
	}
	for _, c := range cases {
		got, cool := restRateLimit(c.status, c.h, []byte(c.body), now)
		if got != c.want || cool != c.cool {
			t.Errorf("%s: limited %v cool %s, want %v %s", c.name, got, cool, c.want, c.cool)
		}
	}
}

func TestGetJSONHonoursRetryAfterWithoutRetrying(t *testing.T) {
	restCooldowns.reset()
	t.Cleanup(restCooldowns.reset)
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)
	var out map[string]any
	err := getJSON(srv.URL+"/x", &out, time.Second)
	var rl *restRateLimitedError
	if !errors.As(err, &rl) || !rl.Fresh {
		t.Fatalf("err = %v, want a fresh rate limit", err)
	}
	if d := time.Until(rl.Until); d < 3590*time.Second || d > 3601*time.Second {
		t.Fatalf("cooldown %s, want the 3600s Retry-After", d)
	}
	/* inside the cooldown: no request at all */
	err = getJSON(srv.URL+"/y", &out, time.Second)
	if !errors.As(err, &rl) || rl.Fresh || hits != 1 {
		t.Fatalf("second call: err %v, hits %d; want a skip with no request", err, hits)
	}
}

// GeckoTerminal answers "Retry-After: 1". A one-second cooldown expires before
// the next poll, so the app re-dials a host that is still limiting. A short
// hint must start a real cooldown, and the next call must not be sent at all.
func TestGetJSONShortRetryAfterStartsRealCooldown(t *testing.T) {
	restCooldowns.reset()
	t.Cleanup(restCooldowns.reset)
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)
	var out map[string]any
	err := getJSON(srv.URL, &out, time.Second)
	var rl *restRateLimitedError
	if !errors.As(err, &rl) || !rl.Fresh {
		t.Fatalf("err = %v, want a fresh rate limit", err)
	}
	if d := time.Until(rl.Until); d < restRetryFloor-5*time.Second || d > restRetryFloor {
		t.Fatalf("cooldown %s, want the %s floor, not the one second hint", d, restRetryFloor)
	}
	err = getJSON(srv.URL+"/again", &out, time.Second)
	if !errors.As(err, &rl) || rl.Fresh || atomic.LoadInt32(&hits) != 1 {
		t.Fatalf("second call: err %v, hits %d; want a skip with no request", err, atomic.LoadInt32(&hits))
	}
}

func TestGetJSONBodyRateLimitOn200(t *testing.T) {
	restCooldowns.reset()
	t.Cleanup(restCooldowns.reset)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"error":{"code":"RATE_LIMITED"}}`))
	}))
	t.Cleanup(srv.Close)
	var out map[string]any
	err := getJSON(srv.URL, &out, time.Second)
	var rl *restRateLimitedError
	if !errors.As(err, &rl) {
		t.Fatalf("err = %v, want rate limited", err)
	}
	if d := time.Until(rl.Until); d < restRateLimitCooldown-5*time.Second || d > restRateLimitCooldown {
		t.Fatalf("cooldown %s, want %s", d, restRateLimitCooldown)
	}
}

func TestArchiveSourcesClassifyHTTP200RateLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"error":{"code":"RATE_LIMITED","message":"synthetic-secret","retry_after":600}}`)
	}))
	defer srv.Close()
	oldBT, oldGecko := bittensorAIBaseURL, ohlcvBaseURL
	bittensorAIBaseURL, ohlcvBaseURL = srv.URL, srv.URL+"/"
	t.Cleanup(func() { bittensorAIBaseURL, ohlcvBaseURL = oldBT, oldGecko })
	now := time.Now()
	window := fillWindow{TF: "5m", Step: 300, From: now.Unix() - 600, To: now.Unix() - 300}
	ask := func() error { return nil }
	cases := []struct {
		source string
		fetch  func() error
	}{
		{sourceBittensorAI, func() error {
			_, err := fetchBittensorAIWindow(srv.Client(), "synthetic-key", window, ask, now)
			return err
		}},
		{sourceTaostats, func() error {
			_, err := taostatsGet(srv.Client(), "synthetic-key", srv.URL, url.Values{}, "test", ask, now)
			return err
		}},
		{sourceGecko, func() error { _, err := fetchGeckoWindow(srv.Client(), window, ask, now); return err }},
	}
	for _, tc := range cases {
		err := tc.fetch()
		var e *sourceFetchError
		if !errors.As(err, &e) || e.Source != tc.source || e.RetryAfter != 600*time.Second || strings.Contains(err.Error(), "synthetic-secret") {
			t.Errorf("%s: expected safe 600s rate-limit error, got %v", tc.source, err)
		}
	}
}

func TestKeyedSourceRateLimitCodeAndDefault(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	mk := func(status int, body string) *http.Response {
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
	}
	if e := classifySourceResponse("taostats", mk(429, ""), now); e.RetryAfter != restRateLimitCooldown {
		t.Fatalf("bare 429 cooldown = %s, want %s", e.RetryAfter, restRateLimitCooldown)
	}
	if e := classifySourceResponse("taostats", mk(400, `{"error":"RATE_LIMITED"}`), now); e.RetryAfter != restRateLimitCooldown || e.Blocked {
		t.Fatalf("RATE_LIMITED body = %+v", e)
	}
	if e := classifySourceResponse("taostats", mk(500, `{"error":"boom"}`), now); e.RetryAfter != 0 {
		t.Fatalf("plain 500 = %+v", e)
	}
}

/* ---------- live tail ---------- */

func TestLiveTailKeepsQuotesApartFromArchive(t *testing.T) {
	liveTail.reset()
	t.Cleanup(liveTail.reset)
	at := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	doc := priceDoc{AlphaUSD: 0.94, Source: "bittensor-rpc (B)", SourceEndpoint: "B", Block: 9, PoolState: "single endpoint B, no warm standby"}
	if !liveTail.add(doc, at) {
		t.Fatal("first quote must append")
	}
	if liveTail.add(doc, at) { /* the same quote served again from cache is not a new point */
		t.Fatal("same timestamp must not append")
	}
	if liveTail.add(doc, at.Add(30*time.Second)) {
		t.Fatal("identical price at a later timestamp must not append")
	}
	if liveTail.add(priceDoc{AlphaUSD: 0}, at.Add(45*time.Second)) {
		t.Fatal("non-positive price must not append")
	}
	pts, lastChecked, lastChanged := liveTail.snapshot()
	if len(pts) != 1 || pts[0].Endpoint != "B" || pts[0].Pool == "" {
		t.Fatalf("tail = %+v", pts)
	}
	if lastChecked != at.Add(30*time.Second).Unix() || lastChanged != at.Unix() {
		t.Fatalf("checked=%d changed=%d, want checked=%d changed=%d", lastChecked, lastChanged, at.Add(30*time.Second).Unix(), at.Unix())
	}
	changed := doc
	changed.AlphaUSD = 0.95
	changed.Block = 10
	if !liveTail.add(changed, at.Add(60*time.Second)) {
		t.Fatal("changed price must append")
	}
	pts, lastChecked, lastChanged = liveTail.snapshot()
	if len(pts) != 2 || pts[1].T-pts[0].T != 60 || pts[1].Close != 0.95 || pts[1].Block != 10 {
		t.Fatalf("tail after change = %+v", pts)
	}
	if lastChecked != at.Add(60*time.Second).Unix() || lastChanged != at.Add(60*time.Second).Unix() {
		t.Fatalf("checked=%d changed=%d after change", lastChecked, lastChanged)
	}
	for i := 0; i < liveTailMax+5; i++ {
		d := doc
		d.AlphaUSD = 1.0 + float64(i)*0.001
		liveTail.add(d, at.Add(time.Duration(100+i)*time.Minute))
	}
	if n := len(liveTail.since(0)); n != liveTailMax {
		t.Fatalf("tail holds %d, want %d", n, liveTailMax)
	}
}
