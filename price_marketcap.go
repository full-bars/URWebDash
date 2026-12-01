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
	mu     sync.Mutex
	mc     float64
	fdv    float64
	chg    float64
	chgSet bool
	source string
	at     time.Time
	ok     bool
}

var marketCapCache marketCapState

/*
withMarketCap fills the supply figures from the pool document when the quote

	itself does not carry them
*/
func withMarketCap(doc priceDoc) priceDoc {
	if doc.MarketCap != nil && doc.FDV != nil {
		return doc
	}
	marketCapCache.mu.Lock()
	defer marketCapCache.mu.Unlock()
	if !marketCapCache.ok || time.Since(marketCapCache.at) > 3*marketCapEvery {
		return doc
	}
	if doc.MarketCap == nil && marketCapCache.mc > 0 {
		v := marketCapCache.mc
		doc.MarketCap = &v
	}
	if doc.FDV == nil && marketCapCache.fdv > 0 {
		v := marketCapCache.fdv
		doc.FDV = &v
	}
	if doc.Change24h == nil && marketCapCache.chgSet {
		v := marketCapCache.chg
		doc.Change24h = &v
	}
	doc.SupplySource = marketCapCache.source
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
	fresh := false
	marketCapCache.mu.Lock()
	defer marketCapCache.mu.Unlock()
	if mcOK && finite(mc) && mc > 0 {
		marketCapCache.mc, fresh = mc, true
	}
	if fdvOK && finite(fdv) && fdv > 0 {
		marketCapCache.fdv, fresh = fdv, true
	}
	if chgOK && finite(chg) {
		marketCapCache.chg, marketCapCache.chgSet, fresh = chg, true, true
	}
	if !fresh {
		/* a response that carried neither figure refreshes nothing: renewing
		   the timestamp would keep an old number on screen forever */
		return nil
	}
	marketCapCache.source = "geckoterminal pool 0-25"
	marketCapCache.at = time.Now()
	marketCapCache.ok = marketCapCache.mc > 0 || marketCapCache.fdv > 0 || marketCapCache.chgSet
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
