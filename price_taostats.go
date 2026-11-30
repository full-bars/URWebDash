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
// sample with no TAO/USD point within taostatsRateMaxSkew is returned as
// pending, so its interval stays open for a later run instead of being
// recorded as having no row.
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
	"sort"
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

/*
the most TAO/USD pages one pool window reads: the pool request plus the

	rate pages must fit the free tier's five requests a minute
*/
const taostatsRateMaxPages = 4

/*
the most pool samples one request asks for, per timeframe. Every sample is

	priced with a TAO/USD point near it, so the window is kept small enough that
	the points it needs fit taostatsRateMaxPages pages
*/
var taostatsWindowSlots = map[string]int{"1h": 100, "1d": 7}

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
taostatsRateRead is one window's TAO/USD points and how far the read got.
complete says the pages reached the end of the window, or the source offered no
further page: only then does the answer hold every point that could price a
sample. newest is the newest point fetched, so a read the page budget cut short
can tell which samples a later page could still price more closely.
*/
type taostatsRateRead struct {
	raw      []byte
	complete bool
	newest   int64
}

/*
parseTaostatsPools turns pool samples into one snapshot row per interval

	start. A sample belongs to the interval it falls in, and when two samples
	fall in one interval the later one is kept. That latest sample is the one
	the interval must use: when it cannot be priced (no usable pool price, or
	no TAO/USD point near enough) the interval is pending rather than closed
	with an older sample's price. Samples outside the window are dropped. A
	sample in an interval that has not ended is pending too: the pool endpoint
	did answer for that interval, so it must not be recorded as "no row" while
	the rate or the final sample may still arrive. Only a sample the source
	never sent leaves a slot without an answer.

	A rate read the page budget cut short may hold a point closer to a sample
	than the nearest one fetched: that slot is pending as well, so a later page
	can still price it with the point it should use.
*/
func parseTaostatsPools(poolsRaw []byte, rates taostatsRateRead, w fillWindow, now time.Time) (fillResult, error) {
	var pools struct {
		Data []taostatsPoolRow `json:"data"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(poolsRaw), &pools); err != nil {
		return fillResult{}, fmt.Errorf("taostats pools: %w", err)
	}
	var rateRows struct {
		Data []taostatsPriceRow `json:"data"`
	}
	if len(bytes.TrimSpace(rates.raw)) > 0 {
		if err := json.Unmarshal(bytes.TrimSpace(rates.raw), &rateRows); err != nil {
			return fillResult{}, fmt.Errorf("taostats tao price: %w", err)
		}
	}
	type point struct {
		t int64
		v float64
	}
	var pts []point
	for _, r := range rateRows.Data {
		t, err := parseTaostatsTime(r.CreatedAt)
		if err == nil && r.Price.ok && r.Price.v > 0 {
			pts = append(pts, point{t.Unix(), r.Price.v})
		}
	}
	rateAt := func(t int64) (float64, int64, bool) {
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
		return best, bestD, bestD <= int64(taostatsRateMaxSkew/time.Second)
	}
	type sample struct {
		at  int64
		tao float64
		ok  bool
	}
	bySlot := map[int64]sample{}
	for _, r := range pools.Data {
		t, err := parseTaostatsTime(r.Timestamp)
		if err != nil {
			/* a row that cannot be placed in an interval cannot be priced, and
			   dropping it would answer for the whole window: the filler would
			   record every start as "no row" and never ask again. A row with a
			   missing timestamp or a null entry is a failed read, while an
			   explicit empty list stays a real empty answer. */
			return fillResult{}, fmt.Errorf("taostats pools: sample has no usable timestamp: %w", err)
		}
		slot := (t.Unix() / w.Step) * w.Step
		if slot < w.From || slot > w.To {
			continue
		}
		/* the latest sample of an interval is the one the slot must use; an
		   older sample must not stand in for it when the latest one cannot be
		   priced, or the slot would be closed with the wrong sample */
		if prev, seen := bySlot[slot]; seen && prev.at >= t.Unix() {
			continue
		}
		bySlot[slot] = sample{at: t.Unix(), tao: r.Price.v, ok: r.Price.ok && r.Price.v > 0}
	}
	var res fillResult
	for slot, s := range bySlot {
		if slot+w.Step > now.Unix() {
			/* still open: a later request gets the final sample */
			res.Pending = append(res.Pending, slot)
			continue
		}
		tao, dist, ok := rateAt(s.at)
		if !ok || !s.ok {
			/* the pool answered but the sample has no usable price, or no
			   TAO/USD point is near enough yet: ask again later instead of
			   closing the interval for good */
			res.Pending = append(res.Pending, slot)
			continue
		}
		/* the pages stop at rates.newest, and the points are read in order:
		   a point on an unread page sits after it, so it can only be closer
		   to this sample when the gap from here to the cut is shorter than
		   the nearest point fetched. Until then the slot stays open. */
		if !rates.complete && rates.newest-s.at < dist {
			res.Pending = append(res.Pending, slot)
			continue
		}
		usd := s.tao * tao
		res.Candles = append(res.Candles, priceCandle{T: slot, Source: sourceTaostats, Open: usd, High: usd, Low: usd, Close: usd})
	}
	sort.Slice(res.Candles, func(i, j int) bool { return res.Candles[i].T < res.Candles[j].T })
	sort.Slice(res.Pending, func(i, j int) bool { return res.Pending[i] < res.Pending[j] })
	return res, nil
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
	/* the SN25 window read and the TAO/USD history read ask this endpoint:
	   a Retry-After either path got is published here, and neither path may
	   reserve a request inside it */
	host := restHost(base)
	if until, blocked := restCooldowns.blocked(host, now); blocked {
		return nil, &restRateLimitedError{Host: host, Until: until}
	}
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
		taostatsPublishCooldown(host, e, now)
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
		taostatsPublishCooldown(host, e, now)
		sourceTelemetry.record("rest:taostats", sanitizeHost(base), "api", dur, e, now)
		return nil, e
	}
	sourceTelemetry.record("rest:taostats", sanitizeHost(base), "api", dur, nil, now)
	return raw, nil
}

/*
taostatsPublishCooldown shares a rate-limit answer with both history paths.

	The SN25 window read and the TAO/USD history read ask the same endpoint, so
	the host registry is the one place both check before reserving a request.
*/
func taostatsPublishCooldown(host string, e *sourceFetchError, now time.Time) {
	if e == nil || e.RetryAfter <= 0 {
		return
	}
	restCooldowns.set(host, now.Add(e.RetryAfter))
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
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(pools), &probe); err != nil {
		return fillResult{}, fmt.Errorf("taostats pools: %w", err)
	}
	/* a 200 that carries no sample list is a failed read, not a window with no
	   samples: the filler would otherwise record a durable "no row" for every
	   requested start while the source is broken. An explicit empty list is a
	   real answer, and skips the TAO/USD request. */
	if len(probe.Data) == 0 || string(bytes.TrimSpace(probe.Data)) == "null" {
		return fillResult{}, fmt.Errorf("taostats pools: response has no sample list")
	}
	var samples []json.RawMessage
	if err := json.Unmarshal(probe.Data, &samples); err != nil {
		return fillResult{}, fmt.Errorf("taostats pools: %w", err)
	}
	if len(samples) == 0 {
		return fillResult{}, nil
	}
	/* the TAO/USD points may sit up to taostatsRateMaxSkew outside the window,
	   and one page holds only taostatsLimit of them: a window of daily samples
	   spans more points than that, so the pages are read until the points
	   reach the window end instead of stopping at the first page and leaving
	   every sample past it pending for good */
	skew := int64(taostatsRateMaxSkew / time.Second)
	windowEnd := w.To + w.Step - 1 + skew
	r := url.Values{}
	r.Set("asset", "TAO")
	r.Set("timestamp_start", strconv.FormatInt(w.From-skew, 10))
	r.Set("timestamp_end", strconv.FormatInt(windowEnd, 10))
	r.Set("order_dir", "asc")
	r.Set("limit", strconv.Itoa(taostatsLimit))
	rates, err := taostatsRatePages(client, key, r, windowEnd, ask, now)
	if err != nil {
		return fillResult{}, err
	}
	return parseTaostatsPools(pools, rates, w, now)
}

/*
taostatsRatePages reads the TAO/USD points of one pool window page by page and
returns them as one answer, with how far the read got. A page that fills the
published limit can end before the window does, so the read continues while the
points are short of the window end, the page carries another page, and the page
budget lasts. A short page, an explicit terminal page or a point that reaches
the window end ends the read and marks it complete. A full page with no
pagination object is not an end: it may be cut before the window does, so the
next page is asked while the budget lasts, and a read the budget stops short is
incomplete: a later page may hold a point closer to a sample near the cut, so
the matcher leaves those samples pending instead of pricing them with the
nearest point fetched.
*/
func taostatsRatePages(client *http.Client, key string, q url.Values, windowEnd int64, ask func() error, now time.Time) (taostatsRateRead, error) {
	var rows []json.RawMessage
	var newest int64
	var complete bool
	page := 1
	for fetched := 0; fetched < taostatsRateMaxPages; fetched++ {
		q.Set("page", strconv.Itoa(page))
		raw, err := taostatsGet(client, key, taostatsPriceURL, q, "tao price", ask, now)
		if err != nil {
			return taostatsRateRead{}, err
		}
		var body struct {
			Data       json.RawMessage `json:"data"`
			Pagination *struct {
				NextPage *int `json:"next_page"`
			} `json:"pagination"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(raw), &body); err != nil {
			return taostatsRateRead{}, fmt.Errorf("taostats tao price: %w", err)
		}
		/* a 200 that carries no point list is a failed read, not the end of the
		   window: a zero-length answer would mark the read complete and the
		   matcher would price samples from the points of the first page only */
		if len(body.Data) == 0 || string(bytes.TrimSpace(body.Data)) == "null" {
			return taostatsRateRead{}, fmt.Errorf("taostats tao price: response has no point list")
		}
		var pageRows []json.RawMessage
		if err := json.Unmarshal(body.Data, &pageRows); err != nil {
			return taostatsRateRead{}, fmt.Errorf("taostats tao price: %w", err)
		}
		prevNewest := newest
		rows = append(rows, pageRows...)
		if stamp := taostatsNewestStamp(pageRows); stamp > newest {
			newest = stamp
		}
		if len(pageRows) < taostatsLimit {
			complete = true /* a short page reaches the end of the window */
			break
		}
		if newest >= windowEnd {
			complete = true /* the points reach the window end */
			break
		}
		if body.Pagination == nil {
			/* a full page with no pagination metadata may be cut before the
			   window does: only an explicit terminal page ends the read. The
			   next page is asked while the budget lasts; a page that does not
			   move the newest point is the same page again, so no later page
			   is reachable and the read stays incomplete. */
			if newest <= prevNewest {
				break
			}
			page++
			continue
		}
		if body.Pagination.NextPage == nil {
			complete = true /* an explicit terminal page */
			break
		}
		if *body.Pagination.NextPage <= page {
			/* a page that repeats its own number cannot be read further: no
			   later page is reachable, so the read stays incomplete and a
			   bucket cut at this page keeps its samples pending instead of
			   being priced with the nearest point fetched so far */
			break
		}
		page = *body.Pagination.NextPage
	}
	var buf bytes.Buffer
	buf.WriteString(`{"data":[`)
	for i, row := range rows {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(row)
	}
	buf.WriteString(`]}`)
	return taostatsRateRead{raw: buf.Bytes(), complete: complete, newest: newest}, nil
}

/* taostatsNewestStamp is the newest timestamp of a page, zero when none parses */
func taostatsNewestStamp(rows []json.RawMessage) int64 {
	var newest int64
	for _, raw := range rows {
		var r taostatsPriceRow
		if json.Unmarshal(raw, &r) != nil {
			continue
		}
		if t, err := parseTaostatsTime(r.CreatedAt); err == nil && t.Unix() > newest {
			newest = t.Unix()
		}
	}
	return newest
}
