package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func seedMarketCap(t *testing.T, mc, fdv float64, at time.Time) {
	t.Helper()
	marketCapCache.mu.Lock()
	oldMC, oldFDV, oldAt, oldOK := marketCapCache.mc, marketCapCache.fdv, marketCapCache.at, marketCapCache.ok
	oldChg, oldChgSet := marketCapCache.chg, marketCapCache.chgSet
	oldSource := marketCapCache.source
	marketCapCache.mc, marketCapCache.fdv = mc, fdv
	marketCapCache.chg, marketCapCache.chgSet = 1.5, true
	marketCapCache.source = "geckoterminal pool 0-25"
	marketCapCache.at, marketCapCache.ok = at, mc > 0 || fdv > 0
	marketCapCache.mu.Unlock()
	t.Cleanup(func() {
		marketCapCache.mu.Lock()
		marketCapCache.mc, marketCapCache.fdv, marketCapCache.at, marketCapCache.ok = oldMC, oldFDV, oldAt, oldOK
		marketCapCache.chg, marketCapCache.chgSet = oldChg, oldChgSet
		marketCapCache.source = oldSource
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

// A quote served from the price cache must lose the supply figures when their
// own refresh stopped: the figures are merged on every read, not stored with
// the quote.
func TestCachedQuoteDropsExpiredMarketCap(t *testing.T) {
	seedMarketCap(t, 41_000_000, 44_000_000, time.Now())

	priceCache.mu.Lock()
	oldDoc, oldAt := priceCache.doc, priceCache.at
	priceCache.doc = priceDoc{AlphaUSD: 0.72}
	priceCache.at = time.Now()
	priceCache.mu.Unlock()
	t.Cleanup(func() {
		priceCache.mu.Lock()
		priceCache.doc, priceCache.at = oldDoc, oldAt
		priceCache.mu.Unlock()
	})

	doc, _, err := cachedPrice()
	if err != nil {
		t.Fatalf("cached price: %v", err)
	}
	if doc.MarketCap == nil {
		t.Fatal("a fresh cache should supply the market cap on a cached quote")
	}

	seedMarketCap(t, 41_000_000, 44_000_000, time.Now().Add(-4*marketCapEvery))
	doc, _, err = cachedPrice()
	if err != nil {
		t.Fatalf("cached price: %v", err)
	}
	if doc.MarketCap != nil || doc.FDV != nil {
		t.Fatalf("an expired figure was served with a cached quote: %v %v", doc.MarketCap, doc.FDV)
	}
}

// A pool response that carries neither figure must not renew the timestamp, or
// an old number stays on screen forever.
func TestRefreshMarketCapDoesNotRenewOnAnEmptyAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":{"attributes":{}}}`))
	}))
	defer srv.Close()
	old := geckoPoolURL
	geckoPoolURL = srv.URL
	t.Cleanup(func() { geckoPoolURL = old })

	seedMarketCap(t, 41_000_000, 44_000_000, time.Now().Add(-time.Minute))
	marketCapCache.mu.Lock()
	before := marketCapCache.at
	marketCapCache.mu.Unlock()
	if err := refreshMarketCap(); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	marketCapCache.mu.Lock()
	after := marketCapCache.at
	marketCapCache.mu.Unlock()
	if !after.Equal(before) {
		t.Fatalf("an empty answer renewed the cache time (%v -> %v)", before, after)
	}
}

// The 24h change is a supply figure too: it is filled from the same document and
// the same source is named, so the card never credits the chain for it.
func TestWithMarketCapFillsTheChangeAndNamesTheSource(t *testing.T) {
	seedMarketCap(t, 41_000_000, 44_000_000, time.Now())
	doc := withMarketCap(priceDoc{AlphaUSD: 0.72})
	if doc.Change24h == nil || *doc.Change24h != 1.5 {
		t.Fatalf("change = %v, want the cached 1.5%%", doc.Change24h)
	}
	if doc.SupplySource != "geckoterminal pool 0-25" {
		t.Fatalf("supply source = %q, want the pool document", doc.SupplySource)
	}
}

// A quote that already carries the change is served as stored.
func TestWithMarketCapKeepsAReportedChange(t *testing.T) {
	seedMarketCap(t, 41_000_000, 44_000_000, time.Now())
	chg := -2.25
	doc := withMarketCap(priceDoc{AlphaUSD: 0.72, Change24h: &chg})
	if doc.Change24h == nil || *doc.Change24h != -2.25 {
		t.Fatalf("change = %v, want the quote's own -2.25", doc.Change24h)
	}
}
