package main

// Optional SN25 price history from Taostats.
//
// Taostats is the second source: it fills an interval that bittensor.ai does
// not hold as a real closed interval. It runs only when TAOSTATS_API_KEY is set
// in this install's environment. The key is sent whole in the Authorization
// header, with no "Bearer" prefix. Taostats serves 1m, 1h and 1d periods, so
// it can only fill the hourly and daily archive. Its volume is a 24-hour
// figure, not a per-interval one, so it is not stored as interval volume.

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

const sourceTaostats = "taostats"

/* the OHLC endpoint; a variable so tests can use a fixture server */
var taostatsBaseURL = "https://api.taostats.io/v1/price/ohlc"

/* archive timeframes Taostats can serve, and its name for each */
var taostatsPeriods = []string{"1h", "1d"}

/* the largest page Taostats allows */
const taostatsLimit = 200

var taostatsSpacing = 7 * time.Second

type taostatsCandle struct {
	Timestamp string  `json:"timestamp"`
	Period    string  `json:"period"`
	Open      flexNum `json:"open"`
	High      flexNum `json:"high"`
	Low       flexNum `json:"low"`
	Close     flexNum `json:"close"`
}

/*
parseTaostatsCandles keeps closed rows with a full price. Rows come newest

	first. The newest one is usually still open, and INSERT OR IGNORE would
	never correct it, so a row whose period has not ended is dropped.
*/
func parseTaostatsCandles(raw []byte, tf string, now time.Time) (bittensorAIParse, error) {
	var body struct {
		Data []taostatsCandle `json:"data"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(raw), &body); err != nil {
		return bittensorAIParse{}, fmt.Errorf("taostats candles: %w", err)
	}
	step := candleSteps[tf]
	var out bittensorAIParse
	for _, r := range body.Data {
		t, err := time.Parse(time.RFC3339, r.Timestamp)
		if err != nil || step == 0 || (r.Period != "" && r.Period != tf) || t.Unix()+step > now.Unix() ||
			!r.Open.ok || !r.High.ok || !r.Low.ok || !r.Close.ok || r.Close.v <= 0 {
			out.Skipped++
			continue
		}
		out.Candles = append(out.Candles, priceCandle{T: t.Unix(), Source: sourceTaostats,
			Open: r.Open.v, High: r.High.v, Low: r.Low.v, Close: r.Close.v})
	}
	return out, nil
}

/* fetchTaostats makes one request for one period */
func fetchTaostats(client *http.Client, key, period string, limit int, now time.Time) ([]byte, error) {
	url := taostatsBaseURL + "?asset=SN25&period=" + period + "&limit=" + strconv.Itoa(limit)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", key)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		e := classifySourceResponse(sourceTaostats, resp, now)
		e.Detail = period + ": " + e.Detail
		return nil, e
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}

/*
runTaostatsBackfill first probes with five hourly rows. A 403 or a Cloudflare

	1010 there marks Taostats unavailable for this install and ends the run, and
	only TAOSTATS_REFRESH=1 tries again. When the probe passes, one request per
	period follows. No probe is sent when both periods are already stored.
*/
func runTaostatsBackfill(db *sql.DB, client *http.Client, key string, refresh bool, now func() time.Time, sleep func(time.Duration)) (sourceRun, error) {
	if db == nil || key == "" {
		return sourceRun{Stored: map[string]int{}}, nil
	}
	return runSourceBackfill(db, sourceAdapter{
		name:       sourceTaostats,
		timeframes: taostatsPeriods,
		spacing:    taostatsSpacing,
		probe: func() error {
			_, err := fetchTaostats(client, key, "1h", 5, now())
			return err
		},
		fetch: func(tf string) ([]byte, error) { return fetchTaostats(client, key, tf, taostatsLimit, now()) },
		parse: parseTaostatsCandles,
	}, refresh, now, sleep)
}
