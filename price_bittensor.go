package main

// One-time SN25 price history backfill from bittensor.ai.
//
// GeckoTerminal leaves an interval out when the pool had no trade, so its
// history has many holes. bittensor.ai serves candles built from the pool
// state, one row per interval. Its free tier allows 10 requests a minute and
// 500 a day, so this file makes one request per interval size (5m, 1h, 4h, 1d)
// once per install, and again only when the owner asks for a refresh. It never
// runs on a page load and never polls.

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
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
	var body struct {
		Data []bittensorAICandle `json:"data"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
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

/* errBittensorAIRateLimited stops the rest of a backfill run */
var errBittensorAIRateLimited = errors.New("bittensor.ai: rate limited (HTTP 429)")

/* fetchBittensorAI makes one request for one interval size */
func fetchBittensorAI(client *http.Client, key, interval string) ([]byte, error) {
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
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, errBittensorAIRateLimited
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("bittensor.ai %s: HTTP %d", interval, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}

/* backfillDone tells whether this interval size was already fetched once */
func backfillDone(db *sql.DB, source, tf string) bool {
	var n int
	err := db.QueryRow(`SELECT count(*) FROM price_source_backfill WHERE source = ? AND timeframe = ?`, source, tf).Scan(&n)
	return err == nil && n > 0
}

/* bittensorAIRun is the outcome of one backfill run, for logs and tests */
type bittensorAIRun struct {
	Requests int
	Stored   map[string]int
}

/*
runBittensorAIBackfill fetches each interval size that has no finished

	backfill yet (or all of them when refresh is set), one request each. It
	stops at the first 429. An interval size whose request failed is not marked
	done, so the next start tries it again, once.
*/
func runBittensorAIBackfill(db *sql.DB, client *http.Client, key string, refresh bool, now func() time.Time, sleep func(time.Duration)) (bittensorAIRun, error) {
	run := bittensorAIRun{Stored: map[string]int{}}
	if db == nil || key == "" {
		return run, nil
	}
	var errs []error
	for _, tf := range bittensorAIIntervals {
		if !refresh && backfillDone(db, sourceBittensorAI, tf) {
			continue
		}
		if run.Requests > 0 {
			sleep(bittensorAISpacing)
		}
		run.Requests++
		raw, err := fetchBittensorAI(client, key, tf)
		if errors.Is(err, errBittensorAIRateLimited) {
			return run, errors.Join(append(errs, err)...)
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		step := candleSteps[tf]
		p, err := parseBittensorAICandles(raw, step, now())
		if err != nil {
			errs = append(errs, err)
			continue
		}
		added, err := storeSourceCandles(db, sourceBittensorAI, tf, step, p.Candles, now())
		if err != nil {
			errs = append(errs, fmt.Errorf("bittensor.ai %s store: %w", tf, err))
			continue
		}
		run.Stored[tf] = added
		log.Printf("[price] bittensor.ai %s: %d rows read, %d new stored, %d carried, %d skipped (partial, not final or no price)",
			tf, len(p.Candles), added, p.Carried, p.Skipped)
		if _, err := db.Exec(`INSERT INTO price_source_backfill (source, timeframe, fetched_at, stored)
			VALUES (?, ?, ?, ?) ON CONFLICT(source, timeframe) DO UPDATE SET fetched_at = excluded.fetched_at, stored = excluded.stored`,
			sourceBittensorAI, tf, now().Unix(), added); err != nil {
			errs = append(errs, err)
		}
	}
	return run, errors.Join(errs...)
}

/*
startBittensorAIBackfill runs the backfill once in the background when

	BITTENSOR_AI_API_KEY is set. BITTENSOR_AI_REFRESH=1 asks again for every
	interval size on this start, which adds only intervals not stored yet.
*/
func startBittensorAIBackfill(db *sql.DB) {
	key := strings.TrimSpace(os.Getenv("BITTENSOR_AI_API_KEY"))
	if key == "" {
		log.Printf("[price] bittensor.ai backfill off: BITTENSOR_AI_API_KEY is not set")
		return
	}
	refresh := os.Getenv("BITTENSOR_AI_REFRESH") == "1"
	go func() {
		client := &http.Client{Timeout: 20 * time.Second}
		run, err := runBittensorAIBackfill(db, client, key, refresh, time.Now, time.Sleep)
		if err != nil {
			log.Printf("[price] bittensor.ai backfill: %d requests, error: %v", run.Requests, err)
		}
	}()
}
