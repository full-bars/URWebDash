package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// No test may reach a live RPC endpoint: the list is empty for the whole
// package, and a test that needs one points it at a local mock. The run also
// stops when CI has no node, so the JS behaviour tests cannot skip silently.
func TestMain(m *testing.M) {
	rpcEndpoints = nil
	/* t.TempDir is usually under /tmp, which the unit check refuses; the tests
	   for that check put the list back with refusePrivateTmp */
	privateTmpDirs = nil
	if err := requireNodeInCI(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

/* captured live on 2026-11-28 from all six endpoints at block 9608701 */
const (
	fxPriceResult = "0x05743d0000000000" /* 4027397 / 1e9 TAO per alpha */
	fxBlockHash   = "0x18895918cdb1243a011213c1848594464404b3875e37316e19fb4da365a5379d"
	fxBlockNumber = "0x929e7d"
)

/*
rpcReply is what the mock sends for one method: a result, an error, nothing,

	or no result key at all
*/
type rpcReply struct {
	result     any
	err        *rpcError
	silent     bool /* never answer, to force a timeout */
	omitResult bool /* send no "result" key, as a broken server does */
}

type mockRPC struct {
	srv   *httptest.Server
	url   string
	conns int32
	mu    sync.Mutex
	calls []string
	/* params of the state_call, for the pinned-hash check */
	stateCallParams []any
	/* refuse the upgrade with this status and body */
	refuseStatus int
	refuseBody   string
	/* split every reply into two frames with a ping in between */
	fragment bool
	replies  map[string]rpcReply
}

func healthyReplies() map[string]rpcReply {
	return map[string]rpcReply{
		"system_health":      {result: map[string]any{"isSyncing": false, "peers": 40, "shouldHavePeers": true}},
		"chain_getBlockHash": {result: fxBlockHash},
		"chain_getHeader":    {result: map[string]any{"number": fxBlockNumber}},
		"state_call":         {result: fxPriceResult},
	}
}

func newMockRPC(t *testing.T, edit func(m *mockRPC)) *mockRPC {
	t.Helper()
	m := &mockRPC{replies: healthyReplies()}
	if edit != nil {
		edit(m)
	}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&m.conns, 1)
		if m.refuseStatus != 0 {
			w.WriteHeader(m.refuseStatus)
			_, _ = io.WriteString(w, m.refuseBody)
			return
		}
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") || r.Header.Get("Sec-WebSocket-Version") != "13" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + wsGUID))
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " +
			base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n")
		_ = rw.Flush()
		m.serve(rw)
	}))
	t.Cleanup(m.srv.Close)
	m.url = "ws" + strings.TrimPrefix(m.srv.URL, "http")
	return m
}

func (m *mockRPC) serve(rw *bufio.ReadWriter) {
	for {
		op, payload, err := readClientFrame(rw.Reader)
		if err != nil || op == wsOpClose {
			return
		}
		if op == wsOpPong {
			m.mu.Lock()
			m.calls = append(m.calls, "pong:"+string(payload))
			m.mu.Unlock()
			continue
		}
		var req struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		if json.Unmarshal(payload, &req) != nil {
			return
		}
		m.mu.Lock()
		m.calls = append(m.calls, req.Method)
		if req.Method == "state_call" {
			m.stateCallParams = req.Params
		}
		rep, ok := m.replies[req.Method]
		m.mu.Unlock()
		if rep.silent {
			continue
		}
		env := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		switch {
		case !ok:
			env["error"] = map[string]any{"code": -32601, "message": "Method not found"}
		case rep.err != nil:
			env["error"] = rep.err
		case rep.omitResult:
			/* leave the key out entirely */
		default:
			env["result"] = rep.result
		}
		out, _ := json.Marshal(env)
		if m.fragment {
			half := len(out) / 2
			writeServerFrame(rw.Writer, false, wsOpText, out[:half])
			writeServerFrame(rw.Writer, true, wsOpPing, []byte("hi"))
			writeServerFrame(rw.Writer, true, wsOpCont, out[half:])
		} else {
			writeServerFrame(rw.Writer, true, wsOpText, out)
		}
		_ = rw.Flush()
	}
}

func (m *mockRPC) count(method string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, c := range m.calls {
		if c == method {
			n++
		}
	}
	return n
}

/* readClientFrame reads one frame and checks the client masked it, as RFC 6455 requires */
func readClientFrame(r *bufio.Reader) (byte, []byte, error) {
	var h [2]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	if h[1]&0x80 == 0 {
		return 0, nil, errors.New("client frame not masked")
	}
	n := uint64(h[1] & 0x7F)
	switch n {
	case 126:
		var b [2]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return 0, nil, err
		}
		n = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err := io.ReadFull(r, b[:]); err != nil {
			return 0, nil, err
		}
		n = binary.BigEndian.Uint64(b[:])
	}
	var mask [4]byte
	if _, err := io.ReadFull(r, mask[:]); err != nil {
		return 0, nil, err
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(r, p); err != nil {
		return 0, nil, err
	}
	for i := range p {
		p[i] ^= mask[i%4]
	}
	return h[0] & 0x0F, p, nil
}

func writeServerFrame(w *bufio.Writer, fin bool, op byte, p []byte) {
	b0 := op
	if fin {
		b0 |= 0x80
	}
	hdr := []byte{b0}
	switch n := len(p); {
	case n < 126:
		hdr = append(hdr, byte(n))
	case n <= 0xFFFF:
		hdr = append(hdr, 126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	_, _ = w.Write(append(hdr, p...))
}

/* fakeClock is a settable now() for the selector */
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time                  { return c.t }
func (c *fakeClock) add(d time.Duration)             { c.t = c.t.Add(d) }
func newClock() *fakeClock                           { return &fakeClock{t: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)} }
func ep(label, url string, archive bool) rpcEndpoint { return rpcEndpoint{label, url, archive} }

func useRPC(t *testing.T, eps ...rpcEndpoint) {
	t.Helper()
	old, oldSel, oldPool := rpcEndpoints, rpcSel, rpcLivePool
	rpcEndpoints, rpcSel = eps, &rpcSelector{}
	/* a fresh pool per test, with the refill run inline, so no socket or
	   goroutine outlives the test that opened it */
	pool := newRPCPool()
	pool.bg = func(f func()) { f() }
	pool.logf = func(string, ...any) {}
	rpcLivePool = pool
	t.Cleanup(func() {
		pool.closeAll()
		rpcEndpoints, rpcSel, rpcLivePool = old, oldSel, oldPool
	})
}

/* ---------- newest quote preference ---------- */

func TestFetchPricePrefersChainQuote(t *testing.T) {
	hits := stubFeeds(t, false)
	m := newMockRPC(t, nil)
	useRPC(t, ep("openTensor archive", m.url, true))
	doc, err := fetchPrice()
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if doc.SourceFamily != sourceBittensorRPC || doc.Source != "bittensor-rpc (openTensor archive)" || doc.SourceEndpoint != "openTensor archive" {
		t.Fatalf("source = %q / %q / %q", doc.SourceFamily, doc.Source, doc.SourceEndpoint)
	}
	if doc.AlphaTAO != 0.004027397 || doc.Block != 0x929e7d {
		t.Fatalf("alpha_tao %v block %d", doc.AlphaTAO, doc.Block)
	}
	if want := 0.004027397 * 233.5; math.Abs(doc.AlphaUSD-want) > 1e-12 || doc.TAOUSD != 233.5 || doc.TAOUSDSource != "coingecko" {
		t.Fatalf("usd %v tao %v (%s)", doc.AlphaUSD, doc.TAOUSD, doc.TAOUSDSource)
	}
	if doc.FX["EUR"] == 0 || doc.Fallback != "" {
		t.Fatalf("fx %v fallback %q", doc.FX, doc.Fallback)
	}
	/* the chain quote is preferred: the GeckoTerminal pool is not asked at all */
	if got := *hits; got != 1 {
		t.Fatalf("feed hits = %d, want 1 (fx only)", got)
	}
	if atomic.LoadInt32(&m.conns) != 1 {
		t.Fatalf("connections = %d, want one per refresh", atomic.LoadInt32(&m.conns))
	}
	/* the price is read at the same pinned block the number came from */
	p := m.stateCallParams
	if len(p) != 3 || p[0] != "SwapRuntimeApi_current_alpha_price" || p[1] != "0x1900" || p[2] != fxBlockHash {
		t.Fatalf("state_call params = %v", p)
	}
}

func TestDecodeAlphaPrice(t *testing.T) {
	if got, err := decodeAlphaPrice(fxPriceResult); err != nil || got != 0.004027397 {
		t.Fatalf("fixture: %v %v", got, err)
	}
	for _, bad := range []string{"0x", "0x0574", "0x05743d000000000000", "zz", "0x0000000000000000", "0x00ca9a3b00000000"} {
		if _, err := decodeAlphaPrice(bad); err == nil {
			t.Errorf("%q decoded, want an error", bad)
		}
	}
	if scaleU16(25) != "0x1900" {
		t.Fatalf("netuid encoding = %s", scaleU16(25))
	}
}

/* ---------- clean fall-through, malformed state, timeout ---------- */

func TestFetchPriceFallsThroughToGecko(t *testing.T) {
	stubFeeds(t, false)
	m := newMockRPC(t, func(m *mockRPC) {
		m.replies["state_call"] = rpcReply{err: &rpcError{Code: -32000, Message: "Exported method SwapRuntimeApi_current_alpha_price is not found"}}
	})
	useRPC(t, ep("openTensor archive", m.url, true))
	doc, err := fetchPrice()
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if doc.SourceFamily != sourceGecko || doc.Source != "geckoterminal pool 0-25" || doc.AlphaUSD != 0.98 {
		t.Fatalf("fallback doc = %+v", doc)
	}
	if !strings.Contains(doc.Fallback, "openTensor archive") || !strings.Contains(doc.Fallback, "not found") {
		t.Fatalf("fallback reason = %q", doc.Fallback)
	}
	if doc.FX["EUR"] == 0 {
		t.Fatal("the CoinGecko answer fetched for RPC must be reused for the fallback quote")
	}
}

func TestFetchPriceWithoutTAOUSDSkipsChain(t *testing.T) {
	stubFeeds(t, true)
	m := newMockRPC(t, nil)
	useRPC(t, ep("openTensor archive", m.url, true))
	doc, err := fetchPrice()
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if doc.SourceFamily != sourceGecko || !strings.Contains(doc.Fallback, "no TAO/USD rate") {
		t.Fatalf("doc = %+v", doc)
	}
	if atomic.LoadInt32(&m.conns) != 0 {
		t.Fatal("no socket may be opened when the chain price cannot be converted")
	}
}

func TestMalformedStateTriesNextEndpoint(t *testing.T) {
	for name, edit := range map[string]func(m *mockRPC){
		"short result":  func(m *mockRPC) { m.replies["state_call"] = rpcReply{result: "0x0574"} },
		"not hex":       func(m *mockRPC) { m.replies["state_call"] = rpcReply{result: "price"} },
		"zero price":    func(m *mockRPC) { m.replies["state_call"] = rpcReply{result: "0x0000000000000000"} },
		"result object": func(m *mockRPC) { m.replies["state_call"] = rpcReply{result: map[string]any{"x": 1}} },
		"null hash":     func(m *mockRPC) { m.replies["chain_getBlockHash"] = rpcReply{result: nil} },
		"bad number":    func(m *mockRPC) { m.replies["chain_getHeader"] = rpcReply{result: map[string]any{"number": "nine"}} },
		"syncing node": func(m *mockRPC) {
			m.replies["system_health"] = rpcReply{result: map[string]any{"isSyncing": true, "peers": 3}}
		},
		"no peers": func(m *mockRPC) {
			m.replies["system_health"] = rpcReply{result: map[string]any{"peers": 0, "shouldHavePeers": true}}
		},
		"missing result":    func(m *mockRPC) { m.replies["state_call"] = rpcReply{omitResult: true} },
		"null health":       func(m *mockRPC) { m.replies["system_health"] = rpcReply{result: nil} },
		"block number junk": func(m *mockRPC) { m.replies["chain_getHeader"] = rpcReply{result: map[string]any{"number": "0x64z"}} },
	} {
		t.Run(name, func(t *testing.T) {
			bad := newMockRPC(t, edit)
			good := newMockRPC(t, nil)
			clk := newClock()
			sel := &rpcSelector{}
			eps := []rpcEndpoint{ep("openTensor archive", bad.url, true), ep(taostatsRPCLabel, good.url, false)}
			q, err := fetchRPCQuote(context.Background(), sel, eps, clk.now)
			if err != nil {
				t.Fatalf("want the next endpoint to answer: %v", err)
			}
			if q.Endpoint.Label != taostatsRPCLabel || rpcSourceLabel(q.Endpoint.Label) != "taostats-rpc" {
				t.Fatalf("answered by %q", q.Endpoint.Label)
			}
			if bad.count("state_call") > 0 && name == "null hash" {
				t.Fatal("a null block hash must never reach state_call (it would read head state)")
			}
			/* the bad endpoint sits out its cooldown */
			if c := sel.candidates(rpcTaskLive, eps, clk.now()); len(c) != 1 || c[0].URL != good.url {
				t.Fatalf("candidates after failure = %v", c)
			}
		})
	}
}

// A missing result key is reported as such, and a null health answer is not a
// healthy node.
func TestWSReportsMissingResultAndNullHealth(t *testing.T) {
	m := newMockRPC(t, func(m *mockRPC) {
		m.replies["system_health"] = rpcReply{omitResult: true}
	})
	c, err := wsDial(context.Background(), m.url, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()
	var h rpcSystemHealth
	err = c.call(context.Background(), "system_health", nil, &h)
	if err == nil || !strings.Contains(err.Error(), "reply has no result") {
		t.Fatalf("err = %v, want the missing-result error", err)
	}

	null := newMockRPC(t, func(m *mockRPC) { m.replies["system_health"] = rpcReply{result: nil} })
	c2, err := wsDial(context.Background(), null.url, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.close()
	if _, err := checkHealth(context.Background(), c2); err == nil || !strings.Contains(err.Error(), "null result") {
		t.Fatalf("null health err = %v", err)
	}
}

func TestRPCTimeoutFallsThrough(t *testing.T) {
	old := rpcTimeout
	rpcTimeout = 150 * time.Millisecond
	t.Cleanup(func() { rpcTimeout = old })
	silent := newMockRPC(t, func(m *mockRPC) { m.replies["system_health"] = rpcReply{silent: true} })
	good := newMockRPC(t, nil)
	clk := newClock()
	sel := &rpcSelector{}
	eps := []rpcEndpoint{ep("openTensor archive", silent.url, true), ep("OnFinality", good.url, true)}
	start := time.Now()
	q, err := fetchRPCQuote(context.Background(), sel, eps, clk.now)
	if err != nil || q.Endpoint.Label != "OnFinality" {
		t.Fatalf("quote %+v err %v", q, err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("timeout took %s", took)
	}
	sel.mu.Lock()
	h := sel.health[silent.url]
	sel.mu.Unlock()
	if !h.Down.Equal(clk.now().Add(rpcCooldown)) || !strings.Contains(h.LastErr, "timeout") {
		t.Fatalf("silent endpoint health = %+v", h)
	}
}

// The per-call timeout is a ceiling, not the budget: a caller deadline that
// comes first ends the call, and the error names the caller's deadline.
func TestWSCallStopsAtContextDeadline(t *testing.T) {
	old := rpcTimeout
	rpcTimeout = 10 * time.Second
	t.Cleanup(func() { rpcTimeout = old })
	m := newMockRPC(t, func(m *mockRPC) { m.replies["chain_getBlockHash"] = rpcReply{silent: true} })
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	c, err := wsDial(ctx, m.url, rpcTimeout)
	if err != nil {
		t.Fatal(err)
	}
	defer c.close()
	start := time.Now()
	var out string
	err = c.call(ctx, "chain_getBlockHash", nil, &out)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the caller deadline", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("call took %s with a 150ms context and a %s per-call timeout", took, rpcTimeout)
	}
}

func TestRateLimitAnd1010CoolDown(t *testing.T) {
	limited := newMockRPC(t, func(m *mockRPC) { m.refuseStatus = http.StatusTooManyRequests })
	blocked := newMockRPC(t, func(m *mockRPC) {
		m.refuseStatus, m.refuseBody = http.StatusForbidden, "error code: 1010"
	})
	clk := newClock()
	sel := &rpcSelector{}
	eps := []rpcEndpoint{ep("openTensor archive", limited.url, true), ep("OnFinality", blocked.url, true)}
	_, err := fetchRPCQuote(context.Background(), sel, eps, clk.now)
	if err == nil || !strings.Contains(err.Error(), "HTTP 429") || !strings.Contains(err.Error(), "Cloudflare 1010") {
		t.Fatalf("err = %v", err)
	}
	/* a 429 upgrade with no Retry-After cools down for wsRateLimitCooldown,
	   the 1010 block for the longer rpcCooldown */
	sel.mu.Lock()
	hl, hb := *sel.health[limited.url], *sel.health[blocked.url]
	sel.mu.Unlock()
	if !hl.RateLimited || !hl.Down.Equal(clk.now().Add(wsRateLimitCooldown)) {
		t.Fatalf("429 health = %+v", hl)
	}
	if hb.RateLimited || !hb.Down.Equal(clk.now().Add(rpcCooldown)) {
		t.Fatalf("1010 health = %+v", hb)
	}
	/* inside both cooldowns: no connection at all, an immediate fall-through */
	clk.add(wsRateLimitCooldown - time.Second)
	if _, err := fetchRPCQuote(context.Background(), sel, eps, clk.now); err == nil || !strings.Contains(err.Error(), "cooldown") {
		t.Fatalf("err in cooldown = %v", err)
	}
	if atomic.LoadInt32(&limited.conns) != 1 || atomic.LoadInt32(&blocked.conns) != 1 {
		t.Fatalf("connections in cooldown: %d, %d", atomic.LoadInt32(&limited.conns), atomic.LoadInt32(&blocked.conns))
	}
	clk.add(2 * time.Second)
	_, _ = fetchRPCQuote(context.Background(), sel, eps, clk.now)
	if n := atomic.LoadInt32(&limited.conns); n != 2 {
		t.Fatalf("after the cooldown the endpoint must be tried again, conns = %d", n)
	}
	if n := atomic.LoadInt32(&blocked.conns); n != 1 {
		t.Fatalf("the 1010 endpoint must still be cooling down, conns = %d", n)
	}
}

func TestAttemptsPerRefreshAreBounded(t *testing.T) {
	var eps []rpcEndpoint
	var mocks []*mockRPC
	for i := 0; i < 5; i++ {
		m := newMockRPC(t, func(m *mockRPC) { m.replies["state_call"] = rpcReply{result: "0x00"} })
		mocks = append(mocks, m)
		eps = append(eps, ep("e"+string(rune('a'+i)), m.url, false))
	}
	if _, err := fetchRPCQuote(context.Background(), &rpcSelector{}, eps, newClock().now); err == nil {
		t.Fatal("want an error")
	}
	total := int32(0)
	for _, m := range mocks {
		total += atomic.LoadInt32(&m.conns)
	}
	if total != int32(rpcMaxAttempts) {
		t.Fatalf("connections = %d, want %d", total, rpcMaxAttempts)
	}
}

func TestPriceRPCOff(t *testing.T) {
	t.Setenv("PRICE_RPC", "off")
	m := newMockRPC(t, nil)
	if _, err := fetchRPCQuote(context.Background(), &rpcSelector{}, []rpcEndpoint{ep("x", m.url, true)}, newClock().now); err == nil || atomic.LoadInt32(&m.conns) != 0 {
		t.Fatalf("err %v conns %d", err, atomic.LoadInt32(&m.conns))
	}
	if st := rpcSourceState(time.Now()); st.State != stateUnavailable {
		t.Fatalf("state = %+v", st)
	}
}

/* ---------- endpoint selection ---------- */

func TestProbeAtMostOncePerTTLAndSticky(t *testing.T) {
	a := newMockRPC(t, nil)
	b := newMockRPC(t, nil)
	clk := newClock()
	sel := &rpcSelector{}
	eps := []rpcEndpoint{ep("openTensor archive", a.url, true), ep("OnFinality", b.url, true)}
	for i := 0; i < 2; i++ { /* round one measures each endpoint once, on use */
		if _, err := fetchRPCQuote(context.Background(), sel, eps, clk.now); err != nil {
			t.Fatal(err)
		}
		clk.add(time.Minute)
	}
	if a.count("system_health") != 1 || b.count("system_health") != 1 {
		t.Fatalf("health calls %d %d", a.count("system_health"), b.count("system_health"))
	}
	/* B measured much faster: it becomes the sticky choice */
	sel.noteProbe(a.url, 400*time.Millisecond, clk.now())
	sel.noteProbe(b.url, 90*time.Millisecond, clk.now())
	for i := 0; i < 5; i++ {
		q, err := fetchRPCQuote(context.Background(), sel, eps, clk.now)
		if err != nil || q.Endpoint.URL != b.url {
			t.Fatalf("refresh %d used %q (%v)", i, q.Endpoint.Label, err)
		}
		clk.add(time.Minute)
	}
	if a.count("system_health") != 1 || b.count("system_health") != 1 {
		t.Fatal("a fresh measurement must not be taken again")
	}
	/* stale: the next use measures again */
	clk.add(rpcProbeTTL)
	if _, err := fetchRPCQuote(context.Background(), sel, eps, clk.now); err != nil {
		t.Fatal(err)
	}
	if a.count("system_health")+b.count("system_health") != 3 {
		t.Fatal("a stale endpoint must be measured on its next use")
	}
}

// A node that reports itself syncing still times its health call. That RTT is
// not a fresh probe: recording it would skip the health check for rpcProbeTTL,
// so the next attempt after the cooldown would accept a price from a node that
// never passed.
func TestFailedHealthCheckIsNotAFreshProbe(t *testing.T) {
	syncing := newMockRPC(t, func(m *mockRPC) {
		m.replies["system_health"] = rpcReply{result: map[string]any{"isSyncing": true, "peers": 3, "shouldHavePeers": true}}
	})
	clk := newClock()
	sel := &rpcSelector{}
	eps := []rpcEndpoint{ep("syncing", syncing.url, false)}
	if _, err := fetchRPCQuote(context.Background(), sel, eps, clk.now); err == nil {
		t.Fatal("a syncing node must fail the quote")
	}
	if !sel.needsProbe(syncing.url, clk.now()) {
		t.Fatal("a failed health check was recorded as a fresh probe")
	}
	/* past the cooldown, inside the probe TTL: the health check must run again */
	clk.add(rpcCooldown + time.Second)
	if _, err := fetchRPCQuote(context.Background(), sel, eps, clk.now); err == nil {
		t.Fatal("after the cooldown the still-syncing node was trusted without a health check")
	}
	if n := syncing.count("system_health"); n != 2 {
		t.Fatalf("system_health calls = %d, want 2", n)
	}
}

// A health check that passed is a real measurement even when the header or the
// price call after it fails: the next lookup must not repeat it.
func TestPassedHealthProbeSurvivesALaterCallFailure(t *testing.T) {
	m := newMockRPC(t, func(m *mockRPC) {
		m.replies["chain_getBlockHash"] = rpcReply{err: &rpcError{Code: -32000, Message: "node down"}}
	})
	clk := newClock()
	sel := &rpcSelector{}
	if _, err := fetchRPCQuote(context.Background(), sel, []rpcEndpoint{ep("a", m.url, false)}, clk.now); err == nil {
		t.Fatal("the quote must fail on the header call")
	}
	if sel.needsProbe(m.url, clk.now()) {
		t.Fatal("a health check that passed was thrown away with the later failure")
	}
	if n := m.count("system_health"); n != 1 {
		t.Fatalf("system_health calls = %d, want 1", n)
	}
}

// The warm pool's lookup records a probe on the same rule as the one-shot path.
func TestPoolLookupProbeFollowsTheHealthCheck(t *testing.T) {
	h := newPoolHarness(t, "A")
	syncing := healthyReplies()
	syncing["system_health"] = rpcReply{result: map[string]any{"isSyncing": true, "peers": 0, "shouldHavePeers": true}}
	slot := &poolSlot{ep: h.eps[0], conn: &fakeConn{replies: syncing}}
	if _, err := h.pool.lookup(context.Background(), slot); err == nil {
		t.Fatal("a syncing node must fail the lookup")
	}
	if !h.sel.needsProbe(h.eps[0].URL, h.clk.now()) {
		t.Fatal("a failed health check was recorded as a fresh probe")
	}

	headerFail := healthyReplies()
	headerFail["chain_getBlockHash"] = rpcReply{err: &rpcError{Code: -32000, Message: "node down"}}
	slot = &poolSlot{ep: h.eps[0], conn: &fakeConn{replies: headerFail}}
	if _, err := h.pool.lookup(context.Background(), slot); err == nil {
		t.Fatal("the lookup must fail on the header call")
	}
	if h.sel.needsProbe(h.eps[0].URL, h.clk.now()) {
		t.Fatal("a health check that passed was thrown away with the later failure")
	}
}

// A refused upgrade whose body stalls must still yield the refusal: the 429 and
// its Retry-After are the pool's cooldown hint, and reading or draining the body
// first can turn them into the dial's own deadline.
func TestWSRefusalKeepsStatusWhenTheBodyStalls(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		reason string
	}{
		{"429", http.StatusTooManyRequests, "Too Many Requests"},
		{"403", http.StatusForbidden, "Forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			hold := make(chan struct{})
			defer close(hold)
			go func() {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				defer c.Close()
				br := bufio.NewReader(c)
				for {
					line, err := br.ReadString('\n')
					if err != nil {
						return
					}
					if line == "\r\n" {
						break
					}
				}
				/* headers promise a body that never arrives */
				_, _ = fmt.Fprintf(c, "HTTP/1.1 %d %s\r\nRetry-After: 120\r\nContent-Length: 65536\r\n\r\n",
					tc.status, tc.reason)
				<-hold
			}()

			start := time.Now()
			_, err = wsDial(context.Background(), "ws://"+ln.Addr().String(), 2*time.Second)
			took := time.Since(start)
			var he *rpcHandshakeError
			if !errors.As(err, &he) {
				t.Fatalf("err = %v, want the refused upgrade", err)
			}
			if he.Status != tc.status || he.RetryAfter != "120" {
				t.Fatalf("handshake = %+v, want status %d and Retry-After 120", he, tc.status)
			}
			if took > time.Second {
				t.Fatalf("the refusal took %s, want no wait for the stalled body", took)
			}
		})
	}
}

func TestCandidateOrder(t *testing.T) {
	clk := newClock()
	eps := []rpcEndpoint{
		ep("openTensor archive", "a", true), ep("OnFinality", "o", true), ep("BlockMachine", "b", false),
		ep("openTensor finney", "f", false), ep(taostatsRPCLabel, "t", false),
	}
	labels := func(c []rpcEndpoint) string {
		var s []string
		for _, e := range c {
			s = append(s, e.URL)
		}
		return strings.Join(s, ",")
	}
	sel := &rpcSelector{}
	if got := labels(sel.candidates(rpcTaskHistory, eps, clk.now())); got != "a,o" {
		t.Fatalf("history candidates = %s, want archive only", got)
	}
	if got := labels(sel.candidates(rpcTaskLive, eps, clk.now())); got != "a,o,b,f,t" {
		t.Fatalf("unmeasured live order = %s", got)
	}
	for url, ms := range map[string]int{"a": 180, "o": 170, "b": 110, "f": 300, "t": 60} {
		sel.noteProbe(url, time.Duration(ms)*time.Millisecond, clk.now())
	}
	/* t is fastest and nothing else is within the margin (100ms here), so the
	   rest follow by latency */
	if got := labels(sel.candidates(rpcTaskLive, eps, clk.now())); got != "t,b,o,a,f" {
		t.Fatalf("measured live order = %s", got)
	}
	/* archive ones are comparable to each other: the preference order decides */
	if got := labels(sel.candidates(rpcTaskHistory, eps, clk.now())); got != "a,o" {
		t.Fatalf("measured history order = %s", got)
	}
	/* sticky leads while fresh, even when another is a little faster */
	sel.noteSuccess(eps[3], clk.now())
	if got := labels(sel.candidates(rpcTaskLive, eps, clk.now())); !strings.HasPrefix(got, "f,") {
		t.Fatalf("sticky order = %s", got)
	}
	/* a failure drops it into cooldown and clears the sticky choice */
	sel.noteFailure(eps[3], errors.New("boom"), clk.now())
	if got := labels(sel.candidates(rpcTaskLive, eps, clk.now())); got != "t,b,o,a" {
		t.Fatalf("after failure = %s", got)
	}
	/* one stale endpoint leads, so it is measured on the next refresh */
	clk.add(rpcProbeTTL - time.Minute)
	sel.noteProbe("a", 180*time.Millisecond, clk.now().Add(-rpcProbeTTL))
	if got := labels(sel.candidates(rpcTaskLive, eps, clk.now())); !strings.HasPrefix(got, "a,") {
		t.Fatalf("stale first = %s", got)
	}
}

func TestEndpointTableCapabilities(t *testing.T) {
	/* rpcEndpoints is cleared for tests, so read the shipped table from source */
	src, err := os.ReadFile("price_rpc.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`{"openTensor archive", "wss://archive.chain.opentensor.ai:443", true}`,
		`{"OnFinality", "wss://bittensor-finney.api.onfinality.io/public-ws", true}`,
		`{"BlockMachine", "wss://rpc.blockmachine.io", false}`,
		`{"openTensor finney", "wss://entrypoint-finney.opentensor.ai:443", false}`,
		`{"openTensor lite", "wss://lite.chain.opentensor.ai:443", false}`,
		`{taostatsRPCLabel, "wss://openrpc.taostats.io:443", false}`,
		`const rpcHistoryEnabled = false`,
	} {
		if !strings.Contains(string(src), want) {
			t.Errorf("price_rpc.go: missing %s", want)
		}
	}
}

/* ---------- framing ---------- */

func TestWSFragmentedReplyWithPing(t *testing.T) {
	m := newMockRPC(t, func(m *mockRPC) { m.fragment = true })
	q, err := fetchRPCQuote(context.Background(), &rpcSelector{}, []rpcEndpoint{ep("OnFinality", m.url, true)}, newClock().now)
	if err != nil || q.AlphaTAO != 0.004027397 {
		t.Fatalf("quote %+v err %v", q, err)
	}
	if m.count("pong:hi") == 0 {
		t.Fatal("a ping must be answered with a pong carrying its payload")
	}
}

func TestWSRejectsMaskedAndOversizeServerFrames(t *testing.T) {
	for name, frame := range map[string][]byte{
		"masked":   {0x81, 0x80 | 2, 1, 2, 3, 4, 'h', 'i'},
		"oversize": append([]byte{0x81, 127}, binary.BigEndian.AppendUint64(nil, wsMaxMessage+1)...),
		"reserved": {0xC1, 0x00},
	} {
		c := &wsConn{br: bufio.NewReader(strings.NewReader(string(frame)))}
		if _, err := c.readMessage(); err == nil {
			t.Errorf("%s frame accepted", name)
		}
	}
}

/* A control frame is never fragmented and never over 125 bytes (RFC 6455 5.5). */
func TestWSRejectsInvalidControlFrames(t *testing.T) {
	for name, frame := range map[string][]byte{
		"fragmented ping":  {wsOpPing, 0x02, 'h', 'i'},
		"oversize ping":    append([]byte{0x80 | wsOpPing, 126, 0, 200}, make([]byte, 200)...),
		"fragmented close": {wsOpClose, 0x00},
	} {
		c := &wsConn{br: bufio.NewReader(strings.NewReader(string(frame)))}
		_, err := c.readMessage()
		if err == nil || !strings.Contains(err.Error(), "control frame") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

/* A legal ping between frames does not count against the message budget. */
func TestWSControlFrameNotCountedInMessage(t *testing.T) {
	client, server := net.Pipe()
	t.Cleanup(func() { client.Close(); server.Close() })
	go io.Copy(io.Discard, server) /* drains the pong the client writes */
	body := bytes.Repeat([]byte("a"), wsMaxMessage)
	frames := [][]byte{
		serverFrameBytes(false, wsOpText, body),
		serverFrameBytes(true, wsOpPing, []byte("p")),
		serverFrameBytes(true, wsOpCont, nil),
	}
	go func() {
		for _, f := range frames {
			if _, err := server.Write(f); err != nil {
				return
			}
		}
	}()
	c := &wsConn{conn: client, br: bufio.NewReader(client), timeout: 5 * time.Second}
	msg, err := c.readMessage()
	if err != nil || len(msg) != wsMaxMessage {
		t.Fatalf("message of %d bytes: %v", len(msg), err)
	}
}

/* serverFrameBytes builds one unmasked server frame, as a server sends it */
func serverFrameBytes(fin bool, op byte, p []byte) []byte {
	b0 := op
	if fin {
		b0 |= 0x80
	}
	hdr := []byte{b0}
	switch n := len(p); {
	case n < 126:
		hdr = append(hdr, byte(n))
	case n <= 0xFFFF:
		hdr = append(hdr, 126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	return append(hdr, p...)
}

/* wsUpgradeHead writes a valid 101 for the request's key, without the final blank line */
func wsUpgradeHead(r *http.Request) string {
	sum := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + wsGUID))
	return "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " +
		base64.StdEncoding.EncodeToString(sum[:]) + "\r\n"
}

// The upgrade response headers are read before the frame reader's message cap
// applies, so a peer cannot make the dial allocate an unbounded header block.
func TestWSDialCapsUpgradeResponseHeaders(t *testing.T) {
	big := strings.Repeat("a", wsMaxHeaderBytes+1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString(wsUpgradeHead(r) + "X-Big: " + big + "\r\n\r\n")
		_ = rw.Flush()
		time.Sleep(200 * time.Millisecond)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := wsDial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), 10*time.Second)
	if err == nil || !strings.Contains(err.Error(), "response headers over") {
		t.Fatalf("err = %v, want the header cap to refuse the upgrade", err)
	}
}

// The cap covers the headers only: a frame the server sends right behind them
// stays buffered for the frame reader.
func TestWSDialKeepsFramesBufferedBehindTheHeaders(t *testing.T) {
	payload := []byte(`{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString(wsUpgradeHead(r) + "\r\n")
		_, _ = rw.Write(serverFrameBytes(true, wsOpText, payload))
		_ = rw.Flush()
		time.Sleep(200 * time.Millisecond)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, err := wsDial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), 10*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer c.close()
	msg, err := c.readMessage()
	if err != nil || string(msg) != string(payload) {
		t.Fatalf("frame = %q, %v; want the buffered frame read after the headers", msg, err)
	}
}

/* ---------- source labelling, in the page ---------- */

func TestRPCSourceLabels(t *testing.T) {
	for in, want := range map[string]string{
		"openTensor archive": "bittensor-rpc (openTensor archive)",
		"OnFinality":         "bittensor-rpc (OnFinality)",
		"BlockMachine":       "bittensor-rpc (BlockMachine)",
		taostatsRPCLabel:     "taostats-rpc",
	} {
		if got := rpcSourceLabel(in); got != want {
			t.Errorf("%s -> %s, want %s", in, got, want)
		}
	}
}

func TestQuoteSourceReadoutAndCSV(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	code := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){") + funcBody(t, indexHTML, "function mkIso(") +
		funcBody(t, indexHTML, "function mkQuoteSource(") + funcBody(t, indexHTML, "function mkCsv(") +
		funcBody(t, indexHTML, "function quoteFetchedText(")
	runNode(t, node, `
const MK_FIELDS=['source','timeframe','time_utc','open_usd','high_usd','low_usd','close_usd','volume_usd','price_source','interval_state','source_choice','also_stored','trades','endpoint','validation_status','sources_agreed'];
function srcState(){ return 'traded interval'; }
function srcStatus(){ return []; }
function srcAgreeCsv(){ return ''; }
function fmtTime(s){ return s; }
let D={price:{alphaUsd:0.94,taoUsd:233.5,source:'bittensor-rpc (openTensor archive)',sourceFamily:'bittensor-rpc',
  sourceEndpoint:'openTensor archive',block:9608701,alphaTao:0.004027397,taoUsdSource:'coingecko',fetchedAt:'2026-11-28T12:00:00Z'}};
`+code+`
const assert=(ok,msg)=>{ if(!ok){ console.log('FAIL '+msg); process.exit(1);} };
let tip=mkQuoteSource(D.price);
assert(tip.startsWith('Source: bittensor-rpc (openTensor archive)'),tip);
assert(tip.includes('block #9608701')&&tip.includes('TAO/USD from coingecko')&&tip.includes('0.00402740 TAO per alpha'),tip);
const v={source:'archive',rows:[{timeframe:'1h',t:1764316800,open:1,high:1,low:1,close:1,volume:2,source:'bittensor.ai',choice:'',alsoStored:[],trades:3}]};
let rows=mkCsv(v).trim().split('\r\n');
assert(rows.length===3,'rows '+rows.length);
assert(rows[1].startsWith('price-archive,1h,')&&rows[1].includes(',bittensor.ai,'),rows[1]);
assert(rows[2]==='live-quote,,2026-11-28T12:00:00Z,,,,0.94,,bittensor-rpc (openTensor archive),live quote at block #9608701,,,,openTensor archive,,',rows[2]);
assert(quoteFetchedText(D.price.fetchedAt,D.price.source).endsWith('. Source: bittensor-rpc (openTensor archive)'),quoteFetchedText(D.price.fetchedAt,D.price.source));
/* taostats endpoint is named as taostats-rpc */
D.price={...D.price,source:'taostats-rpc',sourceEndpoint:'taostats-rpc'};
assert(mkQuoteSource(D.price).startsWith('Source: taostats-rpc ·'),mkQuoteSource(D.price));
assert(mkCsv(v).includes(',taostats-rpc,live quote at block'),'csv taostats');
/* a GeckoTerminal fallback names the source and the reason */
D.price={alphaUsd:0.98,source:'geckoterminal pool 0-25',sourceFamily:'geckoterminal',fallback:'bittensor-rpc: openTensor archive: timeout',fetchedAt:'2026-11-28T12:00:00Z'};
tip=mkQuoteSource(D.price);
assert(tip==='Source: geckoterminal pool 0-25 · Fallback: bittensor-rpc: openTensor archive: timeout',tip);
assert(mkCsv(v).includes('live-quote,,2026-11-28T12:00:00Z,,,,0.98,,geckoterminal pool 0-25,live quote,'),'csv gecko');
/* no quote, no live row */
D.price={};
assert(mkCsv(v).trim().split('\r\n').length===2,'no quote row');
console.log('ok');
`)
	if !strings.Contains(indexHTML, `id="mk-src" tabindex="0"`) {
		t.Error("the quote source cell must be focusable for its readout")
	}
}

// A peer that accepts TCP but never answers the upgrade must not hold the
// caller until the dial timeout after the caller gives up: the read is
// interrupted, so the pool's connection gate is released too.
func TestWSDialCancellationInterruptsTheUpgrade(t *testing.T) {
	arrived := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		close(arrived)
		<-release
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})
	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := wsDial(ctx, url, 10*time.Second)
		done <- err
	}()
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("the dial never reached the server")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want the caller's cancellation", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("canceling the caller did not interrupt the upgrade read (the dial timeout is 10s)")
	}
}
