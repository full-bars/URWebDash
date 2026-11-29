package main

// The warm RPC pool: two open WebSocket connections to two distinct endpoints.
//
// The selector (price_rpc.go) ranks the endpoints. The pool keeps two distinct
// endpoints connected and alternates real lookups between them. When either
// fails or is rate limited, the other is tried on the same lookup. The free
// slot is refilled in the background from the next-best endpoint. With fewer
// than two healthy endpoints the pool runs on one and says so.
//
// The live poller asks for a quote every 30 seconds when idle and every five
// seconds while Markets is visible. The other connection is pinged or given a
// real lookup when due.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

var (
	rpcPollInterval = 30 * time.Second
	rpcStandbyEvery = 5 * time.Minute
)

const rpcPoolSize = 2

type poolSlot struct {
	ep   rpcEndpoint
	conn rpcConn
	/* the last real lookup on this connection, or its connect time */
	exercisedAt time.Time
}

type rpcPool struct {
	/* opMu serialises use of the open connections: a wsConn serves one call at a time */
	opMu      sync.Mutex
	connectMu sync.Mutex
	mu        sync.Mutex
	/* slots[0] is the next endpoint, slots[1] the warm alternative */
	slots     []*poolSlot
	refilling bool
	lastURL   string

	sel  func() *rpcSelector
	eps  func() []rpcEndpoint
	dial func(ctx context.Context, ep rpcEndpoint) (rpcConn, error)
	now  func() time.Time
	/* bg runs the refill. It is a goroutine in the app, and tests replace it */
	bg   func(func())
	logf func(format string, a ...any)
}

func dialWS(ctx context.Context, ep rpcEndpoint) (rpcConn, error) {
	c, err := wsDial(ctx, ep.URL, rpcTimeout)
	if err != nil {
		return nil, err
	}
	return c, nil
}

/* newRPCPool builds the app's pool on the package endpoints and selector */
func newRPCPool() *rpcPool {
	return &rpcPool{
		sel:  func() *rpcSelector { return rpcSel },
		eps:  func() []rpcEndpoint { return rpcEndpoints },
		dial: dialWS,
		now:  time.Now,
		bg:   func(f func()) { go f() },
		logf: func(format string, a ...any) { fmt.Printf(format+"\n", a...) },
	}
}

var rpcLivePool = newRPCPool()

/* rpcPoolStatus names the endpoints in use, for the page and the CSV */
type rpcPoolStatus struct {
	Active   string `json:"active,omitempty"`
	Standby  string `json:"standby,omitempty"`
	Degraded bool   `json:"degraded"`
}

func (s rpcPoolStatus) text() string {
	switch {
	case s.Active == "":
		return "no warm endpoint"
	case s.Standby == "":
		return "single endpoint " + s.Active + ", no warm standby"
	default:
		return "active " + s.Active + ", warm standby " + s.Standby
	}
}

func (p *rpcPool) status() rpcPoolStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	var st rpcPoolStatus
	if len(p.slots) > 0 {
		st.Active = p.slots[0].ep.Label
	}
	if len(p.slots) > 1 {
		st.Standby = p.slots[1].ep.Label
	}
	st.Degraded = len(p.slots) < rpcPoolSize
	return st
}

func (p *rpcPool) inPool(url string) bool {
	for _, s := range p.slots {
		if s.ep.URL == url {
			return true
		}
	}
	return false
}

/* rank orders the slots by the selector's current ranking. Caller holds p.mu */
func (p *rpcPool) rank() {
	order := map[string]int{}
	for i, ep := range p.sel().candidates(rpcTaskLive, p.eps(), p.now()) {
		order[ep.URL] = i + 1
	}
	pos := func(s *poolSlot) int {
		if n, ok := order[s.ep.URL]; ok {
			return n
		}
		return 1 << 30
	}
	if len(p.slots) == 2 && pos(p.slots[1]) < pos(p.slots[0]) {
		p.slots[0], p.slots[1] = p.slots[1], p.slots[0]
	}
}

/*
connectOne opens one healthy connection to the best endpoint that is not

	excluded and not in cooldown. A failed endpoint goes into cooldown and the
	next one is tried at once. At most rpcMaxAttempts endpoints are tried.
*/
func (p *rpcPool) connectOne(ctx context.Context, exclude map[string]bool) (*poolSlot, error) {
	sel := p.sel()
	var errs []string
	tries := 0
	for _, ep := range sel.candidates(rpcTaskLive, p.eps(), p.now()) {
		if exclude[ep.URL] {
			continue
		}
		if tries >= rpcMaxAttempts {
			break
		}
		tries++
		c, err := p.dial(ctx, ep)
		if err == nil {
			rtt, herr := checkHealth(c)
			if rtt > 0 {
				sel.noteProbe(ep.URL, rtt, p.now())
			}
			if herr == nil {
				return &poolSlot{ep: ep, conn: c, exercisedAt: p.now()}, nil
			}
			c.close()
			err = herr
		}
		until, limited := sel.noteFailure(ep, err, p.now())
		p.logf("[price] rpc pool: %s %s on connect, cooldown until %s", ep.Label, failWord(limited), until.UTC().Format(time.RFC3339))
		errs = append(errs, ep.Label+": "+err.Error())
	}
	if tries == 0 {
		return nil, errors.New("no endpoint outside cooldown")
	}
	return nil, errors.New(strings.Join(errs, "; "))
}

func failWord(limited bool) string {
	if limited {
		return "rate limited"
	}
	return "failed"
}

/*
refill connects endpoints until the pool holds rpcPoolSize. Only one refill

	runs at a time. It never waits for a cooldown: an endpoint in cooldown is
	not a candidate, and with none left the pool stays short and degraded.
*/
func (p *rpcPool) refill(ctx context.Context) {
	p.mu.Lock()
	if p.refilling {
		p.mu.Unlock()
		return
	}
	p.refilling = true
	p.mu.Unlock()
	p.connectMu.Lock()
	defer p.connectMu.Unlock()
	defer func() {
		p.mu.Lock()
		p.refilling = false
		p.mu.Unlock()
	}()
	for {
		p.mu.Lock()
		if len(p.slots) >= rpcPoolSize {
			p.mu.Unlock()
			return
		}
		exclude := map[string]bool{}
		for _, s := range p.slots {
			exclude[s.ep.URL] = true
		}
		p.mu.Unlock()
		slot, err := p.connectOne(ctx, exclude)
		if err != nil {
			st := p.status()
			p.logf("[price] rpc pool: refill stopped, %s", st.text())
			return
		}
		p.mu.Lock()
		added := false
		if len(p.slots) < rpcPoolSize && !p.inPool(slot.ep.URL) {
			p.slots = append(p.slots, slot)
			p.rank()
			added = true
		}
		p.mu.Unlock()
		if !added {
			slot.conn.close()
			return
		}
		p.logf("[price] rpc pool: connected %s, %s", slot.ep.Label, p.status().text())
	}
}

/* kickRefill starts a background refill when the pool is short */
func (p *rpcPool) kickRefill() {
	p.mu.Lock()
	short := len(p.slots) < rpcPoolSize && !p.refilling
	p.mu.Unlock()
	if short {
		p.bg(func() { p.refill(context.Background()) })
	}
}

/*
drop closes a failed slot, puts its endpoint in cooldown and promotes the

	next slot. The promotion is only a reorder of the open connections. The
	refill of the free slot runs in the background, so the caller goes on at
	once.
*/
func (p *rpcPool) drop(slot *poolSlot, err error) {
	until, limited := p.sel().noteFailure(slot.ep, err, p.now())
	slot.conn.close()
	p.mu.Lock()
	wasActive := len(p.slots) > 0 && p.slots[0] == slot
	for i, s := range p.slots {
		if s == slot {
			p.slots = append(p.slots[:i], p.slots[i+1:]...)
			break
		}
	}
	next := ""
	if len(p.slots) > 0 {
		next = p.slots[0].ep.Label
	}
	p.mu.Unlock()
	role := "standby"
	if wasActive {
		role = "active"
	}
	what := fmt.Sprintf("[price] rpc pool: %s %s %s, cooldown until %s", role, slot.ep.Label, failWord(limited), until.UTC().Format(time.RFC3339))
	switch {
	case wasActive && next != "":
		p.logf("%s; promoted standby %s", what, next)
	case wasActive:
		p.logf("%s; no warm standby left", what)
	default:
		p.logf("%s; refilling", what)
	}
	p.kickRefill()
}

/* lookup makes one real price lookup on a pooled connection */
func (p *rpcPool) lookup(slot *poolSlot) (rpcQuote, error) {
	sel := p.sel()
	start := time.Now()
	q, err := quoteFromConn(slot.conn, sel.needsProbe(slot.ep.URL, p.now()))
	dur := time.Since(start)
	if q.RTT > 0 {
		sel.noteProbe(slot.ep.URL, q.RTT, p.now())
	}
	if err != nil {
		return rpcQuote{}, err
	}
	sel.noteLookupRTT(slot.ep.URL, dur, p.now())
	q.Endpoint = slot.ep
	slot.exercisedAt = p.now()
	return q, nil
}

/*
quote reads the live price from the active endpoint. A failure drops that

	connection and asks the warm standby on the same call, with no new
	connection and no wait. When both fail the error lets the caller fall
	through to the REST source. Only an empty pool connects inline, once.
*/
func (p *rpcPool) quote(ctx context.Context) (rpcQuote, error) {
	if len(p.eps()) == 0 {
		return rpcQuote{}, errors.New("bittensor-rpc: no endpoint configured")
	}
	p.opMu.Lock()
	defer p.opMu.Unlock()
	p.mu.Lock()
	empty := len(p.slots) == 0
	p.mu.Unlock()
	if empty {
		p.connectMu.Lock()
		p.mu.Lock()
		empty = len(p.slots) == 0
		p.mu.Unlock()
		if empty {
			slot, err := p.connectOne(ctx, nil)
			if err != nil {
				p.connectMu.Unlock()
				p.kickRefill()
				return rpcQuote{}, fmt.Errorf("bittensor-rpc: %s", err)
			}
			p.mu.Lock()
			p.slots = append(p.slots, slot)
			p.mu.Unlock()
		}
		p.connectMu.Unlock()
	}
	p.kickRefill()
	p.mu.Lock()
	if len(p.slots) > 1 && p.slots[0].ep.URL == p.lastURL {
		p.slots[0], p.slots[1] = p.slots[1], p.slots[0]
	}
	choices := append([]*poolSlot(nil), p.slots...)
	p.mu.Unlock()
	var errs []string
	for _, slot := range choices {
		q, err := p.lookup(slot)
		if err == nil {
			p.mu.Lock()
			p.lastURL = slot.ep.URL
			p.mu.Unlock()
			p.sel().noteSuccess(slot.ep, p.now())
			return q, nil
		}
		p.drop(slot, err)
		errs = append(errs, slot.ep.Label+": "+err.Error())
	}
	p.kickRefill()
	return rpcQuote{}, fmt.Errorf("bittensor-rpc: %s", strings.Join(errs, "; "))
}

/*
tendStandby keeps the standby honest: a real lookup when the last one is

	rpcStandbyEvery old, else a WebSocket ping. A failure drops it and starts a
	refill. The quote it reads is not served: it is a health check.
*/
func (p *rpcPool) tendStandby() {
	p.opMu.Lock()
	defer p.opMu.Unlock()
	p.mu.Lock()
	var slot *poolSlot
	if len(p.slots) > 1 {
		slot = p.slots[1]
	}
	p.mu.Unlock()
	if slot == nil {
		p.kickRefill()
		return
	}
	var err error
	if p.now().Sub(slot.exercisedAt) >= rpcStandbyEvery {
		_, err = p.lookup(slot)
	} else {
		err = slot.conn.ping()
	}
	if err != nil {
		p.drop(slot, err)
	}
}

/* closeAll drops every connection, for tests and shutdown */
func (p *rpcPool) closeAll() {
	p.opMu.Lock()
	defer p.opMu.Unlock()
	p.mu.Lock()
	slots := p.slots
	p.slots = nil
	p.mu.Unlock()
	for _, s := range slots {
		s.conn.close()
	}
}
