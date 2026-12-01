package main

// Keyless TAO/USD OHLC adapters: Coinbase Exchange and Kraken.
//
// Both endpoints publish real TAO/USD candles without a key, so they join the
// keyed sources as equal candidates. Nothing here prefers a provider: every
// row keeps the source, endpoint, kind and the candle width the source
// actually served, and the ranking in tao_price.go decides which one is asked.
//
// Coinbase Exchange /products/TAO-USD/candles returns at most 300 candles per
// request, newest first, as [time, low, high, open, close, volume], with
// start/end paging into the past. Its granularity is one of 60, 300, 900,
// 3600, 21600 or 86400 seconds, so 30m, 4h and 4d windows are built from 5m,
// 1h and 1d rows respectively.
//
// Kraken /0/public/OHLC returns up to 720 rows per request as
// [time, open, high, low, close, vwap, volume, count], prices as strings,
// oldest first, and its final row is the candle that is still open. The since
// parameter pages forward. Its intervals include 30, 240 and 1440 minutes, so
// 30m and 4h windows are native and 4d windows are built from 1d rows.
//
// A window is only emitted when every source candle of the archive interval
// arrived: a partial bucket is a gap, never a candle made from fewer trades.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

/* the candle width a source serves for an archive timeframe, in seconds */
func taoSourceGranularity(source, tf string) int64 {
	switch source {
	case sourceCoinbase:
		switch tf {
		case "30m":
			return 300 /* 5m rows, six per 30m interval */
		case "4h":
			return 3600 /* 1h rows, four per 4h interval */
		case "4d":
			return 86400 /* 1d rows, four per 4d interval */
		}
	case sourceKraken:
		switch tf {
		case "30m":
			return 1800
		case "4h":
			return 14400
		case "4d":
			return 86400 /* 1d rows, four per 4d interval */
		}
	case sourceCoinGecko:
		return taoCandleSteps[tf]
	}
	return 0
}

/* a price sample has no candle width, so only OHLC rows report one */
func taoAttemptGranularity(s taoHistorySource, tf string) int64 {
	if s.Kind != taoKindOHLC {
		return 0
	}
	return taoSourceGranularity(s.Source, tf)
}

/* taoOHLCValid rejects a row that cannot be a traded candle */
func taoOHLCValid(o, h, l, c float64) bool {
	for _, v := range []float64{o, h, l, c} {
		if !finite(v) || v <= 0 {
			return false
		}
	}
	return h >= l && h >= o && h >= c && l <= o && l <= c
}

/*
taoKeylessGet sends one keyless REST request for a TAO/USD source. A host in
the shared cooldown is not dialled, a 429 or a rate-limit body starts the
shared cooldown, and every call records its measured latency under
rest:<source> so the ranking can compare real calls.
*/
func taoKeylessGet(client *http.Client, rawURL, source, what string, now time.Time) ([]byte, time.Duration, error) {
	host := restHost(rawURL)
	if until, blocked := restCooldowns.blocked(host, now); blocked {
		return nil, 0, &restRateLimitedError{Host: host, Until: until}
	}
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	start := time.Now()
	resp, err := client.Do(req)
	dur := time.Since(start)
	/* the cooldown starts when the answer arrived, not when the request left */
	recv := time.Now()
	tel := "rest:" + source
	if err != nil {
		terr := fmt.Errorf("%s: transport failed", what)
		sourceTelemetry.record(tel, sanitizeHost(rawURL), "api", dur, terr, now)
		return nil, dur, terr
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		/* the body is still unread here, so the classifier can see a Cloudflare
		   1010 page or a rate-limit object wrapped in an error status */
		fe := classifySourceResponse(source, resp, recv)
		fe.Detail = what + ": " + fe.Detail
		if fe.RetryAfter > 0 {
			restCooldowns.set(host, recv.Add(fe.RetryAfter))
		}
		sourceTelemetry.record(tel, sanitizeHost(rawURL), "api", dur, fe, now)
		return nil, dur, fe
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		sourceTelemetry.record(tel, sanitizeHost(rawURL), "api", dur, err, now)
		return nil, dur, err
	}
	if fe := classifySourceBodyRateLimit(source, resp.Header, raw, recv); fe != nil {
		fe.Detail = what + ": " + fe.Detail
		if fe.RetryAfter > 0 {
			restCooldowns.set(host, recv.Add(fe.RetryAfter))
		}
		sourceTelemetry.record(tel, sanitizeHost(rawURL), "api", dur, fe, now)
		return nil, dur, fe
	}
	sourceTelemetry.record(tel, sanitizeHost(rawURL), "api", dur, nil, now)
	return raw, dur, nil
}

/*
parseCoinbaseTaoCandles reads Coinbase rows. The row is
[time, low, high, open, close, volume], newest first; time is the interval
start. A row that is not aligned to the requested granularity, or whose
interval is still open, is dropped instead of stored.
*/
func parseCoinbaseTaoCandles(raw []byte, tf string, step, gran int64, now time.Time) ([]taoCandle, error) {
	var rows [][]float64
	if err := json.Unmarshal(bytes.TrimSpace(raw), &rows); err != nil {
		return nil, fmt.Errorf("coinbase tao candles: %w", err)
	}
	out := make([]taoCandle, 0, len(rows))
	for _, r := range rows {
		if len(r) < 6 {
			continue
		}
		t := int64(r[0])
		if t <= 0 || gran <= 0 || t%gran != 0 || t+gran > now.Unix() {
			continue /* not this interval, or still open */
		}
		low, high, open, close := r[1], r[2], r[3], r[4]
		if !taoOHLCValid(open, high, low, close) {
			continue
		}
		out = append(out, taoCandle{
			T: t, Timeframe: tf, Source: sourceCoinbase,
			Endpoint: taoEndpointCoinbaseCandles, Kind: taoKindOHLC,
			Granularity: gran, Open: open, High: high, Low: low, Close: close,
			FetchedAt: now.Unix(),
		})
	}
	return out, nil
}

/*
parseKrakenTaoOHLC reads one Kraken answer. The pair key is whatever the

	result names (TAOUSD today). Kraken always ends the array with the current,
	not-yet-committed frame, so that row is dropped by position before the clock
	check: a local clock behind the exchange would otherwise read it as closed and
	store a close that is still moving.
*/
func parseKrakenTaoOHLC(raw []byte, tf string, step, gran int64, now time.Time) ([]taoCandle, error) {
	var body struct {
		Error  []string                   `json:"error"`
		Result map[string]json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(raw), &body); err != nil {
		return nil, fmt.Errorf("kraken tao ohlc: %w", err)
	}
	if len(body.Error) > 0 {
		msg := strings.Join(body.Error, "; ")
		fe := &sourceFetchError{Source: sourceKraken, Status: http.StatusOK, Detail: "kraken: " + msg}
		if textIsRateLimit(msg) {
			fe.RetryAfter = restCooldown(defaultRetryAfter)
			fe.Detail = "kraken: rate limited"
		}
		return nil, fe
	}
	var rows [][]any
	found := false
	for key, rawRows := range body.Result {
		if key == "last" {
			continue
		}
		if err := json.Unmarshal(rawRows, &rows); err != nil {
			return nil, fmt.Errorf("kraken tao ohlc %s: %w", key, err)
		}
		found = true
		break
	}
	if !found {
		return nil, fmt.Errorf("kraken tao ohlc: no pair rows")
	}
	/* the published array always ends with the open frame, whatever since says */
	if len(rows) > 0 {
		rows = rows[:len(rows)-1]
	}
	num := func(v any) (float64, bool) {
		switch x := v.(type) {
		case float64:
			return x, finite(x)
		case string:
			f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
			return f, err == nil && finite(f)
		}
		return 0, false
	}
	out := make([]taoCandle, 0, len(rows))
	for _, r := range rows {
		if len(r) < 8 {
			continue
		}
		ts, ok := num(r[0])
		if !ok {
			continue
		}
		t := int64(ts)
		if t <= 0 || gran <= 0 || t%gran != 0 || t+gran > now.Unix() {
			continue /* the still-open row is not stored */
		}
		open, ok1 := num(r[1])
		high, ok2 := num(r[2])
		low, ok3 := num(r[3])
		closePx, ok4 := num(r[4])
		if !ok1 || !ok2 || !ok3 || !ok4 || !taoOHLCValid(open, high, low, closePx) {
			continue
		}
		out = append(out, taoCandle{
			T: t, Timeframe: tf, Source: sourceKraken,
			Endpoint: taoEndpointKrakenOHLC, Kind: taoKindOHLC,
			Granularity: gran, Open: open, High: high, Low: low, Close: closePx,
			FetchedAt: now.Unix(),
		})
	}
	return out, nil
}

/*
aggregateTaoCandles folds source-width rows into the archive interval. A
bucket is emitted only when every expected source row is present and aligned:
the first at the bucket start, the last ending at the bucket end. A partial
bucket stays a gap so no candle is invented from missing trades.
*/
func aggregateTaoCandles(rows []taoCandle, tf string, step int64, now time.Time) []taoCandle {
	if step <= 0 || len(rows) == 0 {
		return nil
	}
	byBucket := map[int64][]taoCandle{}
	for _, c := range rows {
		if c.Granularity <= 0 || step%c.Granularity != 0 || c.T%c.Granularity != 0 {
			continue
		}
		b := (c.T / step) * step
		if b+step > now.Unix() {
			continue /* bucket still open */
		}
		byBucket[b] = append(byBucket[b], c)
	}
	buckets := make([]int64, 0, len(byBucket))
	for b := range byBucket {
		buckets = append(buckets, b)
	}
	sort.Slice(buckets, func(i, j int) bool { return buckets[i] < buckets[j] })
	out := make([]taoCandle, 0, len(buckets))
	for _, b := range buckets {
		group := byBucket[b]
		sort.Slice(group, func(i, j int) bool { return group[i].T < group[j].T })
		/* page overlap can repeat the boundary candle; keep one of each start */
		deduped := group[:0]
		for _, c := range group {
			if n := len(deduped); n > 0 && deduped[n-1].T == c.T {
				continue
			}
			deduped = append(deduped, c)
		}
		group = deduped
		gran := group[0].Granularity
		need := int(step / gran)
		if len(group) != need {
			continue
		}
		complete := true
		for i, c := range group {
			if c.Granularity != gran || c.T != b+int64(i)*gran {
				complete = false
				break
			}
		}
		if !complete {
			continue
		}
		agg := group[0]
		agg.T, agg.Timeframe, agg.Kind, agg.Granularity = b, tf, taoKindOHLC, gran
		agg.FetchedAt = group[len(group)-1].FetchedAt
		for _, c := range group[1:] {
			if c.High > agg.High {
				agg.High = c.High
			}
			if c.Low < agg.Low {
				agg.Low = c.Low
			}
			agg.Close = c.Close
			if c.FetchedAt > agg.FetchedAt {
				agg.FetchedAt = c.FetchedAt
			}
		}
		out = append(out, agg)
	}
	return out
}

/* one Coinbase page: at most the published 300 candles, inclusive ends */
func coinbasePageURL(from, to, gran int64) string {
	q := url.Values{}
	q.Set("granularity", strconv.FormatInt(gran, 10))
	q.Set("start", time.Unix(from, 0).UTC().Format(time.RFC3339))
	q.Set("end", time.Unix(to, 0).UTC().Format(time.RFC3339))
	return taoCoinbaseBaseURL + "?" + q.Encode()
}

/*
fetchCoinbaseTaoWindow asks Coinbase for the missing window in pages of the
published 300 candles and folds the 5m, 1h or 1d rows into the archive
interval. Pages overlap one candle so neither an inclusive nor an exclusive
end can leave a hole at a page boundary; the repeat is dropped before the
fold. Each page reserves its own slot in the published minute budget, and a
spent budget or a failed page keeps the complete buckets of the pages already
read, returned with the outcome, so a later fill resumes. A bucket is emitted
only when every source row of it arrived, so a cut page can never complete
one. The newest row of an open interval is dropped by the parser.
*/
func fetchCoinbaseTaoWindow(client *http.Client, tf string, step int64, missing []int64, now time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
	gran := taoSourceGranularity(sourceCoinbase, tf)
	if gran <= 0 || step%gran != 0 || len(missing) == 0 {
		return nil, 0, nil
	}
	from := missing[0]
	to := missing[len(missing)-1] + step
	pageCandles := int64(1)
	if taoCoinbaseMaxCandles > 1 {
		pageCandles = int64(taoCoinbaseMaxCandles - 1)
	}
	var all []taoCandle
	start := time.Now()
	for pageFrom := from; pageFrom < to; {
		pageTo := pageFrom + pageCandles*gran
		capped := pageTo >= to-gran
		if capped {
			pageTo = to - gran
		}
		/* reserved right before the request, not once for the whole fill: a fill
		   of many pages spends many requests of the published minute budget */
		if err := admitTaoRequest(admit); err != nil {
			/* the reservation's own error is the outcome: a spent budget is
			   not the source's failure and a local request-log failure is
			   not its quota. The pages that did arrive completed real
			   buckets, and they go back with it so the fill stores them
			   whatever the outcome. */
			return aggregateTaoCandles(all, tf, step, now), time.Since(start), err
		}
		raw, _, err := taoKeylessGet(client, coinbasePageURL(pageFrom, pageTo, gran),
			sourceCoinbase, "coinbase tao candles", now)
		if err != nil {
			/* the pages that did arrive completed real buckets: they go back
			   with the failure so the fill stores them and the next fill asks
			   only for the rest */
			return aggregateTaoCandles(all, tf, step, now), time.Since(start), err
		}
		rows, err := parseCoinbaseTaoCandles(raw, tf, step, gran, now)
		if err != nil {
			return aggregateTaoCandles(all, tf, step, now), time.Since(start), err
		}
		for _, c := range rows {
			if c.T >= pageFrom && c.T <= pageTo {
				all = append(all, c)
			}
		}
		if capped {
			break
		}
		pageFrom = pageTo /* overlap the boundary candle */
	}
	return aggregateTaoCandles(all, tf, step, now), time.Since(start), nil
}

/* one Kraken page: since is inclusive, up to the published 720 rows */
func krakenPageURL(intervalMin int, since int64) string {
	q := url.Values{}
	q.Set("pair", "TAOUSD")
	q.Set("interval", strconv.Itoa(intervalMin))
	q.Set("since", strconv.FormatInt(since, 10))
	return taoKrakenBaseURL + "?" + q.Encode()
}

/*
fetchKrakenTaoWindow asks Kraken for the missing window. The answer holds the
newest 720 rows whatever since says, so one request is everything Kraken can
give: rows older than that window stay missing for another source to fill, and
no since value recovers them. 30m and 4h rows are native; 4d rows are folded
from 1d rows. The open candle last in the answer is dropped by the parser.
*/
func fetchKrakenTaoWindow(client *http.Client, tf string, step int64, missing []int64, now time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
	gran := taoSourceGranularity(sourceKraken, tf)
	if gran <= 0 || step%gran != 0 || gran%60 != 0 || len(missing) == 0 {
		return nil, 0, nil
	}
	intervalMin := int(gran / 60)
	if err := admitTaoRequest(admit); err != nil {
		return nil, 0, err
	}
	start := time.Now()
	raw, _, err := taoKeylessGet(client, krakenPageURL(intervalMin, missing[0]),
		sourceKraken, "kraken tao ohlc", now)
	if err != nil {
		return nil, time.Since(start), err
	}
	rows, err := parseKrakenTaoOHLC(raw, tf, step, gran, now)
	if err != nil {
		return nil, time.Since(start), err
	}
	return aggregateTaoCandles(rows, tf, step, now), time.Since(start), nil
}
