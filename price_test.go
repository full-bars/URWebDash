package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseFloat(t *testing.T) {
	cases := []struct {
		in   string
		want float64
		ok   bool
	}{
		{"0.984516883663126", 0.984516883663126, true},
		{"233.5", 233.5, true},
		{"", 0, false},
		{"null", 0, false},
		{"not a number", 0, false},
	}
	for _, c := range cases {
		got, ok := parseFloat(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("parseFloat(%q)=(%v,%v) want (%v,%v)", c.in, got, ok, c.want, c.ok)
		}
	}
}

// stubFeeds points the two feed urls at one local server. The pool always
// answers; the fx endpoint answers unless failFX is set.
func stubFeeds(t *testing.T, failFX bool) *int {
	t.Helper()
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.URL.Path == "/fx" {
			if failFX {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Write([]byte(`{"bittensor":{"usd":233.5,"eur":209.0,"gbp":174.0,"jpy":36900,"cny":1550,"mxn":4600}}`))
			return
		}
		w.Write([]byte(`{"data":{"attributes":{"name":"SN25 / TAO","base_token_price_usd":"0.98",
			"quote_token_price_usd":"233.5","fdv_usd":"5200000","market_cap_usd":"5190000",
			"price_change_percentage":{"h24":"-2.5"}}}}`))
	}))
	t.Cleanup(srv.Close)
	oldPool, oldFX, oldTTL := geckoPoolURL, geckoFXURL, priceTTL
	geckoPoolURL, geckoFXURL = srv.URL+"/pool", srv.URL+"/fx"
	priceTTL = 60 * time.Second
	priceCache = priceCacheState{}
	t.Cleanup(func() {
		geckoPoolURL, geckoFXURL, priceTTL = oldPool, oldFX, oldTTL
		priceCache = priceCacheState{}
	})
	return &hits
}

func TestFetchPriceParsesPoolAndFX(t *testing.T) {
	stubFeeds(t, false)
	doc, err := fetchPrice()
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if doc.AlphaUSD != 0.98 || doc.TAOUSD != 233.5 {
		t.Errorf("prices: %+v", doc)
	}
	if doc.Change24h == nil || *doc.Change24h != -2.5 {
		t.Errorf("change: %v", doc.Change24h)
	}
	if doc.MarketCap == nil || *doc.MarketCap != 5190000 {
		t.Errorf("mcap: %v", doc.MarketCap)
	}
	if got := doc.FX["EUR"]; got < 0.89 || got > 0.90 {
		t.Errorf("eur rate: %v", got)
	}
	if len(doc.Currencies) != 6 {
		t.Errorf("currencies: %v", doc.Currencies)
	}
}

// A missing fx quote must not cost the alpha price: conversion is the optional
// half of the document.
func TestFetchPriceSurvivesMissingFX(t *testing.T) {
	stubFeeds(t, true)
	doc, err := fetchPrice()
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if doc.AlphaUSD == 0 {
		t.Fatal("alpha price lost")
	}
	if len(doc.Currencies) != 1 || doc.Currencies[0] != "USD" {
		t.Errorf("want USD only, got %v", doc.Currencies)
	}
}

func TestCachedPriceUsesTTL(t *testing.T) {
	hits := stubFeeds(t, false)
	if _, _, err := cachedPrice(); err != nil {
		t.Fatalf("first: %v", err)
	}
	after := *hits
	if _, _, err := cachedPrice(); err != nil {
		t.Fatalf("second: %v", err)
	}
	if *hits != after {
		t.Errorf("second call hit the network: %d -> %d", after, *hits)
	}
	// expiring the entry forces a refetch
	priceCache.at = time.Now().Add(-2 * priceTTL)
	if _, _, err := cachedPrice(); err != nil {
		t.Fatalf("third: %v", err)
	}
	if *hits == after {
		t.Error("expired entry was not refetched")
	}
}

func TestHandlePriceWithNoQuoteReturns502(t *testing.T) {
	oldPool := geckoPoolURL
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	geckoPoolURL = srv.URL + "/pool"
	priceCache = priceCacheState{}
	t.Cleanup(func() { geckoPoolURL = oldPool; priceCache = priceCacheState{} })

	rec := httptest.NewRecorder()
	handlePrice(rec, httptest.NewRequest("GET", "/api/price", nil))
	if rec.Code != http.StatusBadGateway {
		t.Errorf("want 502, got %d", rec.Code)
	}
}

func TestHandlePriceShape(t *testing.T) {
	stubFeeds(t, false)
	rec := httptest.NewRecorder()
	handlePrice(rec, httptest.NewRequest("GET", "/api/price", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	var body struct {
		Price struct {
			AlphaUSD float64            `json:"alpha_usd"`
			FX       map[string]float64 `json:"fx"`
		} `json:"price"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("json: %v", err)
	}
	if body.Price.AlphaUSD == 0 || body.Price.FX["USD"] != 1 {
		t.Errorf("shape: %+v", body.Price)
	}
}

// An fx miss on a later refresh must keep the conversions learned earlier.
func TestRefreshKeepsEarlierFX(t *testing.T) {
	stubFeeds(t, false)
	if _, _, err := cachedPrice(); err != nil {
		t.Fatalf("first: %v", err)
	}
	if _, ok := priceCache.doc.FX["EUR"]; !ok {
		t.Fatal("eur rate not stored")
	}
	// same pool feed, fx now failing
	oldFX := geckoFXURL
	geckoFXURL = "http://127.0.0.1:1/fx"
	t.Cleanup(func() { geckoFXURL = oldFX })
	priceCache.at = time.Now().Add(-2 * priceTTL)
	if _, _, err := cachedPrice(); err != nil {
		t.Fatalf("second: %v", err)
	}
	if _, ok := priceCache.doc.FX["EUR"]; !ok {
		t.Error("earlier eur rate was wiped by a failed fx fetch")
	}
}

// A failed refresh must not be retried on every request. The stub itself
// returns 500 for the pool, so the hit counter is the evidence.
func TestFailureBacksOff(t *testing.T) {
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	oldPool, oldFX := geckoPoolURL, geckoFXURL
	geckoPoolURL, geckoFXURL = srv.URL+"/pool", srv.URL+"/fx"
	priceCache = priceCacheState{}
	t.Cleanup(func() {
		geckoPoolURL, geckoFXURL = oldPool, oldFX
		priceCache = priceCacheState{}
	})

	if _, _, err := cachedPrice(); err == nil {
		t.Fatal("expected the first failure to surface")
	}
	mu.Lock()
	after := hits
	mu.Unlock()
	if _, _, err := cachedPrice(); err == nil {
		t.Fatal("expected an error while backing off")
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != after {
		t.Errorf("backoff ignored: %d -> %d upstream calls", after, hits)
	}
}

// A failed refresh must not make an old quote look new: the age returned is
// measured from the last GOOD quote, not from the failed attempt.
func TestFailedRefreshKeepsQuoteAge(t *testing.T) {
	hits := stubFeeds(t, false)
	_ = hits
	if _, _, err := cachedPrice(); err != nil {
		t.Fatalf("first: %v", err)
	}
	/* age the good quote past the ttl, then make the pool fail */
	priceCache.mu.Lock()
	priceCache.at = time.Now().Add(-10 * time.Minute)
	priceCache.mu.Unlock()
	oldPool := geckoPoolURL
	geckoPoolURL = "http://127.0.0.1:1/pool"
	t.Cleanup(func() { geckoPoolURL = oldPool })

	doc, age, err := cachedPrice()
	if err != nil {
		t.Fatalf("want the last good quote, got %v", err)
	}
	if doc.AlphaUSD == 0 {
		t.Fatal("quote lost")
	}
	if age < 9*time.Minute {
		t.Errorf("a failed refresh reported the quote as %v old; it is ~10m", age)
	}
}

// A reader arriving while a refresh is in flight must not be made to wait for
// it: it gets the previous quote and its age.
func TestReaderDoesNotBlockBehindRefresh(t *testing.T) {
	stubFeeds(t, false)
	if _, _, err := cachedPrice(); err != nil {
		t.Fatalf("prime: %v", err)
	}
	priceCache.mu.Lock()
	priceCache.at = time.Now().Add(-5 * time.Minute) // stale, so the next call refreshes
	priceCache.refreshing = true                     // as if another request were fetching
	priceCache.mu.Unlock()

	start := time.Now()
	doc, age, err := cachedPrice()
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("want the cached quote, got %v", err)
	}
	if doc.AlphaUSD == 0 {
		t.Fatal("quote lost")
	}
	if elapsed > 200*time.Millisecond {
		t.Errorf("reader waited %v behind an in-flight refresh", elapsed)
	}
	if age < 4*time.Minute {
		t.Errorf("age should reflect the stale quote, got %v", age)
	}
}

// A missing 24h change must serialise as null, not as a confident zero.
func TestMissingChangeSerialisesAsNull(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fx" {
			w.Write([]byte(`{"bittensor":{"usd":233.5}}`))
			return
		}
		w.Write([]byte(`{"data":{"attributes":{"name":"SN25 / TAO","base_token_price_usd":"0.98",
			"quote_token_price_usd":"233.5","market_cap_usd":"","price_change_percentage":{}}}}`))
	}))
	t.Cleanup(srv.Close)
	oldPool, oldFX := geckoPoolURL, geckoFXURL
	geckoPoolURL, geckoFXURL = srv.URL+"/pool", srv.URL+"/fx"
	priceCache = priceCacheState{}
	t.Cleanup(func() {
		geckoPoolURL, geckoFXURL = oldPool, oldFX
		priceCache = priceCacheState{}
	})

	rec := httptest.NewRecorder()
	handlePrice(rec, httptest.NewRequest("GET", "/api/price", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Price map[string]json.RawMessage `json:"price"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("json: %v", err)
	}
	if got := string(body.Price["change_24h"]); got != "null" {
		t.Errorf("change_24h serialised as %s, want null", got)
	}
	if got := string(body.Price["market_cap_usd"]); got != "null" {
		t.Errorf("market_cap_usd serialised as %s, want null", got)
	}
}

// A timeout is its own state on the Sources page, not a transport failure.
func TestGetJSONLabelsTimeout(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.Write([]byte(`{}`))
	}))
	t.Cleanup(slow.Close)
	var out struct{}
	err := getJSON(slow.URL+"/slow", &out, 50*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("err = %v, want a timeout label", err)
	}
	if cls, _, _ := classifyErrorForStatus(err, time.Now()); cls != "timeout" {
		t.Fatalf("timeout classified as %q", cls)
	}

	/* a refused connection is still a transport failure */
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	err = getJSON(deadURL+"/gone", &out, time.Second)
	if err == nil || !strings.Contains(err.Error(), "transport failed") {
		t.Fatalf("err = %v, want a transport label", err)
	}
	if cls, _, _ := classifyErrorForStatus(err, time.Now()); cls != "transport" {
		t.Fatalf("refused connection classified as %q", cls)
	}
}

// A 429 whose body is cut off still starts the host's cooldown.
func TestGetJSONTruncated429StartsCooldown(t *testing.T) {
	restCooldowns.reset()
	t.Cleanup(restCooldowns.reset)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			return
		}
		/* headers promise 100 body bytes; only a few arrive before the close */
		buf.WriteString("HTTP/1.1 429 Too Many Requests\r\nRetry-After: 120\r\nContent-Length: 100\r\n\r\n{\"err")
		_ = buf.Flush()
		conn.Close()
	}))
	t.Cleanup(srv.Close)
	start := time.Now()
	var out struct{}
	err := getJSON(srv.URL+"/limited", &out, time.Second)
	var rl *restRateLimitedError
	if !errors.As(err, &rl) || !rl.Fresh {
		t.Fatalf("err = %v, want a fresh rate-limit error", err)
	}
	if d := rl.Until.Sub(start); d < 110*time.Second || d > 130*time.Second {
		t.Fatalf("cooldown ends %v after the request, want the 120s Retry-After", d)
	}
	if until, ok := restCooldowns.blocked(restHost(srv.URL), time.Now()); !ok || !until.Equal(rl.Until) {
		t.Fatalf("host cooldown = %v, %v; want %v", until, ok, rl.Until)
	}
}

// A slow 429 starts its cooldown when the answer arrives, so the response time
// does not shorten a numeric Retry-After.
func TestGetJSONCooldownStartsAtResponse(t *testing.T) {
	restCooldowns.reset()
	t.Cleanup(restCooldowns.reset)
	const delay = 200 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		w.Write([]byte(`{"error":"rate limited"}`))
	}))
	t.Cleanup(srv.Close)
	start := time.Now()
	var out struct{}
	err := getJSON(srv.URL+"/limited", &out, 5*time.Second)
	var rl *restRateLimitedError
	if !errors.As(err, &rl) {
		t.Fatalf("err = %v, want a rate-limit error", err)
	}
	if d := rl.Until.Sub(start); d < 60*time.Second+delay/2 {
		t.Fatalf("cooldown starts %v after the request, before the %v answer", d, delay)
	}
}

// A cached fx answer reports when it was fetched, so /api/price does not
// under-report fx_age_s by up to fxTTL.
func TestCachedFXKeepsItsFetchTime(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"bittensor":{"usd":233.5,"eur":209.0}}`))
	}))
	t.Cleanup(srv.Close)
	oldFX := geckoFXURL
	geckoFXURL = srv.URL + "/fx"
	priceCache = priceCacheState{}
	t.Cleanup(func() { geckoFXURL = oldFX; priceCache = priceCacheState{} })

	fx, at, err := cachedFX()
	if err != nil || at.IsZero() {
		t.Fatalf("first fetch: %v at %v", err, at)
	}
	fx2, at2, err := cachedFX()
	if err != nil {
		t.Fatal(err)
	}
	if !at2.Equal(at) {
		t.Fatalf("a cache hit moved the fx time: %v -> %v", at, at2)
	}
	doc := rpcPriceDoc(rpcQuote{AlphaTAO: 0.4}, fx2, at2, time.Now())
	if !doc.FXAt.Equal(at2) {
		t.Fatalf("doc.FXAt = %v, want the fetch time %v", doc.FXAt, at2)
	}
	if doc.FX["EUR"] <= 0 || fx.Bittensor["usd"] != fx2.Bittensor["usd"] {
		t.Fatalf("fx not carried: %+v", doc.FX)
	}
}

// A partial fx decode is discarded rather than published as a fresh rate.
func TestPartialFXDecodeIsNotPublished(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/fx" {
			/* the gbp value is a string where a number belongs: json fills usd
			   and eur, then fails */
			w.Write([]byte(`{"bittensor":{"usd":233.5,"eur":209.0,"gbp":"oops"}}`))
			return
		}
		w.Write([]byte(`{"data":{"attributes":{"name":"SN25 / TAO","base_token_price_usd":"0.98",
			"quote_token_price_usd":"233.5"}}}`))
	}))
	t.Cleanup(srv.Close)
	oldPool, oldFX := geckoPoolURL, geckoFXURL
	oldEps := rpcEndpoints
	geckoPoolURL, geckoFXURL = srv.URL+"/pool", srv.URL+"/fx"
	/* a configured endpoint keeps fetchPrice on the fx path; it never dials
	   because the fx answer is rejected first */
	rpcEndpoints = []rpcEndpoint{ep("openTensor archive", "ws://127.0.0.1:1", true)}
	priceCache = priceCacheState{}
	t.Cleanup(func() {
		geckoPoolURL, geckoFXURL, rpcEndpoints = oldPool, oldFX, oldEps
		priceCache = priceCacheState{}
	})

	doc, err := fetchPrice()
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if doc.AlphaUSD != 0.98 {
		t.Fatalf("alpha = %v", doc.AlphaUSD)
	}
	if len(doc.Currencies) != 1 || doc.Currencies[0] != "USD" {
		t.Fatalf("partial fx was published: %v", doc.Currencies)
	}
	if !doc.FXAt.IsZero() {
		t.Fatalf("fx time set without an fx answer: %v", doc.FXAt)
	}
}

// A held quote repeats the last accepted read. /api/price must say so and must
// report the read's own age, not the moment the pool handed it back, while the
// live tail keeps advancing its check clock.
func TestHeldQuoteIsLabelledAndKeepsItsReadTime(t *testing.T) {
	stubFeeds(t, false)
	m := newMockRPC(t, nil)
	useRPC(t, ep("openTensor archive", m.url, true))
	liveTail.reset()
	t.Cleanup(liveTail.reset)

	first, _, err := refreshPriceNow()
	if err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	if first.Held || first.QuotedAt.IsZero() {
		t.Fatalf("a fresh quote is held or undated: %+v", first)
	}
	time.Sleep(1200 * time.Millisecond)

	/* the chain stops advancing: the endpoint now serves an older block */
	m.mu.Lock()
	m.replies["chain_getHeader"] = rpcReply{result: map[string]any{"number": "0x929e7c"}}
	m.replies["chain_getBlockHash"] = rpcReply{result: testHash(4242)}
	m.mu.Unlock()
	before := time.Now()

	held, _, err := refreshPriceNow()
	if err != nil {
		t.Fatalf("held fetch: %v", err)
	}
	if !held.Held {
		t.Fatal("the pool held its last quote but the document does not say so")
	}
	if d := first.QuotedAt.Sub(held.QuotedAt); d > 5*time.Second || d < -5*time.Second {
		t.Fatalf("held quote reports %v, want the earlier read near %v", held.QuotedAt, first.QuotedAt)
	}
	if !held.QuotedAt.Before(before.Add(-time.Second)) {
		t.Fatalf("held quote stamped %v, want its read at least 1s before %v", held.QuotedAt, before)
	}
	priceCache.mu.Lock()
	at := priceCache.at
	priceCache.mu.Unlock()
	if !at.Equal(held.QuotedAt) {
		t.Fatalf("cache age origin = %v, want the quote's read time %v", at, held.QuotedAt)
	}

	/* the check clock still advances: the held price is not a new quote */
	_, lastChecked, lastChanged := liveTail.snapshot()
	if lastChanged != first.QuotedAt.Unix() {
		t.Fatalf("last changed = %d, want the first read %d", lastChanged, first.QuotedAt.Unix())
	}
	if lastChecked <= lastChanged {
		t.Fatalf("live tail checked=%d changed=%d, want the check to advance", lastChecked, lastChanged)
	}

	rec := httptest.NewRecorder()
	handlePrice(rec, httptest.NewRequest("GET", "/api/price", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("api status %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Price struct {
			Held      bool   `json:"held"`
			Block     int64  `json:"block"`
			FetchedAt string `json:"fetched_at"`
		} `json:"price"`
		QuoteAgeS  int  `json:"quote_age_s"`
		QuoteIsOld bool `json:"quote_is_old"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !body.Price.Held {
		t.Fatalf("price payload does not carry held: %s", rec.Body.String())
	}
	if body.QuoteAgeS < 1 {
		t.Fatalf("quote_age_s = %d, want the held read's real age", body.QuoteAgeS)
	}
	if body.QuoteIsOld {
		t.Fatalf("a ~1s old held quote reported as old: %s", rec.Body.String())
	}
	if want := held.QuotedAt.UTC().Format(time.RFC3339); body.Price.FetchedAt != want {
		t.Fatalf("fetched_at = %q, want the read time %q", body.Price.FetchedAt, want)
	}
}

// A held quote repeats an earlier read, so its age stays past the TTL while the
// pool holds it. An ordinary reader inside the check gap must be served that
// quote without starting another upstream check; the forced poll path must
// still refresh on its own pace.
func TestHeldQuoteThrottlesOrdinaryRefreshes(t *testing.T) {
	hits := stubFeeds(t, false)
	oldEps := rpcEndpoints
	rpcEndpoints = nil
	t.Cleanup(func() { rpcEndpoints = oldEps })

	/* the quote was read ten minutes ago and the pool checked it just now */
	held := priceDoc{AlphaUSD: 0.98, Held: true, QuotedAt: time.Now().Add(-10 * time.Minute)}
	priceCache.mu.Lock()
	priceCache.doc = held
	priceCache.at = held.QuotedAt
	priceCache.attempt = time.Now()
	priceCache.mu.Unlock()
	before := *hits

	doc, age, err := cachedPrice()
	if err != nil {
		t.Fatalf("read inside the gap: %v", err)
	}
	if *hits != before {
		t.Fatalf("an ordinary reader inside the gap started a check: %d -> %d upstream calls", before, *hits)
	}
	if !doc.Held || doc.AlphaUSD != held.AlphaUSD {
		t.Fatalf("served %+v, want the held quote", doc)
	}
	if age < 9*time.Minute {
		t.Fatalf("quote age = %v, want the held read's ~10m", age)
	}

	/* past the gap one ordinary reader checks again */
	priceCache.mu.Lock()
	priceCache.attempt = time.Now().Add(-2 * priceHeldGap)
	priceCache.mu.Unlock()
	if _, _, err := cachedPrice(); err != nil {
		t.Fatalf("read past the gap: %v", err)
	}
	if *hits == before {
		t.Fatal("past the gap no check ran")
	}

	/* the forced poll path ignores the gap */
	priceCache.mu.Lock()
	priceCache.attempt = time.Now()
	priceCache.mu.Unlock()
	after := *hits
	if _, _, err := refreshPriceNow(); err != nil {
		t.Fatalf("forced refresh: %v", err)
	}
	if *hits == after {
		t.Fatal("the forced refresh was throttled by the held-quote gap")
	}
}
