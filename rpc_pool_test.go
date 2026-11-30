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
	/* when set, every call waits for it or returns the context error */
	stall chan struct{}
}

func (c *fakeConn) call(ctx context.Context, method string, params []any, out any) error {
	c.mu.Lock()
	stall := c.stall
	c.mu.Unlock()
	if stall != nil {
		select {
		case <-stall:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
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

/* stallCalls makes every call on this connection wait until ch is closed */
func (c *fakeConn) stallCalls(ch chan struct{}) {
	c.mu.Lock()
	c.stall = ch
	c.mu.Unlock()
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

/*
gatedFailConn signals when its first call begins, waits for the test, then

	fails it. It makes the moment a lookup is in flight observable, so a test can
	publish a pool slot between two failures.
*/
type gatedFailConn struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *gatedFailConn) call(ctx context.Context, method string, params []any, out any) error {
	c.once.Do(func() { close(c.started) })
	select {
	case <-c.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return &rpcError{Code: -32000, Message: "node down"}
}

func (c *gatedFailConn) ping() error { return nil }
func (c *gatedFailConn) close()      {}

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
	var releaseOnce sync.Once
	releaseDials := func() { releaseOnce.Do(func() { close(release) }) }
	/* register before the goroutines start, so an assertion failure cannot
	   leave a dial blocked and the workers running */
	t.Cleanup(releaseDials)
	h.pool.dial = func(ctx context.Context, e rpcEndpoint) (rpcConn, error) {
		once.Do(func() { close(started); <-release })
		return h.net.dial(ctx, e)
	}
	/* the quote must reach the connect gate of the empty pool before the refill
	   publishes its first slot, or the contested path is never exercised */
	atGate := make(chan struct{})
	var gateOnce sync.Once
	h.pool.onEmptyWait = func() { gateOnce.Do(func() { close(atGate) }) }
	refilled := make(chan struct{})
	go func() { defer close(refilled); h.pool.refill(context.Background()) }()
	waitClosed(t, started, "the first refill dial")
	quoted := make(chan error, 1)
	go func() { _, err := h.pool.quote(context.Background()); quoted <- err }()
	waitClosed(t, atGate, "the quote reaching the connect gate")
	releaseDials()
	select {
	case err := <-quoted:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the quote did not finish")
	}
	waitClosed(t, refilled, "the refill")
	st := h.pool.status()
	if st.Active == "" || st.Standby == "" || st.Active == st.Standby || h.net.dialCount() != 2 {
		t.Fatalf("pool = %+v, dials = %d", st, h.net.dialCount())
	}
}

/* waitClosed fails the test when ch is not closed within a few seconds */
func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("%s did not happen within 3s", what)
	}
}

// A refill blocked in a dial must not publish its socket after closeAll: the
// pool is marked closed before the slots are drained, so the late result is
// rejected and its connection is closed, and a quote on the closed pool
// connects nothing.
func TestPoolCloseRejectsAnInFlightRefill(t *testing.T) {
	h := newPoolHarness(t, "A", "B")
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	var releaseOnce sync.Once
	releaseDial := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseDial)
	h.pool.dial = func(ctx context.Context, e rpcEndpoint) (rpcConn, error) {
		once.Do(func() { close(started); <-release })
		return h.net.dial(ctx, e)
	}
	refilled := make(chan struct{})
	go func() { defer close(refilled); h.pool.refill(context.Background()) }()
	waitClosed(t, started, "the refill dial")
	h.pool.closeAll()
	releaseDial()
	waitClosed(t, refilled, "the refill")
	if st := h.pool.status(); !st.Degraded || st.Active != "" || st.Standby != "" {
		t.Fatalf("pool after close = %+v, want no slot", st)
	}
	conn := h.net.last(h.eps[0].URL)
	if conn == nil {
		t.Fatal("the refill never dialled A")
	}
	conn.mu.Lock()
	closed := conn.closed
	conn.mu.Unlock()
	if !closed {
		t.Fatal("the socket the refill dialled after closeAll was never closed")
	}
	if _, err := h.pool.quote(context.Background()); err == nil {
		t.Fatal("a quote on a closed pool opened a connection")
	}
}

// A standby connected while a lookup runs is tried on the same call: the poll
// must not fall back to REST with a warm endpoint already open.
func TestPoolTriesStandbyPublishedDuringLookup(t *testing.T) {
	h := newPoolHarness(t, "A", "B")
	/* run the refill inline, so it publishes B during the failing lookup */
	h.pool.bg = func(f func()) { f() }
	slotA, err := h.pool.connectOne(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	h.pool.mu.Lock()
	h.pool.slots = append(h.pool.slots, slotA)
	h.pool.mu.Unlock()
	/* A's price read now fails, which drops it and refills from B */
	c := h.net.last(h.eps[0].URL)
	c.mu.Lock()
	c.replies["state_call"] = rpcReply{err: &rpcError{Code: -32000, Message: "node down"}}
	c.mu.Unlock()
	q, err := h.pool.quote(context.Background())
	if err != nil || q.Endpoint.Label != "B" {
		t.Fatalf("quote = %+v, %v; want the standby published during the lookup", q, err)
	}
	if h.net.dialCount() != 2 {
		t.Fatalf("dials = %d, want 2 (no extra connect)", h.net.dialCount())
	}
}

// A standby published between two failures gets its try even when the first
// failure found no new slot: the late-standby attempt stays available until a
// slot is actually appended.
func TestPoolLateStandbyGetsItsTryAfterAFailureFoundNone(t *testing.T) {
	h := newPoolHarness(t, "A", "B", "C")
	h.warm(t)
	a := h.net.last(h.eps[0].URL)
	a.mu.Lock()
	a.replies["state_call"] = rpcReply{err: &rpcError{Code: -32000, Message: "node down"}}
	a.mu.Unlock()

	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	releaseNow := func() { releaseOnce.Do(func() { close(release) }) }
	/* a failed assertion must not leave the quote blocked in the gated call */
	t.Cleanup(releaseNow)
	gated := &gatedFailConn{started: started, release: release}
	h.pool.mu.Lock()
	h.pool.slots[1].conn = gated
	h.pool.mu.Unlock()

	quoted := make(chan struct {
		q   rpcQuote
		err error
	}, 1)
	go func() {
		q, err := h.pool.quote(context.Background())
		quoted <- struct {
			q   rpcQuote
			err error
		}{q, err}
	}()
	/* A is dropped and B's lookup runs while the refill that will publish C is
	   still queued: the late-standby hook already ran and found no new slot */
	waitClosed(t, started, "B's lookup")
	if st := h.pool.status(); st.Active != "B" || st.Standby != "" {
		t.Fatalf("pool = %+v, want B alone while C is unpublished", st)
	}
	h.runBG()
	if st := h.pool.status(); st.Degraded || (st.Active != "C" && st.Standby != "C") {
		t.Fatalf("pool = %+v, want C published as the new standby", st)
	}
	releaseNow()
	select {
	case res := <-quoted:
		if res.err != nil || res.q.Endpoint.Label != "C" {
			t.Fatalf("quote = %+v, %v; want the standby published during the lookup", res.q, res.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the quote did not finish")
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

/* ---------- block rule, refill gate, caller deadline ---------- */

/* setFakeBlock makes this connection report one head */
func setFakeBlock(c *fakeConn, block int64, hash string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.replies["chain_getBlockHash"] = rpcReply{result: hash}
	c.replies["chain_getHeader"] = rpcReply{result: map[string]any{"number": fmt.Sprintf("0x%x", block)}}
}

func testHash(n int64) string { return fmt.Sprintf("0x%064x", n) }

// An endpoint a block behind must not move the live quote back: the other warm
// slot is asked, and when neither slot reaches the last served block the
// previous quote is held with its own block and hash. The same block with a
// new hash is a reorg, accepted once and logged.
func TestPoolRejectsOlderBlockAndAcceptsReorgOnce(t *testing.T) {
	const warmBlock = 0x929e7d
	h := newPoolHarness(t, "A", "B")
	h.warm(t)
	if st := h.pool.status(); st.Active != "A" || st.Standby != "B" {
		t.Fatalf("pool = %+v, want A active and B standby", st)
	}
	a, b := h.net.last(h.eps[0].URL), h.net.last(h.eps[1].URL)

	/* A is one block behind: the quote must come from B */
	setFakeBlock(a, warmBlock-1, testHash(9001))
	setFakeBlock(b, warmBlock, fxBlockHash)
	q, err := h.pool.quote(context.Background())
	if err != nil || q.Endpoint.Label != "B" || q.Block != warmBlock || q.Hash != fxBlockHash {
		t.Fatalf("quote = %+v, %v; want B at block %d", q, err, warmBlock)
	}
	if len(h.pool.slots) != 2 {
		t.Fatalf("a lagging answer dropped a slot: %+v", h.pool.status())
	}

	/* same block, new hash: a reorg, accepted once and logged */
	setFakeBlock(a, warmBlock, testHash(9002))
	setFakeBlock(b, warmBlock-1, testHash(9003))
	q, err = h.pool.quote(context.Background())
	if err != nil || q.Endpoint.Label != "A" || q.Block != warmBlock || q.Hash != testHash(9002) {
		t.Fatalf("reorg quote = %+v, %v; want A with the new hash", q, err)
	}
	logs := strings.Join(h.logs, "\n")
	if !strings.Contains(logs, "reorg at block 9608829") || !strings.Contains(logs, testHash(9002)) {
		t.Fatalf("reorg not logged:\n%s", logs)
	}
	if !strings.Contains(logs, "behind block 9608829") {
		t.Fatalf("the refused older block was not logged:\n%s", logs)
	}

	/* neither slot reaches the last served block: hold the previous quote */
	setFakeBlock(a, warmBlock-1, testHash(9004))
	setFakeBlock(b, warmBlock-1, testHash(9005))
	dials := h.net.dialCount()
	q, err = h.pool.quote(context.Background())
	if err != nil {
		t.Fatalf("a held quote must not be an error: %v", err)
	}
	if q.Endpoint.Label != "A" || q.Block != warmBlock || q.Hash != testHash(9002) {
		t.Fatalf("held quote = %+v; want the previous A quote at block %d", q, warmBlock)
	}
	if h.net.dialCount() != dials {
		t.Fatal("holding the previous quote must not open a connection")
	}
	if len(h.pool.slots) != 2 {
		t.Fatalf("holding must keep both slots: %+v", h.pool.status())
	}
	if !strings.Contains(strings.Join(h.logs, "\n"), "holding the previous quote from block 9608829") {
		t.Fatalf("hold not logged:\n%s", strings.Join(h.logs, "\n"))
	}

	/* the chain moves on again: the next quote is served normally */
	setFakeBlock(b, warmBlock+1, testHash(9006))
	q, err = h.pool.quote(context.Background())
	if err != nil || q.Block != warmBlock+1 || q.Hash != testHash(9006) {
		t.Fatalf("quote after the hold = %+v, %v", q, err)
	}
}

// A quote that arrives while the pool is empty must use the first published
// slot without waiting for the standby connection the refill is opening.
func TestPoolQuoteUsesFirstPublishedSlotDuringRefill(t *testing.T) {
	h := newPoolHarness(t, "A", "B")
	standbyDial := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseDials := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseDials)
	var dials int32
	h.pool.dial = func(ctx context.Context, e rpcEndpoint) (rpcConn, error) {
		if atomic.AddInt32(&dials, 1) == 2 {
			close(standbyDial)
			<-release
		}
		return h.net.dial(ctx, e)
	}
	refilled := make(chan struct{})
	go func() { defer close(refilled); h.pool.refill(context.Background()) }()
	waitClosed(t, standbyDial, "the standby dial")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	quoted := make(chan error, 1)
	go func() { _, err := h.pool.quote(ctx); quoted <- err }()
	select {
	case err := <-quoted:
		if err != nil {
			t.Fatalf("quote while the standby connects: %v", err)
		}
	case <-time.After(2 * time.Second):
		releaseDials()
		t.Fatal("the quote waited behind the standby connect")
	}
	releaseDials()
	waitClosed(t, refilled, "the refill")
	if st := h.pool.status(); st.Active == "" || st.Standby == "" || st.Degraded {
		t.Fatalf("refill did not finish warm: %+v", st)
	}
}

// A quote that saw the empty pool must use the slot a refill publishes while the
// refill still holds the gate to dial the next endpoint. Waiting only for the
// gate would leave the ready connection unused until that dial finishes, and the
// quote would time out into REST.
func TestPoolEmptyQuoteUsesTheFirstPublicationNotTheGate(t *testing.T) {
	h := newPoolHarness(t, "A", "B")
	firstDial := make(chan struct{})
	standbyDial := make(chan struct{})
	releaseFirst := make(chan struct{})
	releaseStandby := make(chan struct{})
	var firstOnce, standbyOnce sync.Once
	relFirst := func() { firstOnce.Do(func() { close(releaseFirst) }) }
	relStandby := func() { standbyOnce.Do(func() { close(releaseStandby) }) }
	/* registered before the goroutines start, so a failed assertion cannot
	   leave a dial blocked */
	t.Cleanup(func() { relFirst(); relStandby() })
	var dials int32
	h.pool.dial = func(ctx context.Context, e rpcEndpoint) (rpcConn, error) {
		switch atomic.AddInt32(&dials, 1) {
		case 1:
			close(firstDial)
			<-releaseFirst
		case 2:
			close(standbyDial)
			<-releaseStandby
		}
		return h.net.dial(ctx, e)
	}
	refilled := make(chan struct{})
	go func() { defer close(refilled); h.pool.refill(context.Background()) }()
	waitClosed(t, firstDial, "the first refill dial")

	/* the quote must observe the empty pool before the refill publishes, and it
	   must reach the wait only after the refill has taken the gate to dial B:
	   that is the ordering in which the first slot is already published */
	atHook := make(chan struct{})
	releaseHook := make(chan struct{})
	var hookOnce, hookReleaseOnce sync.Once
	relHook := func() { hookReleaseOnce.Do(func() { close(releaseHook) }) }
	t.Cleanup(relHook)
	h.pool.onEmptyWait = func() {
		hookOnce.Do(func() { close(atHook) })
		<-releaseHook
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	type quoteResult struct {
		q   rpcQuote
		err error
	}
	quoted := make(chan quoteResult, 1)
	go func() {
		q, err := h.pool.quote(ctx)
		quoted <- quoteResult{q: q, err: err}
	}()
	waitClosed(t, atHook, "the quote seeing the empty pool")

	/* the refill publishes A and holds the gate to dial B, which stays blocked */
	relFirst()
	waitClosed(t, standbyDial, "the standby dial")
	relHook()
	select {
	case res := <-quoted:
		if res.err != nil {
			t.Fatalf("quote while the standby connects: %v", res.err)
		}
		if res.q.Endpoint.Label != "A" {
			t.Fatalf("quote used %q, want the first published slot A", res.q.Endpoint.Label)
		}
	case <-time.After(time.Second):
		t.Fatal("the quote waited behind the standby connect despite a published slot")
	}
	relStandby()
	waitClosed(t, refilled, "the refill")
	if n := h.net.dialCount(); n != 2 {
		t.Fatalf("dials = %d, want 2 (the quote must not open a duplicate connection)", n)
	}
	if st := h.pool.status(); st.Active == "" || st.Standby == "" || st.Degraded {
		t.Fatalf("pool = %+v, want both slots warm", st)
	}
}

// With the pool still empty and a refill holding the gate, a quote must give
// up at its own deadline instead of blocking, and must not cool the endpoint
// down for the caller's deadline. The quote runs in its own goroutine and the
// test waits on an independent timeout: a quote that stops observing ctx would
// otherwise wedge the test at the call and its cleanup would never run.
func TestPoolQuoteHonoursDeadlineWhilePoolIsEmpty(t *testing.T) {
	h := newPoolHarness(t, "A", "B")
	firstDial := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseDials := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseDials)
	var once sync.Once
	h.pool.dial = func(ctx context.Context, e rpcEndpoint) (rpcConn, error) {
		once.Do(func() { close(firstDial) })
		<-release
		return h.net.dial(ctx, e)
	}
	refilled := make(chan struct{})
	go func() { defer close(refilled); h.pool.refill(context.Background()) }()
	waitClosed(t, firstDial, "the first refill dial")

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	type quoteResult struct {
		q   rpcQuote
		err error
	}
	quoted := make(chan quoteResult, 1)
	start := time.Now()
	go func() {
		q, err := h.pool.quote(ctx)
		quoted <- quoteResult{q, err}
	}()
	select {
	case res := <-quoted:
		if res.err == nil || !errors.Is(res.err, context.DeadlineExceeded) {
			t.Fatalf("quote = %v, want the caller deadline", res.err)
		}
		if took := time.Since(start); took > time.Second {
			t.Fatalf("quote waited %s for the connection gate", took)
		}
	case <-time.After(3 * time.Second):
		/* the quote ignored the deadline: unblock it before failing, so the
		   dial guard and this test's cleanup can run */
		releaseDials()
		t.Fatal("quote blocked past the caller's deadline instead of returning")
	}
	h.sel.mu.Lock()
	for url, hs := range h.sel.health {
		if !hs.Down.IsZero() {
			t.Errorf("%s cooled down for the caller's deadline: %+v", url, hs)
		}
	}
	h.sel.mu.Unlock()
	releaseDials()
	waitClosed(t, refilled, "the refill")
}

// A call ended by the caller's deadline closes that connection but does not
// put the endpoint in cooldown, and the standby is not tried after the caller
// has gone.
func TestPoolCallerDeadlineDropsWithoutCooldown(t *testing.T) {
	h := newPoolHarness(t, "A", "B")
	h.warm(t)
	a, b := h.net.last(h.eps[0].URL), h.net.last(h.eps[1].URL)
	stall := make(chan struct{})
	defer close(stall)
	a.stallCalls(stall)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := h.pool.quote(ctx)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("quote = %v, want the caller deadline", err)
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("quote took %s, want the caller's deadline", took)
	}
	if !a.closed {
		t.Fatal("the stalled connection must be closed")
	}
	if b.closed || b.count("state_call") != 0 {
		t.Fatal("the standby must not be tried after the caller's deadline")
	}
	h.sel.mu.Lock()
	ha := h.sel.health[h.eps[0].URL]
	h.sel.mu.Unlock()
	if ha != nil && !ha.Down.IsZero() {
		t.Fatalf("A cooled down for the caller's deadline: %+v", *ha)
	}
	if len(h.pool.slots) != 1 {
		t.Fatalf("slots after the caller's deadline = %d, want the standby only", len(h.pool.slots))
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
	restCooldowns.reset()
	t.Cleanup(restCooldowns.reset)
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
		/* every source is served by this one host here, and a 429 parks the
		   host for the other callers: each case starts from a clear registry */
		restCooldowns.reset()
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
