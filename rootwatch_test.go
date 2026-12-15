package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeRPCLog struct {
	Address     string   `json:"address"`
	Topics      []string `json:"topics"`
	Data        string   `json:"data"`
	BlockNumber string   `json:"blockNumber"`
}

type fakeRPCState struct {
	mu              sync.Mutex
	headBlock       uint64
	headTimestamp   uint64
	rootCount       uint64
	lastRootEpoch   uint64
	lastFundedEpoch uint64
	pending         rootwatchPending
	logs            []fakeRPCLog
	emptyLogs       bool
	failAll         bool
	failCalls       bool
	failLogs        bool
	maxRangeSeen    uint64
	getLogsCalls    int
}

func (f *fakeRPCState) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			JSONRPC string            `json:"jsonrpc"`
			ID      json.RawMessage   `json:"id"`
			Method  string            `json:"method"`
			Params  []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}

		f.mu.Lock()
		defer f.mu.Unlock()

		if f.failAll {
			http.Error(w, "rpc down", http.StatusServiceUnavailable)
			return
		}

		writeResult := func(res any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  res,
			})
		}
		writeErr := func(code int, msg string) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": code, "message": msg},
			})
		}

		switch req.Method {
		case "eth_blockNumber":
			writeResult(fmt.Sprintf("0x%x", f.headBlock))
		case "eth_getBlockByNumber":
			writeResult(map[string]any{
				"number":    fmt.Sprintf("0x%x", f.headBlock),
				"timestamp": fmt.Sprintf("0x%x", f.headTimestamp),
			})
		case "eth_call":
			if f.failCalls {
				writeErr(-32000, "eth_call failed")
				return
			}
			var callObj struct {
				To   string `json:"to"`
				Data string `json:"data"`
			}
			if len(req.Params) < 1 || json.Unmarshal(req.Params[0], &callObj) != nil {
				writeErr(-32602, "invalid params")
				return
			}
			data := strings.ToLower(callObj.Data)
			switch {
			case strings.HasPrefix(data, rootwatchSelectorRootCount):
				writeResult("0x" + encodeUint256Hex(f.rootCount))
			case strings.HasPrefix(data, rootwatchSelectorRoots):
				// 5 words: root(0), total(1), leafCount(2), epoch(3), ledgerHash(4)
				var sb strings.Builder
				sb.WriteString("0x")
				sb.WriteString(encodeUint256Hex(0)) // root
				sb.WriteString(encodeUint256Hex(0)) // total
				sb.WriteString(encodeUint256Hex(0)) // leafCount
				sb.WriteString(encodeUint256Hex(f.lastRootEpoch))
				sb.WriteString(encodeUint256Hex(0)) // ledgerHash
				writeResult(sb.String())
			case strings.HasPrefix(data, rootwatchSelectorLastFunded):
				writeResult("0x" + encodeUint256Hex(f.lastFundedEpoch))
			case strings.HasPrefix(data, rootwatchSelectorPending):
				// 8 words: seq, root, total, leafCount, epoch, ledgerHash, committedBlock, openDemands
				var sb strings.Builder
				sb.WriteString("0x")
				sb.WriteString(encodeUint256Hex(f.pending.Seq))
				sb.WriteString(encodeUint256Hex(0)) // root
				sb.WriteString(encodeUint256Hex(0)) // total
				sb.WriteString(encodeUint256Hex(f.pending.LeafCount))
				sb.WriteString(encodeUint256Hex(f.pending.Epoch))
				sb.WriteString(encodeUint256Hex(0)) // ledgerHash
				sb.WriteString(encodeUint256Hex(f.pending.CommittedBlock))
				sb.WriteString(encodeUint256Hex(f.pending.OpenDemands))
				writeResult(sb.String())
			default:
				writeErr(-32000, "unknown selector")
			}
		case "eth_getLogs":
			f.getLogsCalls++
			if f.failLogs {
				http.Error(w, "logs failed", http.StatusInternalServerError)
				return
			}
			var filter struct {
				Address   string `json:"address"`
				FromBlock string `json:"fromBlock"`
				ToBlock   string `json:"toBlock"`
				Topics    []any  `json:"topics"`
			}
			if len(req.Params) < 1 || json.Unmarshal(req.Params[0], &filter) != nil {
				writeErr(-32602, "invalid filter")
				return
			}
			from, err1 := parseHexUint64(filter.FromBlock)
			to, err2 := parseHexUint64(filter.ToBlock)
			if err1 != nil || err2 != nil || to < from {
				writeErr(-32602, "invalid block range")
				return
			}
			span := to - from + 1
			if span > f.maxRangeSeen {
				f.maxRangeSeen = span
			}
			if span > rootwatchMaxLogRange {
				writeErr(-32000, "range exceeds 3000 blocks")
				return
			}
			if f.emptyLogs {
				writeResult([]fakeRPCLog{})
				return
			}
			var out []fakeRPCLog
			for _, l := range f.logs {
				bn, err := parseHexUint64(l.BlockNumber)
				if err != nil {
					continue
				}
				if bn >= from && bn <= to {
					out = append(out, l)
				}
			}
			if out == nil {
				out = []fakeRPCLog{}
			}
			writeResult(out)
		default:
			writeErr(-32601, "method not found")
		}
	}
}

func encodeUint256Hex(v uint64) string {
	b := make([]byte, 32)
	new(big.Int).SetUint64(v).FillBytes(b)
	return hex.EncodeToString(b)
}

func makeEmissionCapturedLog(epoch, noID, block uint64) fakeRPCLog {
	return fakeRPCLog{
		Address: rootwatchVaultAddress,
		Topics: []string{
			rootwatchTopicEmissionCaptured,
			"0x" + encodeUint256Hex(epoch),
			"0x" + encodeUint256Hex(noID),
		},
		Data:        "0x" + encodeUint256Hex(100) + encodeUint256Hex(100) + encodeUint256Hex(100),
		BlockNumber: fmt.Sprintf("0x%x", block),
	}
}

func makeDistributionCommittedLog(noID, seq, epoch, block uint64) fakeRPCLog {
	return fakeRPCLog{
		Address: rootwatchVaultAddress,
		Topics: []string{
			rootwatchTopicDistributionCommitted,
			"0x" + encodeUint256Hex(noID),
			"0x" + encodeUint256Hex(seq),
		},
		Data: "0x" +
			encodeUint256Hex(epoch) +
			encodeUint256Hex(0) + // root
			encodeUint256Hex(1000) + // total
			encodeUint256Hex(10) + // leafCount
			encodeUint256Hex(0) + // ledgerHash
			encodeUint256Hex(0), // replacedSeq
		BlockNumber: fmt.Sprintf("0x%x", block),
	}
}

func makeDistributionFinalizedLog(noID, seq, rootIndex, epoch, block uint64) fakeRPCLog {
	return fakeRPCLog{
		Address: rootwatchVaultAddress,
		Topics: []string{
			rootwatchTopicDistributionFinalized,
			"0x" + encodeUint256Hex(noID),
			"0x" + encodeUint256Hex(seq),
		},
		Data: "0x" +
			encodeUint256Hex(rootIndex) +
			encodeUint256Hex(epoch) +
			encodeUint256Hex(0) + // root
			encodeUint256Hex(1000) + // total
			encodeUint256Hex(10) + // leafCount
			encodeUint256Hex(0), // ledgerHash
		BlockNumber: fmt.Sprintf("0x%x", block),
	}
}

func TestRootwatchSelectorsAndTopics(t *testing.T) {
	if rootwatchSelectorRootCount != "0x619ebd13" {
		t.Fatalf("rootCount selector = %s, want 0x619ebd13", rootwatchSelectorRootCount)
	}
	if rootwatchSelectorRoots != "0x0fc3cec0" {
		t.Fatalf("roots selector = %s, want 0x0fc3cec0", rootwatchSelectorRoots)
	}
	for name, h := range map[string]string{
		"EmissionCaptured":      rootwatchTopicEmissionCaptured,
		"EmissionDeferred":      rootwatchTopicEmissionDeferred,
		"DistributionCommitted": rootwatchTopicDistributionCommitted,
		"DistributionFinalized": rootwatchTopicDistributionFinalized,
	} {
		if !strings.HasPrefix(h, "0x") || len(h) != 66 {
			t.Errorf("%s topic invalid: %q", name, h)
		}
	}
}

func TestRootwatchEpochSchedule(t *testing.T) {
	cfg := defaultRootwatchConfig()
	cases := []struct {
		epoch   uint64
		wantEnd uint64
		wantDue uint64
	}{
		{7, 9600028, 9601228},
		{8, 9650428, 9651628},
		{9, 9700828, 9702028},
		{10, 9751228, 9752428},
	}
	for _, tc := range cases {
		if got := cfg.epochEndBlock(tc.epoch); got != tc.wantEnd {
			t.Errorf("epoch %d end = %d, want %d", tc.epoch, got, tc.wantEnd)
		}
		if got := cfg.epochDueBlock(tc.epoch); got != tc.wantDue {
			t.Errorf("epoch %d due = %d, want %d", tc.epoch, got, tc.wantDue)
		}
	}
}

func TestRootwatchStateMachineFixtures(t *testing.T) {
	// Recorded chain fixtures from 2026-12-13 04:03 UTC (head block 9,710,894).
	headTimeEpoch9 := uint64(time.Date(2026, 12, 13, 4, 3, 0, 0, time.UTC).Unix())

	baseLogs := []fakeRPCLog{
		makeEmissionCapturedLog(6, 1, 9549631),
		makeDistributionCommittedLog(1, 3, 6, 9549650),
		makeEmissionCapturedLog(7, 1, 9600031),
		// Epoch 7 missed: no DistributionCommitted.
		makeEmissionCapturedLog(8, 1, 9650431),
		makeDistributionCommittedLog(1, 4, 8, 9650447),
		makeDistributionFinalizedLog(1, 4, 3, 8, 9664847),
		makeEmissionCapturedLog(9, 1, 9700831),
		// Epoch 9 missed: no DistributionCommitted through head 9,710,894.
	}

	tests := []struct {
		name              string
		rpc               *fakeRPCState
		wantOverallStatus string
		wantLatestEpoch   uint64
		wantLatestState   string
		wantEpochStates   map[uint64]string
		checkExtra        func(t *testing.T, snap rootwatchSnapshot)
	}{
		{
			name: "live epoch 9 missed with failing logs decided from vault state",
			rpc: &fakeRPCState{
				headBlock:       9710988,
				headTimestamp:   headTimeEpoch9 + (9710988-9710894)*12,
				rootCount:       4,
				lastRootEpoch:   8,
				lastFundedEpoch: 9,
				pending:         rootwatchPending{Seq: 0},
				failLogs:        true,
			},
			wantOverallStatus: "missed",
			wantLatestEpoch:   9,
			wantLatestState:   "missed",
			wantEpochStates: map[uint64]string{
				10: "not_closed",
				9:  "missed",
				8:  "committed",
				7:  "covered",
				6:  "covered",
			},
			checkExtra: func(t *testing.T, snap rootwatchSnapshot) {
				if snap.HeadBlock != 9710988 {
					t.Errorf("head_block = %d, want 9710988", snap.HeadBlock)
				}
				if snap.RootCount == nil || *snap.RootCount != 4 {
					t.Errorf("root_count = %v, want 4", snap.RootCount)
				}
				if snap.LastRootEpoch == nil || *snap.LastRootEpoch != 8 {
					t.Errorf("last_root_epoch = %v, want 8", snap.LastRootEpoch)
				}
				if snap.Error != "" {
					t.Errorf("error = %q, want empty when vault state succeeded", snap.Error)
				}
				if snap.Notes != "logs unavailable" {
					t.Errorf("notes = %q, want %q", snap.Notes, "logs unavailable")
				}
				ep9 := findEpochStatus(t, snap, 9)
				if ep9.DueBlock != 9702028 {
					t.Errorf("ep9 due_block = %d, want 9702028", ep9.DueBlock)
				}
				if ep9.OverdueBlocks == nil || *ep9.OverdueBlocks != 8960 {
					t.Errorf("ep9 overdue_blocks = %v, want 8960", ep9.OverdueBlocks)
				}
				ep8 := findEpochStatus(t, snap, 8)
				if ep8.Reason != "root filed (read from vault state)" {
					t.Errorf("ep8 reason = %q, want %q", ep8.Reason, "root filed (read from vault state)")
				}
				ep7 := findEpochStatus(t, snap, 7)
				if ep7.Reason != "paid with a later root" {
					t.Errorf("ep7 reason = %q, want %q", ep7.Reason, "paid with a later root")
				}
			},
		},
		{
			name: "live epoch 9 missed with empty lite logs decided from vault state",
			rpc: &fakeRPCState{
				headBlock:       9710988,
				headTimestamp:   headTimeEpoch9 + (9710988-9710894)*12,
				rootCount:       4,
				lastRootEpoch:   8,
				lastFundedEpoch: 9,
				pending:         rootwatchPending{Seq: 0},
				emptyLogs:       true,
			},
			wantOverallStatus: "missed",
			wantLatestEpoch:   9,
			wantLatestState:   "missed",
			wantEpochStates: map[uint64]string{
				10: "not_closed",
				9:  "missed",
				8:  "committed",
				7:  "covered",
				6:  "covered",
			},
			checkExtra: func(t *testing.T, snap rootwatchSnapshot) {
				if snap.Error != "" {
					t.Errorf("error = %q, want empty", snap.Error)
				}
				if snap.Notes != "logs unavailable" {
					t.Errorf("notes = %q, want %q", snap.Notes, "logs unavailable")
				}
			},
		},
		{
			name: "epoch 9 missed and epoch 8 committed and epoch 7 covered with logs",
			rpc: &fakeRPCState{
				headBlock:       9710894,
				headTimestamp:   headTimeEpoch9,
				rootCount:       4,
				lastRootEpoch:   8,
				lastFundedEpoch: 9,
				pending:         rootwatchPending{Seq: 0},
				logs:            baseLogs,
			},
			wantOverallStatus: "missed",
			wantLatestEpoch:   9,
			wantLatestState:   "missed",
			wantEpochStates: map[uint64]string{
				10: "not_closed",
				9:  "missed",
				8:  "committed",
				7:  "covered",
				6:  "committed",
			},
			checkExtra: func(t *testing.T, snap rootwatchSnapshot) {
				if snap.HeadBlock != 9710894 {
					t.Errorf("head_block = %d, want 9710894", snap.HeadBlock)
				}
				if snap.RootCount == nil || *snap.RootCount != 4 {
					t.Errorf("root_count = %v, want 4", snap.RootCount)
				}
				if snap.LastRootEpoch == nil || *snap.LastRootEpoch != 8 {
					t.Errorf("last_root_epoch = %v, want 8", snap.LastRootEpoch)
				}
				ep9 := findEpochStatus(t, snap, 9)
				if ep9.DueBlock != 9702028 {
					t.Errorf("ep9 due_block = %d, want 9702028", ep9.DueBlock)
				}
				if ep9.OverdueBlocks == nil || *ep9.OverdueBlocks != 8866 {
					t.Errorf("ep9 overdue_blocks = %v, want 8866", ep9.OverdueBlocks)
				}
				if ep9.OverdueHours == nil || *ep9.OverdueHours < 29.0 || *ep9.OverdueHours > 30.0 {
					t.Errorf("ep9 overdue_hours = %v, want ~29.6", ep9.OverdueHours)
				}
				if ep9.DueTimeUTC == "" {
					t.Errorf("ep9 due_time_utc empty")
				}
				ep8 := findEpochStatus(t, snap, 8)
				if ep8.CommitBlock == nil || *ep8.CommitBlock != 9650447 {
					t.Errorf("ep8 commit_block = %v, want 9650447", ep8.CommitBlock)
				}
				if ep8.CommittedLate {
					t.Errorf("ep8 committed_late = true, want false")
				}
				ep7 := findEpochStatus(t, snap, 7)
				if ep7.Reason != "paid with a later root" {
					t.Errorf("ep7 reason = %q, want %q", ep7.Reason, "paid with a later root")
				}
			},
		},
		{
			name: "epoch 8 committed in window when head is during epoch 9",
			rpc: &fakeRPCState{
				headBlock:       9670000,
				headTimestamp:   headTimeEpoch9 - (9710894-9670000)*12,
				rootCount:       4,
				lastRootEpoch:   8,
				lastFundedEpoch: 8,
				pending:         rootwatchPending{Seq: 0},
				logs:            baseLogs,
			},
			wantOverallStatus: "ok",
			wantLatestEpoch:   8,
			wantLatestState:   "committed",
			wantEpochStates: map[uint64]string{
				9: "not_closed",
				8: "committed",
				7: "covered",
				6: "committed",
			},
		},
		{
			name: "window open with 250 blocks left",
			rpc: &fakeRPCState{
				headBlock:       9702028 - 250, // 9,701,778
				headTimestamp:   headTimeEpoch9 - (9710894-(9702028-250))*12,
				rootCount:       4,
				lastRootEpoch:   8,
				lastFundedEpoch: 9,
				pending:         rootwatchPending{Seq: 0},
				failLogs:        true,
			},
			wantOverallStatus: "warning",
			wantLatestEpoch:   9,
			wantLatestState:   "window_open",
			wantEpochStates: map[uint64]string{
				10: "not_closed",
				9:  "window_open",
				8:  "committed",
				7:  "covered",
			},
			checkExtra: func(t *testing.T, snap rootwatchSnapshot) {
				ep9 := findEpochStatus(t, snap, 9)
				if ep9.BlocksLeft == nil || *ep9.BlocksLeft != 250 {
					t.Errorf("ep9 blocks_left = %v, want 250", ep9.BlocksLeft)
				}
				if ep9.MinutesLeft == nil || *ep9.MinutesLeft != 50 {
					t.Errorf("ep9 minutes_left = %v, want 50", ep9.MinutesLeft)
				}
			},
		},
		{
			name: "all eth_calls failing gives unknown and never red",
			rpc: &fakeRPCState{
				headBlock:     9710988,
				headTimestamp: headTimeEpoch9 + (9710988-9710894)*12,
				failCalls:     true,
				failLogs:      true,
			},
			wantOverallStatus: "unknown",
			wantLatestEpoch:   9,
			wantLatestState:   "unknown",
			wantEpochStates: map[uint64]string{
				10: "not_closed",
				9:  "unknown",
				8:  "unknown",
				7:  "unknown",
				6:  "unknown",
			},
			checkExtra: func(t *testing.T, snap rootwatchSnapshot) {
				if snap.LastRootEpoch != nil {
					t.Errorf("last_root_epoch = %v, want nil", snap.LastRootEpoch)
				}
				raw, err := json.Marshal(snap)
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}
				if !strings.Contains(string(raw), `"last_root_epoch":null`) {
					t.Errorf("expected last_root_epoch:null in JSON, got %s", string(raw))
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.rpc.handler())
			defer srv.Close()

			cfg := defaultRootwatchConfig()
			cfg.RPCEndpoints = []string{srv.URL}
			w := newRootWatcher(cfg, srv.Client(), func() time.Time {
				return time.Date(2026, 12, 13, 4, 3, 5, 0, time.UTC)
			})

			snap := w.pollOnce(context.Background())

			if tc.rpc.maxRangeSeen > rootwatchMaxLogRange {
				t.Fatalf("eth_getLogs range %d exceeded max %d", tc.rpc.maxRangeSeen, rootwatchMaxLogRange)
			}
			if snap.Status != tc.wantOverallStatus {
				t.Errorf("status = %q, want %q (err=%q)", snap.Status, tc.wantOverallStatus, snap.Error)
			}
			if snap.LatestClosed == nil {
				t.Fatalf("latest_closed is nil")
			}
			if snap.LatestClosed.Epoch != tc.wantLatestEpoch {
				t.Errorf("latest_closed.epoch = %d, want %d", snap.LatestClosed.Epoch, tc.wantLatestEpoch)
			}
			if snap.LatestClosed.State != tc.wantLatestState {
				t.Errorf("latest_closed.state = %q, want %q", snap.LatestClosed.State, tc.wantLatestState)
			}
			for ep, wantSt := range tc.wantEpochStates {
				got := findEpochStatus(t, snap, ep)
				if got.State != wantSt {
					t.Errorf("epoch %d state = %q, want %q", ep, got.State, wantSt)
				}
			}
			if tc.checkExtra != nil {
				tc.checkExtra(t, snap)
			}
		})
	}
}

func TestRootwatchEndpointFallbackAndCache(t *testing.T) {
	headTime := uint64(time.Date(2026, 12, 13, 4, 3, 0, 0, time.UTC).Unix())
	badRPC := &fakeRPCState{failAll: true}
	liteRPC := &fakeRPCState{
		headBlock:       9710894,
		headTimestamp:   headTime,
		rootCount:       4,
		lastRootEpoch:   8,
		lastFundedEpoch: 9,
		emptyLogs:       true,
	}
	goodRPC := &fakeRPCState{
		headBlock:       9710894,
		headTimestamp:   headTime,
		rootCount:       4,
		lastRootEpoch:   8,
		lastFundedEpoch: 9,
		logs: []fakeRPCLog{
			makeEmissionCapturedLog(8, 1, 9650431),
			makeDistributionCommittedLog(1, 4, 8, 9650447),
			makeEmissionCapturedLog(9, 1, 9700831),
		},
	}

	srvBad := httptest.NewServer(badRPC.handler())
	defer srvBad.Close()
	srvLite := httptest.NewServer(liteRPC.handler())
	defer srvLite.Close()
	srvGood := httptest.NewServer(goodRPC.handler())
	defer srvGood.Close()

	cfg := defaultRootwatchConfig()
	cfg.RPCEndpoints = []string{srvBad.URL, srvLite.URL, srvGood.URL}
	now := time.Date(2026, 12, 13, 4, 3, 5, 0, time.UTC)
	w := newRootWatcher(cfg, srvGood.Client(), func() time.Time { return now })

	snap := w.pollOnce(context.Background())
	if snap.Status != "missed" {
		t.Fatalf("fallback poll status = %q, want missed (err=%q)", snap.Status, snap.Error)
	}

	// Now fail all endpoints and verify the last good result is cached and served as stale.
	goodRPC.mu.Lock()
	goodRPC.failAll = true
	goodRPC.mu.Unlock()
	liteRPC.mu.Lock()
	liteRPC.failAll = true
	liteRPC.mu.Unlock()

	now = now.Add(time.Minute)
	snap2 := w.pollOnce(context.Background())
	if !snap2.Stale {
		t.Errorf("expected stale=true when all RPCs fail after a good poll")
	}
	if snap2.HeadBlock != 9710894 || snap2.LatestClosed == nil || snap2.LatestClosed.Epoch != 9 {
		t.Errorf("cached good snapshot was lost: %+v", snap2)
	}

	// Verify HTTP handler JSON shape.
	req := httptest.NewRequest(http.MethodGet, "/api/rootwatch", nil)
	rec := httptest.NewRecorder()
	w.handleAPI(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/rootwatch status = %d, want 200", rec.Code)
	}
	var decoded map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("decode /api/rootwatch json: %v", err)
	}
	for _, field := range []string{"chain_id", "vault_address", "pool_no_id", "checked_at", "head_block", "last_root_epoch", "current_epoch", "latest_closed", "epochs", "status"} {
		if _, ok := decoded[field]; !ok {
			t.Errorf("/api/rootwatch JSON missing field %q", field)
		}
	}
}

func findEpochStatus(t *testing.T, snap rootwatchSnapshot, epoch uint64) rootwatchEpochStatus {
	t.Helper()
	for _, e := range snap.Epochs {
		if e.Epoch == epoch {
			return e
		}
	}
	t.Fatalf("epoch %d not found in snapshot epochs (%d items)", epoch, len(snap.Epochs))
	return rootwatchEpochStatus{}
}

func TestRootwatchEnvOverride(t *testing.T) {
	t.Setenv("ROOTWATCH_RPC", "https://rpc-a.example, https://rpc-b.example ")
	t.Setenv("ROOTWATCH_EPOCH_LENGTH", strconv.Itoa(50400))
	cfg := loadRootwatchConfigFromEnv()
	if len(cfg.RPCEndpoints) != 2 || cfg.RPCEndpoints[0] != "https://rpc-a.example" || cfg.RPCEndpoints[1] != "https://rpc-b.example" {
		t.Fatalf("RPCEndpoints = %v", cfg.RPCEndpoints)
	}
}

func TestRootwatchEpoch9FixtureJSONAndEndToEndAlert(t *testing.T) {
	headTime := uint64(time.Date(2026, 12, 13, 4, 3, 0, 0, time.UTC).Unix())
	rpc := &fakeRPCState{
		headBlock:       9710988,
		headTimestamp:   headTime,
		rootCount:       4,
		lastRootEpoch:   8,
		lastFundedEpoch: 9,
		pending:         rootwatchPending{Seq: 0},
		failLogs:        true,
	}
	srv := httptest.NewServer(rpc.handler())
	defer srv.Close()

	storePath := t.TempDir() + "/rootwatch_notified.json"
	var alerts []string
	alerter := newRootwatchAlerter(storePath, func(msg string) bool {
		alerts = append(alerts, msg)
		return true
	})

	cfg := defaultRootwatchConfig()
	cfg.RPCEndpoints = []string{srv.URL}
	w := newRootWatcher(cfg, srv.Client(), func() time.Time {
		return time.Date(2026, 12, 13, 4, 3, 5, 0, time.UTC)
	})
	w.onUpdate = alerter.handleSnapshot
	w.pollOnce(context.Background())

	req := httptest.NewRequest(http.MethodGet, "/api/rootwatch", nil)
	rec := httptest.NewRecorder()
	w.handleAPI(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("HTTP %d", rec.Code)
	}
	var snap rootwatchSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if snap.Status != "missed" || snap.CurrentEpoch != 10 || len(snap.Epochs) != 5 {
		t.Fatalf("unexpected fixture snapshot: status=%s current=%d epochs=%d", snap.Status, snap.CurrentEpoch, len(snap.Epochs))
	}
	if snap.LastRootEpoch == nil || *snap.LastRootEpoch != 8 {
		t.Fatalf("last_root_epoch = %v, want 8", snap.LastRootEpoch)
	}
	if len(alerts) != 1 || !strings.Contains(alerts[0], "MISSED") {
		t.Fatalf("expected 1 MISSED alert, got %v", alerts)
	}

	// Repeat poll while still missed -> no duplicate MISSED alert.
	w.pollOnce(context.Background())
	if len(alerts) != 1 {
		t.Fatalf("MISSED alert duplicated: %v", alerts)
	}

	// Simulate a later root epoch >= 9 appearing in vault state (even with logs still failing) -> RECOVERED alert.
	rpc.mu.Lock()
	rpc.headBlock = 9711010
	rpc.headTimestamp = headTime + (9711010-9710988)*12
	rpc.rootCount = 5
	rpc.lastRootEpoch = 10
	rpc.mu.Unlock()

	snapAfter := w.pollOnce(context.Background())
	if snapAfter.Status != "ok" {
		t.Fatalf("status after recovery = %q, want ok", snapAfter.Status)
	}
	if len(alerts) != 2 || !strings.Contains(alerts[1], "RECOVERED") {
		t.Fatalf("expected RECOVERED alert, got %v", alerts)
	}
	// Repeat poll -> RECOVERED must not duplicate.
	w.pollOnce(context.Background())
	if len(alerts) != 2 {
		t.Fatalf("RECOVERED alert duplicated: %v", alerts)
	}
}
