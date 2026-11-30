package main

// Regression tests for the PR 50 CodeRabbit finding on a source block whose
// database write fails: the block is the only durable record that keeps the
// provider from being asked again, so it must not be lost, and the write error
// must reach the caller instead of looking like a recorded block.

import (
	"database/sql"
	"net/http"
	"strings"
	"testing"
	"time"
)

/* failSourceStateWrites makes every price_source_state write fail */
func failSourceStateWrites(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`CREATE TRIGGER fail_source_state BEFORE INSERT ON price_source_state
		BEGIN SELECT RAISE(ABORT, 'state write failed'); END`); err != nil {
		t.Fatal(err)
	}
}

/* clearPendingSourceStates leaves no in-memory block behind for other tests */
func clearPendingSourceStates(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		pendingSourceStates.mu.Lock()
		pendingSourceStates.m = map[string]sourceState{}
		pendingSourceStates.mu.Unlock()
	})
}

// A block that cannot be stored must still keep the source closed: the write
// error comes back apart from the block, the gate retries the write, and the
// source is not asked again until the block is durable.
func TestSourceBlockWriteFailureKeepsTheSourceClosed(t *testing.T) {
	clearPendingSourceStates(t)
	restCooldowns.reset()
	sourceTelemetry.reset()
	t.Cleanup(func() {
		restCooldowns.reset()
		sourceTelemetry.reset()
	})
	db := priceArchiveDB(t)
	now := keysNow
	failSourceStateWrites(t, db)
	blocked := &sourceFetchError{Source: sourceBittensorAI, Status: http.StatusUnauthorized,
		Blocked: true, Detail: "HTTP 401 (key refused)"}
	stop, err := noteSourceFailure(db, sourceBittensorAI, blocked, now)
	if !stop || err == nil {
		t.Fatalf("stop=%v err=%v, want a stopped run and the state write error", stop, err)
	}
	if allowed, why := sourceGate(db, sourceBittensorAI, false, now); allowed {
		t.Fatalf("a block whose write failed let the source open: %s", why)
	}
	if _, ok, _ := getSourceState(db, sourceBittensorAI); ok {
		t.Fatal("the block was stored even though the write failed")
	}
	/* the page must name the pending block, not an older state */
	keys := func(string) string { return "k" }
	shown := ""
	for _, st := range priceSourceStates(db, keys) {
		if st.Source == sourceBittensorAI {
			shown = st.State
		}
	}
	if shown != stateUnavailable {
		t.Fatalf("page state = %q, want the pending block", shown)
	}
	/* the status page reads the same state */
	status := buildSourcesStatus(db, keys, now)
	shown = ""
	for _, row := range status.Sources {
		if row.ID == "rest:bittensor.ai" {
			shown = row.State
		}
	}
	if shown != "unavailable" {
		t.Fatalf("status page state = %q, want the pending block", shown)
	}
	/* once SQLite accepts writes, the retried block lands and stays in force */
	if _, err := db.Exec(`DROP TRIGGER fail_source_state`); err != nil {
		t.Fatal(err)
	}
	if allowed, why := sourceGate(db, sourceBittensorAI, false, now); allowed {
		t.Fatalf("the retried block did not keep the source closed: %s", why)
	}
	st, ok, err := getSourceState(db, sourceBittensorAI)
	if err != nil || !ok || st.State != stateUnavailable {
		t.Fatalf("stored state = %+v, %v, want the retried block", st, err)
	}
	if _, pending := pendingSourceState(sourceBittensorAI); pending {
		t.Fatal("the pending block was not cleared after its write landed")
	}
}

// A state read that fails is not a source never asked: it may hide a block or
// a Retry-After wait, so the gate keeps the source closed. A missing row is the
// normal first request and still opens the source.
func TestSourceGateKeepsTheSourceClosedWhenItsStateCannotBeRead(t *testing.T) {
	clearPendingSourceStates(t)
	db := priceArchiveDB(t)
	now := keysNow
	if err := setSourceState(db, sourceState{Source: sourceBittensorAI, State: stateUnavailable,
		Detail: "HTTP 401 (key refused)", UpdatedAt: now.Unix()}); err != nil {
		t.Fatal(err)
	}
	/* the block is stored, then the state table cannot be read at all */
	if _, err := db.Exec(`DROP TABLE price_source_state`); err != nil {
		t.Fatal(err)
	}
	if allowed, why := sourceGate(db, sourceBittensorAI, true, now); allowed {
		t.Fatalf("an unreadable state let the source open: %s", why)
	}
	/* the page names the fault instead of showing the source as never asked */
	shown := sourceState{}
	for _, st := range priceSourceStates(db, func(string) string { return "k" }) {
		if st.Source == sourceBittensorAI {
			shown = st
		}
	}
	if shown.State != stateError || !strings.Contains(shown.Detail, "not readable") {
		t.Fatalf("page state = %+v, want the unreadable state named", shown)
	}

	/* an empty state table is a source never asked: the first request goes out */
	if err := ensureSourceStateSchema(db); err != nil {
		t.Fatal(err)
	}
	if allowed, why := sourceGate(db, sourceBittensorAI, false, now); !allowed {
		t.Fatalf("a source that was never asked was kept closed: %s", why)
	}
}

// A fill that cannot record the block reports the write failure: the run stops
// on that source, the reason names the failed write, and the source is not
// asked again in the same run.
func TestGapFillReportsAStateWriteFailure(t *testing.T) {
	clearPendingSourceStates(t)
	hourlyWindow(t)
	db := priceArchiveDB(t)
	storeHours(t, db, allButHours(3)...)
	failSourceStateWrites(t, db)
	src := gapSource{name: sourceBittensorAI, refresh: true, maxSlots: 10,
		timeframes: map[string]bool{"1h": true},
		fetch: func(w fillWindow, ask func() error) (fillResult, error) {
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			return fillResult{}, &sourceFetchError{Source: sourceBittensorAI, Status: http.StatusUnauthorized,
				Blocked: true, Detail: "HTTP 401 (key refused)"}
		}}
	run, err := runGapFill(db, []gapSource{src}, func() time.Time { return keysNow }, noSleep)
	if err == nil || !strings.Contains(err.Error(), "state") {
		t.Fatalf("err = %v, want the state write failure", err)
	}
	if run.Disabled[sourceBittensorAI] != "source state not writable" {
		t.Fatalf("disabled = %q, want the failed state write named", run.Disabled[sourceBittensorAI])
	}
	if run.Requests != 1 {
		t.Fatalf("requests = %d, want the source asked once and then skipped", run.Requests)
	}
	if allowed, _ := sourceGate(db, sourceBittensorAI, false, keysNow); allowed {
		t.Fatal("the failed block let the source open again")
	}
}
