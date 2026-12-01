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
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"sync"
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

/*
taostatsResponseNow is when a Taostats response arrived. The read clock is fixed

	when a window read starts, so a Retry-After must be measured from here
	instead: a page that answers 120 seconds into a read must park the host for
	120 seconds, not for the 90 the read clock would leave. Tests inject a fixed
	arrival.
*/
var taostatsResponseNow = func(time.Time) time.Time { return time.Now() }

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
	/* a wait starts when the answer arrives, not when the window read did:
	   the read clock is fixed at its start, and a page can answer a minute
	   into it */
	respAt := taostatsResponseNow(now)
	if resp.StatusCode != http.StatusOK {
		e := classifySourceResponse(sourceTaostats, resp, respAt)
		e.Detail = what + ": " + e.Detail
		taostatsPublishCooldown(host, e, respAt)
		sourceTelemetry.record("rest:taostats", sanitizeHost(base), "api", dur, e, now)
		return nil, e
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		sourceTelemetry.record("rest:taostats", sanitizeHost(base), "api", dur, err, now)
		return nil, err
	}
	if e := classifySourceBodyRateLimit(sourceTaostats, resp.Header, raw, respAt); e != nil {
		e.Detail = what + ": " + e.Detail
		taostatsPublishCooldown(host, e, respAt)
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
	at is when the answer arrived, so the wait a relative Retry-After asks for
	starts then and not when the window read did.
*/
func taostatsPublishCooldown(host string, e *sourceFetchError, at time.Time) {
	if e == nil || e.RetryAfter <= 0 {
		return
	}
	restCooldowns.set(host, at.Add(e.RetryAfter))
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
	   every sample past it pending for good. A read the source's allowance cut
	   short keeps its place, so a later run continues it instead of paying
	   again for the pages this one bought. */
	skew := int64(taostatsRateMaxSkew / time.Second)
	rate := taostatsRateResume(w.TF, w.From-skew, w.To+w.Step-1+skew)
	r := url.Values{}
	r.Set("asset", "TAO")
	r.Set("timestamp_start", strconv.FormatInt(rate.from, 10))
	r.Set("timestamp_end", strconv.FormatInt(rate.to, 10))
	r.Set("order_dir", "asc")
	r.Set("limit", strconv.Itoa(taostatsLimit))
	rates, err := taostatsRatePages(client, key, r, w.TF, rate, ask, now)
	if err != nil {
		return fillResult{}, err
	}
	return parseTaostatsPools(pools, rates, w, now)
}

/*
taostatsRatePlace is where a rate read stopped: the bounds its page numbers

	belong to, the page to ask next and the points already read. A window that
	needs more pages than one run's allowance can buy keeps its place, so the
	next run continues the read instead of paying again for the same pages.
*/
type taostatsRatePlace struct {
	from, to int64
	page     int
	rows     []json.RawMessage
	newest   int64
	gen      uint64
}

/* the most rate places kept per timeframe: a stalled window keeps its place */
const taostatsRatePlaceKeep = 3

var taostatsRatePlaces = struct {
	mu   sync.Mutex
	byTF map[string]map[int64]*taostatsRatePlace
	gen  uint64
}{byTF: map[string]map[int64]*taostatsRatePlace{}}

/* taostatsRateStart is where a rate read begins */
type taostatsRateStart struct {
	from, to int64 /* the bounds the page numbers belong to */
	page     int
	rows     []json.RawMessage
	newest   int64
}

/*
taostatsRateResume returns the place saved for this read: the page to ask, the

	points already read and the start they were read from. A saved place is
	resumed while it starts at or before this read and its points reach this
	read's start: its page numbers belong to that start, the pages are read in
	ascending time, and page N continues right after the newest point saved, so
	the read pays for no page twice. A window whose first start was stored by
	another fill, or whose end moved on, still continues where the read stopped.
	A read that needs points before the saved ones, or whose start sits past
	them, cannot use those page numbers and starts from page one over points it
	never read.
*/
func taostatsRateResume(tf string, from, to int64) taostatsRateStart {
	taostatsRatePlaces.mu.Lock()
	defer taostatsRatePlaces.mu.Unlock()
	var best *taostatsRatePlace
	for _, p := range taostatsRatePlaces.byTF[tf] {
		if from < p.from || p.newest < from {
			continue
		}
		if best == nil || p.gen > best.gen {
			best = p
		}
	}
	if best == nil {
		return taostatsRateStart{from: from, to: to, page: 1}
	}
	return taostatsRateStart{from: best.from, to: to, page: best.page,
		rows: append([]json.RawMessage(nil), best.rows...), newest: best.newest}
}

/*
taostatsRateSave keeps where a read stopped, unless a place already saved for

	the same bounds is further along: two fills of one window cannot move the
	place back
*/
func taostatsRateSave(tf string, from, to int64, page int, rows []json.RawMessage, newest int64) {
	taostatsRatePlaces.mu.Lock()
	defer taostatsRatePlaces.mu.Unlock()
	if taostatsRatePlaces.byTF[tf] == nil {
		taostatsRatePlaces.byTF[tf] = map[int64]*taostatsRatePlace{}
	}
	if old, ok := taostatsRatePlaces.byTF[tf][from]; ok && old.to == to && old.page >= page {
		return
	}
	taostatsRatePlaces.gen++
	taostatsRatePlaces.byTF[tf][from] = &taostatsRatePlace{
		from: from, to: to, page: page,
		rows:   append([]json.RawMessage(nil), rows...),
		newest: newest, gen: taostatsRatePlaces.gen,
	}
	/* a stalled window keeps its place, so the kept set must not grow with
	   every window ever tried: the oldest place goes first */
	for len(taostatsRatePlaces.byTF[tf]) > taostatsRatePlaceKeep {
		oldest, oldestGen := int64(0), uint64(0)
		first := true
		for w, p := range taostatsRatePlaces.byTF[tf] {
			if first || p.gen < oldestGen {
				oldest, oldestGen, first = w, p.gen, false
			}
		}
		delete(taostatsRatePlaces.byTF[tf], oldest)
	}
}

/* taostatsRateForget drops the place of a read that reached the window end */
func taostatsRateForget(tf string, from int64) {
	taostatsRatePlaces.mu.Lock()
	delete(taostatsRatePlaces.byTF[tf], from)
	taostatsRatePlaces.mu.Unlock()
}

/* taostatsRateForgetAll drops every place: the tests start from none */
func taostatsRateForgetAll() {
	taostatsRatePlaces.mu.Lock()
	taostatsRatePlaces.byTF = map[string]map[int64]*taostatsRatePlace{}
	taostatsRatePlaces.mu.Unlock()
}

/* taostatsRateRows assembles the points of a read into one answer */
func taostatsRateRows(rows []json.RawMessage) []byte {
	var buf bytes.Buffer
	buf.WriteString(`{"data":[`)
	for i, row := range rows {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(row)
	}
	buf.WriteString(`]}`)
	return buf.Bytes()
}

/*
taostatsRateNotSent tells whether a page was refused before it was sent: the

	source's gate closed, or the shared host wait stopped it
*/
func taostatsRateNotSent(err error) bool {
	if errors.Is(err, errGateClosed) {
		return true
	}
	var rl *restRateLimitedError
	return errors.As(err, &rl)
}

/*
taostatsRatePages reads the TAO/USD points of one pool window page by page and

	returns them as one answer, with how far the read got. A page that fills the
	published limit can end before the window does, so the read continues while
	the points are short of the window end, the page carries another page, and
	the page budget lasts. A short page, an explicit terminal page or a point
	that reaches the window end ends the read and marks it complete. A full page
	with no pagination object is not an end: it may be cut before the window
	does, so the next page is asked while the budget lasts, and a read the
	budget stops short is incomplete: a later page may hold a point closer to a
	sample near the cut, so the matcher leaves those samples pending instead of
	pricing them with the nearest point fetched.

	The pages a read bought are never thrown away. A page the allowance, a block
	or the shared wait refused is not a source failure: the points already read
	still price the samples they reach, so they are returned as an incomplete
	answer and the samples they cannot price stay pending. The place is saved
	whenever a read stops before the window end, so the next run resumes at the
	page it stopped at rather than paying again for the pages already read.
*/
func taostatsRatePages(client *http.Client, key string, q url.Values, tf string, start taostatsRateStart, ask func() error, now time.Time) (taostatsRateRead, error) {
	rows, newest, page := start.rows, start.newest, start.page
	var complete, dead bool
	for fetched := 0; fetched < taostatsRateMaxPages; fetched++ {
		q.Set("page", strconv.Itoa(page))
		raw, err := taostatsGet(client, key, taostatsPriceURL, q, "tao price", ask, now)
		if err != nil {
			/* the pages already paid for are kept for the run that reads the
			   rest: a refused page is retried from the place, not from the
			   first page */
			if len(rows) > 0 {
				taostatsRateSave(tf, start.from, start.to, page, rows, newest)
			}
			if len(rows) > 0 && taostatsRateNotSent(err) {
				return taostatsRateRead{raw: taostatsRateRows(rows), newest: newest}, nil
			}
			return taostatsRateRead{}, err
		}
		var body struct {
			Data       json.RawMessage `json:"data"`
			Pagination *struct {
				NextPage *int `json:"next_page"`
			} `json:"pagination"`
		}
		if err := json.Unmarshal(bytes.TrimSpace(raw), &body); err != nil {
			taostatsRateSave(tf, start.from, start.to, page, rows, newest)
			return taostatsRateRead{}, fmt.Errorf("taostats tao price: %w", err)
		}
		/* a 200 that carries no point list is a failed read, not the end of the
		   window: a zero-length answer would mark the read complete and the
		   matcher would price samples from the points of the first page only */
		if len(body.Data) == 0 || string(bytes.TrimSpace(body.Data)) == "null" {
			taostatsRateSave(tf, start.from, start.to, page, rows, newest)
			return taostatsRateRead{}, fmt.Errorf("taostats tao price: response has no point list")
		}
		var pageRows []json.RawMessage
		if err := json.Unmarshal(body.Data, &pageRows); err != nil {
			taostatsRateSave(tf, start.from, start.to, page, rows, newest)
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
		if newest >= start.to {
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
				dead = true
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
			dead = true
			break
		}
		page = *body.Pagination.NextPage
	}
	switch {
	case complete:
		taostatsRateForget(tf, start.from)
	case !dead && len(rows) > 0:
		/* the page budget stopped the read: keep the place so the next run
		   resumes there instead of paying again for these pages */
		taostatsRateSave(tf, start.from, start.to, page, rows, newest)
	}
	return taostatsRateRead{raw: taostatsRateRows(rows), complete: complete, newest: newest}, nil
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
