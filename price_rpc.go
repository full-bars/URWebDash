package main

// bittensor-rpc: the SN25 alpha price read from the chain itself.
//
// The price is the runtime API SwapRuntimeApi_current_alpha_price(netuid),
// called with state_call at a pinned block. It returns a SCALE u64 that is
// the runtime's own current_price (TAO per alpha) times 1e9, so the balancer
// weights the swap pallet applies are included and nothing is re-derived from
// raw storage. Verified on 2026-11-28 against subtensor 24e1fc7b12ea
// (runtime/src/lib.rs, SwapRuntimeApi impl): all six endpoints below returned
// the same value at head, and the TAO ratio matched GeckoTerminal's pool quote
// within 0.04%. At blocks 3, 10 and 30 days back, the two keyless archives
// agreed with each other and with GeckoTerminal's TAO-denominated hourly
// candles within 0.25%.
//
// History stays OFF (rpcHistoryEnabled). The chain only knows alpha in TAO, and
// the price archive stores USD closes. No chain storage holds TAO/USD for a
// past instant, so a USD history row would need a second, unverified source.
// The archive-capable endpoints are therefore used for the live quote only.
// The TAO price is verified, the USD conversion of a past price is not.
//
// Endpoint notes, measured on 2026-11-28:
//   - BlockMachine answers keyless requests for the newest 100 blocks only
//     (error -32002 on chain_getBlockHash of an older block). A historical
//     call with a missing hash falls back to head state and looks like a
//     success, so BlockMachine is live-only here, and every historical read
//     must pin a validated block hash.
//   - Finney, Lite and Taostats openrpc discard old state ("State already
//     discarded"): live only.

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	sourceBittensorRPC = "bittensor-rpc"
	/* the Taostats endpoint is named on its own, as the owner asked */
	taostatsRPCLabel = "taostats-rpc"
)

/* rpcHistoryEnabled stays false until a verified USD conversion of a past TAO price exists */
const rpcHistoryEnabled = false

type rpcEndpoint struct {
	Label string
	URL   string
	/* Archive: historical state_call works keyless, measured, not assumed */
	Archive bool
}

/*
rpcEndpoints is the preference order. It is a var so tests can point it at a

	local server: TestMain clears it, so no test can reach a live endpoint.
*/
var rpcEndpoints = []rpcEndpoint{
	{"openTensor archive", "wss://archive.chain.opentensor.ai:443", true},
	{"OnFinality", "wss://bittensor-finney.api.onfinality.io/public-ws", true},
	{"BlockMachine", "wss://rpc.blockmachine.io", false},
	{"openTensor finney", "wss://entrypoint-finney.opentensor.ai:443", false},
	{"openTensor lite", "wss://lite.chain.opentensor.ai:443", false},
	{taostatsRPCLabel, "wss://openrpc.taostats.io:443", false},
}

var (
	/* a measurement older than this is stale and is taken again on next use */
	rpcProbeTTL = 30 * time.Minute
	/* an endpoint that failed is skipped this long */
	rpcCooldown = 5 * time.Minute
	/* connect plus upgrade, and then each call */
	rpcTimeout = 6 * time.Second
	/* the most endpoints one refresh tries before it falls through */
	rpcMaxAttempts = 3
)

/* latency within this margin of the best counts as comparable: preference order decides */
const (
	rpcComparableRatio = 1.25
	rpcComparableAbs   = 40 * time.Millisecond
)

type rpcTask int

const (
	rpcTaskLive rpcTask = iota
	rpcTaskHistory
)

type rpcHealth struct {
	RTT          time.Duration
	ProbedAt     time.Time
	LookupRTT    time.Duration
	LastLookupAt time.Time
	Down         time.Time /* skipped until this time */
	LastErr      string
	/* the last failure was a rate limit, and Down is its cooldown */
	RateLimited bool
}

/*
rpcSelector keeps the cached health of each endpoint for this process. It

	never opens a connection itself: a measurement is the system_health call
	made on the connection a refresh opens anyway.
*/
type rpcSelector struct {
	mu     sync.Mutex
	health map[string]*rpcHealth
	sticky string
	/* the endpoint and outcome of the last attempt, for the page */
	lastUsed string
	lastErr  string
}

var rpcSel = &rpcSelector{}

func (s *rpcSelector) get(url string) *rpcHealth {
	if s.health == nil {
		s.health = map[string]*rpcHealth{}
	}
	h := s.health[url]
	if h == nil {
		h = &rpcHealth{}
		s.health[url] = h
	}
	return h
}

/*
candidates lists the endpoints to try, in order, for one task.

	Capability comes first: history asks archive endpoints only. Endpoints in
	cooldown are left out. Then:
	  1. While any candidate has no fresh measurement, the first such one in
	     preference order leads, so it is measured on a refresh that needs a
	     connection anyway. That is at most one measurement per endpoint per
	     rpcProbeTTL, and never a separate probe.
	  2. Once all are measured, the sticky choice leads while it is fresh.
	  3. Otherwise the lowest round-trip leads. Comparable latencies keep the
	     preference order.
	The rest follow by measured latency, as fallbacks.
*/
func (s *rpcSelector) candidates(task rpcTask, eps []rpcEndpoint, now time.Time) []rpcEndpoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	type cand struct {
		ep    rpcEndpoint
		pref  int
		fresh bool
		rtt   time.Duration
	}
	var cs []cand
	for i, ep := range eps {
		if task == rpcTaskHistory && !ep.Archive {
			continue
		}
		h := s.get(ep.URL)
		if now.Before(h.Down) {
			continue
		}
		fresh := !h.ProbedAt.IsZero() && now.Sub(h.ProbedAt) < rpcProbeTTL
		cs = append(cs, cand{ep, i, fresh, h.RTT})
	}
	if len(cs) == 0 {
		return nil
	}
	/* fresh ones by comparable latency, then preference; unmeasured ones after, in preference order */
	best := time.Duration(math.MaxInt64)
	for _, c := range cs {
		if c.fresh && c.rtt < best {
			best = c.rtt
		}
	}
	comparable := func(d time.Duration) bool {
		return float64(d) <= float64(best)*rpcComparableRatio || d-best <= rpcComparableAbs
	}
	sort.SliceStable(cs, func(i, j int) bool {
		a, b := cs[i], cs[j]
		if a.fresh != b.fresh {
			return a.fresh
		}
		if !a.fresh {
			return a.pref < b.pref
		}
		ca, cb := comparable(a.rtt), comparable(b.rtt)
		if ca != cb {
			return ca
		}
		if ca {
			return a.pref < b.pref
		}
		return a.rtt < b.rtt
	})
	out := make([]rpcEndpoint, 0, len(cs))
	lead := -1
	for i, c := range cs {
		if !c.fresh {
			lead = i /* rule 1: measure the first unmeasured one */
			break
		}
	}
	if lead < 0 {
		for i, c := range cs {
			if c.ep.URL == s.sticky {
				lead = i /* rule 2 */
				break
			}
		}
	}
	if lead < 0 {
		lead = 0 /* rule 3: the sort put the best first */
	}
	out = append(out, cs[lead].ep)
	for i, c := range cs {
		if i != lead {
			out = append(out, c.ep)
		}
	}
	return out
}

/* needsProbe tells whether this endpoint's measurement is missing or stale */
func (s *rpcSelector) needsProbe(url string, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.get(url)
	return h.ProbedAt.IsZero() || now.Sub(h.ProbedAt) >= rpcProbeTTL
}

func (s *rpcSelector) noteProbe(url string, rtt time.Duration, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.get(url)
	h.RTT, h.ProbedAt = rtt, now
}

func (s *rpcSelector) noteLookupRTT(url string, rtt time.Duration, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.get(url)
	h.LastLookupAt = now
	if rtt > 0 {
		h.LookupRTT = rtt
	}
}

func (s *rpcSelector) noteSuccess(ep rpcEndpoint, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.get(ep.URL)
	h.LastErr, h.RateLimited = "", false
	h.LastLookupAt = now
	s.sticky, s.lastUsed, s.lastErr = ep.URL, ep.Label, ""
}

/*
noteFailure puts the endpoint in cooldown and drops it as the sticky choice.

	A rate limit cools down for its Retry-After, else wsRateLimitCooldown. Any
	other failure cools down for rpcCooldown. It returns the cooldown end and
	whether the failure was a rate limit.
*/
func (s *rpcSelector) noteFailure(ep rpcEndpoint, err error, now time.Time) (time.Time, bool) {
	limited, cool := rpcFailureCooldown(err, now)
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.get(ep.URL)
	h.Down, h.LastErr, h.RateLimited = now.Add(cool), err.Error(), limited
	if s.sticky == ep.URL {
		s.sticky = ""
	}
	s.lastUsed, s.lastErr = ep.Label, err.Error()
	return h.Down, limited
}

/*
rpcFailureCooldown sorts one failure: a JSON-RPC rate-limit error or a refused

	upgrade with HTTP 429 is a rate limit, and anything else is a plain failure.
*/
func rpcFailureCooldown(err error, now time.Time) (bool, time.Duration) {
	var re *rpcError
	if errors.As(err, &re) {
		if ok, d := rpcErrorRateLimit(re); ok {
			return true, d
		}
	}
	var he *rpcHandshakeError
	if errors.As(err, &he) && he.Status == 429 {
		if d, ok := retryAfterValue(he.RetryAfter, now); ok {
			return true, d
		}
		return true, wsRateLimitCooldown
	}
	return false, rpcCooldown
}

/* rpcSourceLabel is the name hover, focus and CSV show for one endpoint */
func rpcSourceLabel(endpointLabel string) string {
	if endpointLabel == taostatsRPCLabel {
		return taostatsRPCLabel
	}
	return sourceBittensorRPC + " (" + endpointLabel + ")"
}

/* rpcQuote is one price read from one endpoint at one block */
type rpcQuote struct {
	AlphaTAO float64
	Block    int64
	Hash     string
	Endpoint rpcEndpoint
	RTT      time.Duration /* 0 when this refresh did not measure */
	/* the health check behind RTT passed: a failed one still times its call,
	   and its RTT must not count as a fresh probe */
	Probed bool
	/* the pool served its last accepted block again: the values above are that
	   earlier quote, not a new read */
	Held bool
	/* when the quote was read. A held quote keeps the time of the read it
	   repeats, so the age a reader sees is the quote's own age */
	At time.Time
}

var blockHashRe = regexp.MustCompile(`^0x[0-9a-fA-F]{64}$`)

/* the runtime returns exactly 1 TAO for a subnet that is not dynamic, which SN25 is */
const rpcStablePrice = 1_000_000_000

/*
decodeAlphaPrice reads the state_call result: a SCALE u64, little endian,

	that is TAO per alpha times 1e9. Anything else is refused, never guessed.
*/
func decodeAlphaPrice(result string) (float64, error) {
	raw, err := hex.DecodeString(trim0x(result))
	if err != nil {
		return 0, fmt.Errorf("price result is not hex")
	}
	if len(raw) != 8 {
		return 0, fmt.Errorf("price result must be 8 bytes, got %d", len(raw))
	}
	var v uint64
	for i := 7; i >= 0; i-- {
		v = v<<8 | uint64(raw[i])
	}
	if v == 0 {
		return 0, errors.New("price is zero (no alpha reserve)")
	}
	if v == rpcStablePrice {
		return 0, errors.New("price is exactly 1 TAO, the stable-mechanism value, not a pool price")
	}
	return float64(v) / 1e9, nil
}

/* scaleU16 is the SCALE encoding of a u16, the NetUid argument */
func scaleU16(v uint16) string { return fmt.Sprintf("0x%02x%02x", byte(v), byte(v>>8)) }

type rpcSystemHealth struct {
	IsSyncing       bool `json:"isSyncing"`
	Peers           int  `json:"peers"`
	ShouldHavePeers bool `json:"shouldHavePeers"`
}

/* rpcConn is one open JSON-RPC connection. wsConn is the real one, tests use fakes */
type rpcConn interface {
	call(ctx context.Context, method string, params []any, out any) error
	ping() error
	close()
}

/* checkHealth makes the system_health call and returns its round trip */
func checkHealth(ctx context.Context, c rpcConn) (time.Duration, error) {
	start := time.Now()
	/* a pointer, so a null result stays null instead of decoding to a zero
	   value that reads as a healthy node */
	var h *rpcSystemHealth
	if err := c.call(ctx, "system_health", nil, &h); err != nil {
		return 0, fmt.Errorf("system_health: %w", err)
	}
	rtt := time.Since(start)
	if rtt <= 0 {
		rtt = time.Nanosecond
	}
	if h == nil {
		return rtt, fmt.Errorf("system_health: null result")
	}
	if h.IsSyncing || (h.ShouldHavePeers && h.Peers == 0) {
		return rtt, fmt.Errorf("node not healthy (syncing %v, peers %d)", h.IsSyncing, h.Peers)
	}
	return rtt, nil
}

/*
quoteFromConn reads the price on one open connection: a health check when the

	measurement is due, then the best block hash, its header, and the runtime
	price at that same hash, so the price and the block number match. Every
	call carries ctx, so a caller deadline bounds the whole lookup.
*/
func quoteFromConn(ctx context.Context, c rpcConn, probe bool) (rpcQuote, error) {
	var q rpcQuote
	if probe {
		rtt, err := checkHealth(ctx, c)
		q.RTT = rtt
		if err != nil {
			return q, err
		}
		/* only a passed health check is a fresh probe: a node that reports
		   itself syncing still times its call, and recording that as a probe
		   would hide the next check for rpcProbeTTL while the node stays bad */
		q.Probed = true
	}
	var hash string
	if err := c.call(ctx, "chain_getBlockHash", nil, &hash); err != nil {
		return q, fmt.Errorf("chain_getBlockHash: %w", err)
	}
	if !blockHashRe.MatchString(hash) {
		return q, fmt.Errorf("chain_getBlockHash: not a block hash")
	}
	var hdr struct {
		Number string `json:"number"`
	}
	if err := c.call(ctx, "chain_getHeader", []any{hash}, &hdr); err != nil {
		return q, fmt.Errorf("chain_getHeader: %w", err)
	}
	/* Sscanf would stop at the first junk byte and read 0x64z as block 100,
	   and the block goes into the quote and the never-move-back rule */
	if !strings.HasPrefix(hdr.Number, "0x") {
		return q, fmt.Errorf("chain_getHeader: bad block number")
	}
	n, err := strconv.ParseInt(hdr.Number[2:], 16, 64)
	if err != nil || n <= 0 {
		return q, fmt.Errorf("chain_getHeader: bad block number")
	}
	var res string
	if err := c.call(ctx, "state_call", []any{"SwapRuntimeApi_current_alpha_price", scaleU16(snNetuid), hash}, &res); err != nil {
		return q, fmt.Errorf("state_call: %w", err)
	}
	p, err := decodeAlphaPrice(res)
	if err != nil {
		return q, err
	}
	q.AlphaTAO, q.Block, q.Hash = p, n, hash
	return q, nil
}

/*
fetchRPCQuote is the one-shot path with no pool. The live quote uses the warm
pool (rpc_pool.go) instead. fetchRPCQuote opens one connection per attempt, at most rpcMaxAttempts

	attempts, and closes each one before it returns. A failed endpoint goes
	into cooldown and the next candidate is tried. When every attempt fails,
	the error lists them and the caller falls through to the next source.
*/
func fetchRPCQuote(ctx context.Context, sel *rpcSelector, eps []rpcEndpoint, now func() time.Time) (rpcQuote, error) {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("PRICE_RPC")), "off") {
		return rpcQuote{}, errors.New("bittensor-rpc: off (PRICE_RPC=off)")
	}
	cands := sel.candidates(rpcTaskLive, eps, now())
	if len(cands) == 0 {
		if len(eps) == 0 {
			return rpcQuote{}, errors.New("bittensor-rpc: no endpoint configured")
		}
		return rpcQuote{}, errors.New("bittensor-rpc: every endpoint is in cooldown")
	}
	var errs []string
	for i, ep := range cands {
		if i >= rpcMaxAttempts {
			break
		}
		q, err := quoteOnce(ctx, sel, ep, now)
		if err == nil {
			return q, nil
		}
		if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
			/* the caller's own deadline ended the try: no cooldown for the endpoint */
			errs = append(errs, ep.Label+": "+err.Error())
			break
		}
		sel.noteFailure(ep, err, now())
		errs = append(errs, ep.Label+": "+err.Error())
	}
	return rpcQuote{}, fmt.Errorf("bittensor-rpc: %s", strings.Join(errs, "; "))
}

func quoteOnce(ctx context.Context, sel *rpcSelector, ep rpcEndpoint, now func() time.Time) (rpcQuote, error) {
	c, err := wsDial(ctx, ep.URL, rpcTimeout)
	if err != nil {
		return rpcQuote{}, err
	}
	defer c.close()
	probe := sel.needsProbe(ep.URL, now())
	q, err := quoteFromConn(ctx, c, probe)
	if q.Probed && q.RTT > 0 {
		/* a health check that passed is a real measurement even when a later
		   header or price call fails */
		sel.noteProbe(ep.URL, q.RTT, now())
	}
	if err != nil {
		return rpcQuote{}, err
	}
	q.Endpoint = ep
	sel.noteSuccess(ep, now())
	return q, nil
}

/* rpcSourceState is the live source line the archive page lists after the history sources */
func rpcSourceState(now time.Time) sourceState {
	st := sourceState{Source: sourceBittensorRPC, State: stateOK, Detail: "live quote only, no key needed, not used for history"}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("PRICE_RPC")), "off") {
		st.State, st.Detail = stateUnavailable, "off (PRICE_RPC=off)"
		return st
	}
	/* read before rpcSel.mu: the pool takes its own lock first, then the selector's */
	pool := rpcLivePool.status()
	rpcSel.mu.Lock()
	defer rpcSel.mu.Unlock()
	if rpcSel.lastErr != "" {
		st.State, st.Detail = stateError, "last try "+rpcSel.lastUsed+": "+rpcSel.lastErr
	} else if rpcSel.lastUsed != "" {
		st.Detail = "live quote via " + rpcSourceLabel(rpcSel.lastUsed) + ", not used for history"
	}
	if pool.Active != "" {
		st.Detail += ", " + pool.text()
	}
	st.UpdatedAt = now.Unix()
	return st
}
