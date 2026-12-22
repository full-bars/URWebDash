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

/*
rpcHeldMax is how long the last accepted block outranks a lower one. An endpoint
that once reported a block far ahead of the chain would otherwise freeze the live
price until a restart. Past this age the quote on offer is the newer observation.
*/
const rpcHeldMax = 10 * time.Minute

type poolSlot struct {
	ep   rpcEndpoint
	conn rpcConn
	/* the last real lookup on this connection, or its connect time */
	exercisedAt time.Time
}

type rpcPool struct {
	/* opGate serialises use of the open connections: a wsConn serves one call at a
	   time. It is a channel so a quote can stop waiting at its own deadline instead
	   of queueing behind a standby lookup past it. */
	opGate    chan struct{}
	opGateOne sync.Once
	/* connectGate is held only around one connectOne, so a quote can use a slot the moment it is published */
	connectOnce sync.Once
	connectGate chan struct{}
	/* slotWake is closed and replaced every time a slot is published, so a
	   quote waiting on an empty pool wakes on the first publication instead of
	   the connection gate the refill holds while it dials the second slot */
	slotWakeOnce sync.Once
	slotWake     chan struct{}
	mu           sync.Mutex
	/* slots[0] is the next endpoint, slots[1] the warm alternative */
	slots     []*poolSlot
	refilling bool
	/* closed marks a pool that will not connect again: closeAll sets it before
	   it drains the slots, so a refill dialling right now publishes nothing
	   that shutdown would never close */
	closed  bool
	lastURL string
	/* the last quote served, so a lagging endpoint cannot move the live price back */
	haveQuote bool
	lastBlock int64
	lastHash  string
	/* hash changes accepted at lastBlock: the first one is a reorg, and a second
	   one at the same height is held rather than served */
	hashFixes int
	lastQuote rpcQuote
	/* when lastQuote was accepted: a held quote reports this, not the moment
	   the pool handed it out again */
	lastQuoteAt time.Time

	sel  func() *rpcSelector
	eps  func() []rpcEndpoint
	dial func(ctx context.Context, ep rpcEndpoint) (rpcConn, error)
	now  func() time.Time
	/* bg runs the refill. It is a goroutine in the app, and tests replace it */
	bg   func(func())
	logf func(format string, a ...any)
	/* a test hook, called just before an empty pool waits for the connect
	   gate, so a test can prove the concurrent-refill path was taken */
	onEmptyWait func()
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
	A caller deadline that ends a try does not put the endpoint in cooldown.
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
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		tries++
		c, err := p.dial(ctx, ep)
		if err == nil {
			rtt, herr := checkHealth(ctx, c)
			if herr == nil {
				/* a passed health check is the probe; a node that reports
				   itself syncing is not a fresh measurement */
				if rtt > 0 {
					sel.noteProbe(ep.URL, rtt, p.now())
				}
				return &poolSlot{ep: ep, conn: c, exercisedAt: p.now()}, nil
			}
			c.close()
			err = herr
		}
		if cerr := ctx.Err(); cerr != nil {
			return nil, cerr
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

/* gate returns the one-token gate that serialises connection setup */
func (p *rpcPool) gate() chan struct{} {
	p.connectOnce.Do(func() { p.connectGate = make(chan struct{}, 1) })
	return p.connectGate
}

/* lockConnect waits for the connection gate, or gives up when ctx ends */
func (p *rpcPool) lockConnect(ctx context.Context) error {
	g := p.gate()
	select {
	case g <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *rpcPool) unlockConnect() { <-p.gate() }

/*
slotPublished returns the channel closed when the next slot is published.

	Caller holds p.mu, so a publication cannot slip between the caller's slot
	check and its wait.
*/
func (p *rpcPool) slotPublished() <-chan struct{} {
	p.slotWakeOnce.Do(func() { p.slotWake = make(chan struct{}) })
	return p.slotWake
}

/* notifySlotPublished wakes every waiter after a slot is appended. Caller holds p.mu */
func (p *rpcPool) notifySlotPublished() {
	p.slotWakeOnce.Do(func() { p.slotWake = make(chan struct{}) })
	close(p.slotWake)
	p.slotWake = make(chan struct{})
}

/* gateOps returns the one-token gate that serialises operations on the open connections */
func (p *rpcPool) gateOps() chan struct{} {
	p.opGateOne.Do(func() { p.opGate = make(chan struct{}, 1) })
	return p.opGate
}

/*
lockOps waits for the operation gate. A quote queued behind a standby lookup

	stops at its own deadline instead of running past it; without a deadline in ctx
	the per-call timeout is the budget, so a stuck holder cannot stall a refresh
	forever. The gate is still taken before any socket is used, so operations on
	one connection stay serialised.
*/
func (p *rpcPool) lockOps(ctx context.Context) error {
	g := p.gateOps()
	deadline := time.Now().Add(rpcTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case g <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return context.DeadlineExceeded
	}
}

func (p *rpcPool) unlockOps() { <-p.gateOps() }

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
	if p.closed || p.refilling {
		p.mu.Unlock()
		return
	}
	p.refilling = true
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.refilling = false
		p.mu.Unlock()
	}()
	for {
		p.mu.Lock()
		if p.closed || len(p.slots) >= rpcPoolSize {
			p.mu.Unlock()
			return
		}
		exclude := map[string]bool{}
		for _, s := range p.slots {
			exclude[s.ep.URL] = true
		}
		p.mu.Unlock()
		/* the gate covers one connect only: a published slot is usable while the next connects */
		if err := p.lockConnect(ctx); err != nil {
			p.logf("[price] rpc pool: refill stopped, %s", p.status().text())
			return
		}
		slot, err := p.connectOne(ctx, exclude)
		if err != nil {
			p.unlockConnect()
			st := p.status()
			p.logf("[price] rpc pool: refill stopped, %s", st.text())
			return
		}
		/* the slot is published while the gate is still held: a foreground quote
		   that saw an empty pool rechecks under the same gate, so it cannot open a
		   second connection to the endpoint this refill just connected */
		p.mu.Lock()
		closed := p.closed
		added := false
		if !closed && len(p.slots) < rpcPoolSize && !p.inPool(slot.ep.URL) {
			p.slots = append(p.slots, slot)
			p.rank()
			p.notifySlotPublished()
			added = true
		}
		p.mu.Unlock()
		/* the gate is free before the next attempt, so quotes can use this slot
		   while the standby connects */
		p.unlockConnect()
		if !added {
			/* a slot the pool no longer wants: a duplicate URL, a filled pool,
			   or a closeAll that ran while this dial was in flight. Either way
			   nothing pools the socket, so it is closed here */
			slot.conn.close()
			if closed {
				p.logf("[price] rpc pool: pool closed during the refill, %s closed", slot.ep.Label)
			}
			return
		}
		p.logf("[price] rpc pool: connected %s, %s", slot.ep.Label, p.status().text())
	}
}

/* kickRefill starts a background refill when the pool is short */
func (p *rpcPool) kickRefill() {
	p.mu.Lock()
	short := !p.closed && len(p.slots) < rpcPoolSize && !p.refilling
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
func (p *rpcPool) lookup(ctx context.Context, slot *poolSlot) (rpcQuote, error) {
	sel := p.sel()
	start := time.Now()
	q, err := quoteFromConn(ctx, slot.conn, sel.needsProbe(slot.ep.URL, p.now()))
	dur := time.Since(start)
	if q.Probed && q.RTT > 0 {
		/* only a health check that passed counts as a fresh probe; a later call
		   failing does not undo it */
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
connectWhenEmpty makes sure the pool holds a slot before a quote reads one. It

	waits for the first slot a refill publishes, or for the connection gate,
	whichever comes first: a refill publishes each slot before it dials the next
	and holds the gate for that dial, so waiting only for the gate would leave a
	ready connection unused for a whole dial timeout. The slots are rechecked
	under the gate, so a quote still never opens a duplicate connection to an
	endpoint a refill just published.
*/
func (p *rpcPool) connectWhenEmpty(ctx context.Context) error {
	for {
		p.mu.Lock()
		ready := len(p.slots) > 0
		closed := p.closed
		published := p.slotPublished()
		p.mu.Unlock()
		if closed {
			/* a closed pool connects nothing: a socket made now would never
			   be closed by closeAll, which already returned */
			return errors.New("pool closed")
		}
		if ready {
			return nil
		}
		select {
		case <-published:
			/* a refill published a slot: use it instead of dialling one */
		case p.gate() <- struct{}{}:
			p.mu.Lock()
			ready = len(p.slots) > 0
			p.mu.Unlock()
			if ready {
				p.unlockConnect()
				return nil
			}
			slot, err := p.connectOne(ctx, nil)
			if err != nil {
				p.unlockConnect()
				p.kickRefill()
				return err
			}
			p.mu.Lock()
			p.slots = append(p.slots, slot)
			p.notifySlotPublished()
			p.mu.Unlock()
			p.unlockConnect()
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

/*
quote reads the live price from the active endpoint. A failure drops that

	connection and asks the warm standby on the same call, with no new
	connection and no wait. When both fail the error lets the caller fall
	through to the REST source. Only an empty pool connects inline, once.

	A quote from a block older than the last one served is refused and the
	other slot is asked. When neither slot reaches the last served block, the
	previous quote is held with its own block and hash: the live series never
	moves back. The same block with a new hash is a reorg, accepted once and
	logged. A caller deadline ends the call without putting the endpoint in
	cooldown.
*/
func (p *rpcPool) quote(ctx context.Context) (rpcQuote, error) {
	if len(p.eps()) == 0 {
		return rpcQuote{}, errors.New("bittensor-rpc: no endpoint configured")
	}
	if err := ctx.Err(); err != nil {
		return rpcQuote{}, fmt.Errorf("bittensor-rpc: %w", err)
	}
	if err := p.lockOps(ctx); err != nil {
		return rpcQuote{}, fmt.Errorf("bittensor-rpc: %w", err)
	}
	defer p.unlockOps()
	p.mu.Lock()
	empty := len(p.slots) == 0
	p.mu.Unlock()
	if empty {
		if hook := p.onEmptyWait; hook != nil {
			hook()
		}
		/* wait for the first published slot or the gate: a refill dialling its
		   second endpoint must not hide the connection it already published */
		if err := p.connectWhenEmpty(ctx); err != nil {
			return rpcQuote{}, fmt.Errorf("bittensor-rpc: %w", err)
		}
	}
	p.kickRefill()
	p.mu.Lock()
	if len(p.slots) > 1 && p.slots[0].ep.URL == p.lastURL {
		p.slots[0], p.slots[1] = p.slots[1], p.slots[0]
	}
	choices := append([]*poolSlot(nil), p.slots...)
	p.mu.Unlock()
	var errs []string
	stale := false
	lateAdded := false
	/* a standby published by a refill during this quote gets one try, with no
	   connect and no wait; otherwise the poll falls back to REST until the next
	   tick even though a warm endpoint is open */
	addLate := func() {
		if lateAdded {
			return
		}
		if extra := p.untriedSlot(choices); extra != nil {
			choices = append(choices, extra)
			lateAdded = true
		}
	}
	for i := 0; i < len(choices); i++ {
		slot := choices[i]
		q, err := p.lookup(ctx, slot)
		if err == nil {
			ok, reorg, behind := p.acceptQuote(q)
			if !ok {
				/* refused: the endpoint is behind the last accepted block, or it
				   offers another hash at a height that already took its reorg */
				stale = true
				if behind == q.Block {
					errs = append(errs, fmt.Sprintf("%s: block %d already took its reorg fix", slot.ep.Label, q.Block))
					p.logf("[price] rpc pool: %s served a second hash at block %d; holding the accepted one", slot.ep.Label, q.Block)
				} else {
					errs = append(errs, fmt.Sprintf("%s: block %d is behind the accepted block %d", slot.ep.Label, q.Block, behind))
					p.logf("[price] rpc pool: %s served block %d, behind block %d; trying the other slot", slot.ep.Label, q.Block, behind)
				}
				addLate()
				continue
			}
			if reorg {
				p.logf("[price] rpc pool: reorg at block %d, hash %s accepted", q.Block, q.Hash)
			}
			p.mu.Lock()
			p.lastURL = slot.ep.URL
			p.mu.Unlock()
			p.sel().noteSuccess(slot.ep, p.now())
			return q, nil
		}
		if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
			/* the caller's deadline ended the call: close the connection but do not blame the endpoint */
			p.dropQuiet(slot, err)
			return rpcQuote{}, fmt.Errorf("bittensor-rpc: %s: %w", slot.ep.Label, err)
		}
		p.drop(slot, err)
		errs = append(errs, slot.ep.Label+": "+err.Error())
		addLate()
	}
	if stale {
		if held, ok := p.heldQuote(); ok {
			p.logf("[price] rpc pool: no endpoint reached block %d, holding the previous quote from block %d", p.lastAcceptedBlock(), held.Block)
			return held, nil
		}
	}
	p.kickRefill()
	return rpcQuote{}, fmt.Errorf("bittensor-rpc: %s", strings.Join(errs, "; "))
}

/*
untriedSlot returns a pool slot whose URL is not among tried, or nil. It is

	how a standby published during a lookup gets its one try.
*/
func (p *rpcPool) untriedSlot(tried []*poolSlot) *poolSlot {
	in := make(map[string]bool, len(tried))
	for _, s := range tried {
		in[s.ep.URL] = true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.slots {
		if !in[s.ep.URL] {
			return s
		}
	}
	return nil
}

/*
acceptQuote records a served quote under the block rule: a block older than

	the last served one is refused, and the same block with a different hash is a
	reorg that is accepted once: the first replacement hash at a height is served,
	a second one at that height is held. A newer block is always accepted. It
	returns the last accepted block when the quote is refused.
*/
func (p *rpcPool) acceptQuote(q rpcQuote) (ok, reorg bool, behind int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.haveQuote && q.Block < p.lastBlock && p.now().Sub(p.lastQuoteAt) >= rpcHeldMax {
		p.logf("[price] rpc pool: no endpoint reached block %d for %s, going on from block %d", p.lastBlock, rpcHeldMax, q.Block)
		p.haveQuote, p.hashFixes = false, 0
	}
	if p.haveQuote {
		if q.Block < p.lastBlock {
			return false, false, p.lastBlock
		}
		if q.Block > p.lastBlock {
			p.hashFixes = 0
		}
		if q.Block == p.lastBlock && q.Hash != p.lastHash {
			if p.hashFixes >= 1 {
				/* the height already took its one reorg fix: hold the accepted
				   quote instead of chasing hashes at a standing height */
				return false, false, p.lastBlock
			}
			p.hashFixes++
			reorg = true
		}
	}
	p.haveQuote, p.lastBlock, p.lastHash, p.lastQuote = true, q.Block, q.Hash, q
	p.lastQuoteAt = p.now()
	return true, reorg, 0
}

/* heldQuote returns the last served quote, for a poll no endpoint could match */
func (p *rpcPool) heldQuote() (rpcQuote, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	q := p.lastQuote
	q.Held = p.haveQuote
	/* the original read time, so a reader can tell how old the held price is */
	q.At = p.lastQuoteAt
	return q, p.haveQuote
}

func (p *rpcPool) lastAcceptedBlock() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastBlock
}

/* dropQuiet closes a slot whose call the caller's context ended, without a cooldown */
func (p *rpcPool) dropQuiet(slot *poolSlot, why error) {
	slot.conn.close()
	p.mu.Lock()
	wasActive := len(p.slots) > 0 && p.slots[0] == slot
	for i, s := range p.slots {
		if s == slot {
			p.slots = append(p.slots[:i], p.slots[i+1:]...)
			break
		}
	}
	p.mu.Unlock()
	role := "standby"
	if wasActive {
		role = "active"
	}
	p.logf("[price] rpc pool: %s %s closed after the caller's deadline (%v); no cooldown", role, slot.ep.Label, why)
	p.kickRefill()
}

/*
tendStandby keeps the standby honest: a real lookup when the last one is

	rpcStandbyEvery old, else a WebSocket ping. A failure drops it and starts a
	refill. The quote it reads is not served: it is a health check.
*/
func (p *rpcPool) tendStandby() {
	if err := p.lockOps(context.Background()); err != nil {
		return
	}
	defer p.unlockOps()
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
		_, err = p.lookup(context.Background(), slot)
	} else {
		err = slot.conn.ping()
	}
	if err != nil {
		p.drop(slot, err)
	}
}

/*
closeAll drops every connection, for tests and shutdown. The pool is marked

	closed before its slots are drained: a refill that is blocked in a dial
	publishes nothing after this, and closes the socket its dial returns.
*/
func (p *rpcPool) closeAll() {
	/* a shutdown waits for an operation in flight rather than closing a socket
	   under it: the gate is taken without a deadline */
	p.gateOps() <- struct{}{}
	defer p.unlockOps()
	p.mu.Lock()
	p.closed = true
	slots := p.slots
	p.slots = nil
	/* wake a quote waiting for the first publication: it rechecks and finds
	   the pool closed instead of waiting for a slot that never comes */
	p.notifySlotPublished()
	p.mu.Unlock()
	for _, s := range slots {
		s.conn.close()
	}
}
