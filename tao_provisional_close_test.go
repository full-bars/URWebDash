package main

// CoinGecko Demo revises OHLC values for up to two days after a candle closes,
// so a close stored inside that window is provisional: a later fetch replaces
// it under the archive's normal rules. A close fetched after the window is
// final and is never overwritten, and no other source's closed candle is ever
// replaced.

import (
	"database/sql"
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
