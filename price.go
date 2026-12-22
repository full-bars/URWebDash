package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Alpha price for subnet 25.
//
// The live quote comes from the chain first (bittensor-rpc, price_rpc.go) and
// from the GeckoTerminal pool below when no RPC endpoint answers.
//
// The coordinator carries no price: /sn/price, /sn/stake, /sn/alpha and
// /sn/status all 404. The public subnet pool is quoted by GeckoTerminal on the
// "bittensor" network, where every subnet pool has the deterministic address
// "0-<netuid>" — the same keyless feed the ur.xyz site resolves against. The
// quote is alpha per TAO in USD, so one call answers both the alpha price and
// the TAO price.
//
// Currency conversion comes from CoinGecko's public simple-price endpoint,
// which returns TAO in each currency; the ratio to TAO-USD is the fx rate. That
// keeps the list short and honest: five currencies, no key, no rate-limit
// trouble at this cadence.

/* vars, not consts, so tests can point them at a local server */
var (
	geckoPoolURL = "https://api.geckoterminal.com/api/v2/networks/bittensor/pools/0-25"
	geckoFXURL   = "https://api.coingecko.com/api/v3/simple/price?ids=bittensor&vs_currencies=usd,eur,gbp,jpy,cny,mxn"
	priceTTL     = 60 * time.Second
	/* after a failure, wait this long before trying upstream again */
	priceRetry = 30 * time.Second
	/* a held RPC quote repeats an earlier read, so its age never drops below
	   the TTL again. Ordinary readers are throttled on the last completed
	   check instead of starting one RPC refresh each; the live poller is
	   forced and keeps its own pace */
	priceHeldGap = 30 * time.Second
	/* a TAO/USD answer is reused this long, so the 30-second live poll asks
	   CoinGecko at most once per window */
	fxTTL = 5 * time.Minute
)

type priceDoc struct {
	AlphaUSD    float64            `json:"alpha_usd"`
	TAOUSD      float64            `json:"tao_usd"`
	Change24h   *float64           `json:"change_24h"`
	MarketCap   *float64           `json:"market_cap_usd"`
	FDV         *float64           `json:"fdv_usd"`
	Pool        string             `json:"pool"`
	Source      string             `json:"source"`
	FetchedAt   string             `json:"fetched_at"`
	Currencies  []string           `json:"currencies"`
	QuotedAt    time.Time          `json:"-"`
	FXAt        time.Time          `json:"-"`
	FX          map[string]float64 `json:"fx"`
	FetchedFrom string             `json:"-"`
	/* the source family (bittensor-rpc or geckoterminal) and, for RPC, the
	   endpoint, block and TAO price the quote was read from */
	SourceFamily   string  `json:"source_family"`
	SourceEndpoint string  `json:"source_endpoint,omitempty"`
	Block          int64   `json:"block,omitempty"`
	AlphaTAO       float64 `json:"alpha_tao,omitempty"`
	TAOUSDSource   string  `json:"tao_usd_source,omitempty"`
	/* where the supply figures (market cap, FDV, 24h change) came from when the
	   quote itself does not carry them */
	SupplySource string `json:"supply_source,omitempty"`
	/* where the 24h change came from when the quote did not report it */
	ChangeSource string `json:"change_source,omitempty"`
	/* why a preferred source was skipped for this quote, if one was */
	Fallback string `json:"fallback,omitempty"`
	/* the warm RPC pool at the time of the quote: active endpoint and standby,
	   or the single endpoint when no standby is warm */
	PoolState string `json:"pool_state,omitempty"`
	/* the pool served its last accepted block again because no endpoint reached
	   a newer one: the price is not a new observation */
	Held bool `json:"held,omitempty"`
}

// priceCache holds the last good document. A failed refresh keeps serving the
// previous quote rather than blanking the page; Stale reports how old it is.
type priceCacheState struct {
	mu         sync.Mutex
	doc        priceDoc
	at         time.Time // last CONFIRMED good quote
	attempt    time.Time // last refresh attempt, success or not
	fail       string
	refreshing bool
	/* the last CoinGecko answer and its time, reused for fxTTL */
	fx   geckoFX
	fxAt time.Time
}

var priceCache priceCacheState

type geckoPool struct {
	Data struct {
		Attributes struct {
			Name       string `json:"name"`
			BasePrice  string `json:"base_token_price_usd"`
			QuotePrice string `json:"quote_token_price_usd"`
			FDV        string `json:"fdv_usd"`
			MarketCap  string `json:"market_cap_usd"`
			Change     struct {
				H24 string `json:"h24"`
			} `json:"price_change_percentage"`
		} `json:"attributes"`
	} `json:"data"`
}

type geckoFX struct {
	Bittensor map[string]float64 `json:"bittensor"`
}

func telemetryIDForURL(rawURL string) string {
	switch {
	case rawURL == geckoFXURL || strings.Contains(rawURL, "coingecko.com"):
		return "rest:coingecko"
	case rawURL == geckoPoolURL || strings.Contains(rawURL, "geckoterminal.com"):
		return "rest:geckoterminal"
	default:
		return ""
	}
}

func getJSON(rawURL string, out interface{}, timeout time.Duration) error {
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return fmt.Errorf("invalid price source URL")
	}
	req.Header.Set("Accept", "application/json")
	host, now := restHost(rawURL), time.Now()
	telID := telemetryIDForURL(rawURL)
	/* a host inside its rate-limit cooldown is not asked again */
	if until, ok := restCooldowns.blocked(host, now); ok {
		return &restRateLimitedError{Host: host, Until: until}
	}
	start := time.Now()
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	dur := time.Since(start)
	/* the cooldown starts when the answer arrived, not when the request left:
	   a slow 429 must not shorten its own Retry-After by the response time */
	recv := time.Now()
	if err != nil {
		terr := fmt.Errorf("price source transport failed")
		if isTimeoutError(err) {
			/* the Sources page names a timeout as its own state, not a transport
			   fault. The word "timeout" is what classifyErrorForStatus keys on. */
			terr = fmt.Errorf("price source timeout")
		}
		if telID != "" {
			sourceTelemetry.record(telID, sanitizeHost(rawURL), "api", dur, terr, now)
		}
		return terr
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		/* a 429 whose body was cut off still starts the host's cooldown */
		if limited, cool := restRateLimit(resp.StatusCode, resp.Header, nil, recv); limited {
			until := recv.Add(cool)
			restCooldowns.set(host, until)
			fmt.Printf("[price] %s rate limited, cooldown until %s\n", host, until.UTC().Format(time.RFC3339))
			rerr := &restRateLimitedError{Host: host, Until: until, Fresh: true}
			if telID != "" {
				sourceTelemetry.record(telID, sanitizeHost(rawURL), "api", dur, rerr, now)
			}
			return rerr
		}
		if telID != "" {
			sourceTelemetry.record(telID, sanitizeHost(rawURL), "api", dur, err, now)
		}
		return err
	}
	/* a 429, or a rate-limit code in an error body, starts the host's cooldown */
	if resp.StatusCode != http.StatusOK || bodyHasErrorKey(body) {
		if limited, cool := restRateLimit(resp.StatusCode, resp.Header, body, recv); limited {
			until := recv.Add(cool)
			restCooldowns.set(host, until)
			fmt.Printf("[price] %s rate limited, cooldown until %s\n", host, until.UTC().Format(time.RFC3339))
			rerr := &restRateLimitedError{Host: host, Until: until, Fresh: true}
			if telID != "" {
				sourceTelemetry.record(telID, sanitizeHost(rawURL), "api", dur, rerr, now)
			}
			return rerr
		}
	}
	if resp.StatusCode != http.StatusOK {
		herr := fmt.Errorf("price source HTTP %d", resp.StatusCode)
		if telID != "" {
			sourceTelemetry.record(telID, sanitizeHost(rawURL), "api", dur, herr, now)
		}
		return herr
	}
	if err := json.Unmarshal(body, out); err != nil {
		if telID != "" {
			sourceTelemetry.record(telID, sanitizeHost(rawURL), "api", dur, err, now)
		}
		return err
	}
	if telID != "" {
		sourceTelemetry.record(telID, sanitizeHost(rawURL), "api", dur, nil, now)
	}
	return nil
}

/*
isTimeoutError tells whether a request error is a timeout: the client's own

	deadline or the context's. A timeout is its own state on the Sources page,
	so it must not be recorded as a transport failure.
*/
func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

/*
bodyHasErrorKey tells whether a 200 body is an error object, so a normal

	answer is never searched for rate-limit words
*/
func bodyHasErrorKey(body []byte) bool {
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil {
		return false
	}
	for _, k := range []string{"error", "errors", "status", "code"} {
		if _, ok := top[k]; ok {
			return true
		}
	}
	return false
}

// parseFloat tolerates the empty and "null" strings these feeds use for a
// value they do not have, so one missing field cannot fail the whole quote.
func parseFloat(s string) (float64, bool) {
	if s == "" || s == "null" {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false
	}
	return f, true
}

func floatPtr(f float64, ok bool) *float64 {
	if !ok {
		return nil
	}
	return &f
}

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

/* a feed can carry NaN or Inf through a parse without failing it */
func floatPtrIfFinite(f float64, ok bool) *float64 {
	if !ok || !finite(f) {
		return nil
	}
	return &f
}

func finiteOr(f float64, ok bool) float64 {
	if !ok || !finite(f) {
		return 0
	}
	return f
}

// fetchPrice prefers the chain: the bittensor-rpc price in TAO times the
// CoinGecko TAO/USD rate. It needs both, so without a TAO/USD rate, or when no
// RPC endpoint answers, it falls through to the GeckoTerminal pool quote and
// names the reason in Fallback. The chain price is read on the warm pool
// (rpc_pool.go), so a refresh reuses open sockets, and the page render never
// calls this.
func fetchPrice() (priceDoc, error) {
	if len(rpcEndpoints) == 0 {
		return fetchGeckoPrice(nil, time.Time{}, "")
	}
	if strings.EqualFold(strings.TrimSpace(os.Getenv("PRICE_RPC")), "off") {
		return fetchGeckoPrice(nil, time.Time{}, "bittensor-rpc: off (PRICE_RPC=off)")
	}
	fx, fxAt, fxErr := cachedFX()
	usd := fx.Bittensor["usd"]
	if fxErr != nil || !(usd > 0) || !finite(usd) {
		const msg = "bittensor-rpc skipped: no TAO/USD rate to convert the chain price"
		if fxErr != nil {
			/* a decode that failed can leave a partial map behind: publish no
			   rate at all rather than those fragments, and do not repeat the
			   CoinGecko request that just failed */
			return fetchGeckoPrice(&geckoFX{}, time.Time{}, msg)
		}
		return fetchGeckoPrice(&fx, fxAt, msg)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(rpcMaxAttempts)*2*rpcTimeout)
	defer cancel()
	q, err := rpcLivePool.quote(ctx)
	if err != nil {
		doc, gerr := fetchGeckoPrice(&fx, fxAt, err.Error())
		doc.PoolState = rpcLivePool.status().text()
		return doc, gerr
	}
	doc := rpcPriceDoc(q, fx, fxAt, time.Now())
	doc.PoolState = rpcLivePool.status().text()
	return doc, nil
}

/*
cachedFX returns the CoinGecko answer and the time it was fetched, fetched

	again once it is fxTTL old. The time is the stored fxAt on a cache hit and
	the fetch time on a new answer, so a quote built from a cached rate reports
	the rate's true age.
*/
func cachedFX() (geckoFX, time.Time, error) {
	priceCache.mu.Lock()
	fx, at := priceCache.fx, priceCache.fxAt
	priceCache.mu.Unlock()
	if !at.IsZero() && time.Since(at) < fxTTL && fx.Bittensor["usd"] > 0 {
		return fx, at, nil
	}
	got, err := fetchFX()
	recv := time.Time{}
	if err == nil {
		recv = time.Now()
	}
	if err == nil && got.Bittensor["usd"] > 0 {
		priceCache.mu.Lock()
		priceCache.fx, priceCache.fxAt = got, recv
		priceCache.mu.Unlock()
	}
	return got, recv, err
}

func fetchFX() (geckoFX, error) {
	var fx geckoFX
	err := getJSON(geckoFXURL, &fx, 15*time.Second)
	return fx, err
}

/*
applyFX fills the fx table and currency list from one CoinGecko answer. at is

	the moment that answer was fetched, so a cached rate keeps its true age.
*/
func applyFX(doc *priceDoc, fx geckoFX, at time.Time) {
	if usd, ok := fx.Bittensor["usd"]; ok && usd > 0 {
		/* USD alone is a valid answer, and the rate's age is known whenever the
		   call carried one: a zero FXAt would report a cached rate as fresh */
		doc.FXAt = at
		for _, cur := range []string{"eur", "gbp", "jpy", "cny", "mxn"} {
			if v, ok := fx.Bittensor[cur]; ok && v > 0 {
				doc.FX[strings.ToUpper(cur)] = v / usd
			}
		}
	}
	for _, cur := range []string{"USD", "EUR", "GBP", "JPY", "CNY", "MXN"} {
		if _, ok := doc.FX[cur]; ok && cur != "USD" {
			doc.Currencies = append(doc.Currencies, cur)
		}
	}
}

/*
rpcPriceDoc builds the quote from the chain price. The pool name, 24h change,

	market cap and FDV are GeckoTerminal fields with no chain equivalent read
	here, so they stay unknown rather than being borrowed from another source.
*/
func rpcPriceDoc(q rpcQuote, fx geckoFX, fxAt, now time.Time) priceDoc {
	usd := fx.Bittensor["usd"]
	/* a held quote repeats an earlier read, so it keeps that read's time: the
	   reported age must say how old the observation is, not when the pool last
	   handed it back */
	quotedAt := now
	if q.Held && !q.At.IsZero() {
		quotedAt = q.At
	}
	doc := priceDoc{
		AlphaUSD:       q.AlphaTAO * usd,
		TAOUSD:         usd,
		Source:         rpcSourceLabel(q.Endpoint.Label),
		SourceFamily:   sourceBittensorRPC,
		SourceEndpoint: q.Endpoint.Label,
		Block:          q.Block,
		AlphaTAO:       q.AlphaTAO,
		TAOUSDSource:   "coingecko",
		Held:           q.Held,
		FetchedAt:      quotedAt.UTC().Format(time.RFC3339),
		QuotedAt:       quotedAt,
		FX:             map[string]float64{"USD": 1},
		Currencies:     []string{"USD"},
	}
	applyFX(&doc, fx, fxAt)
	return doc
}

/*
fetchGeckoPrice reads the GeckoTerminal pool quote. fx is the CoinGecko

	answer already fetched this refresh with its fetch time, or nil to fetch it
	here. The pool call is required, fx is optional: a price without conversion
	is still useful. A local fetch that fails is discarded, so a partial decode
	is never published as a fresh rate.
*/
func fetchGeckoPrice(fx *geckoFX, fxAt time.Time, fallback string) (priceDoc, error) {
	var pool geckoPool
	if err := getJSON(geckoPoolURL, &pool, 15*time.Second); err != nil {
		return priceDoc{}, fmt.Errorf("pool quote: %w", err)
	}
	a := pool.Data.Attributes
	alpha, alphaOK := parseFloat(a.BasePrice)
	if !alphaOK || alpha <= 0 || !finite(alpha) {
		return priceDoc{}, fmt.Errorf("pool quote: alpha price missing or non-finite")
	}
	tao, taoOK := parseFloat(a.QuotePrice)
	chg, chgOK := parseFloat(a.Change.H24)
	mc, mcOK := parseFloat(a.MarketCap)
	fdv, fdvOK := parseFloat(a.FDV)
	tao = finiteOr(tao, taoOK)
	doc := priceDoc{
		AlphaUSD:     alpha,
		TAOUSD:       tao,
		Change24h:    floatPtrIfFinite(chg, chgOK),
		MarketCap:    floatPtrIfFinite(mc, mcOK),
		FDV:          floatPtrIfFinite(fdv, fdvOK),
		Pool:         a.Name,
		Source:       "geckoterminal pool 0-25",
		SourceFamily: sourceGecko,
		TAOUSDSource: "geckoterminal pool 0-25",
		Fallback:     fallback,
		FetchedAt:    time.Now().UTC().Format(time.RFC3339),
		QuotedAt:     time.Now(),
		FX:           map[string]float64{"USD": 1},
		Currencies:   []string{"USD"},
	}
	if fx == nil {
		got, err := fetchFX()
		at := time.Time{}
		if err == nil {
			at = time.Now()
		} else {
			got = geckoFX{}
		}
		fx, fxAt = &got, at
	}
	applyFX(&doc, *fx, fxAt)
	return doc, nil
}

// cachedPrice returns the document plus the age of its QUOTE (measured from the
// last confirmed good refresh, never from a failed attempt). Network calls are
// made with the lock released: a slow upstream must not queue every reader
// behind it, and a reader that arrives mid-refresh gets the previous quote and
// its true age instead of waiting.
// peekPrice returns whatever is already cached without ever starting a fetch.
// The page render uses this: a cold cache must render an empty price section,
// not hold the whole dashboard for the pool and fx timeouts.
func peekPrice() (priceDoc, time.Duration, bool) {
	priceCache.mu.Lock()
	doc, age := priceCache.doc, time.Since(priceCache.at)
	priceCache.mu.Unlock()
	if doc.AlphaUSD <= 0 {
		return priceDoc{}, 0, false
	}
	return withMarketCap(doc), age, true
}

func cachedPrice() (priceDoc, time.Duration, error) { return loadPrice(false) }

/*
refreshPriceNow is the live poller's refresh: it skips the TTL and the

	failure backoff, because the poller already runs at a fixed pace.
*/
func refreshPriceNow() (priceDoc, time.Duration, error) { return loadPrice(true) }

/*
loadPrice is loadPriceRaw plus the supply figures, applied on every read rather
than stored in the cache: a figure whose own refresh stopped must disappear when
it goes stale, even if the quote is still served from the cache.
*/
func loadPrice(force bool) (priceDoc, time.Duration, error) {
	doc, age, err := loadPriceRaw(force)
	if err != nil {
		return doc, age, err
	}
	return withMarketCap(doc), age, nil
}

func loadPriceRaw(force bool) (priceDoc, time.Duration, error) {
	priceCache.mu.Lock()
	age := time.Since(priceCache.at)
	if !force && priceCache.doc.AlphaUSD > 0 && age < priceTTL {
		doc := priceCache.doc
		priceCache.mu.Unlock()
		return doc, age, nil
	}
	/* a held quote repeats an earlier read, so its age stays past the TTL for
	   as long as the pool holds it. The age is the observation's, but starting
	   a check on every request is not: ordinary readers are throttled on the
	   last completed check, and the forced poll path skips this. */
	if !force && priceCache.doc.AlphaUSD > 0 && priceCache.doc.Held &&
		!priceCache.attempt.IsZero() && time.Since(priceCache.attempt) < priceHeldGap {
		doc := priceCache.doc
		priceCache.mu.Unlock()
		return doc, age, nil
	}
	if priceCache.refreshing {
		doc, has := priceCache.doc, priceCache.doc.AlphaUSD > 0
		priceCache.mu.Unlock()
		if has {
			return doc, age, nil
		}
		return priceDoc{}, 0, fmt.Errorf("price refresh already in flight")
	}
	/* back off after a failure instead of retrying on every request. This
	   applies with no cached quote too: otherwise a cold start against a dead
	   upstream makes every reader wait out its own 15s timeout. */
	if !force && priceCache.fail != "" && time.Since(priceCache.attempt) < priceRetry {
		if priceCache.doc.AlphaUSD > 0 {
			doc := priceCache.doc
			priceCache.mu.Unlock()
			return doc, age, nil
		}
		err := fmt.Errorf("%s", priceCache.fail)
		priceCache.mu.Unlock()
		return priceDoc{}, 0, err
	}
	priceCache.refreshing = true
	priceCache.mu.Unlock()
	/* a panic in the fetch must not leave the refresh marked as running: no
	   later call would ever fetch a price again */
	fetched := false
	defer func() {
		if !fetched {
			priceCache.mu.Lock()
			priceCache.refreshing = false
			priceCache.mu.Unlock()
		}
	}()

	doc, err := fetchPrice()
	fetched = true

	priceCache.mu.Lock()
	defer priceCache.mu.Unlock()
	priceCache.refreshing = false
	priceCache.attempt = time.Now()
	if err != nil {
		priceCache.fail = err.Error()
		if priceCache.doc.AlphaUSD > 0 {
			return priceCache.doc, time.Since(priceCache.at), nil
		}
		return priceDoc{}, 0, err
	}
	/* merge per currency: a partial fx answer keeps whatever it omits rather
	   than erasing rates learned on an earlier refresh */
	if len(priceCache.doc.FX) > 0 {
		carried := false
		for cur, rate := range priceCache.doc.FX {
			if _, ok := doc.FX[cur]; !ok {
				doc.FX[cur] = rate
				carried = true
			}
		}
		if carried {
			if doc.FXAt.IsZero() {
				doc.FXAt = priceCache.doc.FXAt
			}
			doc.Currencies = nil
			for _, cur := range []string{"USD", "EUR", "GBP", "JPY", "CNY", "MXN"} {
				if _, ok := doc.FX[cur]; ok {
					doc.Currencies = append(doc.Currencies, cur)
				}
			}
		}
	}
	/* the age origin is the quote's own timestamp, not the moment the cache
	   got around to storing it */
	at := doc.QuotedAt
	if at.IsZero() {
		at = time.Now()
	}
	priceCache.doc, priceCache.at, priceCache.fail = doc, at, ""
	/* the tail's check clock is when this poll happened, not the age of the
	   quote: a held price must not stop "last checked" from advancing */
	checked := time.Now()
	liveTail.add(doc, checked)
	taoLiveTail.add(doc, checked)
	return doc, time.Since(at), nil
}

func handlePrice(w http.ResponseWriter, r *http.Request) {
	doc, age, err := cachedPrice()
	w.Header().Set("Content-Type", "application/json")
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	fxAge := 0
	if !doc.FXAt.IsZero() {
		fxAge = int(time.Since(doc.FXAt).Seconds())
	}
	payload := map[string]interface{}{
		"price":        doc,
		"quote_age_s":  int(age.Seconds()),
		"fx_age_s":     fxAge,
		"quote_is_old": age > priceTTL,
	}
	json.NewEncoder(w).Encode(payload)
}
