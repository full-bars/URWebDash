package main

// One-time SN25 price history backfill from bittensor.ai.
//
// GeckoTerminal leaves an interval out when the pool had no trade, so its
// history has many holes. bittensor.ai serves candles built from the pool
// state, one row per interval. Its free tier allows 10 requests a minute and
// 500 a day, so this file makes one request per interval size (5m, 1h, 4h, 1d)
// once per install, and again only when the owner asks for a refresh. Every
// request counts against a budget of four a day per install (price_sources.go).
// It never runs on a page load and never polls.

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

/* the candles endpoint for subnet 25; a variable so tests can use a fixture server */
var bittensorAIBaseURL = "https://api.bittensor.ai/api/v2/subnets/25/candles"

/* the interval sizes the backfill asks for, coarse ones first */
var bittensorAIIntervals = []string{"1d", "4h", "1h", "5m"}

/* the most rows one request asks for */
const bittensorAICountback = 500

/* time between two requests: 4 requests stay well under 10 a minute */
var bittensorAISpacing = 7 * time.Second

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
	if err != nil {
		return err
	}
	f.v, f.ok = v, true
	return nil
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
	Carried int
}

/*
parseBittensorAICandles keeps final, closed rows with a full USD price. A

	partial or non-final row can still change, and INSERT OR IGNORE would never
	correct it, so it is dropped. A carried row is kept with its flag set: it
	holds the previous price, not a trade, and the charts do not draw it.
*/
func parseBittensorAICandles(raw []byte, step int64, now time.Time) (bittensorAIParse, error) {
	/* the API wraps the rows in {"data": [...]}; a saved copy may be the bare list */
	var body struct {
		Data []bittensorAICandle `json:"data"`
	}
	raw = bytes.TrimSpace(raw)
	var err error
	if len(raw) > 0 && raw[0] == '[' {
		err = json.Unmarshal(raw, &body.Data)
	} else {
		err = json.Unmarshal(raw, &body)
	}
	if err != nil {
		return bittensorAIParse{}, fmt.Errorf("bittensor.ai candles: %w", err)
	}
	var out bittensorAIParse
	for _, r := range body.Data {
		t, err := time.Parse(time.RFC3339, r.OpenAt)
		if err != nil || r.Partial || r.Final == nil || !*r.Final || (r.Closed != nil && !*r.Closed) ||
			t.Unix()+step > now.Unix() ||
			!r.OpenUSD.ok || !r.HighUSD.ok || !r.LowUSD.ok || !r.CloseUSD.ok || r.CloseUSD.v <= 0 {
			out.Skipped++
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

/* fetchBittensorAI makes one request for one interval size */
func fetchBittensorAI(client *http.Client, key, interval string, now time.Time) ([]byte, error) {
	url := bittensorAIBaseURL + "?interval=" + interval + "&countback=" + strconv.Itoa(bittensorAICountback)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		/* the error names the URL only; the key is in a header and never printed */
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		e := classifySourceResponse(sourceBittensorAI, resp, now)
		e.Detail = interval + ": " + e.Detail
		return nil, e
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}

/* backfillDone tells whether this interval size was already fetched once */
func backfillDone(db *sql.DB, source, tf string) bool {
	var n int
	err := db.QueryRow(`SELECT count(*) FROM price_source_backfill WHERE source = ? AND timeframe = ?`, source, tf).Scan(&n)
	return err == nil && n > 0
}

/*
runBittensorAIBackfill fetches each interval size that has no finished

	backfill yet (or all of them on a refresh), one request each, within the
	daily budget of this install. A fresh install makes four requests once.
*/
func runBittensorAIBackfill(db *sql.DB, client *http.Client, key string, refresh bool, now func() time.Time, sleep func(time.Duration)) (sourceRun, error) {
	if db == nil || key == "" {
		return sourceRun{Stored: map[string]int{}}, nil
	}
	return runSourceBackfill(db, sourceAdapter{
		name:       sourceBittensorAI,
		timeframes: bittensorAIIntervals,
		spacing:    bittensorAISpacing,
		fetch:      func(tf string) ([]byte, error) { return fetchBittensorAI(client, key, tf, now()) },
		parse: func(raw []byte, tf string, at time.Time) (bittensorAIParse, error) {
			return parseBittensorAICandles(raw, candleSteps[tf], at)
		},
	}, refresh, now, sleep)
}
