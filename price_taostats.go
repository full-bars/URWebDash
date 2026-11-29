package main

// Optional SN25 price intervals from Taostats, the second source for a gap.
//
// Taostats runs only when TAOSTATS_API_KEY is set in this install's
// environment. The key is sent whole in the Authorization header, with no
// "Bearer" prefix, together with a browser-like User-Agent.
//
// SN25 has no rows in /v1/price/ohlc, so that endpoint is never used. The
// source is /v1/subnets/pools/history with frequency by_hour or by_day: one
// pool state sample per bucket, priced in TAO, with no volume and no trade
// count. To store a USD price, the same window of /v1/price/history for TAO
// is read and each sample is priced with the TAO/USD point nearest to it. A
// sample with no TAO/USD point within taostatsRateMaxSkew is dropped, and its
// interval stays a gap for the next source.
//
// A stored Taostats row is a pool snapshot, not an OHLC interval: open, high,
// low and close all hold the one sampled price.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const sourceTaostats = "taostats"

/* the endpoints; variables so tests can use a fixture server */
var (
	taostatsPoolsURL = "https://api.taostats.io/v1/subnets/pools/history"
	taostatsPriceURL = "https://api.taostats.io/v1/price/history"
)

/* the largest page Taostats allows */
const taostatsLimit = 200

/* a browser-like User-Agent: the Taostats edge blocks bare client strings */
const taostatsUserAgent = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36"

/* the furthest a TAO/USD point may be from a pool sample to price it */
const taostatsRateMaxSkew = time.Hour

/* the Taostats frequency for each archive timeframe it can serve */
var taostatsFrequency = map[string]string{"1h": "by_hour", "1d": "by_day"}

type taostatsPoolRow struct {
	Timestamp string  `json:"timestamp"`
	Price     flexNum `json:"price"`
}

type taostatsPriceRow struct {
	CreatedAt string  `json:"created_at"`
	Price     flexNum `json:"price"`
}

/* parseTaostatsTime reads the ISO 8601 stamps Taostats serves */
func parseTaostatsTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse("2006-01-02T15:04:05.000", s)
}

/*
parseTaostatsPools turns pool samples into one snapshot row per interval

	start. A sample belongs to the interval it falls in, and when two samples
	fall in one interval the later one is kept. Samples outside the window, in
	an interval that has not ended, or with no TAO/USD point near them are
	dropped.
*/
func parseTaostatsPools(poolsRaw, ratesRaw []byte, w fillWindow, now time.Time) ([]priceCandle, error) {
	var pools struct {
		Data []taostatsPoolRow `json:"data"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(poolsRaw), &pools); err != nil {
		return nil, fmt.Errorf("taostats pools: %w", err)
	}
	var rates struct {
		Data []taostatsPriceRow `json:"data"`
	}
	if len(bytes.TrimSpace(ratesRaw)) > 0 {
		if err := json.Unmarshal(bytes.TrimSpace(ratesRaw), &rates); err != nil {
			return nil, fmt.Errorf("taostats tao price: %w", err)
		}
	}
	type point struct {
		t int64
		v float64
	}
	var pts []point
	for _, r := range rates.Data {
		t, err := parseTaostatsTime(r.CreatedAt)
		if err == nil && r.Price.ok && r.Price.v > 0 {
			pts = append(pts, point{t.Unix(), r.Price.v})
		}
	}
	rateAt := func(t int64) (float64, bool) {
		best, bestD := 0.0, int64(math.MaxInt64)
		for _, p := range pts {
			d := p.t - t
			if d < 0 {
				d = -d
			}
			if d < bestD {
				best, bestD = p.v, d
			}
		}
		return best, bestD <= int64(taostatsRateMaxSkew/time.Second)
	}
	type sample struct {
		at  int64
		usd float64
	}
	bySlot := map[int64]sample{}
	for _, r := range pools.Data {
		t, err := parseTaostatsTime(r.Timestamp)
		if err != nil || !r.Price.ok || r.Price.v <= 0 {
			continue
		}
		slot := (t.Unix() / w.Step) * w.Step
		if slot < w.From || slot > w.To || slot+w.Step > now.Unix() {
			continue
		}
		tao, ok := rateAt(t.Unix())
		if !ok {
			continue
		}
		if prev, seen := bySlot[slot]; seen && prev.at >= t.Unix() {
			continue
		}
		bySlot[slot] = sample{t.Unix(), r.Price.v * tao}
	}
	out := make([]priceCandle, 0, len(bySlot))
	for slot, s := range bySlot {
		out = append(out, priceCandle{T: slot, Source: sourceTaostats, Open: s.usd, High: s.usd, Low: s.usd, Close: s.usd})
	}
	return out, nil
}

/* taostatsGet sends one gated request with the Taostats headers */
func taostatsGet(client *http.Client, key, base string, q url.Values, what string, ask func() error, now time.Time) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, base+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", key)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", taostatsUserAgent)
	if err := ask(); err != nil {
		return nil, err
	}
	start := time.Now()
	resp, err := client.Do(req)
	dur := time.Since(start)
	if err != nil {
		sourceTelemetry.record("rest:taostats", sanitizeHost(base), "api", dur, err, now)
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		e := classifySourceResponse(sourceTaostats, resp, now)
		e.Detail = what + ": " + e.Detail
		sourceTelemetry.record("rest:taostats", sanitizeHost(base), "api", dur, e, now)
		return nil, e
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		sourceTelemetry.record("rest:taostats", sanitizeHost(base), "api", dur, err, now)
		return nil, err
	}
	if e := classifySourceBodyRateLimit(sourceTaostats, resp.Header, raw, now); e != nil {
		e.Detail = what + ": " + e.Detail
		sourceTelemetry.record("rest:taostats", sanitizeHost(base), "api", dur, e, now)
		return nil, e
	}
	sourceTelemetry.record("rest:taostats", sanitizeHost(base), "api", dur, nil, now)
	return raw, nil
}

/*
fetchTaostatsWindow reads the pool samples of one window. When the window

	has none, no TAO/USD request is sent.
*/
func fetchTaostatsWindow(client *http.Client, key string, w fillWindow, ask func() error, now time.Time) (fillResult, error) {
	freq, ok := taostatsFrequency[w.TF]
	if !ok {
		return fillResult{}, nil
	}
	start, end := strconv.FormatInt(w.From, 10), strconv.FormatInt(w.To+w.Step-1, 10)
	q := url.Values{}
	q.Set("netuid", "25")
	q.Set("frequency", freq)
	q.Set("timestamp_start", start)
	q.Set("timestamp_end", end)
	q.Set("order_dir", "asc")
	q.Set("limit", strconv.Itoa(taostatsLimit))
	pools, err := taostatsGet(client, key, taostatsPoolsURL, q, "pools "+freq, ask, now)
	if err != nil {
		return fillResult{}, err
	}
	var probe struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(pools), &probe); err != nil {
		return fillResult{}, fmt.Errorf("taostats pools: %w", err)
	}
	if len(probe.Data) == 0 {
		return fillResult{}, nil
	}
	/* the TAO/USD points may sit up to taostatsRateMaxSkew outside the window */
	skew := int64(taostatsRateMaxSkew / time.Second)
	r := url.Values{}
	r.Set("asset", "TAO")
	r.Set("timestamp_start", strconv.FormatInt(w.From-skew, 10))
	r.Set("timestamp_end", strconv.FormatInt(w.To+w.Step-1+skew, 10))
	r.Set("order_dir", "asc")
	r.Set("limit", strconv.Itoa(taostatsLimit))
	rates, err := taostatsGet(client, key, taostatsPriceURL, r, "tao price", ask, now)
	if err != nil {
		return fillResult{}, err
	}
	candles, err := parseTaostatsPools(pools, rates, w, now)
	if err != nil {
		return fillResult{}, err
	}
	return fillResult{Candles: candles}, nil
}
