package main

import (
	"testing"
	"time"
)

func seedMarketCap(t *testing.T, mc, fdv float64, at time.Time) {
	t.Helper()
	marketCapCache.mu.Lock()
	oldMC, oldFDV, oldAt, oldOK := marketCapCache.mc, marketCapCache.fdv, marketCapCache.at, marketCapCache.ok
	marketCapCache.mc, marketCapCache.fdv = mc, fdv
	marketCapCache.at, marketCapCache.ok = at, mc > 0 || fdv > 0
	marketCapCache.mu.Unlock()
	t.Cleanup(func() {
		marketCapCache.mu.Lock()
		marketCapCache.mc, marketCapCache.fdv, marketCapCache.at, marketCapCache.ok = oldMC, oldFDV, oldAt, oldOK
		marketCapCache.mu.Unlock()
	})
}

// The chain quote carries no supply figures, so the pool document's values are
// filled in for it.
func TestWithMarketCapFillsTheChainQuote(t *testing.T) {
	seedMarketCap(t, 41_000_000, 44_000_000, time.Now())
	doc := withMarketCap(priceDoc{AlphaUSD: 0.72})
	if doc.MarketCap == nil || *doc.MarketCap != 41_000_000 {
		t.Fatalf("market cap = %v, want the cached figure", doc.MarketCap)
	}
	if doc.FDV == nil || *doc.FDV != 44_000_000 {
		t.Fatalf("fdv = %v, want the cached figure", doc.FDV)
	}
}

// A quote that already carries the figures is served as stored.
func TestWithMarketCapKeepsTheQuoteValues(t *testing.T) {
	seedMarketCap(t, 1, 2, time.Now())
	mc, fdv := 5.0, 6.0
	doc := withMarketCap(priceDoc{AlphaUSD: 0.72, MarketCap: &mc, FDV: &fdv})
	if *doc.MarketCap != 5 || *doc.FDV != 6 {
		t.Fatalf("quote figures were overwritten: %v %v", *doc.MarketCap, *doc.FDV)
	}
}

// A stale cache is not used: a figure nobody refreshed is not reported.
func TestWithMarketCapIgnoresAStaleCache(t *testing.T) {
	seedMarketCap(t, 41_000_000, 44_000_000, time.Now().Add(-4*marketCapEvery))
	doc := withMarketCap(priceDoc{AlphaUSD: 0.72})
	if doc.MarketCap != nil || doc.FDV != nil {
		t.Fatalf("stale figures served: %v %v", doc.MarketCap, doc.FDV)
	}
}
