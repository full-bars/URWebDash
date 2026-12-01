package main

// SN25 price intervals from bittensor.ai, the first source for a stored gap.
//
// GeckoTerminal leaves an interval out when the pool had no trade, so its
// history has many holes. bittensor.ai serves candles built from the pool
// state, one row per interval. Its free tier allows 10 requests a minute and
// 500 a day. A request is made only for a missing window (price_coverage.go),
// with from_time and to_time set to that window, and counts against a budget
// of four a day per install (price_sources.go).

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

/* the candles endpoint for subnet 25; a variable so tests can use a fixture server */
var bittensorAIBaseURL = "https://api.bittensor.ai/api/v2/subnets/25/candles"

/*
bittensorBucket is the widest boundary the candles API accepts for a

	timeframe: it answers 5m and 1h requests only on hour boundaries, and the
	coarser intervals on their own boundary.
*/
func bittensorBucket(tf string) int64 {
	switch tf {
	case "5m", "1h":
		return 3600
	case "4h":
		return 14400
	case "1d":
		return 86400
	}
	return 0
}

/*
bittensorAskWindow pads a fill window out to the buckets the API accepts,

	so a 5m gap is asked as the hour that contains it. The caller still keeps
	only the rows its own window asked for.
*/
func bittensorAskWindow(w fillWindow) fillWindow {
	b := bittensorBucket(w.TF)
	if b <= 0 || w.Step <= 0 {
		return w
	}
	from := w.From - ((w.From%b)+b)%b
	endExclusive := w.To + w.Step
	if r := endExclusive % b; r != 0 {
		endExclusive += b - r
	}
	if endExclusive-from < w.Step {
		endExclusive = from + w.Step
	}
	return fillWindow{TF: w.TF, Step: w.Step, From: from, To: endExclusive - w.Step}
}

/* flexNum reads a JSON number or a numeric string; null stays unset */
type flexNum struct {
	v  float64
	ok bool
}

func (f *flexNum) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || string(b) == "null" {
		return nil
	}
	s := strings.Trim(string(b), `"`)
	if s == "" {
		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || !finite(v) {
		/* "N/A", "Inf", "NaN" and an out-of-range "1e999" are unusable values,
		   not a broken answer: the field reads as unset and the row classifier
		   drops only the candle that carries it. Failing the decode here would
		   discard every usable row of the same response, and a row that cannot
		   be stored must stay askable rather than be answered for. */
		return nil
	}
	f.v, f.ok = v, true
	return nil
}

/* flexPriceOK reports whether a parsed field holds a usable price */
func flexPriceOK(f flexNum) bool { return f.ok && f.v > 0 && finite(f.v) }

/*
bittensorCandleOK reports whether a row carries a usable OHLC price: every
value finite and above zero, and the high not below the low. A non-finite
volume is not checked here: it is stored as unset.
*/
func bittensorCandleOK(r bittensorAICandle) bool {
	return flexPriceOK(r.OpenUSD) && flexPriceOK(r.HighUSD) && flexPriceOK(r.LowUSD) &&
		flexPriceOK(r.CloseUSD) && r.HighUSD.v >= r.LowUSD.v
}

type bittensorAICandle struct {
	OpenAt    string  `json:"open_at"`
	OpenUSD   flexNum `json:"open_price_usd"`
	HighUSD   flexNum `json:"high_price_usd"`
	LowUSD    flexNum `json:"low_price_usd"`
	CloseUSD  flexNum `json:"close_price_usd"`
	VolumeUSD flexNum `json:"volume_usd"`
	Trades    *int64  `json:"trades"`
	Carried   bool    `json:"carried"`
	IsCarried bool    `json:"is_carried"`
	Partial   bool    `json:"partial"`
	Final     *bool   `json:"final"`
	Closed    *bool   `json:"closed"`
}

/* what one response held, for the log line */
type bittensorAIParse struct {
	Candles []priceCandle
	Skipped int /* partial, not final, still open, or without a USD price */
	/* interval starts skipped because the row can still change (partial, not
	   final, still open): a later request may get the final row */
	Pending []int64
	/* interval starts whose row is final and closed but does not carry a
	   usable price: the row may be corrected, so the start must stay askable
	   rather than be recorded as a durable "no row" answer */
	Rejected []int64
	Carried  int
}

/*
parseBittensorAICandles keeps final, closed rows with a usable USD price. A

	partial or non-final row can still change, and INSERT OR IGNORE would never
	correct it, so it is dropped. A carried row is kept with its flag set: it
	holds the previous price, not a trade, and the charts do not draw it. A row
	with a non-finite, zero or negative OHLC value, or a high below its low, is
	dropped: it is not a candle.
*/
func parseBittensorAICandles(raw []byte, step int64, now time.Time) (bittensorAIParse, error) {
	/* the API wraps the rows in {"data": [...]}; a saved copy may be the bare
	   list. A 200 that carries neither (an error object, say) is a failed read,
	   not an empty answer: the filler would otherwise record a durable "no row"
	   check for every requested interval while the source is still down. */
	raw = bytes.TrimSpace(raw)
	var rows []bittensorAICandle
	if len(raw) > 0 && raw[0] == '[' {
		if err := json.Unmarshal(raw, &rows); err != nil {
			return bittensorAIParse{}, fmt.Errorf("bittensor.ai candles: %w", err)
		}
	} else {
		var body struct {
			Data json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			return bittensorAIParse{}, fmt.Errorf("bittensor.ai candles: %w", err)
		}
		if len(body.Data) == 0 || string(body.Data) == "null" {
			return bittensorAIParse{}, fmt.Errorf("bittensor.ai candles: response has no candle list")
		}
		if err := json.Unmarshal(body.Data, &rows); err != nil {
			return bittensorAIParse{}, fmt.Errorf("bittensor.ai candles: %w", err)
		}
	}
	var out bittensorAIParse
	for _, r := range rows {
		t, err := time.Parse(time.RFC3339, r.OpenAt)
		if err != nil {
			/* a row that cannot be assigned to an interval is a malformed
			   answer, not an empty one: returning success would record every
			   requested start as a durable "no row" while the source is still
			   answering. An explicit empty data list stays a real answer. */
			return bittensorAIParse{}, fmt.Errorf("bittensor.ai candles: row has no interval start: %w", err)
		}
		if r.Partial || r.Final == nil || !*r.Final || (r.Closed != nil && !*r.Closed) ||
			t.Unix()+step > now.Unix() ||
			!bittensorCandleOK(r) {
			out.Skipped++
			switch {
			case r.Partial || r.Final == nil || !*r.Final || (r.Closed != nil && !*r.Closed) || t.Unix()+step > now.Unix():
				/* the row can still change, so it is neither stored nor
				   recorded as a "no row" answer */
				out.Pending = append(out.Pending, t.Unix())
			default:
				/* closed and final, but its OHLC is not a candle: the source
				   may correct the row, so the start stays askable */
				out.Rejected = append(out.Rejected, t.Unix())
			}
			continue
		}
		c := priceCandle{T: t.Unix(), Source: sourceBittensorAI,
			Open: r.OpenUSD.v, High: r.HighUSD.v, Low: r.LowUSD.v, Close: r.CloseUSD.v,
			Carried: r.Carried || r.IsCarried}
		if r.VolumeUSD.ok {
			c.Volume = r.VolumeUSD.v
		}
		if r.Trades != nil {
			n := *r.Trades
			c.Trades = &n
		}
		if c.Carried {
			out.Carried++
		}
		out.Candles = append(out.Candles, c)
	}
	return out, nil
}

/* the most interval starts one request asks for (the API allows 1000) */
const bittensorAIMaxSlots = 1000

/*
fetchBittensorAIWindow asks for one window only: from_time is the first

	missing interval start and to_time (exclusive) is the end of the last one.
*/
func fetchBittensorAIWindow(client *http.Client, key string, w fillWindow, ask func() error, now time.Time) (fillResult, error) {
	/* the candles API answers only requests whose from_time and to_time sit on
	   its own bucket boundaries: an hour for the 5m and 1h intervals, the
	   interval itself above that. A 5m gap therefore has to be asked as the
	   whole hour around it, or the request is refused with INVALID_WINDOW and
	   the gap never fills. Ask the padded bucket, then keep only the rows the
	   caller's own window asked for. */
	askW := bittensorAskWindow(w)
	q := url.Values{}
	q.Set("interval", w.TF)
	q.Set("from_time", time.Unix(askW.From, 0).UTC().Format(time.RFC3339))
	q.Set("to_time", time.Unix(askW.To+askW.Step, 0).UTC().Format(time.RFC3339))
	q.Set("limit", strconv.Itoa(askW.slots()))
	req, err := http.NewRequest(http.MethodGet, bittensorAIBaseURL+"?"+q.Encode(), nil)
	if err != nil {
		return fillResult{}, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	if err := ask(); err != nil {
		return fillResult{}, err
	}
	start := time.Now()
	resp, err := client.Do(req)
	dur := time.Since(start)
	if err != nil {
		sourceTelemetry.record("rest:bittensor.ai", sanitizeHost(bittensorAIBaseURL), "api", dur, err, now)
		/* the error names the URL only; the key is in a header and never printed */
		return fillResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		e := classifySourceResponse(sourceBittensorAI, resp, now)
		e.Detail = w.TF + ": " + e.Detail
		sourceTelemetry.record("rest:bittensor.ai", sanitizeHost(bittensorAIBaseURL), "api", dur, e, now)
		return fillResult{}, e
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		sourceTelemetry.record("rest:bittensor.ai", sanitizeHost(bittensorAIBaseURL), "api", dur, err, now)
		return fillResult{}, err
	}
	if e := classifySourceBodyRateLimit(sourceBittensorAI, resp.Header, raw, now); e != nil {
		e.Detail = w.TF + ": " + e.Detail
		sourceTelemetry.record("rest:bittensor.ai", sanitizeHost(bittensorAIBaseURL), "api", dur, e, now)
		return fillResult{}, e
	}
	p, err := parseBittensorAICandles(raw, w.Step, now)
	if err != nil {
		sourceTelemetry.record("rest:bittensor.ai", sanitizeHost(bittensorAIBaseURL), "api", dur, err, now)
		return fillResult{}, err
	}
	sourceTelemetry.record("rest:bittensor.ai", sanitizeHost(bittensorAIBaseURL), "api", dur, nil, now)
	/* the request covered the padded bucket; the caller's window decides what
	   counts as an answer, so rows from the padding are dropped here. The span
	   keeps the interval after the last start: a row stamped a second off the
	   grid inside the window must reach offGridRow as a malformed answer, not
	   be dropped here as if the source had answered nothing. */
	last := w.To + w.Step
	in := func(ts int64) bool { return ts >= w.From && ts < last }
	candles := make([]priceCandle, 0, len(p.Candles))
	for _, c := range p.Candles {
		if in(c.T) {
			candles = append(candles, c)
		}
	}
	pending := make([]int64, 0, len(p.Pending))
	for _, ts := range p.Pending {
		if in(ts) {
			pending = append(pending, ts)
		}
	}
	rejected := make([]int64, 0, len(p.Rejected))
	for _, ts := range p.Rejected {
		if in(ts) {
			rejected = append(rejected, ts)
		}
	}
	return fillResult{Candles: candles, Pending: pending, Rejected: rejected}, nil
}
