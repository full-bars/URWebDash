package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func u64ptr(v uint64) *uint64   { return &v }
func i64ptr(v int64) *int64     { return &v }
func f64ptr(v float64) *float64 { return &v }

func TestRootwatchAlertsAndRestartDedupe(t *testing.T) {
	storePath := filepath.Join(t.TempDir(), "rootwatch_notified.json")
	var sent []string
	sendFn := func(msg string) bool {
		sent = append(sent, msg)
		return true
	}

	alerter := newRootwatchAlerter(storePath, sendFn)

	// 1. Committed in window -> no alert.
	alerter.handleSnapshot(rootwatchSnapshot{
		Status: "ok",
		LatestClosed: &rootwatchEpochStatus{
			Epoch: 8, State: "committed", EndBlock: 9650428, DueBlock: 9651628, CommitBlock: u64ptr(9650447),
		},
		Epochs: []rootwatchEpochStatus{
			{Epoch: 9, State: "not_closed", EndBlock: 9700828, DueBlock: 9702028},
			{Epoch: 8, State: "committed", EndBlock: 9650428, DueBlock: 9651628, CommitBlock: u64ptr(9650447)},
		},
	})
	if len(sent) != 0 {
		t.Fatalf("expected 0 alerts for committed epoch, got %v", sent)
	}

	// 2. Unknown (chain read failed / lite logs) -> no alert.
	alerter.handleSnapshot(rootwatchSnapshot{
		Status: "unknown",
		LatestClosed: &rootwatchEpochStatus{
			Epoch: 9, State: "unknown", EndBlock: 9700828, DueBlock: 9702028,
		},
		Epochs: []rootwatchEpochStatus{
			{Epoch: 10, State: "not_closed", EndBlock: 9751228, DueBlock: 9752428},
			{Epoch: 9, State: "unknown", EndBlock: 9700828, DueBlock: 9702028},
		},
	})
	if len(sent) != 0 {
		t.Fatalf("expected 0 alerts for unknown state, got %v", sent)
	}

	// 3. Window open with 250 blocks left (>= 100) -> no Discord alert yet.
	alerter.handleSnapshot(rootwatchSnapshot{
		Status: "warning",
		LatestClosed: &rootwatchEpochStatus{
			Epoch: 9, State: "window_open", EndBlock: 9700828, DueBlock: 9702028,
			BlocksLeft: u64ptr(250), MinutesLeft: i64ptr(50),
		},
		Epochs: []rootwatchEpochStatus{
			{Epoch: 10, State: "not_closed", EndBlock: 9751228, DueBlock: 9752428},
			{Epoch: 9, State: "window_open", EndBlock: 9700828, DueBlock: 9702028, BlocksLeft: u64ptr(250), MinutesLeft: i64ptr(50)},
		},
	})
	if len(sent) != 0 {
		t.Fatalf("expected 0 alerts at 250 blocks left, got %v", sent)
	}

	// 4. Window open with 80 blocks left (< 100) -> 1 warning alert.
	warnSnap := rootwatchSnapshot{
		Status: "warning",
		LatestClosed: &rootwatchEpochStatus{
			Epoch: 9, State: "window_open", EndBlock: 9700828, DueBlock: 9702028,
			BlocksLeft: u64ptr(80), MinutesLeft: i64ptr(16),
		},
		Epochs: []rootwatchEpochStatus{
			{Epoch: 10, State: "not_closed", EndBlock: 9751228, DueBlock: 9752428},
			{Epoch: 9, State: "window_open", EndBlock: 9700828, DueBlock: 9702028, BlocksLeft: u64ptr(80), MinutesLeft: i64ptr(16)},
		},
	}
	alerter.handleSnapshot(warnSnap)
	if len(sent) != 1 || !strings.Contains(sent[0], "Epoch 9") || !strings.Contains(strings.ToLower(sent[0]), "warning") {
		t.Fatalf("expected 1 warning alert for epoch 9, got %v", sent)
	}
	// Repeat poll at 50 blocks left -> must not duplicate.
	warnSnap.LatestClosed.BlocksLeft = u64ptr(50)
	warnSnap.Epochs[1].BlocksLeft = u64ptr(50)
	alerter.handleSnapshot(warnSnap)
	if len(sent) != 1 {
		t.Fatalf("warning alert duplicated: %v", sent)
	}

	// 5. Window ends with no commit -> 1 MISSED alert.
	missedSnap := rootwatchSnapshot{
		Status: "missed",
		LatestClosed: &rootwatchEpochStatus{
			Epoch: 9, State: "missed", EndBlock: 9700828, DueBlock: 9702028,
			DueTimeUTC: "2026-12-11T22:29:48Z", OverdueBlocks: u64ptr(8866), OverdueHours: f64ptr(29.6),
		},
		Epochs: []rootwatchEpochStatus{
			{Epoch: 10, State: "not_closed", EndBlock: 9751228, DueBlock: 9752428},
			{Epoch: 9, State: "missed", EndBlock: 9700828, DueBlock: 9702028, DueTimeUTC: "2026-12-11T22:29:48Z", OverdueBlocks: u64ptr(8866), OverdueHours: f64ptr(29.6)},
			{Epoch: 7, State: "missed", EndBlock: 9600028, DueBlock: 9601228},
		},
	}
	alerter.handleSnapshot(missedSnap)
	if len(sent) != 2 || !strings.Contains(sent[1], "MISSED") || !strings.Contains(sent[1], "Epoch 9") {
		t.Fatalf("expected MISSED alert for epoch 9, got %v", sent)
	}

	// 6. Simulate process restart: new alerter reading the same persisted store.
	alerterAfterRestart := newRootwatchAlerter(storePath, sendFn)
	alerterAfterRestart.handleSnapshot(missedSnap)
	if len(sent) != 2 {
		t.Fatalf("MISSED alert repeated after restart: %v", sent)
	}

	// 7. Late commit appears -> 1 RECOVERED alert, deduped across restart.
	recoveredSnap := rootwatchSnapshot{
		Status: "ok",
		LatestClosed: &rootwatchEpochStatus{
			Epoch: 9, State: "committed", EndBlock: 9700828, DueBlock: 9702028,
			CommitBlock: u64ptr(9712000), CommittedLate: true,
		},
		Epochs: []rootwatchEpochStatus{
			{Epoch: 10, State: "not_closed", EndBlock: 9751228, DueBlock: 9752428},
			{Epoch: 9, State: "committed", EndBlock: 9700828, DueBlock: 9702028, CommitBlock: u64ptr(9712000), CommittedLate: true},
		},
	}
	alerterAfterRestart.handleSnapshot(recoveredSnap)
	if len(sent) != 3 || !strings.Contains(sent[2], "RECOVERED") || !strings.Contains(sent[2], "9712000") {
		t.Fatalf("expected RECOVERED alert for epoch 9, got %v", sent)
	}

	alerterAfterRestart2 := newRootwatchAlerter(storePath, sendFn)
	alerterAfterRestart2.handleSnapshot(recoveredSnap)
	if len(sent) != 3 {
		t.Fatalf("RECOVERED alert repeated after restart: %v", sent)
	}

	// 8. Covered recovery (e.g. epoch 10 missed, then epoch 11 root covers it) -> 1 RECOVERED alert.
	missed10 := rootwatchSnapshot{
		Status: "missed",
		LatestClosed: &rootwatchEpochStatus{
			Epoch: 10, State: "missed", EndBlock: 9751228, DueBlock: 9752428,
			DueTimeUTC: "2026-12-18T22:29:48Z",
		},
		Epochs: []rootwatchEpochStatus{
			{Epoch: 11, State: "not_closed", EndBlock: 9801628, DueBlock: 9802828},
			{Epoch: 10, State: "missed", EndBlock: 9751228, DueBlock: 9752428, DueTimeUTC: "2026-12-18T22:29:48Z"},
		},
	}
	alerterAfterRestart2.handleSnapshot(missed10)
	if len(sent) != 4 || !strings.Contains(sent[3], "MISSED") || !strings.Contains(sent[3], "Epoch 10") {
		t.Fatalf("expected MISSED alert for epoch 10, got %v", sent)
	}
	covered10 := rootwatchSnapshot{
		Status: "ok",
		LatestClosed: &rootwatchEpochStatus{
			Epoch: 10, State: "covered", EndBlock: 9751228, DueBlock: 9752428, Reason: "paid with a later root",
		},
		Epochs: []rootwatchEpochStatus{
			{Epoch: 11, State: "not_closed", EndBlock: 9801628, DueBlock: 9802828},
			{Epoch: 10, State: "covered", EndBlock: 9751228, DueBlock: 9752428, Reason: "paid with a later root"},
		},
	}
	alerterAfterRestart2.handleSnapshot(covered10)
	if len(sent) != 5 || !strings.Contains(sent[4], "RECOVERED") || !strings.Contains(sent[4], "Epoch 10") {
		t.Fatalf("expected RECOVERED alert for covered epoch 10, got %v", sent)
	}
}

func TestRootwatchRecoveryOutsideDisplayWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "alerts.json")
	var sent []string
	allow := true
	send := func(msg string) bool { sent = append(sent, msg); return allow }
	a := newRootwatchAlerter(path, send)
	missed := rootwatchSnapshot{LatestClosed: &rootwatchEpochStatus{Epoch: 9}, Epochs: []rootwatchEpochStatus{{Epoch: 9, State: "missed"}}}
	a.handleSnapshot(missed)
	if len(sent) != 1 {
		t.Fatalf("missing initial alert: %v", sent)
	}
	covered := rootwatchSnapshot{RootCount: u64ptr(1), LastRootEpoch: u64ptr(15), Pending: &rootwatchPending{}, Epochs: []rootwatchEpochStatus{{Epoch: 15, State: "committed"}}}
	failed := covered
	failed.Error = "vault state read failed"
	a.handleSnapshot(failed)
	if len(sent) != 1 {
		t.Fatalf("failed read sent alert: %v", sent)
	}
	incomplete := covered
	incomplete.Pending = nil
	a.handleSnapshot(incomplete)
	if len(sent) != 1 {
		t.Fatalf("incomplete read sent alert: %v", sent)
	}
	allow = false
	a.handleSnapshot(covered)
	if len(sent) != 2 || !strings.Contains(sent[1], "Epoch 9 payout covered by a later root") {
		t.Fatalf("missing recovery attempt: %v", sent)
	}
	allow = true
	a = newRootwatchAlerter(path, send)
	a.handleSnapshot(covered)
	if len(sent) != 3 {
		t.Fatalf("failed delivery was not retried: %v", sent)
	}
	a = newRootwatchAlerter(path, send)
	a.handleSnapshot(covered)
	if len(sent) != 3 {
		t.Fatalf("recovery repeated after restart: %v", sent)
	}
}
