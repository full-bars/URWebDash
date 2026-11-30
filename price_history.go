package main

// Alpha price history.
//
// A single quote tells you nothing about direction, so the dashboard draws a
// trend line. The price already comes from GeckoTerminal's pool quote for
// subnet 25, and the same API serves OHLCV candles, so the chart reads real
// history instead of starting empty and filling as this process samples.
//
// One cache per range: the API is rate limited, and a chart is not worth a
// request per page load.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

type pricePoint struct {
	T     int64   `json:"t"`
	Close float64 `json:"close"`
}

type ohlcvSpec struct {
	timeframe string
	aggregate int
	limit     int
}

/*
minute candles cover the last hour, hourly candles the day and the week, daily

	candles the month. Limits are the number of candles, so 168 hours is 7 days.
*/
var ohlcvRanges = map[string]ohlcvSpec{
	"1h":  {"minute", 5, 12},
	"24h": {"hour", 1, 24},
	"7d":  {"hour", 1, 168},
	"30d": {"day", 1, 30},
}

/*
the free API allows a few requests a minute and answers 429 when pushed, so

	each range is cached on its own clock: the longer the window, the longer a
	sample stays useful. A 429 parks that range for a while instead of retrying
	on every page load.
*/
type priceHistCache struct {
	mu      sync.Mutex
	at      map[string]time.Time
	data    map[string][]pricePoint
	blocked map[string]time.Time
}

var priceHist = priceHistCache{at: map[string]time.Time{}, data: map[string][]pricePoint{}, blocked: map[string]time.Time{}}

func priceHistTTL(r string) time.Duration {
	switch r {
	case "1h":
		return 5 * time.Minute
	case "24h":
		return 10 * time.Minute
	case "7d":
		return 15 * time.Minute
	default:
		return 30 * time.Minute
	}
}

/* the pool's OHLCV endpoint; a variable so tests can point it at a fixture */
var ohlcvBaseURL = "https://api.geckoterminal.com/api/v2/networks/bittensor/pools/0-25/ohlcv/"

/*
decodeGeckoOHLCV requires the provider's data.attributes.ohlcv_list array. A

	200 without it (an error object, say) is a failed read, not an empty answer:
	the filler would otherwise record every requested slot as checked with no
	row while the source is still down, and the warmer would treat a broken
	payload as "no samples yet". An explicit empty array is a real answer.
*/
func decodeGeckoOHLCV(raw []byte) ([][]float64, error) {
	var out struct {
		Data struct {
			Attributes struct {
				List json.RawMessage `json:"ohlcv_list"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if len(out.Data.Attributes.List) == 0 || string(out.Data.Attributes.List) == "null" {
		return nil, errors.New("response has no ohlcv_list")
	}
	var list [][]float64
	if err := json.Unmarshal(out.Data.Attributes.List, &list); err != nil {
		return nil, err
	}
	/* a null row (or one without a timestamp) cannot be assigned to an
	   interval: that is a malformed answer, not an empty one. Skipping it
	   would hand the filler the same result as an explicit empty list and
	   record every requested start as a durable "no row". */
	for _, row := range list {
		if len(row) == 0 || !finite(row[0]) || row[0] <= 0 {
			return nil, errors.New("response has an ohlcv row without an interval start")
		}
	}
	return list, nil
}

/*
geckoCloseGrace keeps a candle that closed this recently out of the archive.
GeckoTerminal indexes late trades, so the last minutes of a candle can still
change after the boundary; a fetch that starts just before it must not freeze
a partial close with INSERT OR IGNORE.
*/
const geckoCloseGrace = 60 * time.Second

/*
fetchOHLCV reads one range. Every closed candle is also kept in the price

	archive when db is set, so the long-term history needs no extra request.
*/
func fetchOHLCV(db *sql.DB, spec ohlcvSpec) ([]pricePoint, error) {
	url := ohlcvBaseURL +
		spec.timeframe + "?aggregate=" + strconv.Itoa(spec.aggregate) +
		"&limit=" + strconv.Itoa(spec.limit) + "&currency=usd&token=base"
	host, now := restHost(url), time.Now()
	/* the same gate as the other REST callers: a host cooling down is not
	   dialled again, and a 429 or a rate-limit body here starts the shared
	   cooldown the rest of the process reads */
	if until, blocked := restCooldowns.blocked(host, now); blocked {
		return nil, &restRateLimitedError{Host: host, Until: until}
	}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	start := time.Now()
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	dur := time.Since(start)
	/* the cooldown starts when the answer arrived, not when the request left:
	   a slow 429 must not shorten its own Retry-After by the response time */
	recv := time.Now()
	if err != nil {
		sourceTelemetry.record("rest:geckoterminal", sanitizeHost(url), "api", dur, err, now)
		return nil, err
	}
	defer resp.Body.Close()
	/* a rate limit becomes the shared cooldown error, like getJSON's */
	cool := func(e *sourceFetchError) error {
		until := recv.Add(e.RetryAfter)
		restCooldowns.set(host, until)
		rerr := &restRateLimitedError{Host: host, Until: until, Fresh: true}
		sourceTelemetry.record("rest:geckoterminal", sanitizeHost(url), "api", dur, rerr, now)
		return rerr
	}
	if resp.StatusCode != http.StatusOK {
		e := classifySourceResponse(sourceGecko, resp, recv)
		if e.RetryAfter > 0 {
			return nil, cool(e)
		}
		sourceTelemetry.record("rest:geckoterminal", sanitizeHost(url), "api", dur, e, now)
		return nil, e
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	/* a 200 can still be a rate-limit error object */
	if e := classifySourceBodyRateLimit(sourceGecko, resp.Header, raw, recv); e != nil {
		return nil, cool(e)
	}

	list, err := decodeGeckoOHLCV(raw)
	if err != nil {
		perr := fmt.Errorf("geckoterminal ohlcv: %w", err)
		sourceTelemetry.record("rest:geckoterminal", sanitizeHost(url), "api", dur, perr, time.Now())
		return nil, perr
	}
	sourceTelemetry.record("rest:geckoterminal", sanitizeHost(url), "api", dur, nil, time.Now())
	/* rows arrive newest first: [ts, open, high, low, close, volume] */
	tf, step := candleTimeframe(spec)
	candles := make([]priceCandle, 0, len(list))
	pts := make([]pricePoint, 0, len(list))
	for i := len(list) - 1; i >= 0; i-- {
		row := list[i]
		if len(row) < 5 {
			continue
		}
		if len(row) >= 6 {
			candles = append(candles, priceCandle{T: int64(row[0]), Timeframe: tf,
				Open: row[1], High: row[2], Low: row[3], Close: row[4], Volume: row[5]})
		}
		pts = append(pts, pricePoint{T: int64(row[0]), Close: row[4]})
	}
	/* a failed write costs archive rows, not the chart, so it is logged only.
	   The cutoff is when the request started, not when the answer landed: a
	   fetch that began before a boundary can return a candle that was still
	   open at that point, and the INSERT would keep its partial close for good */
	if _, err := storeCandlesAt(db, tf, step, candles, start.Add(-geckoCloseGrace), time.Now()); err != nil {
		fmt.Printf("[price] archive %s: %v\n", tf, err)
	}
	return pts, nil
}

func handlePriceHistory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	sel := strings.TrimSpace(r.URL.Query().Get("range"))
	if _, ok := ohlcvRanges[sel]; !ok {
		sel = "24h"
	}

	/* serve cache only: fetching on a page load is what made the chart appear and
	   disappear, because the free API allows a handful of calls a minute and this
	   endpoint is hit on every visit. The warmer below keeps the ranges fresh. */
	priceHist.mu.Lock()
	pts, ok := priceHist.data[sel]
	priceHist.mu.Unlock()
	if !ok || len(pts) == 0 {
		/* a short window can be cut from a longer cached one instead of asking
		   the API again */
		pts = deriveRange(sel)
	}
	encodePoints(w, pts)
}

/*
deriveRange falls back to a coarser cached series: the last twelve hourly

	points are the last half day, which is close enough for a trend line while the
	real window is unavailable.
*/
func deriveRange(sel string) []pricePoint {
	priceHist.mu.Lock()
	defer priceHist.mu.Unlock()
	if sel != "1h" {
		return nil
	}
	src := priceHist.data["24h"]
	if len(src) < 2 {
		return nil
	}
	n := 12
	if len(src) < n {
		n = len(src)
	}
	out := make([]pricePoint, n)
	copy(out, src[len(src)-n:])
	return out
}

/*
priceHistoryWarmer fills every range in the background, one call at a time and

	spaced out, so the endpoint never has to touch the network on a request.
*/
func priceHistoryWarmer(db *sql.DB) {
	order := []string{"24h", "7d", "30d", "1h"}
	for {
		for _, sel := range order {
			priceHist.mu.Lock()
			fresh := time.Since(priceHist.at[sel]) < priceHistTTL(sel)
			parked := time.Now().Before(priceHist.blocked[sel])
			priceHist.mu.Unlock()
			if fresh || parked {
				continue
			}
			if pts, err := fetchOHLCV(db, ohlcvRanges[sel]); err == nil && len(pts) > 0 {
				priceHist.mu.Lock()
				priceHist.data[sel] = pts
				priceHist.at[sel] = time.Now()
				priceHist.mu.Unlock()
			} else if err != nil {
				priceHist.mu.Lock()
				priceHist.blocked[sel] = time.Now().Add(90 * time.Second)
				priceHist.mu.Unlock()
			}
			time.Sleep(12 * time.Second) /* stay under the API rate limit */
		}
		time.Sleep(time.Minute)
	}
}

/*
always an array: a nil slice marshals to null, which reads as a broken payload

	to the chart rather than "no samples yet".
*/
func encodePoints(w http.ResponseWriter, pts []pricePoint) {
	if pts == nil {
		pts = []pricePoint{}
	}
	_ = json.NewEncoder(w).Encode(pts)
}

/* GeckoTerminal serves at most 1000 rows per request */
const geckoMaxSlots = 1000

/* the GeckoTerminal timeframe and aggregate for each archive timeframe */
var geckoSpecs = map[string]ohlcvSpec{"5m": {"minute", 5, 0}, "1h": {"hour", 1, 0}, "4h": {"hour", 4, 0}, "1d": {"day", 1, 0}}

/*
fetchGeckoWindow is the last resort for a stored gap. GeckoTerminal has no

	start parameter, so the window is asked as before_timestamp (the end of the
	window) with limit set to the number of missing intervals. It leaves out an
	interval with no trade, so a missing row means no trade, not an error.
*/
func fetchGeckoWindow(client *http.Client, w fillWindow, ask func() error, now time.Time) (fillResult, error) {
	spec, ok := geckoSpecs[w.TF]
	if !ok {
		return fillResult{}, nil
	}
	url := ohlcvBaseURL + spec.timeframe + "?aggregate=" + strconv.Itoa(spec.aggregate) +
		"&before_timestamp=" + strconv.FormatInt(w.To+w.Step, 10) +
		"&limit=" + strconv.Itoa(w.slots()) + "&currency=usd&token=base"
	host := restHost(url)
	/* the same gate as the other REST callers: a host parked by any caller's
	   429 is not dialled from here either. Nothing was sent, so the fill sees
	   a closed gate (no budget, a block, a Retry-After wait) and not a
	   failure of this source. */
	if _, blocked := restCooldowns.blocked(host, now); blocked {
		return fillResult{}, errGateClosed
	}
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return fillResult{}, err
	}
	req.Header.Set("Accept", "application/json")
	if err := ask(); err != nil {
		return fillResult{}, err
	}
	start := time.Now()
	resp, err := client.Do(req)
	dur := time.Since(start)
	/* the cooldown starts when the answer arrived, not when it was asked for */
	recv := time.Now()
	if err != nil {
		sourceTelemetry.record("rest:geckoterminal", sanitizeHost(url), "api", dur, err, now)
		return fillResult{}, err
	}
	defer resp.Body.Close()
	/* a 429 here parks the host for the live poller too: one registry */
	cool := func(e *sourceFetchError) {
		if e.RetryAfter > 0 {
			restCooldowns.set(host, recv.Add(e.RetryAfter))
		}
	}
	if resp.StatusCode != http.StatusOK {
		e := classifySourceResponse(sourceGecko, resp, recv)
		e.Detail = w.TF + ": " + e.Detail
		cool(e)
		sourceTelemetry.record("rest:geckoterminal", sanitizeHost(url), "api", dur, e, now)
		return fillResult{}, e
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		sourceTelemetry.record("rest:geckoterminal", sanitizeHost(url), "api", dur, err, now)
		return fillResult{}, err
	}
	if e := classifySourceBodyRateLimit(sourceGecko, resp.Header, raw, recv); e != nil {
		e.Detail = w.TF + ": " + e.Detail
		cool(e)
		sourceTelemetry.record("rest:geckoterminal", sanitizeHost(url), "api", dur, e, now)
		return fillResult{}, e
	}
	list, lerr := decodeGeckoOHLCV(raw)
	if lerr != nil {
		perr := fmt.Errorf("geckoterminal ohlcv: %w", lerr)
		sourceTelemetry.record("rest:geckoterminal", sanitizeHost(url), "api", dur, perr, now)
		return fillResult{}, perr
	}
	sourceTelemetry.record("rest:geckoterminal", sanitizeHost(url), "api", dur, nil, now)
	var res fillResult
	/* the same grace as the warmer: a candle that closed within the last
	   minute can still take a late trade, so it stays pending */
	closed := now.Add(-geckoCloseGrace).Unix()
	for _, row := range list {
		if len(row) < 6 || row[4] <= 0 {
			continue
		}
		t := int64(row[0])
		if t+w.Step > closed {
			/* still open: a later request gets the final row */
			res.Pending = append(res.Pending, t)
			continue
		}
		res.Candles = append(res.Candles, priceCandle{T: t, Source: sourceGecko,
			Open: row[1], High: row[2], Low: row[3], Close: row[4], Volume: row[5]})
	}
	return res, nil
}
