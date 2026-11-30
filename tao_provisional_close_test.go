package main

// CoinGecko Demo revises OHLC values for up to two days after a candle closes,
// so a close stored inside that window is provisional: a later fetch replaces
// it under the archive's normal rules. A close fetched after the window is
// final and is never overwritten, and no other source's closed candle is ever
// replaced.

import (
	"database/sql"
	"net/http"
	"testing"
	"time"
)

func TestCoinGeckoProvisionalCloseIsReplaced(t *testing.T) {
	db := taoTestDB(t)
	now := taoTestNow()
	step := taoCandleSteps["30m"]
	slot := now.Unix() - step /* closed at now */
	candle := func(close float64, fetched int64) taoCandle {
		return taoCandle{
			T: slot, Timeframe: "30m", Source: sourceCoinGecko,
			Endpoint: taoEndpointCoinGeckoOHLC, Kind: taoKindOHLC,
			Open: 100, High: 101, Low: 99, Close: close,
			FetchedAt: fetched, Granularity: step,
		}
	}
	stored := func(source string) taoCandle {
		t.Helper()
		rows, err := readTaoCandles(db, "30m")
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range rows {
			if c.Source == source {
				return c
			}
		}
		t.Fatalf("no stored row from %s", source)
		return taoCandle{}
	}
	store := func(c taoCandle) int {
		t.Helper()
		n, err := storeTaoCandles(db, "30m", step, []taoCandle{c}, now)
		if err != nil {
			t.Fatalf("store: %v", err)
		}
		return n
	}

	/* the first close lands inside the revision window: provisional */
	if n := store(candle(100.5, now.Unix())); n != 1 {
		t.Fatalf("stored %d rows for the first close, want 1", n)
	}
	/* a corrected close fetched inside the window replaces it */
	if n := store(candle(101.5, now.Add(time.Hour).Unix())); n != 1 {
		t.Fatalf("stored %d rows for the corrected close, want the provisional row replaced", n)
	}
	if got := stored(sourceCoinGecko); got.Close != 101.5 {
		t.Fatalf("close = %v, want the corrected 101.5", got.Close)
	}

	/* this fetch lands after the revision window: its close is final */
	window := int64(coingeckoRevisionWindow / time.Second)
	finalAt := slot + step + window + 60
	if n := store(candle(102.5, finalAt)); n != 1 {
		t.Fatalf("stored %d rows for the final close, want the provisional row replaced", n)
	}
	if got := stored(sourceCoinGecko); got.Close != 102.5 {
		t.Fatalf("close = %v, want the final 102.5", got.Close)
	}
	/* a later correction can no longer overwrite the final row */
	if n := store(candle(999, finalAt+60)); n != 0 {
		t.Fatalf("stored %d rows over a final close, want the no-overwrite rule kept", n)
	}
	if got := stored(sourceCoinGecko); got.Close != 102.5 {
		t.Fatalf("close = %v, want the final 102.5 kept", got.Close)
	}
}

// A price sample from the same provider must not downgrade the OHLC row it
// shares the archive slot with, and another source's recent OHLC close keeps
// the no-overwrite rule: the provisional rule is CoinGecko's OHLC rows only.
func TestProvisionalRuleDoesNotLoosenOtherRows(t *testing.T) {
	db := taoTestDB(t)
	now := taoTestNow()
	step := taoCandleSteps["30m"]
	slot := now.Unix() - step
	row := func(source, endpoint, kind string, close float64) taoCandle {
		return taoCandle{
			T: slot, Timeframe: "30m", Source: source, Endpoint: endpoint,
			Kind: kind, Open: 100, High: 101, Low: 99, Close: close,
			FetchedAt: now.Unix(), Granularity: step,
		}
	}
	store := func(c taoCandle) int {
		t.Helper()
		n, err := storeTaoCandles(db, "30m", step, []taoCandle{c}, now)
		if err != nil {
			t.Fatalf("store: %v", err)
		}
		return n
	}
	read := func(source string) taoCandle {
		t.Helper()
		rows, err := readTaoCandles(db, "30m")
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range rows {
			if c.Source == source {
				return c
			}
		}
		t.Fatalf("no stored row from %s", source)
		return taoCandle{}
	}

	if n := store(row(sourceCoinGecko, taoEndpointCoinGeckoOHLC, taoKindOHLC, 100.5)); n != 1 {
		t.Fatalf("stored the CoinGecko candle = %d", n)
	}
	if n := store(row(sourceCoinGecko, taoEndpointCoinGeckoMarketChart, taoKindPriceSample, 150)); n != 0 {
		t.Fatalf("a price sample replaced the CoinGecko OHLC row: %d rows", n)
	}
	if got := read(sourceCoinGecko); got.Kind != taoKindOHLC || got.Close != 100.5 {
		t.Fatalf("CoinGecko row = %s %v, want the OHLC candle kept", got.Kind, got.Close)
	}

	if n := store(row(sourceCoinbase, taoEndpointCoinbaseCandles, taoKindOHLC, 100.5)); n != 1 {
		t.Fatalf("stored the Coinbase candle = %d", n)
	}
	if n := store(row(sourceCoinbase, taoEndpointCoinbaseCandles, taoKindOHLC, 101.5)); n != 0 {
		t.Fatalf("a recent Coinbase close was replaced: %d rows", n)
	}
	if got := read(sourceCoinbase); got.Close != 100.5 {
		t.Fatalf("Coinbase close = %v, want its first closed candle kept", got.Close)
	}
}

// A provisional close counts as coverage, so no gap asks for it. The warmer
// must still make the one fetch that can return the slot before the provider's
// range moves past it, and the corrected close replaces the provisional one.
// The refresh is bounded to that window: no request before it, none after it,
// and none once the slot has had its final fetch.
func TestProvisionalCloseGetsAFinalFetchBeforeItsRangeEnds(t *testing.T) {
	taoResetGlobals(t)
	db := taoTestDB(t)
	tf := "30m"
	step := taoCandleSteps[tf]
	now := time.Date(2026, 11, 29, 11, 50, 0, 0, time.UTC)
	first, last, ok := taoExpectedWindow(tf, now)
	if !ok {
		t.Fatal("no 30m window")
	}
	/* this slot is 23h50m old: still inside the provider's one-day range, so
	   its provisional close can still be corrected, and it is due now */
	slot := now.Add(-23*time.Hour - 50*time.Minute).Unix()
	if slot < first || slot > last {
		t.Fatalf("slot %d is outside the window [%d, %d]", slot, first, last)
	}
	/* every slot is covered; the due one was fetched when it closed, the rest
	   are fresh observations */
	for ts := first; ts <= last; ts += step {
		fetched, close := now.Unix(), 100.0
		if ts == slot {
			fetched, close = ts+step, 100.5
		}
		if _, err := storeTaoCandles(db, tf, step, []taoCandle{{
			T: ts, Timeframe: tf, Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
			Kind: taoKindOHLC, Open: 100, High: 101, Low: 99, Close: close,
			FetchedAt: fetched, Granularity: step,
		}}, time.Unix(fetched, 0)); err != nil {
			t.Fatal(err)
		}
	}
	missing, err := findTaoMissingSlots(db, tf, now)
	if err != nil || len(missing) != 0 {
		t.Fatalf("missing = %v, %v; the provisional close must count as coverage", missing, err)
	}
	/* the refresh is bounded: not before the last fetchable window, and not
	   after the provider's range has moved past the slot */
	for _, at := range []time.Time{now.Add(-20 * time.Minute), now.Add(20 * time.Minute)} {
		if due, err := findTaoProvisionalSlots(db, tf, at); err != nil || len(due) != 0 {
			t.Fatalf("due at %v = %v, %v; want no refresh outside the final window", at, due, err)
		}
	}
	if due, err := findTaoProvisionalSlots(db, tf, now); err != nil || len(due) != 1 || due[0] != slot {
		t.Fatalf("due = %v, %v; want the provisional slot %d", due, err, slot)
	}

	var asked []int64
	src := taoHistorySource{
		ID: "cg:ohlc", Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
		Kind: taoKindOHLC, Verified: true, ClosedFinal: true, PerMinLimit: 30,
		SupportsTF: func(string) bool { return true },
		Fetch: func(client *http.Client, gotTF string, gotStep int64, missing []int64, at time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
			if err := admit(); err != nil {
				return nil, 0, err
			}
			asked = append(asked, missing...)
			return []taoCandle{{
				T: slot, Timeframe: gotTF, Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
				Kind: taoKindOHLC, Open: 100, High: 102, Low: 99, Close: 101.5,
				FetchedAt: at.Unix(), Granularity: gotStep,
			}}, 0, nil
		},
	}
	rep, err := fillTaoTimeframe(db, nil, []taoHistorySource{src}, tf, now)
	if err != nil {
		t.Fatalf("fill: %v", err)
	}
	if rep.Requests != 1 || len(asked) != 1 || asked[0] != slot {
		t.Fatalf("requests=%d asked=%v, want one final fetch for the due slot %d", rep.Requests, asked, slot)
	}
	rows, err := readTaoCandles(db, tf)
	if err != nil {
		t.Fatal(err)
	}
	got := 0.0
	for _, c := range rows {
		if c.T == slot && c.Source == sourceCoinGecko {
			got = c.Close
		}
	}
	if got != 101.5 {
		t.Fatalf("stored close = %v, want the corrected 101.5", got)
	}
	/* the slot had its final fetch: the next fill makes no request */
	if due, err := findTaoProvisionalSlots(db, tf, now); err != nil || len(due) != 0 {
		t.Fatalf("due after the refresh = %v, %v; want none", due, err)
	}
	asked = nil
	rep, err = fillTaoTimeframe(db, nil, []taoHistorySource{src}, tf, now)
	if err != nil {
		t.Fatalf("second fill: %v", err)
	}
	if rep.Requests != 0 || len(asked) != 0 {
		t.Fatalf("second fill requests=%d asked=%v, want no repeat refresh", rep.Requests, asked)
	}
}

// Two fills can fetch the same provisional CoinGecko candle: the fill that
// commits last may have started first. Its older close must not replace the
// corrected one already stored, and the observation stamps order two fills
// made inside one second.
func TestOlderObservationCannotReplaceCorrectedClose(t *testing.T) {
	step := taoCandleSteps["30m"]
	now := taoTestNow()
	slot := now.Unix() - step
	store := func(t *testing.T, db *sql.DB, close float64, at time.Time) int {
		t.Helper()
		n, err := storeTaoCandles(db, "30m", step, []taoCandle{{
			T: slot, Timeframe: "30m", Source: sourceCoinGecko,
			Endpoint: taoEndpointCoinGeckoOHLC, Kind: taoKindOHLC,
			Open: 100, High: 101, Low: 99, Close: close,
			FetchedAt: at.Unix(), Granularity: step,
		}}, at)
		if err != nil {
			t.Fatalf("store: %v", err)
		}
		return n
	}
	stored := func(t *testing.T, db *sql.DB) float64 {
		t.Helper()
		rows, err := readTaoCandles(db, "30m")
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range rows {
			if c.Source == sourceCoinGecko {
				return c.Close
			}
		}
		t.Fatal("no stored CoinGecko row")
		return 0
	}
	for _, tc := range []struct {
		name         string
		newer, older time.Duration
	}{
		{"an older second", 2 * time.Second, time.Second},
		{"the same second", time.Second + 900*time.Millisecond, time.Second + 400*time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := taoTestDB(t)
			/* the newer fill commits its corrected close first */
			if n := store(t, db, 282, now.Add(tc.newer)); n != 1 {
				t.Fatalf("stored %d rows for the newer close, want 1", n)
			}
			/* the older fill commits after it and must not go back */
			if n := store(t, db, 280, now.Add(tc.older)); n != 0 {
				t.Fatalf("stored %d rows for the older close, want the corrected row kept", n)
			}
			if got := stored(t, db); got != 282 {
				t.Fatalf("close = %v, want the corrected 282 kept", got)
			}
		})
	}

	/* the observation stamps still decide: a newer fill replaces */
	db := taoTestDB(t)
	if n := store(t, db, 280, now.Add(time.Second+400*time.Millisecond)); n != 1 {
		t.Fatalf("stored %d rows for the older close, want 1", n)
	}
	if n := store(t, db, 282, now.Add(time.Second+900*time.Millisecond)); n != 1 {
		t.Fatalf("stored %d rows for the newer close, want the provisional row replaced", n)
	}
	if got := stored(t, db); got != 282 {
		t.Fatalf("close = %v, want the newer 282", got)
	}
}
