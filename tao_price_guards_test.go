package main

// Regression tests for PR 50 CodeRabbit findings on the TAO/USD fill: an older
// success must not clear a newer provider block, two writes in one second keep
// their real order, and ranking clears only the block it read. A failed
// reservation write is a database error, not a spent provider budget.

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A success is stamped with the moment its request went out and a refusal with
// the moment its answer arrived, so a success from an earlier request cannot
// clear a block a newer refusal just wrote.
func TestOlderSuccessDoesNotClearANewerProviderBlock(t *testing.T) {
	db := taoTestDB(t)
	blockedAt := time.Unix(1_700_100_000, 0)
	setTaoSourceState(db, sourceState{
		Source: sourceCoinGecko, State: stateUnavailable, Detail: "HTTP 401 (access refused)",
		Until: blockedAt.Add(taoBlockedCooldown).Unix(), UpdatedAt: blockedAt.Unix(),
	})
	/* the success comes from a fill that started before the refusal arrived */
	setTaoSourceStateIfNotOlder(db, sourceState{
		Source: sourceCoinGecko, State: stateOK, UpdatedAt: blockedAt.Add(-time.Minute).Unix(),
	})
	st, ok := getTaoSourceState(db, sourceCoinGecko)
	if !ok || st.State != stateUnavailable || st.Until != blockedAt.Add(taoBlockedCooldown).Unix() {
		t.Fatalf("state = %+v, want the newer block kept", st)
	}

	/* a retry that is not older, after a key change or an expiry, does update */
	setTaoSourceStateIfNotOlder(db, sourceState{
		Source: sourceCoinGecko, State: stateOK, UpdatedAt: blockedAt.Add(time.Second).Unix(),
	})
	st, ok = getTaoSourceState(db, sourceCoinGecko)
	if !ok || st.State != stateOK {
		t.Fatalf("state = %+v, want the later success recorded", st)
	}
}

// The fill's success write goes through the ordered store: a refusal recorded by
// another fill while this request was in flight must survive it.
func TestTaoFillSuccessKeepsAConcurrentBlock(t *testing.T) {
	taoResetGlobals(t)
	db := taoTestDB(t)
	now := time.Unix(1_700_100_000, 0)
	slot, _, ok := taoExpectedWindow("30m", now)
	if !ok {
		t.Fatal("no 30m window")
	}
	src := taoHistorySource{
		ID: "cg:ohlc", Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
		Kind: taoKindOHLC, Verified: true, ClosedFinal: true, PerMinLimit: 30, MaxSlotsPerCall: 10,
		SupportsTF: func(string) bool { return true },
		Fetch: func(client *http.Client, tf string, step int64, missing []int64, at time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
			if err := admit(); err != nil {
				return nil, 0, err
			}
			/* another fill's refusal lands while this request is in flight */
			setTaoSourceState(db, sourceState{
				Source: sourceCoinGecko, State: stateUnavailable, Detail: "HTTP 401 (access refused)",
				Until: time.Now().Add(taoBlockedCooldown).Unix(), UpdatedAt: time.Now().Unix(),
			})
			return []taoCandle{{
				T: slot, Timeframe: tf, Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
				Kind: taoKindOHLC, Open: 1, High: 1, Low: 1, Close: 1, FetchedAt: at.Unix(),
			}}, 0, nil
		},
	}
	rep, err := fillTaoTimeframe(db, nil, []taoHistorySource{src}, "30m", now)
	if err != nil {
		t.Fatalf("fill: %v", err)
	}
	if rep.Stored != 1 {
		t.Fatalf("stored = %d, want 1", rep.Stored)
	}
	st, ok := getTaoSourceState(db, sourceCoinGecko)
	if !ok || st.State != stateUnavailable {
		t.Fatalf("state = %+v, want the concurrent block kept", st)
	}
}

// Two fills can overlap inside one second: the success carries the fill's
// start and the refusal the moment its answer arrived, so the nanosecond order
// must keep the refusal that arrived after the request started, and let a retry
// that started after the refusal replace it.
func TestSameSecondRefusalSurvivesAnEarlierSuccess(t *testing.T) {
	db := taoTestDB(t)
	base := time.Unix(1_700_100_000, 0)
	refusedAt := base.Add(600 * time.Millisecond)
	setTaoSourceState(db, sourceState{
		Source: sourceCoinGecko, State: stateUnavailable, Detail: "HTTP 401 (access refused)",
		Until: refusedAt.Add(taoBlockedCooldown).Unix(), UpdatedAt: refusedAt.Unix(), UpdatedNS: refusedAt.UnixNano(),
	})
	/* the other fill started 500ms before the refusal and succeeded */
	startedAt := base.Add(100 * time.Millisecond)
	setTaoSourceStateIfNotOlder(db, sourceState{
		Source: sourceCoinGecko, State: stateOK, UpdatedAt: startedAt.Unix(), UpdatedNS: startedAt.UnixNano(),
	})
	st, ok := getTaoSourceState(db, sourceCoinGecko)
	if !ok || st.State != stateUnavailable || st.Detail != "HTTP 401 (access refused)" {
		t.Fatalf("state = %+v, want the same-second refusal kept", st)
	}
	/* a retry that starts 200ms after the refusal may still replace it */
	retryAt := base.Add(800 * time.Millisecond)
	setTaoSourceStateIfNotOlder(db, sourceState{
		Source: sourceCoinGecko, State: stateOK, UpdatedAt: retryAt.Unix(), UpdatedNS: retryAt.UnixNano(),
	})
	st, ok = getTaoSourceState(db, sourceCoinGecko)
	if !ok || st.State != stateOK {
		t.Fatalf("state = %+v, want the later retry recorded", st)
	}
}

// The fill's own success write goes through the same ordering: a refusal
// recorded by another fill while this request was in flight keeps the block
// even when both stamps land in the same second.
func TestTaoFillKeepsASameSecondConcurrentBlock(t *testing.T) {
	taoResetGlobals(t)
	db := taoTestDB(t)
	now := time.Unix(1_700_100_000, 100_000_000)
	slot, _, ok := taoExpectedWindow("30m", now)
	if !ok {
		t.Fatal("no 30m window")
	}
	src := taoHistorySource{
		ID: "cg:ohlc", Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
		Kind: taoKindOHLC, Verified: true, ClosedFinal: true, PerMinLimit: 30, MaxSlotsPerCall: 10,
		SupportsTF: func(string) bool { return true },
		Fetch: func(client *http.Client, tf string, step int64, missing []int64, at time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
			if err := admit(); err != nil {
				return nil, 0, err
			}
			/* the refusal arrives 400ms after this fill started, in its second */
			refusedAt := now.Add(500 * time.Millisecond)
			setTaoSourceState(db, sourceState{
				Source: sourceCoinGecko, State: stateUnavailable, Detail: "HTTP 401 (access refused)",
				Until: refusedAt.Add(taoBlockedCooldown).Unix(), UpdatedAt: refusedAt.Unix(), UpdatedNS: refusedAt.UnixNano(),
			})
			return []taoCandle{{
				T: slot, Timeframe: tf, Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
				Kind: taoKindOHLC, Open: 1, High: 1, Low: 1, Close: 1, FetchedAt: at.Unix(),
			}}, 0, nil
		},
	}
	rep, err := fillTaoTimeframe(db, nil, []taoHistorySource{src}, "30m", now)
	if err != nil {
		t.Fatalf("fill: %v", err)
	}
	if rep.Stored != 1 {
		t.Fatalf("stored = %d, want 1", rep.Stored)
	}
	if st, ok := getTaoSourceState(db, sourceCoinGecko); !ok || st.State != stateUnavailable {
		t.Fatalf("state = %+v, want the same-second refusal kept", st)
	}
}

// Ranking clears a block only when the row is still the one it read. A refusal
// another fill wrote after that read must survive, and ranking must use the
// state now stored instead of ranking a provider whose new block it deleted.
func TestClearTaoSourceStateOnlyClearsTheVersionItRead(t *testing.T) {
	db := taoTestDB(t)
	now := time.Unix(1_700_100_000, 0)
	setTaoSourceState(db, sourceState{
		Source: sourceCoinGecko, State: stateUnavailable, Detail: "HTTP 401 (access refused)",
		Until: now.Unix(), UpdatedAt: now.Unix(), UpdatedNS: now.UnixNano(),
	})
	read, ok := getTaoSourceState(db, sourceCoinGecko)
	if !ok {
		t.Fatal("no state to read")
	}
	later := now.Add(200 * time.Millisecond)
	setTaoSourceState(db, sourceState{
		Source: sourceCoinGecko, State: stateUnavailable, Detail: "HTTP 403 (access refused)",
		Until: later.Add(taoBlockedCooldown).Unix(), UpdatedAt: later.Unix(), UpdatedNS: later.UnixNano(),
	})
	if clearTaoSourceStateIfVersion(db, read) {
		t.Fatal("the clear matched a state ranking had not read")
	}
	if st, ok := getTaoSourceState(db, sourceCoinGecko); !ok || st.Detail != "HTTP 403 (access refused)" {
		t.Fatalf("state = %+v, want the newer refusal kept", st)
	}
	/* the row that was read is cleared while it is still the stored one */
	fresh, ok := getTaoSourceState(db, sourceCoinGecko)
	if !ok || !clearTaoSourceStateIfVersion(db, fresh) {
		t.Fatal("the row ranking read was not cleared")
	}
	if _, ok := getTaoSourceState(db, sourceCoinGecko); ok {
		t.Fatal("the cleared row is still stored")
	}
}

// When the delete cannot land, ranking keeps the stored block: a provider whose
// block could not be cleared is not handed to the fill as if it were free.
func TestRankingKeepsABlockItCouldNotClear(t *testing.T) {
	db := taoTestDB(t)
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	step := taoCandleSteps["30m"]
	env := func(k string) string {
		if k == "COINGECKO_API_KEY" {
			return "same-key"
		}
		return ""
	}
	setTaoSourceState(db, sourceState{
		Source: sourceCoinGecko, State: stateUnavailable,
		Detail:    "HTTP 401 (access refused) [key " + keyFingerprint("same-key") + "]",
		Until:     now.Add(-time.Second).Unix(),
		UpdatedAt: now.Add(-taoBlockedCooldown).Unix(),
		UpdatedNS: now.Add(-taoBlockedCooldown).UnixNano(),
	})
	/* the row changes under ranking: the delete it issues must not match it */
	if _, err := db.Exec(`CREATE TRIGGER hold_source_state BEFORE DELETE ON tao_source_state
		BEGIN SELECT RAISE(ABORT, 'held'); END`); err != nil {
		t.Fatal(err)
	}
	missing := []int64{now.Unix() - step}
	ranked, skipped, _ := rankTaoCandidates(db, defaultTaoHistorySources(env), "30m", step, missing, now)
	for _, c := range ranked {
		if c.Source.Source == sourceCoinGecko {
			t.Fatalf("a blocked provider was ranked after its clear failed: %+v", c)
		}
	}
	blocked := false
	for _, sk := range skipped {
		if sk.Source == sourceCoinGecko && strings.HasPrefix(sk.Reason, "blocked") {
			blocked = true
		}
	}
	if !blocked {
		t.Fatalf("the stored block is not reported: %+v", skipped)
	}
	if _, ok := getTaoSourceState(db, sourceCoinGecko); !ok {
		t.Fatal("the block a fill wrote was deleted unseen")
	}

	/* once the clear can land, the expired block lifts and the source ranks */
	if _, err := db.Exec(`DROP TRIGGER hold_source_state`); err != nil {
		t.Fatal(err)
	}
	ranked, _, _ = rankTaoCandidates(db, defaultTaoHistorySources(env), "30m", step, missing, now)
	found := false
	for _, c := range ranked {
		if c.Source.Source == sourceCoinGecko {
			found = true
		}
	}
	if !found {
		t.Fatal("an expired block kept the provider out after it could be cleared")
	}
	if _, ok := getTaoSourceState(db, sourceCoinGecko); ok {
		t.Fatal("the cleared block is still stored")
	}
}

// A database written before updated_ns existed migrates on open, and a legacy
// row keeps whole-second precision: it still reads and clears.
func TestTaoSourceStateGainsTheSubSecondStamp(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	const legacy = `CREATE TABLE tao_source_state (
		source TEXT PRIMARY KEY, state TEXT NOT NULL, detail TEXT NOT NULL,
		until INTEGER NOT NULL DEFAULT 0, updated_at INTEGER NOT NULL)`
	if _, err := db.Exec(legacy); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO tao_source_state (source, state, detail, until, updated_at)
		VALUES (?, ?, ?, ?, ?)`, sourceCoinGecko, stateUnavailable, "HTTP 401 (access refused)", 0, 1_700_100_000); err != nil {
		t.Fatal(err)
	}
	if err := ensureTaoPriceSchema(db); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	if has, err := tableHasColumn(db, "tao_source_state", "updated_ns"); err != nil || !has {
		t.Fatalf("updated_ns column: has=%v err=%v", has, err)
	}
	st, ok := getTaoSourceState(db, sourceCoinGecko)
	if !ok || st.UpdatedAt != 1_700_100_000 || st.UpdatedNS != 0 {
		t.Fatalf("legacy row = %+v, want its whole-second stamp kept", st)
	}
	if !clearTaoSourceStateIfVersion(db, st) {
		t.Fatal("a legacy row could not be cleared")
	}
}

// A reservation that cannot be written is a local database failure: the fill
// reports it with the partial report, keeps the buckets the fetched pages
// completed, and does not cool the provider down or call the budget spent.
func TestTaoFillReportsAReservationWriteFailure(t *testing.T) {
	taoResetGlobals(t)
	db := taoTestDB(t)
	now := time.Unix(1_700_100_000, 0)
	slot, _, ok := taoExpectedWindow("30m", now)
	if !ok {
		t.Fatal("no 30m window")
	}
	/* the reads behind the budget still work; only the reservation write fails */
	if _, err := db.Exec(`CREATE TRIGGER deny_request_reservations BEFORE INSERT ON tao_source_requests
		BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`); err != nil {
		t.Fatal(err)
	}
	src := taoHistorySource{
		ID: "ts:history", Source: sourceTaostats, Endpoint: taoEndpointTaostatsPriceHistory,
		Kind: taoKindPriceSample, Verified: true, ClosedFinal: true, PerMinLimit: 30, MaxSlotsPerCall: 10,
		Host:       func() string { return "taostats.example" },
		SupportsTF: func(string) bool { return true },
		Fetch: func(client *http.Client, tf string, step int64, missing []int64, at time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
			/* a later page cannot be reserved after the first one was paid for */
			candles := []taoCandle{{
				T: slot, Timeframe: tf, Source: sourceTaostats, Endpoint: taoEndpointTaostatsPriceHistory,
				Kind: taoKindPriceSample, Open: 1, High: 1, Low: 1, Close: 1, FetchedAt: at.Unix(),
			}}
			return candles, 0, admit()
		},
	}
	rep, ferr := fillTaoTimeframe(db, nil, []taoHistorySource{src}, "30m", now)
	/* the completed bucket is stored, and the local failure still comes back
	   with the partial report: the warmer must not read it as a clean finish */
	if !errors.Is(ferr, errTaoReserveFailed) {
		t.Fatalf("fill: %v, want the local reservation failure", ferr)
	}
	if rep.Stored != 1 {
		t.Fatalf("stored = %d, want the completed bucket kept", rep.Stored)
	}
	if rep.Requests != 0 {
		t.Fatalf("requests = %d, want none reported for an unwritable reservation", rep.Requests)
	}
	var failed, budgetSkipped bool
	for _, a := range rep.Attempted {
		switch {
		case a.Outcome == "failed" && strings.Contains(a.Reason, "request log"):
			failed = true
		case a.Outcome == "skipped" && strings.Contains(a.Reason, "rate limit"):
			budgetSkipped = true
		}
	}
	if !failed {
		t.Fatalf("the reservation failure is not on record: %+v", rep.Attempted)
	}
	if budgetSkipped {
		t.Fatalf("a database failure was reported as spent provider budget: %+v", rep.Attempted)
	}
	/* a local write failure is not the provider's: no state and no cooldown */
	if st, ok := getTaoSourceState(db, sourceTaostats); ok {
		t.Fatalf("the local failure was recorded against the provider: %+v", st)
	}
	if _, blocked := restCooldowns.blocked("taostats.example", now); blocked {
		t.Fatal("a local write failure parked the provider host")
	}
}

// A storage failure after an earlier page was stored comes back with the
// partial report too: the stored bucket is kept, and the progress already made
// does not hide the failure from the warmer.
func TestTaoFillReturnsAStorageFailureAfterPartialProgress(t *testing.T) {
	taoResetGlobals(t)
	db := taoTestDB(t)
	now := time.Unix(1_700_100_000, 0)
	missing := taoWindowSlots(t, "30m", now)
	slotA, slotB := missing[0], missing[1]
	src := func(id string, slot int64, breakWrites bool) taoHistorySource {
		return taoHistorySource{
			ID: id, Source: sourceTaostats, Endpoint: "/" + id,
			Kind: taoKindPriceSample, Verified: true, ClosedFinal: true,
			PerMinLimit: 30, MaxSlotsPerCall: 10,
			SupportsTF: func(string) bool { return true },
			Fetch: func(client *http.Client, tf string, step int64, _ []int64, at time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
				if err := admit(); err != nil {
					return nil, 0, err
				}
				if breakWrites {
					/* the database starts refusing writes after the first page */
					if _, err := db.Exec(`CREATE TRIGGER deny_candle_writes BEFORE INSERT ON tao_price_candles
						BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`); err != nil {
						return nil, 0, err
					}
				}
				return []taoCandle{{
					T: slot, Timeframe: tf, Source: sourceTaostats, Endpoint: "/" + id,
					Kind: taoKindPriceSample, Open: 1, High: 1, Low: 1, Close: 1, FetchedAt: at.Unix(),
				}}, 0, nil
			},
		}
	}
	rep, err := fillTaoTimeframe(db, nil, []taoHistorySource{src("a", slotA, false), src("b", slotB, true)}, "30m", now)
	if err == nil || !strings.Contains(err.Error(), "disk I/O error") {
		t.Fatalf("fill err = %v, want the storage failure returned with the partial report", err)
	}
	if rep.Stored != 1 {
		t.Fatalf("stored = %d, want the first page's bucket kept", rep.Stored)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM tao_price_candles WHERE timeframe = '30m' AND ts = ?`, slotA).Scan(&n); err != nil || n != 1 {
		t.Fatalf("first bucket in the archive: %d rows, %v", n, err)
	}
}

// A request that returns 401 while another is in flight writes a six-hour
// block. A later non-blocking failure from the other request must not replace
// it with an error state that lets ranking try the refused key again, while a
// passed expiry or a changed key still records the failure.
func TestGenericFailureKeepsAnActiveProviderBlock(t *testing.T) {
	now := time.Unix(1_700_100_000, 0)
	blockedAt := now.Add(-time.Minute)
	blockState := func() sourceState {
		return sourceState{
			Source: sourceCoinGecko, State: stateUnavailable,
			Detail:    "HTTP 401 (access refused) [key " + keyFingerprint("refused-key") + "]",
			Until:     now.Add(taoBlockedCooldown).Unix(),
			UpdatedAt: blockedAt.Unix(), UpdatedNS: blockedAt.UnixNano(),
		}
	}
	badRequest := &sourceFetchError{Source: sourceCoinGecko, Status: http.StatusBadRequest, Detail: "HTTP 400"}
	for _, tc := range []struct {
		name string
		key  string
		prep func(db *sql.DB)
		err  error
		want string
	}{
		{"a non-blocking 4xx keeps the block", "refused-key", nil, badRequest, stateUnavailable},
		{"a generic failure keeps the block", "refused-key", nil, errors.New("synthetic fetch fault"), stateUnavailable},
		{"a changed key records the failure", "new-key", nil, badRequest, stateError},
		{"an expired block is replaced", "refused-key", func(db *sql.DB) {
			st := blockState()
			st.Until = now.Add(-time.Second).Unix()
			setTaoSourceState(db, st)
		}, badRequest, stateError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := taoTestDB(t)
			setTaoSourceState(db, blockState())
			if tc.prep != nil {
				tc.prep(db)
			}
			if reason := noteTaoSourceError(db, sourceCoinGecko, tc.key, tc.err, now); reason == "" {
				t.Fatal("the failure is not reported")
			}
			st, ok := getTaoSourceState(db, sourceCoinGecko)
			if !ok || st.State != tc.want {
				t.Fatalf("state = %+v, want %s", st, tc.want)
			}
			if tc.want != stateUnavailable {
				return
			}
			if st.Until != blockState().Until {
				t.Fatalf("block expiry = %d, want it kept at %d", st.Until, blockState().Until)
			}
			/* with the block kept, ranking still refuses the refused key */
			ranked, skipped, _ := rankTaoCandidates(db, []taoHistorySource{{
				ID: "cg:ohlc", Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
				Kind: taoKindOHLC, Verified: true, Key: tc.key,
				SupportsTF: func(string) bool { return true },
			}}, "30m", 1800, []int64{now.Unix() - 1800}, now)
			if len(ranked) != 0 {
				t.Fatalf("ranking handed out a key whose refusal is still in force: %+v", ranked)
			}
			blocked := false
			for _, sk := range skipped {
				if sk.Source == sourceCoinGecko && strings.HasPrefix(sk.Reason, "blocked") {
					blocked = true
				}
			}
			if !blocked {
				t.Fatalf("the kept block is not reported: %+v", skipped)
			}
		})
	}
}

// An unreadable request log is a local fault, not a spent provider budget: the
// fill reports it and sends nothing, the run is not a clean finish with no
// requests, and the source gate stays closed rather than spending a request it
// cannot count.
func TestTaoFillReportsAnUnreadableRequestLog(t *testing.T) {
	taoResetGlobals(t)
	db := taoTestDB(t)
	now := time.Unix(1_700_100_000, 0)
	src := taoHistorySource{
		ID: "cg:ohlc", Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
		Kind: taoKindOHLC, Verified: true, ClosedFinal: true, PerMinLimit: 30, MaxSlotsPerCall: 10,
		SupportsTF: func(string) bool { return true },
		Fetch: func(client *http.Client, tf string, step int64, missing []int64, at time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
			t.Fatal("a request was sent with its budget unreadable")
			return nil, 0, nil
		},
	}
	/* the counts cannot be read; the rest of the database still works */
	if _, err := db.Exec(`ALTER TABLE tao_source_requests RENAME TO tao_source_requests_gone`); err != nil {
		t.Fatal(err)
	}
	rep, err := fillTaoTimeframe(db, nil, []taoHistorySource{src}, "30m", now)
	if err == nil || !strings.Contains(err.Error(), "request log") {
		t.Fatalf("fill err = %v, want the local request-log fault", err)
	}
	if rep.Requests != 0 || rep.Stored != 0 {
		t.Fatalf("report = %+v, want no request and no store", rep)
	}
	for _, a := range rep.Attempted {
		if strings.Contains(a.Reason, "rate limit") || strings.Contains(a.Reason, "quota") {
			t.Fatalf("a local fault was reported as spent provider budget: %+v", a)
		}
	}
	/* the shared gate reads the same log: it stays closed */
	if ok, why := sourceGate(db, sourceTaostats, false, now); ok {
		t.Fatalf("the gate opened with the request log unreadable: %s", why)
	}
}

// A 401 refusal holds the key for six hours. A 429, or a generic rate-limited
// failure, from another request in flight with the same key must not replace
// that refusal with a one-minute wait: ranking would retry the refused key a
// minute later. The host cooldown is carried separately by the failure itself.
func TestRateLimitDoesNotReplaceAnActiveProviderRefusal(t *testing.T) {
	now := time.Unix(1_700_100_000, 0)
	blockedAt := now.Add(-time.Minute)
	refusal := sourceState{
		Source: sourceCoinGecko, State: stateUnavailable,
		Detail:    "HTTP 401 (access refused) [key " + keyFingerprint("refused-key") + "]",
		Until:     now.Add(taoBlockedCooldown).Unix(),
		UpdatedAt: blockedAt.Unix(), UpdatedNS: blockedAt.UnixNano(),
	}
	hostLimit := &restRateLimitedError{Host: "api.coingecko.com", Until: now.Add(time.Minute), Fresh: true}
	for _, tc := range []struct {
		name         string
		err          error
		hostCooldown bool
	}{
		{"a 429 with a retry-after", &sourceFetchError{Source: sourceCoinGecko, Status: http.StatusTooManyRequests, Detail: "HTTP 429", RetryAfter: time.Minute}, true},
		{"a host cooldown rate limit", hostLimit, true},
		{"a generic rate-limited failure", errors.New("provider said too many requests"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := taoTestDB(t)
			setTaoSourceState(db, refusal)
			if reason := noteTaoSourceError(db, sourceCoinGecko, "refused-key", tc.err, now); reason == "" {
				t.Fatal("the failure is not reported")
			}
			st, ok := getTaoSourceState(db, sourceCoinGecko)
			if !ok || st.State != stateUnavailable {
				t.Fatalf("state = %+v, want the refusal kept", st)
			}
			if st.Until != refusal.Until {
				t.Fatalf("refusal expiry = %d, want it kept at %d", st.Until, refusal.Until)
			}
			if stored := taoKeyFingerprintIn(st.Detail); stored != keyFingerprint("refused-key") {
				t.Fatalf("refusal fingerprint = %q, want the refused key kept", stored)
			}
			/* the host cooldown is kept apart from the refusal, and applies */
			if tc.hostCooldown {
				if until, ok := taoFailureCooldown(tc.err, now); !ok || !until.After(now) {
					t.Fatalf("the failure carries no host cooldown: until %v, ok %v", until, ok)
				}
			}
			/* ranking still refuses the key the provider refused */
			ranked, _, _ := rankTaoCandidates(db, []taoHistorySource{{
				ID: "cg:ohlc", Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
				Kind: taoKindOHLC, Verified: true, Key: "refused-key",
				SupportsTF: func(string) bool { return true },
			}}, "30m", 1800, []int64{now.Unix() - 1800}, now)
			if len(ranked) != 0 {
				t.Fatalf("ranking handed out a key whose refusal is still in force: %+v", ranked)
			}
		})
	}
}

// A rate limit is still recorded when no refusal stands: an expired refusal or
// one for a different key can be replaced, so the shorter wait is kept and
// ranking waits it out instead of retrying the key at once.
func TestRateLimitRecordsWithoutAnActiveRefusal(t *testing.T) {
	now := time.Unix(1_700_100_000, 0)
	blockedAt := now.Add(-time.Hour)
	refusal := func(until time.Time, key string) sourceState {
		return sourceState{
			Source: sourceCoinGecko, State: stateUnavailable,
			Detail:    "HTTP 401 (access refused) [key " + keyFingerprint(key) + "]",
			Until:     until.Unix(),
			UpdatedAt: blockedAt.Unix(), UpdatedNS: blockedAt.UnixNano(),
		}
	}
	limited := &sourceFetchError{Source: sourceCoinGecko, Status: http.StatusTooManyRequests, Detail: "HTTP 429", RetryAfter: time.Minute}
	for _, tc := range []struct {
		name string
		key  string
		prep func(db *sql.DB)
	}{
		{"no stored state", "refused-key", nil},
		{"an expired refusal", "refused-key", func(db *sql.DB) {
			setTaoSourceState(db, refusal(now.Add(-time.Second), "refused-key"))
		}},
		{"a refusal for another key", "new-key", func(db *sql.DB) {
			setTaoSourceState(db, refusal(now.Add(taoBlockedCooldown), "old-key"))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := taoTestDB(t)
			if tc.prep != nil {
				tc.prep(db)
			}
			noteTaoSourceError(db, sourceCoinGecko, tc.key, limited, now)
			st, ok := getTaoSourceState(db, sourceCoinGecko)
			if !ok || st.State != stateRateLimited {
				t.Fatalf("state = %+v, want the rate limit recorded", st)
			}
			if want := now.Add(time.Minute).Unix(); st.Until != want {
				t.Fatalf("rate-limit expiry = %d, want %d", st.Until, want)
			}
		})
	}
}

/*
taoBusyTestDB opens a database whose pool waits on a held write lock instead

	of failing at once, so a test can order another writer into the middle of a
	state write.
*/
func taoBusyTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "tao_busy.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := ensureTaoPriceSchema(db); err != nil {
		t.Fatal(err)
	}
	if err := ensureSourceStateSchema(db); err != nil {
		t.Fatal(err)
	}
	return db
}

/*
waitForCheckedOutConns waits until at least n connections are in use, so a test
can order a competing write into a held lock without guessing at a sleep.
*/
func waitForCheckedOutConns(t *testing.T, db *sql.DB, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if inUse := db.Stats().InUse; inUse >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("competing writer never reached the database: %d connections in use, want %d", db.Stats().InUse, n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The refusal check is part of the state write, not a read before it: a 401
// that lands while a generic failure already decided to write must survive that
// write. The failure holds its write behind a lock until the refusal lands, so
// a read-then-write would replace the refusal and let ranking retry the key.
func TestRefusalLandedDuringTheStateWriteSurvivesIt(t *testing.T) {
	db := taoBusyTestDB(t)
	now := time.Unix(1_700_100_000, 0)
	ctx := context.Background()
	lock, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := lock.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	/* a failed assertion below must not leave the writer parked behind this
	   lock for the rest of the test binary's life */
	defer func() { _, _ = lock.ExecContext(ctx, "ROLLBACK") }()

	done := make(chan struct{})
	go func() {
		defer close(done)
		noteTaoSourceError(db, sourceCoinGecko, "refused-key", errors.New("synthetic fetch fault"), now)
	}()
	/* the failure holds a second pooled connection and is waiting on the lock,
	   so it has already read the state and will write as soon as the lock
	   clears; waiting on the pool instead of a fixed sleep keeps the ordering
	   the test names without a timing guess */
	waitForCheckedOutConns(t, db, 2)
	/* the other request's 401 lands while the failure waits to write */
	if _, err := lock.ExecContext(ctx, `INSERT INTO tao_source_state (source, state, detail, until, updated_at, updated_ns) VALUES (?, ?, ?, ?, ?, ?)`,
		sourceCoinGecko, stateUnavailable,
		"HTTP 401 (access refused) [key "+keyFingerprint("refused-key")+"]",
		now.Add(taoBlockedCooldown).Unix(), now.Add(-time.Second).Unix(), now.Add(-time.Second).UnixNano()); err != nil {
		t.Fatal(err)
	}
	/* the 401 is committed before the guarded write may run: prove the
	   competing write really landed, so a statement that silently failed
	   cannot leave the ordering unexercised */
	var landed string
	if err := lock.QueryRowContext(ctx, `SELECT state FROM tao_source_state WHERE source = ?`, sourceCoinGecko).Scan(&landed); err != nil {
		t.Fatalf("the competing 401 is not in the database: %v", err)
	}
	if landed != stateUnavailable {
		t.Fatalf("competing row state = %q, want the 401 committed", landed)
	}
	if _, err := lock.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the failure's state write did not finish")
	}
	st, ok := getTaoSourceState(db, sourceCoinGecko)
	if !ok || st.State != stateUnavailable {
		t.Fatalf("state = %+v, want the 401 refusal that landed during the write", st)
	}
	if st.Until != now.Add(taoBlockedCooldown).Unix() {
		t.Fatalf("refusal expiry = %d, want the 401's expiry kept", st.Until)
	}
}
