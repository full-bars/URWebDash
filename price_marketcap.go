package main

// Market cap and FDV belong to the pool document, not to the chain: the runtime
// API behind the live quote reports a price and nothing about supply. The quote
// itself comes from the chain now, so those two figures are refreshed on their
// own slow schedule from the keyless pool endpoint and merged into every served
// quote. A missing figure stays missing: the card says so rather than showing a
// number nobody reported.

import (
	"os"
	"strings"
	"sync"
	"time"
)

const marketCapEvery = 10 * time.Minute

type marketCapState struct {
	mu sync.Mutex
	/* each figure carries its own time: a response that reports only one of
	   them must not renew the others */
	mc, fdv, chg       float64
	mcAt, fdvAt, chgAt time.Time
	source             string
}

var marketCapCache marketCapState

/*
withMarketCap fills the supply figures from the pool document when the quote

	itself does not carry them
*/
func withMarketCap(doc priceDoc) priceDoc {
	if doc.MarketCap != nil && doc.FDV != nil && doc.Change24h != nil {
		return doc
	}
	now := time.Now()
	fresh := func(at time.Time) bool { return !at.IsZero() && now.Sub(at) <= 3*marketCapEvery }

	marketCapCache.mu.Lock()
	defer marketCapCache.mu.Unlock()
	filledSupply := false
	if doc.MarketCap == nil && marketCapCache.mc > 0 && fresh(marketCapCache.mcAt) {
		v := marketCapCache.mc
		doc.MarketCap, filledSupply = &v, true
	}
	if doc.FDV == nil && marketCapCache.fdv > 0 && fresh(marketCapCache.fdvAt) {
		v := marketCapCache.fdv
		doc.FDV, filledSupply = &v, true
	}
	if filledSupply {
		doc.SupplySource = marketCapCache.source
	}
	if doc.Change24h == nil && fresh(marketCapCache.chgAt) {
		v := marketCapCache.chg
		doc.Change24h = &v
		doc.ChangeSource = marketCapCache.source
	}
	return doc
}

/* refreshMarketCap reads the pool document for the supply figures only */
func refreshMarketCap() error {
	var pool geckoPool
	if err := getJSON(geckoPoolURL, &pool, 15*time.Second); err != nil {
		return err
	}
	a := pool.Data.Attributes
	mc, mcOK := parseFloat(a.MarketCap)
	fdv, fdvOK := parseFloat(a.FDV)
	chg, chgOK := parseFloat(a.Change.H24)
	now := time.Now()
	marketCapCache.mu.Lock()
	defer marketCapCache.mu.Unlock()
	/* a figure the response did not carry keeps its own age, so an old value
	   expires on its own schedule instead of inheriting a fresh timestamp */
	if mcOK && finite(mc) && mc > 0 {
		marketCapCache.mc, marketCapCache.mcAt = mc, now
	}
	if fdvOK && finite(fdv) && fdv > 0 {
		marketCapCache.fdv, marketCapCache.fdvAt = fdv, now
	}
	if chgOK && finite(chg) {
		marketCapCache.chg, marketCapCache.chgAt = chg, now
	}
	marketCapCache.source = "geckoterminal pool 0-25"
	return nil
}

/* runMarketCapRefresh keeps the supply figures fresh while the process runs */
func runMarketCapRefresh() {
	_ = refreshMarketCap()
	t := time.NewTicker(marketCapEvery)
	defer t.Stop()
	for range t.C {
		_ = refreshMarketCap()
	}
}

/*
marketCapEnabled keeps the pool read out of an install that turned the RPC

	path off and is served by the pool document already
*/
func marketCapEnabled() bool {
	return !strings.EqualFold(strings.TrimSpace(os.Getenv("PRICE_RPC")), "off")
}
