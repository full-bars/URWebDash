package main

// Regression tests for the PR 50 CodeRabbit finding on a source block whose
// database write fails: the block is the only durable record that keeps the
// provider from being asked again, so it must not be lost, and the write error
// must reach the caller instead of looking like a recorded block.

import (
	"database/sql"
	"net/http"
	"path/filepath"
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
		pendingSourceStates.m = map[pendingSourceKey]sourceState{}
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
	if _, pending := pendingSourceStateFor(db, sourceBittensorAI); pending {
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

// A successful fill clears the pending block of the install database that
// stored the success only. One process can open two install databases: another
// database's block that failed to land still makes no request, so this write
// must leave its retry in force.
func TestGapFillSuccessClearsOnlyItsOwnPendingBlock(t *testing.T) {
	clearPendingSourceStates(t)
	hourlyWindow(t)
	dbThis := priceArchiveDB(t)
	dbOther := priceArchiveDB(t)
	now := keysNow
	failSourceStateWrites(t, dbOther)
	blocked := &sourceFetchError{Source: sourceBittensorAI, Status: http.StatusUnauthorized,
		Blocked: true, Detail: "HTTP 401 (key refused)"}
	if _, err := noteSourceFailure(dbOther, sourceBittensorAI, blocked, now); err == nil {
		t.Fatal("the failed state write was not reported")
	}
	if _, pending := pendingSourceStateFor(dbOther, sourceBittensorAI); !pending {
		t.Fatal("the block that failed to land is not pending")
	}
	/* a fill stores its success in the first database at the same stamp */
	storeHours(t, dbThis, allButHours(3)...)
	src := gapSource{name: sourceBittensorAI, refresh: true, maxSlots: 10,
		timeframes: map[string]bool{"1h": true},
		fetch: func(w fillWindow, ask func() error) (fillResult, error) {
			if err := ask(); err != nil {
				return fillResult{}, err
			}
			return fillResult{Candles: []priceCandle{{T: w.From, Open: 2, High: 3, Low: 1, Close: 2}}}, nil
		}}
	if _, err := runGapFill(dbThis, []gapSource{src}, func() time.Time { return keysNow }, noSleep); err != nil {
		t.Fatalf("fill: %v", err)
	}
	if st := stateOf(t, dbThis, sourceBittensorAI); st.State != stateOK {
		t.Fatalf("the storing database's state = %q, want the stored success", st.State)
	}
	if _, pending := pendingSourceStateFor(dbOther, sourceBittensorAI); !pending {
		t.Fatal("another install database's success cleared this database's pending block")
	}
	if allowed, _ := sourceGate(dbOther, sourceBittensorAI, false, keysNow); allowed {
		t.Fatal("the pending block no longer keeps its own database closed")
	}
}

// A pending block belongs to the install database whose write failed. One
// process can open two install databases: the block must not close the source
// in the other one, and the other's successful write must not clear it.
func TestPendingSourceBlockIsScopedToItsDatabase(t *testing.T) {
	clearPendingSourceStates(t)
	open := func(name string) *sql.DB {
		t.Helper()
		db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), name))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		if err := ensurePriceArchiveSchema(db); err != nil {
			t.Fatal(err)
		}
		return db
	}
	dbA, dbB := open("a.db"), open("b.db")
	now := keysNow
	failSourceStateWrites(t, dbA)
	blocked := &sourceFetchError{Source: sourceBittensorAI, Status: http.StatusUnauthorized,
		Blocked: true, Detail: "HTTP 401 (key refused)"}
	if _, err := noteSourceFailure(dbA, sourceBittensorAI, blocked, now); err == nil {
		t.Fatal("the failed state write was not reported")
	}
	if _, pending := pendingSourceStateFor(dbA, sourceBittensorAI); !pending {
		t.Fatal("the block that failed to land is not pending")
	}
	/* the second install database has no block of its own: its source opens */
	if allowed, why := sourceGate(dbB, sourceBittensorAI, false, now); !allowed {
		t.Fatalf("another install database's block closed the source: %s", why)
	}
	/* its own successful write supersedes nothing in the first database */
	if _, err := noteSourceFailure(dbB, sourceBittensorAI,
		&sourceFetchError{Source: sourceBittensorAI, Status: http.StatusBadRequest, Detail: "HTTP 400"}, now); err != nil {
		t.Fatalf("the second database's write: %v", err)
	}
	if _, pending := pendingSourceStateFor(dbA, sourceBittensorAI); !pending {
		t.Fatal("the second database's write cleared the first one's pending block")
	}
	if allowed, _ := sourceGate(dbA, sourceBittensorAI, false, now); allowed {
		t.Fatal("the pending block no longer keeps its own database closed")
	}
}
