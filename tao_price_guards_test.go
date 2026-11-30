package main

// Regression tests for two PR 50 CodeRabbit findings on the TAO/USD fill: an
// older success must not clear a newer provider block, and a failed reservation
// write is a database error, not a spent provider budget.

import (
	"net/http"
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

// A reservation that cannot be written is a local database failure: the fill
// reports it, keeps the buckets the fetched pages completed, and does not cool
// the provider down or call the budget spent.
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
	if ferr != nil {
		t.Fatalf("fill: %v", ferr)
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
