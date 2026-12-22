package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fundingCall is one recorded fundedThrough eth_call.
type fundingCall struct {
	data  string
	epoch uint64
	block string
}

// fundingFixture answers fundedThrough and pools calls. Other selectors go to
// the fakeRPCState handler.
type fundingFixture struct {
	mu         sync.Mutex
	firstEpoch uint64
	failPools  bool
	cum        map[uint64]*big.Int
	failEpoch  map[uint64]bool
	allFail    bool
	calls      []fundingCall
}

func newFundingFixture(firstEpoch uint64) *fundingFixture {
	return &fundingFixture{
		firstEpoch: firstEpoch,
		cum:        map[uint64]*big.Int{},
		failEpoch:  map[uint64]bool{},
	}
}

// calldataBody lower-cases calldata and drops its 0x prefix.
func calldataBody(data string) string {
	return strings.TrimPrefix(strings.ToLower(data), "0x")
}

// selectorBody drops the 0x prefix of a selector constant.
func selectorBody(sel string) string {
	return strings.TrimPrefix(sel, "0x")
}

func fundingHexWord(v *big.Int) string {
	s := v.Text(16)
	return strings.Repeat("0", 64-len(s)) + s
}

func writeFundingResult(w http.ResponseWriter, id json.RawMessage, result string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func writeFundingError(w http.ResponseWriter, id json.RawMessage) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": -32000, "message": "read failed"},
	})
}

func (f *fundingFixture) wrap(base http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read failed", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if json.Unmarshal(body, &req) != nil || req.Method != "eth_call" || len(req.Params) == 0 {
			base(w, r)
			return
		}
		var call struct {
			Data string `json:"data"`
		}
		if json.Unmarshal(req.Params[0], &call) != nil {
			base(w, r)
			return
		}
		data := calldataBody(call.Data)
		switch {
		case strings.HasPrefix(data, selectorBody(rootwatchSelectorFundedThru)):
			var block string
			if len(req.Params) > 1 {
				_ = json.Unmarshal(req.Params[1], &block)
			}
			f.serveFundedThrough(w, req.ID, data, block)
		case strings.HasPrefix(data, selectorBody(rootwatchSelectorPools)):
			f.servePools(w, req.ID)
		default:
			base(w, r)
		}
	}
}

func (f *fundingFixture) serveFundedThrough(w http.ResponseWriter, id json.RawMessage, data, block string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Calldata body: 4-byte selector, then noId word, then epoch word.
	if len(data) != 8+64+64 {
		writeFundingError(w, id)
		return
	}
	epochBig, ok := new(big.Int).SetString(data[8+64:], 16)
	if !ok || !epochBig.IsUint64() {
		writeFundingError(w, id)
		return
	}
	epoch := epochBig.Uint64()
	f.calls = append(f.calls, fundingCall{data: "0x" + data, epoch: epoch, block: block})
	if f.allFail || f.failEpoch[epoch] {
		writeFundingError(w, id)
		return
	}
	v := f.cum[epoch]
	if v == nil {
		v = new(big.Int)
	}
	writeFundingResult(w, id, "0x"+fundingHexWord(v))
}

func (f *fundingFixture) servePools(w http.ResponseWriter, id json.RawMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failPools {
		writeFundingError(w, id)
		return
	}
	// pools(uint256) returns (bytes32 hotkey, uint64 firstEpoch, bool registered).
	result := "0x" + fundingHexWord(new(big.Int)) +
		fundingHexWord(new(big.Int).SetUint64(f.firstEpoch)) +
		fundingHexWord(big.NewInt(1))
	writeFundingResult(w, id, result)
}

type fundingHarness struct {
	t   *testing.T
	rpc *fakeRPCState
	fx  *fundingFixture
	w   *rootWatcher
	now time.Time
}

func newFundingHarness(t *testing.T, firstEpoch, lastFunded uint64) *fundingHarness {
	t.Helper()
	fx := newFundingFixture(firstEpoch)
	rpc := &fakeRPCState{headBlock: 9710894, headTimestamp: 1766100000, lastFundedEpoch: lastFunded}
	srv := httptest.NewServer(fx.wrap(rpc.handler()))
	t.Cleanup(srv.Close)
	cfg := defaultRootwatchConfig()
	cfg.RPCEndpoints = []string{srv.URL}
	h := &fundingHarness{
		t:   t,
		rpc: rpc,
		fx:  fx,
		now: time.Date(2026, 12, 19, 1, 0, 0, 0, time.UTC),
	}
	h.w = newRootWatcher(cfg, srv.Client(), func() time.Time { return h.now })
	return h
}

func (h *fundingHarness) setCum(values map[uint64]uint64) {
	h.fx.mu.Lock()
	defer h.fx.mu.Unlock()
	for e, v := range values {
		h.fx.cum[e] = new(big.Int).SetUint64(v)
	}
}

func (h *fundingHarness) poll() rootwatchSnapshot {
	h.t.Helper()
	return h.w.pollOnce(context.Background())
}

func (h *fundingHarness) callEpochs() []uint64 {
	h.fx.mu.Lock()
	defer h.fx.mu.Unlock()
	var out []uint64
	for _, c := range h.fx.calls {
		out = append(out, c.epoch)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func (h *fundingHarness) resetCalls() {
	h.fx.mu.Lock()
	defer h.fx.mu.Unlock()
	h.fx.calls = nil
}

func fundingRow(t *testing.T, pf *rootwatchPoolFunding, epoch uint64) rootwatchFundingEpoch {
	t.Helper()
	for _, row := range pf.Epochs {
		if row.Epoch == epoch {
			return row
		}
	}
	t.Fatalf("epoch %d missing from poolFunding (%d rows)", epoch, len(pf.Epochs))
	return rootwatchFundingEpoch{}
}

// wantRow checks a row. "-" means nil.
func wantRow(t *testing.T, row rootwatchFundingEpoch, cum, added, alpha string) {
	t.Helper()
	check := func(name string, got *string, want string) {
		t.Helper()
		if want == "-" {
			if got != nil {
				t.Errorf("epoch %d %s = %q, want null", row.Epoch, name, *got)
			}
			return
		}
		if got == nil || *got != want {
			t.Errorf("epoch %d %s = %v, want %q", row.Epoch, name, got, want)
		}
	}
	check("cumulative", row.Cumulative, cum)
	check("added", row.Added, added)
	check("addedAlpha", row.AddedAlpha, alpha)
}

func TestPoolFundingHappyPathBaselineAndCalldata(t *testing.T) {
	h := newFundingHarness(t, 4, 9)
	h.setCum(map[uint64]uint64{
		4: 1_000_000_000_000,
		5: 1_250_000_000_000,
		6: 1_250_000_000_000,
		7: 1_425_650_000_000,
		8: 17_582_870_000_000,
		9: 17_582_870_000_000,
	})

	snap := h.poll()
	if snap.Error != "" {
		t.Fatalf("poll error = %q", snap.Error)
	}
	pf := snap.PoolFunding
	if pf == nil {
		t.Fatal("poolFunding missing")
	}
	if pf.Source != "chain" || pf.Block != snap.HeadBlock || pf.Stale {
		t.Errorf("poolFunding header = %+v, want chain block %d fresh", pf, snap.HeadBlock)
	}
	if pf.ReadAt != h.now.UnixMilli() {
		t.Errorf("readAt = %d, want %d", pf.ReadAt, h.now.UnixMilli())
	}
	// The window starts at firstEpoch, so no baseline read is needed.
	wantRow(t, fundingRow(t, pf, 4), "1000000000000", "1000000000000", "1000.0000")
	wantRow(t, fundingRow(t, pf, 5), "1250000000000", "250000000000", "250.0000")
	wantRow(t, fundingRow(t, pf, 6), "1250000000000", "0", "0.0000")
	wantRow(t, fundingRow(t, pf, 7), "1425650000000", "175650000000", "175.6500")
	wantRow(t, fundingRow(t, pf, 8), "17582870000000", "16157220000000", "16157.2200")
	wantRow(t, fundingRow(t, pf, 9), "17582870000000", "0", "0.0000")

	// v1 epochs (before firstEpoch) get no reads, and the reads are exactly 4..9.
	got := h.callEpochs()
	want := []uint64{4, 5, 6, 7, 8, 9}
	if len(got) != len(want) {
		t.Fatalf("fundedThrough reads = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("fundedThrough reads = %v, want %v", got, want)
		}
	}

	// Calldata: selector, then noId 1, then the epoch.
	for _, c := range h.fx.calls {
		if !strings.HasPrefix(c.data, "0x"+selectorBody(rootwatchSelectorFundedThru)) {
			t.Errorf("selector mismatch in %q", c.data)
		}
		body := calldataBody(c.data)
		if len(body) != 8+128 {
			t.Errorf("calldata body length = %d, want 136", len(body))
		}
		if body[8:8+64] != fundingHexWord(big.NewInt(1)) {
			t.Errorf("first word (noId) = %s, want noId 1", body[8:8+64])
		}
		if body[8+64:] != fundingHexWord(new(big.Int).SetUint64(c.epoch)) {
			t.Errorf("second word (epoch) = %s, want epoch %d", body[8+64:], c.epoch)
		}
	}
}

func TestPoolFundingWindowCapsAtSixteenWithBaselineRead(t *testing.T) {
	h := newFundingHarness(t, 1, 30)
	values := map[uint64]uint64{}
	for e := uint64(0); e <= 30; e++ {
		values[e] = e * 1_000_000_000
	}
	h.setCum(values)

	snap := h.poll()
	pf := snap.PoolFunding
	if pf == nil || len(pf.Epochs) != 16 {
		t.Fatalf("poolFunding rows = %v, want 16", pf)
	}
	if pf.Epochs[0].Epoch != 15 || pf.Epochs[15].Epoch != 30 {
		t.Errorf("window = %d..%d, want 15..30", pf.Epochs[0].Epoch, pf.Epochs[15].Epoch)
	}
	// The window starts after firstEpoch, so the snapshot at 14 is read as the baseline.
	got := h.callEpochs()
	if len(got) != 17 || got[0] != 14 || got[16] != 30 {
		t.Errorf("fundedThrough reads = %v, want 14..30", got)
	}
	wantRow(t, pf.Epochs[0], "15000000000", "1000000000", "1.0000")
}

func TestPoolFundingMiddleReadFailureNullsTwoEpochsOnly(t *testing.T) {
	h := newFundingHarness(t, 4, 9)
	h.setCum(map[uint64]uint64{4: 100, 5: 200, 6: 300, 7: 400, 8: 500, 9: 600})
	h.fx.mu.Lock()
	h.fx.failEpoch[6] = true
	h.fx.mu.Unlock()

	snap := h.poll()
	if snap.Error != "" || snap.PoolFunding == nil || snap.PoolFunding.Stale {
		t.Fatalf("funding read failure must not fail the poll: err=%q pf=%+v", snap.Error, snap.PoolFunding)
	}
	pf := snap.PoolFunding
	wantRow(t, fundingRow(t, pf, 5), "200", "100", "0.0000")
	wantRow(t, fundingRow(t, pf, 6), "-", "-", "-")
	wantRow(t, fundingRow(t, pf, 7), "400", "-", "-")
	wantRow(t, fundingRow(t, pf, 8), "500", "100", "0.0000")
}

func TestPoolFundingNegativeDifferenceIsNull(t *testing.T) {
	h := newFundingHarness(t, 4, 6)
	h.setCum(map[uint64]uint64{4: 100, 5: 50, 6: 80})

	pf := h.poll().PoolFunding
	if pf == nil {
		t.Fatal("poolFunding missing")
	}
	wantRow(t, fundingRow(t, pf, 5), "50", "-", "-")
	// 80 is below the 100 already read, so it is no baseline and has none.
	wantRow(t, fundingRow(t, pf, 6), "80", "-", "-")
}

func TestPoolFundingBigValuesStayExact(t *testing.T) {
	h := newFundingHarness(t, 4, 5)
	big64 := new(big.Int).Add(new(big.Int).Lsh(big.NewInt(1), 64), big.NewInt(7))
	maxWord := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	h.fx.mu.Lock()
	h.fx.cum[4] = big64
	h.fx.cum[5] = maxWord
	h.fx.mu.Unlock()

	pf := h.poll().PoolFunding
	if pf == nil {
		t.Fatal("poolFunding missing")
	}
	wantRow(t, fundingRow(t, pf, 4),
		"18446744073709551623", "18446744073709551623", "18446744073.7096")
	wantRow(t, fundingRow(t, pf, 5),
		"115792089237316195423570985008687907853269984665640564039457584007913129639935",
		"115792089237316195423570985008687907853269984665640564039439137263839420088312",
		"115792089237316195423570985008687907853269984665640564039439137263839.4201")
}

func TestPoolFundingRPCErrorKeepsPreviousBlockStale(t *testing.T) {
	h := newFundingHarness(t, 4, 6)
	h.setCum(map[uint64]uint64{4: 100, 5: 200, 6: 300})
	first := h.poll().PoolFunding
	if first == nil || first.Stale {
		t.Fatalf("first poll funding = %+v", first)
	}

	// Every fundedThrough read fails, but the state reads still work.
	h.fx.mu.Lock()
	h.fx.allFail = true
	h.fx.mu.Unlock()
	h.rpc.mu.Lock()
	h.rpc.headBlock = 9710999
	h.rpc.mu.Unlock()
	h.now = h.now.Add(time.Minute)

	snap := h.poll()
	pf := snap.PoolFunding
	if pf == nil || !pf.Stale {
		t.Fatalf("poolFunding after funding failure = %+v, want stale", pf)
	}
	if pf.Block != first.Block || pf.ReadAt != first.ReadAt || len(pf.Epochs) != 3 {
		t.Errorf("stale block = block %d readAt %d rows %d, want previous block %d readAt %d",
			pf.Block, pf.ReadAt, len(pf.Epochs), first.Block, first.ReadAt)
	}

	// A failed poll (head read down) also keeps the cached funding, marked stale.
	h.rpc.mu.Lock()
	h.rpc.failAll = true
	h.rpc.mu.Unlock()
	snap = h.poll()
	if !snap.Stale || snap.PoolFunding == nil || !snap.PoolFunding.Stale {
		t.Fatalf("cached snapshot funding not marked stale: stale=%v pf=%+v", snap.Stale, snap.PoolFunding)
	}
	if snap.PoolFunding.Block != first.Block {
		t.Errorf("cached block = %d, want %d", snap.PoolFunding.Block, first.Block)
	}
}

func TestPoolFundingNoPreviousAndPoolsFailureOmitsBlock(t *testing.T) {
	h := newFundingHarness(t, 4, 6)
	h.fx.mu.Lock()
	h.fx.failPools = true
	h.fx.mu.Unlock()

	snap := h.poll()
	if snap.PoolFunding != nil {
		t.Errorf("poolFunding = %+v, want omitted when the pool read fails and nothing is cached", snap.PoolFunding)
	}
	if snap.Error != "" {
		t.Errorf("funding failure must not fail the poll: %q", snap.Error)
	}
}

func TestPoolFundingNoFundedEpochsGivesEmptyFreshBlock(t *testing.T) {
	h := newFundingHarness(t, 4, 3)
	pf := h.poll().PoolFunding
	if pf == nil || pf.Stale || len(pf.Epochs) != 0 || pf.Block == 0 {
		t.Fatalf("poolFunding = %+v, want an empty fresh block", pf)
	}
	if got := h.callEpochs(); len(got) != 0 {
		t.Errorf("fundedThrough reads = %v, want none", got)
	}
}

func TestPoolFundingJSONShape(t *testing.T) {
	h := newFundingHarness(t, 4, 5)
	h.setCum(map[uint64]uint64{4: 100, 5: 50})
	snap := h.poll()

	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	var decoded struct {
		PoolFunding struct {
			Source string `json:"source"`
			Block  uint64 `json:"block"`
			ReadAt int64  `json:"readAt"`
			Epochs []struct {
				Epoch      uint64  `json:"epoch"`
				Cumulative *string `json:"cumulative"`
				Added      *string `json:"added"`
				AddedAlpha *string `json:"addedAlpha"`
			} `json:"epochs"`
		} `json:"poolFunding"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if decoded.PoolFunding.Source != "chain" || decoded.PoolFunding.Block != snap.HeadBlock {
		t.Errorf("poolFunding header = %+v", decoded.PoolFunding)
	}
	if decoded.PoolFunding.ReadAt != h.now.UnixMilli() {
		t.Errorf("readAt = %d, want unix ms %d", decoded.PoolFunding.ReadAt, h.now.UnixMilli())
	}
	if len(decoded.PoolFunding.Epochs) != 2 {
		t.Fatalf("epochs = %d, want 2", len(decoded.PoolFunding.Epochs))
	}
	row := decoded.PoolFunding.Epochs[1]
	if row.Cumulative == nil || *row.Cumulative != "50" || row.Added != nil || row.AddedAlpha != nil {
		t.Errorf("row 5 = %+v, want cumulative \"50\" and null added fields", row)
	}
	if !strings.Contains(string(raw), `"added":null`) {
		t.Errorf("JSON must carry an explicit null for unknown added: %s", raw)
	}
}

func TestRaoToAlpha4Rounding(t *testing.T) {
	cases := map[int64]string{
		0:          "0.0000",
		1:          "0.0000",
		50000:      "0.0001",
		999999999:  "1.0000",
		1234567890: "1.2346",
		1000000000: "1.0000",
	}
	for rao, want := range cases {
		if got := raoToAlpha4(big.NewInt(rao)); got != want {
			t.Errorf("raoToAlpha4(%d) = %q, want %q", rao, got, want)
		}
	}
}

// Every funding read names the head block, so a lagging fallback cannot answer
// with an older state.
func TestPoolFundingReadsArePinnedToOneBlock(t *testing.T) {
	h := newFundingHarness(t, 4, 6)
	h.setCum(map[uint64]uint64{4: 100, 5: 150, 6: 180})
	if h.poll().PoolFunding == nil {
		t.Fatal("poolFunding missing")
	}
	want := fmt.Sprintf("0x%x", h.rpc.headBlock)
	h.fx.mu.Lock()
	defer h.fx.mu.Unlock()
	for _, c := range h.fx.calls {
		if c.block != want {
			t.Errorf("epoch %d read at block %q, want %q", c.epoch, c.block, want)
		}
	}
}

// A settled figure already read survives a later failed read.
func TestPoolFundingKeepsKnownRowWhenAReadFails(t *testing.T) {
	h := newFundingHarness(t, 4, 6)
	h.setCum(map[uint64]uint64{4: 100, 5: 150, 6: 180})
	h.poll()
	h.fx.mu.Lock()
	h.fx.failEpoch[5] = true
	h.fx.mu.Unlock()
	pf := h.poll().PoolFunding
	wantRow(t, fundingRow(t, pf, 5), "150", "50", "0.0000")
	wantRow(t, fundingRow(t, pf, 6), "180", "30", "0.0000")
}
