package main

// CoinGecko Demo revises OHLC values for up to two days after a candle closes,
// so a close stored inside that window is provisional: a later fetch replaces
// it under the archive's normal rules. A close fetched after the window is
// final and is never overwritten, and no other source's closed candle is ever
// replaced.

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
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
			FetchedAt: at.Unix(), FetchedNS: int64(at.Nanosecond()), Granularity: step,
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

/*
seedProvisionalWindow stores a full CoinGecko window whose second-oldest slot
is the provisional close that is due its final fetch. Slots named in skip are
left missing, so a fill has a gap to work on as well.
*/
func seedProvisionalWindow(t *testing.T, db *sql.DB, tf string, now time.Time, skip ...int64) int64 {
	t.Helper()
	step := taoCandleSteps[tf]
	first, last, ok := taoExpectedWindow(tf, now)
	if !ok {
		t.Fatalf("no %s window", tf)
	}
	skipSet := map[int64]bool{}
	for _, ts := range skip {
		skipSet[ts] = true
	}
	/* the second-oldest slot is inside the last fetch the provider can still
	   return, and its close was fetched when it closed: provisional and due */
	dueSlot := first + step
	for ts := first; ts <= last; ts += step {
		if skipSet[ts] {
			continue
		}
		fetched, close := now.Unix(), 100.0
		if ts == dueSlot {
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
	return dueSlot
}

// A fetch that removes the fill's gap can still return nothing for a due
// provisional close: the due set is recomputed from the stored rows, so a close
// near the provider's range boundary still gets its final fetch, and a close
// the same fetch did cover is not asked twice.
func TestProvisionalCloseStillDueAfterAGapFetchDoesNotCoverIt(t *testing.T) {
	tf := "30m"
	step := taoCandleSteps[tf]
	now := time.Date(2026, 11, 29, 11, 50, 0, 0, time.UTC)
	last := (now.Unix()/step)*step - step
	missingSlot := last - 5*step
	for _, tc := range []struct {
		name    string
		covered bool
	}{
		{"gap fetch leaves the due close out", false},
		{"gap fetch covers the due close", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taoResetGlobals(t)
			db := taoTestDB(t)
			dueSlot := seedProvisionalWindow(t, db, tf, now, missingSlot)
			if due, err := findTaoProvisionalSlots(db, tf, now); err != nil || len(due) != 1 || due[0] != dueSlot {
				t.Fatalf("due = %v, %v; want only the provisional %d", due, err, dueSlot)
			}
			var asked [][]int64
			src := taoHistorySource{
				ID: "cg:ohlc", Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
				Kind: taoKindOHLC, Verified: true, ClosedFinal: true, PerMinLimit: 30, MaxSlotsPerCall: 10,
				SupportsTF: func(string) bool { return true },
				Fetch: func(client *http.Client, gotTF string, gotStep int64, missing []int64, at time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
					if err := admit(); err != nil {
						return nil, 0, err
					}
					asked = append(asked, append([]int64(nil), missing...))
					var out []taoCandle
					for _, ts := range missing {
						close := 100.3
						if ts == dueSlot {
							close = 101.5
						}
						out = append(out, taoCandle{
							T: ts, Timeframe: gotTF, Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
							Kind: taoKindOHLC, Open: 100, High: 102, Low: 99, Close: close,
							FetchedAt: at.Unix(), Granularity: gotStep,
						})
					}
					if tc.covered {
						/* the same answer carries the due close too */
						out = append(out, taoCandle{
							T: dueSlot, Timeframe: gotTF, Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
							Kind: taoKindOHLC, Open: 100, High: 102, Low: 99, Close: 101.5,
							FetchedAt: at.Unix(), Granularity: gotStep,
						})
					}
					return out, 0, nil
				},
			}
			rep, err := fillTaoTimeframe(db, nil, []taoHistorySource{src}, tf, now)
			if err != nil {
				t.Fatalf("fill: %v", err)
			}
			want := 2
			if tc.covered {
				want = 1
			}
			if len(asked) != want || rep.Requests != want {
				t.Fatalf("asked %v with %d requests, want %d", asked, rep.Requests, want)
			}
			if asked[0][0] != missingSlot {
				t.Fatalf("the first request asked %v, want the gap %d", asked[0], missingSlot)
			}
			if !tc.covered && (len(asked[1]) != 1 || asked[1][0] != dueSlot) {
				t.Fatalf("the second request asked %v, want only the due close %d", asked[1], dueSlot)
			}
			if due, err := findTaoProvisionalSlots(db, tf, now); err != nil || len(due) != 0 {
				t.Fatalf("due after the fill = %v, %v; want none", due, err)
			}
			stored := 0.0
			rows, err := readTaoCandles(db, tf)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range rows {
				if c.T == dueSlot && c.Source == sourceCoinGecko {
					stored = c.Close
				}
			}
			if stored != 101.5 {
				t.Fatalf("stored close = %v, want the corrected 101.5", stored)
			}
		})
	}
}

// Two fills can parse the same slot, and the fill that started first can reach
// CoinGecko last. The candle carries the observation of its own request, so the
// correction from the later request wins the upsert instead of losing on the
// fill's start.
func TestCoinGeckoCandlesCarryTheirOwnObservation(t *testing.T) {
	db := taoTestDB(t)
	tf := "30m"
	step := taoCandleSteps[tf]
	/* the slot has just closed on the real clock: the stored row stays inside
	   the revision window, so a later observation may replace it */
	wall := time.Now()
	slot := (wall.Unix()/step)*step - step
	var price string
	client := &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{},
			Body: io.NopCloser(strings.NewReader(price))}, nil
	})}
	source := func() taoHistorySource {
		for _, s := range defaultTaoHistorySources(func(k string) string {
			if k == "COINGECKO_API_KEY" {
				return "test-key"
			}
			return ""
		}) {
			if s.Source == sourceCoinGecko && s.Endpoint == taoEndpointCoinGeckoOHLC {
				return s
			}
		}
		t.Fatal("no CoinGecko OHLC source")
		return taoHistorySource{}
	}
	body := func(close float64) string {
		return fmt.Sprintf(`[[%d,100,101,99,%g]]`, (slot+step)*1000, close)
	}
	/* fill B starts a second later but reaches CoinGecko first */
	startA, startB := time.Unix(slot+step, 0), time.Unix(slot+step+1, 0)
	price = body(280)
	candlesB, _, err := source().Fetch(client, tf, step, []int64{slot}, startB, func() error { return nil })
	if err != nil || len(candlesB) != 1 {
		t.Fatalf("fill B parse = %d rows, %v", len(candlesB), err)
	}
	if n, err := storeTaoCandles(db, tf, step, candlesB, startB); err != nil || n != 1 {
		t.Fatalf("stored %d rows for fill B, %v", n, err)
	}
	price = body(282)
	candlesA, _, err := source().Fetch(client, tf, step, []int64{slot}, startA, func() error { return nil })
	if err != nil || len(candlesA) != 1 {
		t.Fatalf("fill A parse = %d rows, %v", len(candlesA), err)
	}
	/* the correction is stamped with its own request, not with fill A's start */
	if candlesA[0].FetchedAt < startA.Unix() {
		t.Fatalf("fetched_at %d is before the fill start %d", candlesA[0].FetchedAt, startA.Unix())
	}
	if candlesA[0].FetchedAt == startA.Unix() && candlesA[0].FetchedNS == int64(startA.Nanosecond()) {
		t.Fatalf("the candle carries the fill's start, not its observation: %+v", candlesA[0])
	}
	n, err := storeTaoCandles(db, tf, step, candlesA, startA)
	if err != nil || n != 1 {
		t.Fatalf("stored %d rows for the later observation, %v; want the provisional row replaced", n, err)
	}
	rows, err := readTaoCandles(db, tf)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Close != 282 {
		t.Fatalf("stored %+v, want the later observation's 282", rows)
	}
}

// The provisional refresh applies the provider eligibility ranking uses: a
// stored 401 block keeps the refused key from being asked, while a passed
// expiry or a changed key still lifts it.
func TestProvisionalRefreshHonoursAProviderBlock(t *testing.T) {
	tf := "30m"
	now := time.Date(2026, 11, 29, 11, 50, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		key       string
		until     time.Time
		wantFetch bool
	}{
		{"a live block keeps the key out", "same-key", now.Add(taoBlockedCooldown), false},
		{"an expired block lifts", "same-key", now.Add(-time.Second), true},
		{"a changed key lifts", "new-key", now.Add(taoBlockedCooldown), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taoResetGlobals(t)
			db := taoTestDB(t)
			dueSlot := seedProvisionalWindow(t, db, tf, now)
			setTaoSourceState(db, sourceState{
				Source: sourceCoinGecko, State: stateUnavailable,
				Detail:    "HTTP 401 (access refused) [key " + keyFingerprint("same-key") + "]",
				Until:     tc.until.Unix(),
				UpdatedAt: now.Add(-time.Minute).Unix(), UpdatedNS: now.Add(-time.Minute).UnixNano(),
			})
			asked := 0
			src := taoHistorySource{
				ID: "cg:ohlc", Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
				Kind: taoKindOHLC, Verified: true, ClosedFinal: true,
				PerMinLimit: 30, MaxSlotsPerCall: 10, Key: tc.key,
				SupportsTF: func(string) bool { return true },
				Fetch: func(client *http.Client, gotTF string, gotStep int64, missing []int64, at time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
					if err := admit(); err != nil {
						return nil, 0, err
					}
					asked++
					return []taoCandle{{
						T: dueSlot, Timeframe: gotTF, Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
						Kind: taoKindOHLC, Open: 100, High: 102, Low: 99, Close: 101.5,
						FetchedAt: at.Unix(), Granularity: gotStep,
					}}, 0, nil
				},
			}
			rep, err := fillTaoTimeframe(db, nil, []taoHistorySource{src}, tf, now)
			if err != nil {
				t.Fatalf("fill: %v", err)
			}
			if !tc.wantFetch {
				if asked != 0 || rep.Requests != 0 {
					t.Fatalf("asked %d with %d requests, want the stored block honoured", asked, rep.Requests)
				}
				if st, ok := getTaoSourceState(db, sourceCoinGecko); !ok || st.State != stateUnavailable {
					t.Fatalf("state = %+v, want the block kept", st)
				}
				found := false
				for _, a := range rep.Attempted {
					if a.Source == sourceCoinGecko && a.Outcome == "skipped" && strings.HasPrefix(a.Reason, "blocked") {
						found = true
					}
				}
				if !found {
					t.Fatalf("the block is not reported: %+v", rep.Attempted)
				}
				return
			}
			if asked != 1 || rep.Requests != 1 {
				t.Fatalf("asked %d with %d requests, want the block lifted", asked, rep.Requests)
			}
			if st, ok := getTaoSourceState(db, sourceCoinGecko); !ok || st.State != stateOK {
				t.Fatalf("state = %+v, want the successful fetch recorded", st)
			}
		})
	}
}

// A provisional refresh that cannot write its corrected candle is a local
// failure. The rows the gap fill stored must not hide it: the fill returns the
// partial count and the write error, and the warmer status names it.
func TestProvisionalRefreshStorageFailureIsReportedAfterStoredRows(t *testing.T) {
	tf := "30m"
	step := taoCandleSteps[tf]
	now := time.Date(2026, 11, 29, 11, 50, 0, 0, time.UTC)
	last := (now.Unix()/step)*step - step
	missingSlot := last - 5*step
	db := taoTestDB(t)
	dueSlot := seedProvisionalWindow(t, db, tf, now, missingSlot)
	calls := 0
	src := taoHistorySource{
		ID: "cg:ohlc", Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
		Kind: taoKindOHLC, Verified: true, ClosedFinal: true, PerMinLimit: 30, MaxSlotsPerCall: 10,
		SupportsTF: func(string) bool { return true },
		Fetch: func(client *http.Client, gotTF string, gotStep int64, missing []int64, at time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
			if err := admit(); err != nil {
				return nil, 0, err
			}
			calls++
			if calls == 1 {
				/* the gap fetch's bucket is written before the refresh */
				return []taoCandle{{
					T: missing[0], Timeframe: gotTF, Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
					Kind: taoKindOHLC, Open: 100, High: 102, Low: 99, Close: 100.3,
					FetchedAt: at.Unix(), Granularity: gotStep,
				}}, 0, nil
			}
			/* the archive starts refusing writes before the refresh stores
			   its corrected close */
			if _, err := db.Exec(`CREATE TRIGGER deny_candle_writes BEFORE INSERT ON tao_price_candles
				BEGIN SELECT RAISE(ABORT, 'disk I/O error'); END`); err != nil {
				return nil, 0, err
			}
			return []taoCandle{{
				T: dueSlot, Timeframe: gotTF, Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
				Kind: taoKindOHLC, Open: 100, High: 102, Low: 99, Close: 101.5,
				FetchedAt: at.Unix(), Granularity: gotStep,
			}}, 0, nil
		},
	}
	rep, err := fillTaoTimeframe(db, nil, []taoHistorySource{src}, tf, now)
	if err == nil || !strings.Contains(err.Error(), "disk I/O error") {
		t.Fatalf("fill err = %v, want the provisional write failure returned", err)
	}
	if !errors.Is(err, errTaoStoreFailed) {
		t.Fatalf("fill err = %v, want it marked as a local store failure", err)
	}
	if rep.Stored != 1 {
		t.Fatalf("stored = %d, want the gap fetch's bucket kept in the partial report", rep.Stored)
	}
	/* the warmer status says why the fill is not a clean finish */
	if _, _, fail := taoHistState.getAttempts(tf); !strings.Contains(fail, "disk I/O error") {
		t.Fatalf("fill status failure = %q, want the write failure named", fail)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM tao_price_candles WHERE timeframe = ? AND ts = ?`, tf, missingSlot).Scan(&n); err != nil || n != 1 {
		t.Fatalf("the gap bucket in the archive: %d rows, %v", n, err)
	}
}

// A gap store failure and a provisional refresh failure in the same fill are
// two distinct local faults. The refresh must not replace the first: both stay
// on the returned error, so the warmer status cannot lose the gap failure that
// came before it.
func TestGapAndRefreshStoreFailuresAreBothReported(t *testing.T) {
	tf := "30m"
	step := taoCandleSteps[tf]
	now := time.Date(2026, 11, 29, 11, 50, 0, 0, time.UTC)
	last := (now.Unix()/step)*step - step
	missingSlot := last - 5*step
	db := taoTestDB(t)
	dueSlot := seedProvisionalWindow(t, db, tf, now, missingSlot)
	/* each fault names the statement it refused, so the returned error shows
	   whether the second one hid the first */
	for _, trg := range []struct {
		slot, msg string
	}{{fmt.Sprint(missingSlot), "gap write refused"}, {fmt.Sprint(dueSlot), "refresh write refused"}} {
		if _, err := db.Exec(fmt.Sprintf(`CREATE TRIGGER deny_%s BEFORE INSERT ON tao_price_candles
			WHEN NEW.ts = %s BEGIN SELECT RAISE(ABORT, '%s'); END`, trg.msg[:3], trg.slot, trg.msg)); err != nil {
			t.Fatal(err)
		}
	}
	calls := 0
	src := taoHistorySource{
		ID: "cg:ohlc", Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
		Kind: taoKindOHLC, Verified: true, ClosedFinal: true, PerMinLimit: 30, MaxSlotsPerCall: 10,
		SupportsTF: func(string) bool { return true },
		Fetch: func(client *http.Client, gotTF string, gotStep int64, missing []int64, at time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
			if err := admit(); err != nil {
				return nil, 0, err
			}
			calls++
			slot := missingSlot
			if calls > 1 {
				slot = dueSlot
			}
			return []taoCandle{{
				T: slot, Timeframe: gotTF, Source: sourceCoinGecko, Endpoint: taoEndpointCoinGeckoOHLC,
				Kind: taoKindOHLC, Open: 100, High: 102, Low: 99, Close: 100.3,
				FetchedAt: at.Unix(), Granularity: gotStep,
			}}, 0, nil
		},
	}
	_, err := fillTaoTimeframe(db, nil, []taoHistorySource{src}, tf, now)
	if err == nil {
		t.Fatal("fill returned no error")
	}
	if !errors.Is(err, errTaoStoreFailed) {
		t.Fatalf("fill err = %v, want it marked as a local store failure", err)
	}
	for _, want := range []string{"gap write refused", "refresh write refused"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("fill err = %v, want %q preserved in the joined local failure", err, want)
		}
	}
	if _, _, fail := taoHistState.getAttempts(tf); !strings.Contains(fail, "gap write refused") || !strings.Contains(fail, "refresh write refused") {
		t.Fatalf("fill status failure = %q, want both local faults named", fail)
	}
}
