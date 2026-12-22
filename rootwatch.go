package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/sha3"
)

// Bittensor EVM (chain ID 964) settlement vault v2 root watcher.
//
// SN25 payout roots are committed by the coordinator within a 1,200-block window
// after each epoch closes (about 4 hours at 12 seconds per block).
// Epoch length is 50,400 blocks. Epoch 8 ended at block 9,650,428, so epoch e
// ends at 9,650,428 + 50,400 * (e - 8). All schedule parameters can be
// overridden via ROOTWATCH_* environment variables.
const (
	rootwatchChainID          uint64 = 964
	rootwatchVaultAddress            = "0xe4865eb1bebdf5c6a10c9d37f3ccdd59aee8f20c"
	rootwatchPoolNoID         uint64 = 1
	rootwatchAnchorEpoch      uint64 = 8
	rootwatchAnchorEndBlock   uint64 = 9650428
	rootwatchEpochLength      uint64 = 50400
	rootwatchWindowBlocks     uint64 = 1200
	rootwatchBlockSeconds     uint64 = 12
	rootwatchMaxLogRange      uint64 = 3000
	rootwatchWarnBannerBlocks uint64 = 300
	rootwatchWarnAlertBlocks  uint64 = 100
	rootwatchClosedEpochCount        = 4
	rootwatchPollInterval            = 60 * time.Second
	rootwatchRPCTimeout              = 12 * time.Second
	rootwatchLogCallTimeout          = 5 * time.Second

	// Primary serves eth_call, eth_blockNumber, and best-effort eth_getLogs (ranges <= 3,000 blocks).
	// Secondary serves eth_call and eth_blockNumber, and returns empty eth_getLogs.
	rootwatchDefaultPrimaryRPC   = "https://bittensor-finney.api.onfinality.io/public"
	rootwatchDefaultSecondaryRPC = "https://lite.chain.opentensor.ai"
)

var (
	rootwatchTopicEmissionCaptured      = keccak256Hex("EmissionCaptured(uint256,uint256,uint256,uint256,uint256)")
	rootwatchTopicEmissionDeferred      = keccak256Hex("EmissionDeferred(uint256,uint256,uint256)")
	rootwatchTopicDistributionCommitted = keccak256Hex("DistributionCommitted(uint256,uint64,uint64,bytes32,uint256,uint64,bytes32,uint64)")
	rootwatchTopicDistributionFinalized = keccak256Hex("DistributionFinalized(uint256,uint64,uint256,uint64,bytes32,uint256,uint64,bytes32)")

	rootwatchSelectorRootCount  = keccakSelectorHex("rootCount(uint256)")
	rootwatchSelectorRoots      = keccakSelectorHex("roots(uint256,uint256)")
	rootwatchSelectorPending    = keccakSelectorHex("pending(uint256)")
	rootwatchSelectorLastFunded = keccakSelectorHex("lastFundedEpoch(uint256)")
	rootwatchSelectorFundedThru = keccakSelectorHex("fundedThrough(uint256,uint256)")
	rootwatchSelectorPools      = keccakSelectorHex("pools(uint256)")
)

// rootwatchFundingWindow is how many of the newest funded epochs get a
// fundedThrough read in each poll.
const rootwatchFundingWindow uint64 = 16

// rootwatchFundingTimeout bounds all pool funding reads of one poll.
const rootwatchFundingTimeout = 15 * time.Second

func keccak256Hex(sig string) string {
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write([]byte(sig))
	return "0x" + hex.EncodeToString(h.Sum(nil))
}

func keccakSelectorHex(sig string) string {
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write([]byte(sig))
	return "0x" + hex.EncodeToString(h.Sum(nil)[:4])
}

type rootwatchConfig struct {
	ChainID        uint64
	VaultAddress   string
	PoolNoID       uint64
	AnchorEpoch    uint64
	AnchorEndBlock uint64
	EpochLength    uint64
	WindowBlocks   uint64
	BlockSeconds   uint64
	RPCEndpoints   []string
}

func defaultRootwatchConfig() rootwatchConfig {
	return rootwatchConfig{
		ChainID:        rootwatchChainID,
		VaultAddress:   rootwatchVaultAddress,
		PoolNoID:       rootwatchPoolNoID,
		AnchorEpoch:    rootwatchAnchorEpoch,
		AnchorEndBlock: rootwatchAnchorEndBlock,
		EpochLength:    rootwatchEpochLength,
		WindowBlocks:   rootwatchWindowBlocks,
		BlockSeconds:   rootwatchBlockSeconds,
		RPCEndpoints: []string{
			rootwatchDefaultPrimaryRPC,
			rootwatchDefaultSecondaryRPC,
		},
	}
}

func loadRootwatchConfigFromEnv() rootwatchConfig {
	cfg := defaultRootwatchConfig()
	if raw := strings.TrimSpace(os.Getenv("ROOTWATCH_RPC")); raw != "" {
		var eps []string
		for _, part := range strings.Split(raw, ",") {
			u := strings.TrimSpace(part)
			if u != "" {
				eps = append(eps, u)
			}
		}
		if len(eps) > 0 {
			cfg.RPCEndpoints = eps
		}
	}
	if v, ok := envUint64("ROOTWATCH_EPOCH_ANCHOR_NUM"); ok && v > 0 {
		cfg.AnchorEpoch = v
	}
	if v, ok := envUint64("ROOTWATCH_EPOCH_ANCHOR_END"); ok && v > 0 {
		cfg.AnchorEndBlock = v
	}
	if v, ok := envUint64("ROOTWATCH_EPOCH_LENGTH"); ok && v > 0 {
		cfg.EpochLength = v
	}
	if v, ok := envUint64("ROOTWATCH_WINDOW_BLOCKS"); ok && v > 0 {
		cfg.WindowBlocks = v
	}
	if v, ok := envUint64("ROOTWATCH_BLOCK_SECONDS"); ok && v > 0 {
		cfg.BlockSeconds = v
	}
	return cfg
}

func envUint64(name string) (uint64, bool) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func (c rootwatchConfig) epochEndBlock(epoch uint64) uint64 {
	diff := int64(epoch) - int64(c.AnchorEpoch)
	end := int64(c.AnchorEndBlock) + diff*int64(c.EpochLength)
	if end < 0 {
		return 0
	}
	return uint64(end)
}

func (c rootwatchConfig) epochDueBlock(epoch uint64) uint64 {
	return c.epochEndBlock(epoch) + c.WindowBlocks
}

func (c rootwatchConfig) latestClosedEpoch(headBlock uint64) uint64 {
	delta := int64(headBlock) - int64(c.AnchorEndBlock)
	epLen := int64(c.EpochLength)
	if delta >= 0 {
		return c.AnchorEpoch + uint64(delta/epLen)
	}
	back := uint64((-delta-1)/epLen) + 1
	if back >= c.AnchorEpoch {
		return 0
	}
	return c.AnchorEpoch - back
}

func (c rootwatchConfig) estimateBlockTime(block, headBlock uint64, headTime time.Time) time.Time {
	if headTime.IsZero() {
		return time.Time{}
	}
	deltaBlocks := int64(block) - int64(headBlock)
	return headTime.Add(time.Duration(deltaBlocks) * time.Duration(c.BlockSeconds) * time.Second).UTC()
}

type rootwatchPending struct {
	Seq            uint64 `json:"seq"`
	Epoch          uint64 `json:"epoch"`
	CommittedBlock uint64 `json:"committed_block"`
	OpenDemands    uint64 `json:"open_demands"`
	LeafCount      uint64 `json:"leaf_count"`
}

type rootwatchEpochStatus struct {
	Epoch          uint64   `json:"epoch"`
	State          string   `json:"state"` // committed, covered, window_open, missed, not_closed, unknown
	EndBlock       uint64   `json:"end_block"`
	DueBlock       uint64   `json:"due_block"`
	DueTimeUTC     string   `json:"due_time_utc,omitempty"`
	CapturedBlock  *uint64  `json:"captured_block,omitempty"`
	CommitBlock    *uint64  `json:"commit_block,omitempty"`
	CommitTimeUTC  string   `json:"commit_time_utc,omitempty"`
	CommittedLate  bool     `json:"committed_late,omitempty"`
	FinalizedBlock *uint64  `json:"finalized_block,omitempty"`
	Deferred       bool     `json:"deferred,omitempty"`
	BlocksLeft     *uint64  `json:"blocks_left,omitempty"`
	MinutesLeft    *int64   `json:"minutes_left,omitempty"`
	OverdueBlocks  *uint64  `json:"overdue_blocks,omitempty"`
	OverdueHours   *float64 `json:"overdue_hours,omitempty"`
	Reason         string   `json:"reason,omitempty"`
}

// rootwatchFundingEpoch is one epoch of the pool's chain funding. Cumulative
// is the fundedThrough snapshot for the epoch. Added is the rao difference from
// the snapshot of the epoch before. Nil means unknown, never zero.
type rootwatchFundingEpoch struct {
	Epoch      uint64  `json:"epoch"`
	Cumulative *string `json:"cumulative"`
	Added      *string `json:"added"`
	AddedAlpha *string `json:"addedAlpha"`
}

// rootwatchPoolFunding is the chain read of the pool's funding. Amounts are
// decimal rao strings. Block is the head block of the poll that read them.
type rootwatchPoolFunding struct {
	Source string                  `json:"source"`
	Block  uint64                  `json:"block"`
	ReadAt int64                   `json:"readAt"`
	Stale  bool                    `json:"stale,omitempty"`
	Epochs []rootwatchFundingEpoch `json:"epochs"`
}

type rootwatchSnapshot struct {
	ChainID         uint64                 `json:"chain_id"`
	VaultAddress    string                 `json:"vault_address"`
	PoolNoID        uint64                 `json:"pool_no_id"`
	CheckedAt       string                 `json:"checked_at"`
	HeadBlock       uint64                 `json:"head_block"`
	HeadTimeUTC     string                 `json:"head_time_utc,omitempty"`
	RootCount       *uint64                `json:"root_count,omitempty"`
	LastRootEpoch   *uint64                `json:"last_root_epoch"`
	LastFundedEpoch *uint64                `json:"last_funded_epoch,omitempty"`
	Pending         *rootwatchPending      `json:"pending,omitempty"`
	PoolFunding     *rootwatchPoolFunding  `json:"poolFunding,omitempty"`
	CurrentEpoch    uint64                 `json:"current_epoch"`
	LatestClosed    *rootwatchEpochStatus  `json:"latest_closed,omitempty"`
	Epochs          []rootwatchEpochStatus `json:"epochs"`
	Status          string                 `json:"status"` // ok, window_open, warning, missed, unknown
	RPCUsed         string                 `json:"rpc_used,omitempty"`
	Notes           string                 `json:"notes,omitempty"`
	Error           string                 `json:"error,omitempty"`
	Stale           bool                   `json:"stale,omitempty"`
}

type rootWatcher struct {
	cfg    rootwatchConfig
	client *http.Client
	now    func() time.Time

	mu       sync.RWMutex
	hasGood  bool
	lastGood rootwatchSnapshot
	latest   rootwatchSnapshot
	onUpdate func(rootwatchSnapshot)
}

func newRootWatcher(cfg rootwatchConfig, client *http.Client, now func() time.Time) *rootWatcher {
	if client == nil {
		client = &http.Client{Timeout: rootwatchRPCTimeout}
	}
	if now == nil {
		now = time.Now
	}
	initial := rootwatchSnapshot{
		ChainID:      cfg.ChainID,
		VaultAddress: cfg.VaultAddress,
		PoolNoID:     cfg.PoolNoID,
		Status:       "unknown",
		Epochs:       []rootwatchEpochStatus{},
		Error:        "not checked yet",
	}
	return &rootWatcher{
		cfg:    cfg,
		client: client,
		now:    now,
		latest: initial,
	}
}

func (w *rootWatcher) snapshot() rootwatchSnapshot {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.latest
}

func (w *rootWatcher) start(ctx context.Context) {
	go keepRunning("rootwatch", func() {
		w.pollOnce(ctx)
		t := time.NewTicker(rootwatchPollInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				w.pollOnce(ctx)
			}
		}
	})
}

func (w *rootWatcher) handleAPI(rw http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	snap := w.snapshot()
	rw.Header().Set("Content-Type", "application/json")
	rw.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(rw).Encode(snap)
}

func (w *rootWatcher) pollOnce(ctx context.Context) rootwatchSnapshot {
	checkedAt := w.now().UTC()
	snap, ok, err := w.fetchSnapshot(ctx, checkedAt)

	w.mu.Lock()
	if ok {
		w.hasGood = true
		w.lastGood = snap
		w.latest = snap
	} else if w.hasGood {
		cached := w.lastGood
		cached.Stale = true
		cached.CheckedAt = checkedAt.Format(time.RFC3339)
		if err != nil {
			cached.Error = err.Error()
		}
		if cached.PoolFunding != nil {
			pf := *cached.PoolFunding
			pf.Stale = true
			cached.PoolFunding = &pf
		}
		w.latest = cached
	} else {
		w.latest = snap
	}
	out := w.latest
	cb := w.onUpdate
	w.mu.Unlock()

	if cb != nil && ok {
		cb(out)
	}
	return out
}

type rpcLogEntry struct {
	Address     string   `json:"address"`
	Topics      []string `json:"topics"`
	Data        string   `json:"data"`
	BlockNumber string   `json:"blockNumber"`
}

type parsedVaultEvents struct {
	captured  map[uint64]uint64
	deferred  map[uint64]uint64
	committed map[uint64]uint64
	finalized map[uint64]uint64
	totalLogs int
}

func newParsedVaultEvents() parsedVaultEvents {
	return parsedVaultEvents{
		captured:  map[uint64]uint64{},
		deferred:  map[uint64]uint64{},
		committed: map[uint64]uint64{},
		finalized: map[uint64]uint64{},
	}
}

func (w *rootWatcher) fetchSnapshot(ctx context.Context, checkedAt time.Time) (rootwatchSnapshot, bool, error) {
	snap := rootwatchSnapshot{
		ChainID:      w.cfg.ChainID,
		VaultAddress: w.cfg.VaultAddress,
		PoolNoID:     w.cfg.PoolNoID,
		CheckedAt:    checkedAt.Format(time.RFC3339),
		Status:       "unknown",
		Epochs:       []rootwatchEpochStatus{},
	}
	if len(w.cfg.RPCEndpoints) == 0 {
		snap.Error = "no RPC endpoints configured"
		return snap, false, errors.New(snap.Error)
	}

	// Step 1: Read head block number and timestamp from the first working endpoint.
	var headBlock uint64
	var headTime time.Time
	var headRPC string
	for _, ep := range w.cfg.RPCEndpoints {
		bn, ts, err := w.rpcHeadBlock(ctx, ep)
		if err == nil && bn > 0 {
			headBlock = bn
			headTime = ts
			headRPC = ep
			break
		}
	}
	if headBlock == 0 {
		snap.Error = "head block read failed"
		return snap, false, errors.New(snap.Error)
	}

	snap.HeadBlock = headBlock
	if !headTime.IsZero() {
		snap.HeadTimeUTC = headTime.UTC().Format(time.RFC3339)
	}
	snap.RPCUsed = rootwatchEndpointIdentity(headRPC)

	// Step 2: Authoritative eth_call state reads (rootCount, roots[rootCount-1], lastFundedEpoch, pending).
	if rc, ok := w.rpcUintCallFallback(ctx, rootwatchSelectorRootCount, w.cfg.PoolNoID); ok {
		snap.RootCount = &rc
		if rc > 0 {
			if lre, ok := w.rpcRootEpochFallback(ctx, w.cfg.PoolNoID, rc-1); ok {
				snap.LastRootEpoch = &lre
			}
		}
	}
	if lf, ok := w.rpcUintCallFallback(ctx, rootwatchSelectorLastFunded, w.cfg.PoolNoID); ok {
		snap.LastFundedEpoch = &lf
	}
	if pend, ok := w.rpcPendingFallback(ctx, w.cfg.PoolNoID); ok {
		snap.Pending = &pend
	}

	// Pool funding is best-effort: it never changes stateKnown. When no funding
	// read succeeds, the previous good block stays, marked stale.
	if funding, ok := w.fetchPoolFunding(ctx, headBlock, snap.LastFundedEpoch); ok {
		snap.PoolFunding = funding
	} else if prev := w.previousPoolFunding(); prev != nil {
		stale := *prev
		stale.Stale = true
		snap.PoolFunding = &stale
	}

	stateKnown := snap.RootCount != nil && snap.Pending != nil && (*snap.RootCount == 0 || snap.LastRootEpoch != nil)
	var filedThrough uint64
	if snap.LastRootEpoch != nil && *snap.LastRootEpoch > filedThrough {
		filedThrough = *snap.LastRootEpoch
	}
	if snap.Pending != nil && snap.Pending.Seq > 0 && snap.Pending.Epoch > filedThrough {
		filedThrough = snap.Pending.Epoch
	}

	latestClosed := w.cfg.latestClosedEpoch(headBlock)
	currentEpoch := latestClosed + 1
	snap.CurrentEpoch = currentEpoch

	// Build list of closed epochs to inspect: latestClosed down to latestClosed-3.
	var closedEpochs []uint64
	for i := 0; i < rootwatchClosedEpochCount; i++ {
		if latestClosed < uint64(i) {
			break
		}
		ep := latestClosed - uint64(i)
		if ep == 0 {
			break
		}
		closedEpochs = append(closedEpochs, ep)
	}

	// Step 3: Best-effort vault logs for block detail (capture, commit, finalize).
	// Log failures never override a state decided from vault eth_call reads.
	ranges := w.buildLogRanges(closedEpochs, headBlock)
	events, logsRPC, logsOK := w.fetchLogsBestEffort(ctx, ranges, closedEpochs, snap.LastFundedEpoch)
	if logsRPC != "" {
		snap.RPCUsed = rootwatchEndpointIdentity(logsRPC)
	}
	// lastFunded also advances when emission is deferred. Without the logs that
	// show a deferral, a snapshot that did not grow shows the same thing.
	if !logsOK && snap.PoolFunding != nil {
		for _, row := range snap.PoolFunding.Epochs {
			if row.Added != nil && *row.Added == "0" {
				if events.deferred == nil {
					events.deferred = map[uint64]uint64{}
				}
				events.deferred[row.Epoch] = 0 // block unknown without logs
			}
		}
	}
	if !logsOK {
		snap.Notes = "logs unavailable"
	}

	// Step 4: Build epoch states (current epoch + last 4 closed epochs, newest first).
	epochs := make([]rootwatchEpochStatus, 0, 1+len(closedEpochs))
	curEnd := w.cfg.epochEndBlock(currentEpoch)
	curDue := w.cfg.epochDueBlock(currentEpoch)
	curStatus := rootwatchEpochStatus{
		Epoch:    currentEpoch,
		State:    "not_closed",
		EndBlock: curEnd,
		DueBlock: curDue,
	}
	if t := w.cfg.estimateBlockTime(curDue, headBlock, headTime); !t.IsZero() {
		curStatus.DueTimeUTC = t.Format(time.RFC3339)
	}
	epochs = append(epochs, curStatus)

	for _, ep := range closedEpochs {
		st := w.evalClosedEpoch(ep, headBlock, headTime, events, stateKnown, filedThrough, snap.LastFundedEpoch, snap.Pending)
		epochs = append(epochs, st)
	}

	snap.Epochs = epochs
	if len(epochs) > 1 {
		lc := epochs[1]
		snap.LatestClosed = &lc
	}

	snap.Status = computeOverallStatus(snap.LatestClosed)
	if !stateKnown {
		snap.Error = "vault state read failed"
		return snap, false, errors.New(snap.Error)
	}
	return snap, true, nil
}

type blockRange struct {
	from uint64
	to   uint64
}

func (w *rootWatcher) buildLogRanges(closedEpochs []uint64, headBlock uint64) []blockRange {
	if len(closedEpochs) == 0 {
		return nil
	}
	var out []blockRange
	// Latest closed epoch: scan from its end block through headBlock in chunks of <= 3000.
	latestEnd := w.cfg.epochEndBlock(closedEpochs[0])
	if latestEnd <= headBlock {
		out = append(out, chunkBlockRange(latestEnd, headBlock, rootwatchMaxLogRange)...)
	}
	// Earlier closed epochs: scan [endBlock, min(headBlock, endBlock+2999)] (1 chunk each).
	for _, ep := range closedEpochs[1:] {
		start := w.cfg.epochEndBlock(ep)
		if start > headBlock {
			continue
		}
		end := start + rootwatchMaxLogRange - 1
		if end > headBlock {
			end = headBlock
		}
		if end >= latestEnd {
			if latestEnd == 0 {
				continue
			}
			end = latestEnd - 1
		}
		if start <= end {
			out = append(out, chunkBlockRange(start, end, rootwatchMaxLogRange)...)
		}
	}
	return out
}

func chunkBlockRange(from, to, maxSpan uint64) []blockRange {
	if to < from || maxSpan == 0 {
		return nil
	}
	var chunks []blockRange
	for cur := from; cur <= to; {
		end := cur + maxSpan - 1
		if end > to || end < cur {
			end = to
		}
		chunks = append(chunks, blockRange{from: cur, to: end})
		if end == to {
			break
		}
		cur = end + 1
	}
	return chunks
}

func (w *rootWatcher) fetchLogsBestEffort(
	ctx context.Context,
	ranges []blockRange,
	closedEpochs []uint64,
	lastFunded *uint64,
) (parsedVaultEvents, string, bool) {
	bestEv := newParsedVaultEvents()
	for _, ep := range w.cfg.RPCEndpoints {
		ev, err := w.fetchLogsFromEndpoint(ctx, ep, ranges)
		if ev.totalLogs > bestEv.totalLogs {
			bestEv = ev
		}
		if err != nil {
			continue
		}
		if logsLookEmpty(ev, closedEpochs, lastFunded) {
			continue
		}
		return ev, ep, true
	}
	return bestEv, "", false
}

// logsLookEmpty detects lite endpoints that return [] for eth_getLogs.
// If no EmissionCaptured event was observed for any closed epoch that should
// have one, the endpoint's logs cannot be trusted to declare a missed root.
func logsLookEmpty(ev parsedVaultEvents, closedEpochs []uint64, lastFunded *uint64) bool {
	if len(closedEpochs) == 0 {
		return false
	}
	if len(ev.captured) > 0 || len(ev.committed) > 0 || len(ev.deferred) > 0 {
		return false
	}
	if lastFunded != nil && *lastFunded > 0 {
		for _, ep := range closedEpochs {
			if ep <= *lastFunded {
				return true
			}
		}
	}
	// Even without lastFundedEpoch, 4 closed epochs returning zero vault logs
	// means eth_getLogs is empty (lite node or pruned logs).
	return true
}

func (w *rootWatcher) fetchLogsFromEndpoint(ctx context.Context, endpoint string, ranges []blockRange) (parsedVaultEvents, error) {
	ev := newParsedVaultEvents()
	for _, r := range ranges {
		callCtx, cancel := context.WithTimeout(ctx, rootwatchLogCallTimeout)
		logs, err := w.rpcGetLogs(callCtx, endpoint, r.from, r.to)
		cancel()
		if err != nil {
			return ev, err
		}
		ev.totalLogs += len(logs)
		for _, l := range logs {
			w.applyVaultLog(&ev, l)
		}
	}
	return ev, nil
}

func (w *rootWatcher) applyVaultLog(ev *parsedVaultEvents, l rpcLogEntry) {
	if len(l.Topics) < 3 {
		return
	}
	bn, err := parseHexUint64(l.BlockNumber)
	if err != nil {
		return
	}
	t0 := strings.ToLower(l.Topics[0])
	switch t0 {
	case rootwatchTopicEmissionCaptured:
		ep, err1 := parseHexUint64(l.Topics[1])
		noID, err2 := parseHexUint64(l.Topics[2])
		if err1 == nil && err2 == nil && noID == w.cfg.PoolNoID {
			if prev, ok := ev.captured[ep]; !ok || bn < prev {
				ev.captured[ep] = bn
			}
		}
	case rootwatchTopicEmissionDeferred:
		ep, err1 := parseHexUint64(l.Topics[1])
		noID, err2 := parseHexUint64(l.Topics[2])
		if err1 == nil && err2 == nil && noID == w.cfg.PoolNoID {
			if prev, ok := ev.deferred[ep]; !ok || bn < prev {
				ev.deferred[ep] = bn
			}
		}
	case rootwatchTopicDistributionCommitted:
		noID, err1 := parseHexUint64(l.Topics[1])
		ep, err2 := parseDataWordUint64(l.Data, 0)
		if err1 == nil && err2 == nil && noID == w.cfg.PoolNoID {
			if prev, ok := ev.committed[ep]; !ok || bn < prev {
				ev.committed[ep] = bn
			}
		}
	case rootwatchTopicDistributionFinalized:
		noID, err1 := parseHexUint64(l.Topics[1])
		ep, err2 := parseDataWordUint64(l.Data, 1)
		if err1 == nil && err2 == nil && noID == w.cfg.PoolNoID {
			if prev, ok := ev.finalized[ep]; !ok || bn < prev {
				ev.finalized[ep] = bn
			}
		}
	}
}

func (w *rootWatcher) evalClosedEpoch(
	ep uint64,
	headBlock uint64,
	headTime time.Time,
	ev parsedVaultEvents,
	stateKnown bool,
	filedThrough uint64,
	lastFunded *uint64,
	pend *rootwatchPending,
) rootwatchEpochStatus {
	endBlock := w.cfg.epochEndBlock(ep)
	dueBlock := w.cfg.epochDueBlock(ep)
	st := rootwatchEpochStatus{
		Epoch:    ep,
		EndBlock: endBlock,
		DueBlock: dueBlock,
	}
	if t := w.cfg.estimateBlockTime(dueBlock, headBlock, headTime); !t.IsZero() {
		st.DueTimeUTC = t.Format(time.RFC3339)
	}
	if capBlock, ok := ev.captured[ep]; ok {
		cb := capBlock
		st.CapturedBlock = &cb
	}
	if finBlock, ok := ev.finalized[ep]; ok {
		fb := finBlock
		st.FinalizedBlock = &fb
	}
	if _, ok := ev.deferred[ep]; ok {
		st.Deferred = true
	}

	// 1. Commit event in logs, or active pending(noId) for this epoch.
	if cb, ok := ev.committed[ep]; ok {
		commitBlock := cb
		st.State = "committed"
		st.CommitBlock = &commitBlock
		st.CommittedLate = commitBlock > dueBlock
		if t := w.cfg.estimateBlockTime(commitBlock, headBlock, headTime); !t.IsZero() {
			st.CommitTimeUTC = t.Format(time.RFC3339)
		}
		return st
	}
	if pend != nil && pend.Seq > 0 && pend.Epoch == ep {
		st.State = "committed"
		if pend.CommittedBlock > 0 {
			commitBlock := pend.CommittedBlock
			st.CommitBlock = &commitBlock
			st.CommittedLate = commitBlock > dueBlock
			if t := w.cfg.estimateBlockTime(commitBlock, headBlock, headTime); !t.IsZero() {
				st.CommitTimeUTC = t.Format(time.RFC3339)
			}
		} else {
			st.Reason = "root filed (read from vault state)"
		}
		return st
	}

	// 2. Vault state shows a finalized or pending root covering this epoch.
	if stateKnown && filedThrough >= ep {
		if filedThrough == ep {
			st.State = "committed"
			st.Reason = "root filed (read from vault state)"
			return st
		}
		st.State = "covered"
		st.Reason = "paid with a later root"
		return st
	}

	// 3. Commit window is still open.
	if headBlock <= dueBlock && stateKnown {
		st.State = "window_open"
		left := dueBlock - headBlock
		mins := int64(math.Round(float64(left*w.cfg.BlockSeconds) / 60.0))
		st.BlocksLeft = &left
		st.MinutesLeft = &mins
		return st
	}

	// 4. Past due with known vault state, not yet filed, funded, and not deferred.
	funded := (lastFunded != nil && *lastFunded >= ep) || st.CapturedBlock != nil
	if headBlock > dueBlock && stateKnown && filedThrough < ep && funded && !st.Deferred {
		st.State = "missed"
		overdue := headBlock - dueBlock
		hours := math.Round((float64(overdue*w.cfg.BlockSeconds)/3600.0)*10.0) / 10.0
		st.OverdueBlocks = &overdue
		st.OverdueHours = &hours
		return st
	}

	// 5. Fallback: never mark red when state could not be read or funding/deferral is unclear.
	st.State = "unknown"
	if !stateKnown {
		st.Reason = "chain read failed"
	} else if st.Deferred {
		st.Reason = fmt.Sprintf("emission deferred for epoch %d", ep)
	} else {
		st.Reason = "chain read failed"
	}
	return st
}

func computeOverallStatus(latest *rootwatchEpochStatus) string {
	if latest == nil {
		return "unknown"
	}
	switch latest.State {
	case "missed":
		return "missed"
	case "window_open":
		if latest.BlocksLeft != nil && *latest.BlocksLeft < rootwatchWarnBannerBlocks {
			return "warning"
		}
		return "window_open"
	case "committed", "covered":
		return "ok"
	default:
		return "unknown"
	}
}

// --- JSON-RPC helpers ---

// rootwatchEndpointIdentity never exposes endpoint credentials or token-bearing paths.
func rootwatchEndpointIdentity(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return u.Hostname()
}

func (w *rootWatcher) rpcCall(ctx context.Context, endpoint, method string, params any, out any) error {
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return errors.New("invalid RPC endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.client.Do(req)
	if err != nil {
		return errors.New("RPC request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("rpc HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return err
	}
	if env.Error != nil {
		return fmt.Errorf("rpc error %d", env.Error.Code)
	}
	if len(env.Result) == 0 || string(env.Result) == "null" {
		return errors.New("rpc empty result")
	}
	return json.Unmarshal(env.Result, out)
}

func (w *rootWatcher) rpcHeadBlock(ctx context.Context, endpoint string) (uint64, time.Time, error) {
	var bnHex string
	if err := w.rpcCall(ctx, endpoint, "eth_blockNumber", []any{}, &bnHex); err != nil {
		return 0, time.Time{}, err
	}
	bn, err := parseHexUint64(bnHex)
	if err != nil {
		return 0, time.Time{}, err
	}
	var blk struct {
		Timestamp string `json:"timestamp"`
	}
	var ts time.Time
	if err := w.rpcCall(ctx, endpoint, "eth_getBlockByNumber", []any{bnHex, false}, &blk); err == nil {
		if sec, perr := parseHexUint64(blk.Timestamp); perr == nil && sec > 0 {
			ts = time.Unix(int64(sec), 0).UTC()
		}
	}
	return bn, ts, nil
}

func (w *rootWatcher) rpcUintCallFallback(ctx context.Context, selector string, arg uint64) (uint64, bool) {
	data := selector + encodeUint256Word(arg)
	callObj := map[string]string{
		"to":   w.cfg.VaultAddress,
		"data": data,
	}
	for _, ep := range w.cfg.RPCEndpoints {
		var resHex string
		if err := w.rpcCall(ctx, ep, "eth_call", []any{callObj, "latest"}, &resHex); err != nil {
			continue
		}
		v, err := parseDataWordUint64(resHex, 0)
		if err == nil {
			return v, true
		}
	}
	return 0, false
}

func (w *rootWatcher) rpcRootEpochFallback(ctx context.Context, noID, index uint64) (uint64, bool) {
	data := rootwatchSelectorRoots + encodeUint256Word(noID) + encodeUint256Word(index)
	callObj := map[string]string{
		"to":   w.cfg.VaultAddress,
		"data": data,
	}
	for _, ep := range w.cfg.RPCEndpoints {
		var resHex string
		if err := w.rpcCall(ctx, ep, "eth_call", []any{callObj, "latest"}, &resHex); err != nil {
			continue
		}
		// 5 words: root(0), total(1), leafCount(2), epoch(3), ledgerHash(4)
		s := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(resHex), "0x"), "0X")
		if len(s) < 5*64 {
			continue
		}
		v, err := parseDataWordUint64(resHex, 3)
		if err == nil {
			return v, true
		}
	}
	return 0, false
}

func (w *rootWatcher) rpcPendingFallback(ctx context.Context, noID uint64) (rootwatchPending, bool) {
	data := rootwatchSelectorPending + encodeUint256Word(noID)
	callObj := map[string]string{
		"to":   w.cfg.VaultAddress,
		"data": data,
	}
	for _, ep := range w.cfg.RPCEndpoints {
		var resHex string
		if err := w.rpcCall(ctx, ep, "eth_call", []any{callObj, "latest"}, &resHex); err != nil {
			continue
		}
		// 8 words: seq(0), root(1), total(2), leafCount(3), epoch(4), ledgerHash(5), committedBlock(6), openDemands(7)
		seq, err0 := parseDataWordUint64(resHex, 0)
		leafCount, err3 := parseDataWordUint64(resHex, 3)
		epoch, err4 := parseDataWordUint64(resHex, 4)
		committedBlock, err6 := parseDataWordUint64(resHex, 6)
		openDemands, err7 := parseDataWordUint64(resHex, 7)
		if err0 == nil && err3 == nil && err4 == nil && err6 == nil && err7 == nil {
			return rootwatchPending{
				Seq:            seq,
				Epoch:          epoch,
				CommittedBlock: committedBlock,
				OpenDemands:    openDemands,
				LeafCount:      leafCount,
			}, true
		}
	}
	return rootwatchPending{}, false
}

func (w *rootWatcher) rpcGetLogs(ctx context.Context, endpoint string, fromBlock, toBlock uint64) ([]rpcLogEntry, error) {
	filter := map[string]any{
		"address":   w.cfg.VaultAddress,
		"fromBlock": fmt.Sprintf("0x%x", fromBlock),
		"toBlock":   fmt.Sprintf("0x%x", toBlock),
	}
	var logs []rpcLogEntry
	if err := w.rpcCall(ctx, endpoint, "eth_getLogs", []any{filter}, &logs); err != nil {
		return nil, err
	}
	return logs, nil
}

func encodeUint256Word(v uint64) string {
	b := make([]byte, 32)
	new(big.Int).SetUint64(v).FillBytes(b)
	return hex.EncodeToString(b)
}

func parseHexUint64(s string) (uint64, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "0x")
	s = strings.TrimPrefix(s, "0X")
	if s == "" {
		return 0, errors.New("empty hex")
	}
	s = strings.TrimLeft(s, "0")
	if s == "" {
		return 0, nil
	}
	return strconv.ParseUint(s, 16, 64)
}

func parseDataWordUint64(dataHex string, wordIdx int) (uint64, error) {
	s := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(dataHex), "0x"), "0X")
	start := wordIdx * 64
	end := start + 64
	if len(s) < end {
		return 0, fmt.Errorf("data too short for word %d", wordIdx)
	}
	return parseHexUint64(s[start:end])
}

// parseDataWordBig decodes one 32-byte word of ABI return data as a uint256.
func parseDataWordBig(dataHex string, wordIdx int) (*big.Int, error) {
	s := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(dataHex), "0x"), "0X")
	start := wordIdx * 64
	end := start + 64
	if len(s) < end {
		return nil, fmt.Errorf("data too short for word %d", wordIdx)
	}
	b, err := hex.DecodeString(s[start:end])
	if err != nil {
		return nil, err
	}
	return new(big.Int).SetBytes(b), nil
}

// rpcFundedThroughFallback reads fundedThrough(noID, epoch) at the given block.
// It returns nil when every endpoint fails. An endpoint that has not reached the
// block refuses it, so a lagging fallback cannot answer with an older state.
func (w *rootWatcher) rpcFundedThroughFallback(ctx context.Context, noID, epoch uint64, block string) *big.Int {
	data := rootwatchSelectorFundedThru + encodeUint256Word(noID) + encodeUint256Word(epoch)
	callObj := map[string]string{
		"to":   w.cfg.VaultAddress,
		"data": data,
	}
	for _, ep := range w.cfg.RPCEndpoints {
		var resHex string
		if err := w.rpcCall(ctx, ep, "eth_call", []any{callObj, block}, &resHex); err != nil {
			continue
		}
		if v, err := parseDataWordBig(resHex, 0); err == nil {
			return v
		}
	}
	return nil
}

// rpcPoolFirstEpochFallback reads firstEpoch from pools(noID). Its struct is
// (bytes32 hotkey, uint64 firstEpoch, bool registered), so firstEpoch is word 1.
func (w *rootWatcher) rpcPoolFirstEpochFallback(ctx context.Context, noID uint64, block string) (uint64, bool) {
	data := rootwatchSelectorPools + encodeUint256Word(noID)
	callObj := map[string]string{
		"to":   w.cfg.VaultAddress,
		"data": data,
	}
	for _, ep := range w.cfg.RPCEndpoints {
		var resHex string
		if err := w.rpcCall(ctx, ep, "eth_call", []any{callObj, block}, &resHex); err != nil {
			continue
		}
		if v, err := parseDataWordUint64(resHex, 1); err == nil {
			return v, true
		}
	}
	return 0, false
}

// raoToAlpha4 formats a rao amount as alpha with 4 decimals, rounding half up.
// One alpha is 1e9 rao, so 1e5 rao is one unit of the fourth decimal.
func raoToAlpha4(rao *big.Int) string {
	q := new(big.Int).Add(rao, big.NewInt(50000))
	q.Quo(q, big.NewInt(100000))
	whole, frac := new(big.Int).QuoRem(q, big.NewInt(10000), new(big.Int))
	return fmt.Sprintf("%s.%04d", whole.String(), frac.Int64())
}

// fetchPoolFunding reads fundedThrough for the newest funded epochs of the pool
// (noId, PoolNoID). It returns false when the pool or the funding reads cannot
// be used at all. Single failed reads only produce nil fields.
func (w *rootWatcher) fetchPoolFunding(ctx context.Context, headBlock uint64, lastFunded *uint64) (*rootwatchPoolFunding, bool) {
	if lastFunded == nil {
		return nil, false
	}
	// The reads run before the root state is published, so they share one
	// short deadline and cannot hold back an alert for long.
	ctx, cancel := context.WithTimeout(ctx, rootwatchFundingTimeout)
	defer cancel()
	block := fmt.Sprintf("0x%x", headBlock)
	firstEpoch, ok := w.rpcPoolFirstEpochFallback(ctx, w.cfg.PoolNoID, block)
	if !ok {
		return nil, false
	}
	out := &rootwatchPoolFunding{
		Source: "chain",
		Block:  headBlock,
		Epochs: []rootwatchFundingEpoch{},
	}
	// lastFunded was read at latest, which can be one epoch past headBlock. The
	// pinned read below keeps the list consistent with the block shown.
	lf, ok := w.rpcLastFundedAt(ctx, w.cfg.PoolNoID, block)
	if !ok {
		return nil, false
	}
	if firstEpoch == 0 || lf < firstEpoch {
		out.ReadAt = w.now().UnixMilli()
		return out, true
	}

	start := firstEpoch
	if lf-firstEpoch+1 > rootwatchFundingWindow {
		start = lf - (rootwatchFundingWindow - 1)
	}

	// The zero baseline applies only before the first v2 epoch. Any other start
	// needs a read of the snapshot just before it.
	var prev *big.Int
	if start == firstEpoch {
		prev = new(big.Int)
	} else {
		prev = w.rpcFundedThroughFallback(ctx, w.cfg.PoolNoID, start-1, block)
	}

	// The snapshot is a running total, so it never goes down. A lower value is a
	// bad read and must not become the baseline of the next epoch.
	high := new(big.Int)
	if prev != nil {
		high.Set(prev)
	}
	known := w.knownFunding()

	anyRead := false
	for e := start; e <= lf; e++ {
		cur := w.rpcFundedThroughFallback(ctx, w.cfg.PoolNoID, e, block)
		lower := cur != nil && cur.Cmp(high) < 0
		if cur != nil && !lower {
			high.Set(cur)
		} else if old, ok := known[e]; ok {
			// A settled snapshot does not change, so keep the figure already read.
			out.Epochs = append(out.Epochs, old)
			prev, _ = new(big.Int).SetString(*old.Cumulative, 10)
			continue
		}
		row := rootwatchFundingEpoch{Epoch: e}
		if cur != nil {
			anyRead = true
			cum := cur.String()
			row.Cumulative = &cum
			if prev != nil && !lower {
				d := new(big.Int).Sub(cur, prev)
				if d.Sign() >= 0 {
					added := d.String()
					alpha := raoToAlpha4(d)
					row.Added = &added
					row.AddedAlpha = &alpha
				}
			}
		}
		out.Epochs = append(out.Epochs, row)
		prev = cur
		if lower {
			prev = nil
		}
	}
	out.ReadAt = w.now().UnixMilli()
	if !anyRead {
		return nil, false
	}
	return out, true
}

// knownFunding returns the complete rows of the last good poll by epoch.
func (w *rootWatcher) knownFunding() map[uint64]rootwatchFundingEpoch {
	rows := map[uint64]rootwatchFundingEpoch{}
	if prev := w.previousPoolFunding(); prev != nil {
		for _, row := range prev.Epochs {
			if row.Cumulative != nil && row.Added != nil {
				rows[row.Epoch] = row
			}
		}
	}
	return rows
}

// rpcLastFundedAt reads lastFundedEpoch(noID) at the given block.
func (w *rootWatcher) rpcLastFundedAt(ctx context.Context, noID uint64, block string) (uint64, bool) {
	callObj := map[string]string{
		"to":   w.cfg.VaultAddress,
		"data": rootwatchSelectorLastFunded + encodeUint256Word(noID),
	}
	for _, ep := range w.cfg.RPCEndpoints {
		var resHex string
		if err := w.rpcCall(ctx, ep, "eth_call", []any{callObj, block}, &resHex); err != nil {
			continue
		}
		if v, err := parseDataWordUint64(resHex, 0); err == nil {
			return v, true
		}
	}
	return 0, false
}

// previousPoolFunding returns the funding block of the last good poll, or nil.
func (w *rootWatcher) previousPoolFunding() *rootwatchPoolFunding {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if !w.hasGood {
		return nil
	}
	return w.lastGood.PoolFunding
}

// --- Discord alerts with restart-safe dedupe ---

type rootwatchAlertRecord struct {
	Warned    bool   `json:"warned,omitempty"`
	Missed    bool   `json:"missed,omitempty"`
	Recovered bool   `json:"recovered,omitempty"`
	LastState string `json:"last_state,omitempty"`
}

type rootwatchAlerter struct {
	mu        sync.Mutex
	storePath string
	send      func(string) bool
	loaded    bool
	dirty     bool
	store     map[string]rootwatchAlertRecord
}

func newRootwatchAlerter(storePath string, send func(string) bool) *rootwatchAlerter {
	return &rootwatchAlerter{
		storePath: storePath,
		send:      send,
	}
}

func (a *rootwatchAlerter) resolvePath() string {
	if a.storePath != "" {
		return a.storePath
	}
	return filepath.Join(stateDir(), "rootwatch_notified.json")
}

func (a *rootwatchAlerter) loadLocked() error {
	if a.loaded {
		return nil
	}
	b, err := os.ReadFile(a.resolvePath())
	if errors.Is(err, os.ErrNotExist) {
		a.store = map[string]rootwatchAlertRecord{}
		a.loaded = true
		return nil
	}
	if err != nil {
		return err
	}
	var m map[string]rootwatchAlertRecord
	if err := json.Unmarshal(b, &m); err != nil || m == nil {
		/* a damaged store would silence root alerts for good: set it aside and
		   start over, which at worst repeats the alert of the latest epoch */
		fmt.Printf("[rootwatch] alert store is damaged, starting a new one (old file kept as %s.bad)\n", a.resolvePath())
		if err := os.Rename(a.resolvePath(), a.resolvePath()+".bad"); err != nil {
			return err
		}
		m = map[string]rootwatchAlertRecord{}
	}
	a.store = m
	a.loaded = true
	return nil
}

func (a *rootwatchAlerter) saveLocked() error {
	path := a.resolvePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(a.store)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, b, 0o600)
}

func (a *rootwatchAlerter) deliver(msg string) bool {
	if a.send != nil {
		return a.send(msg)
	}
	url := discordWebhookURL()
	if url == "" {
		return false
	}
	status, err := sendDiscordWebhook(url, msg)
	if err != nil {
		fmt.Printf("[webhook] %s\n", webhookFailureText(status, err))
		return false
	}
	return status >= 200 && status < 300
}

func formatDueShortUTC(iso string) string {
	if iso == "" {
		return "unknown UTC"
	}
	t, err := time.Parse(time.RFC3339, iso)
	if err != nil {
		return iso
	}
	return t.UTC().Format("Jan 2, 15:04 UTC")
}

// handleSnapshot posts once per state transition:
//   - warning when fewer than 100 blocks remain with no commit
//   - MISSED when the window ends with no commit (for the latest closed epoch)
//   - RECOVERED when a previously missed epoch receives a late commit
func (a *rootwatchAlerter) handleSnapshot(snap rootwatchSnapshot) {
	if snap.Stale || snap.Error != "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.loadLocked(); err != nil {
		fmt.Printf("[rootwatch] alert store load error: %v\n", err)
		return
	}

	var latestEpoch uint64
	if snap.LatestClosed != nil {
		latestEpoch = snap.LatestClosed.Epoch
	}

	for _, ep := range snap.Epochs {
		if ep.State == "unknown" || ep.State == "not_closed" {
			continue
		}
		key := strconv.FormatUint(ep.Epoch, 10)
		rec := a.store[key]

		switch ep.State {
		case "window_open":
			if ep.Epoch == latestEpoch && ep.BlocksLeft != nil && *ep.BlocksLeft < rootwatchWarnAlertBlocks && !rec.Warned && !rec.Missed {
				if a.deliver(fmt.Sprintf("SN25 root warning: Epoch %d payout root not filed yet. %d blocks left (due by block %d).",
					ep.Epoch, *ep.BlocksLeft, ep.DueBlock)) {
					rec.Warned = true
					rec.LastState = "warning"
					a.store[key] = rec
					a.dirty = true
				}
			}
		case "missed":
			if ep.Epoch == latestEpoch && !rec.Missed {
				if a.deliver(fmt.Sprintf("SN25 root MISSED: Epoch %d payout root was due by block %d (%s). Payouts wait for the next root.",
					ep.Epoch, ep.DueBlock, formatDueShortUTC(ep.DueTimeUTC))) {
					rec.Missed = true
					rec.LastState = "missed"
					a.store[key] = rec
					a.dirty = true
				}
			}
		case "committed", "covered":
			if rec.Missed && !rec.Recovered {
				var msg string
				if ep.State == "covered" {
					msg = fmt.Sprintf("SN25 root RECOVERED: Epoch %d payout covered by a later root.", ep.Epoch)
				} else if ep.CommitBlock != nil {
					msg = fmt.Sprintf("SN25 root RECOVERED: Epoch %d payout root committed at block %d.", ep.Epoch, *ep.CommitBlock)
				} else {
					msg = fmt.Sprintf("SN25 root RECOVERED: Epoch %d payout root filed (read from vault state).", ep.Epoch)
				}
				if a.deliver(msg) {
					rec.Recovered = true
					rec.LastState = "recovered"
					a.store[key] = rec
					a.dirty = true
				}
			}
		}
	}

	// The display window is bounded, but a missed alert can remain unresolved
	// longer. Only use complete, fresh vault state for these older records.
	if !snap.Stale && snap.Error == "" && snap.RootCount != nil && snap.Pending != nil && (*snap.RootCount == 0 || snap.LastRootEpoch != nil) {
		var filedThrough uint64
		if snap.LastRootEpoch != nil {
			filedThrough = *snap.LastRootEpoch
		}
		if snap.Pending.Seq > 0 && snap.Pending.Epoch > filedThrough {
			filedThrough = snap.Pending.Epoch
		}
		visible := make(map[uint64]bool, len(snap.Epochs))
		for _, ep := range snap.Epochs {
			visible[ep.Epoch] = true
		}
		for key, rec := range a.store {
			ep, err := strconv.ParseUint(key, 10, 64)
			if err != nil || ep == 0 || visible[ep] || !rec.Missed || rec.Recovered || ep > filedThrough {
				continue
			}
			msg := fmt.Sprintf("SN25 root RECOVERED: Epoch %d payout covered by a later root.", ep)
			if ep == filedThrough {
				msg = fmt.Sprintf("SN25 root RECOVERED: Epoch %d payout root filed (read from vault state).", ep)
			}
			if a.deliver(msg) {
				rec.Recovered = true
				rec.LastState = "recovered"
				a.store[key] = rec
				a.dirty = true
			}
		}
	}

	if a.dirty {
		if err := a.saveLocked(); err != nil {
			fmt.Printf("[rootwatch] alert store save error: %v\n", err)
		} else {
			a.dirty = false
		}
	}
}
