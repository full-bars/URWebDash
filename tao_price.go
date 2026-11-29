package main

// First-class TAO/USD price tracking beside SN25 alpha.
//
// TAO/USD uses:
//   - Real CoinGecko TAO/USD quotes (already fetched for currency conversion)
//     and fallback GeckoTerminal quote_token_price_usd kept in an in-memory
//     live tail (never written to the closed interval archive).
//   - Verified CoinGecko public keyless OHLC history (/coins/bittensor/ohlc):
//     30-minute intervals for days=1 and 4-hour intervals for days=30, stored
//     in its own tao_price_candles table. TAO candles are NEVER derived from
//     SN25 alpha data, and missing volume stays null.
//
// When no stored TAO history exists for a timeframe, the API reports an empty
// candle list with statusLabel "current quote only; no stored TAO history".

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

/* var so tests can redirect to a local fixture server */
var taoOHLCBaseURL = "https://api.coingecko.com/api/v3/coins/bittensor/ohlc"

const taoNoHistoryLabel = "current quote only; no stored TAO history"

var taoCandleSteps = map[string]int64{
	"30m": 1800,
	"4h":  14400,
}

type taoCandle struct {
	T         int64    `json:"t"`
	Timeframe string   `json:"timeframe"`
	Source    string   `json:"source"`
	Open      float64  `json:"open"`
	High      float64  `json:"high"`
	Low       float64  `json:"low"`
	Close     float64  `json:"close"`
	Volume    *float64 `json:"volume"` /* CoinGecko OHLC reports no volume; always null */
	FetchedAt int64    `json:"fetchedAt"`
}

func ensureTaoPriceSchema(db *sql.DB) error {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS tao_price_candles (
		timeframe TEXT NOT NULL,
		ts INTEGER NOT NULL,
		source TEXT NOT NULL DEFAULT 'coingecko',
		open REAL NOT NULL,
		high REAL NOT NULL,
		low REAL NOT NULL,
		close REAL NOT NULL,
		fetched_at INTEGER NOT NULL,
		PRIMARY KEY (timeframe, ts, source)
	)`)
	if err != nil {
		return fmt.Errorf("tao price schema: %w", err)
	}
	return nil
}

/*
parseCoinGeckoTaoOHLC parses [[ts_ms, open, high, low, close], ...] into

	closed TAO/USD intervals aligned to step.
*/
func parseCoinGeckoTaoOHLC(raw []byte, tf string, step int64, now time.Time) ([]taoCandle, error) {
	var rows [][]float64
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("coingecko tao ohlc: %w", err)
	}
	out := make([]taoCandle, 0, len(rows))
	for _, r := range rows {
		if len(r) < 5 {
			continue
		}
		ts := int64(r[0]) / 1000
		o, h, l, c := r[1], r[2], r[3], r[4]
		if ts <= 0 || !finite(o) || !finite(h) || !finite(l) || !finite(c) || o <= 0 || h <= 0 || l <= 0 || c <= 0 {
			continue
		}
		if ts+step > now.Unix() {
			continue /* open interval: never store partial candles */
		}
		out = append(out, taoCandle{
			T:         ts,
			Timeframe: tf,
			Source:    sourceCoinGecko,
			Open:      o,
			High:      h,
			Low:       l,
			Close:     c,
			FetchedAt: now.Unix(),
		})
	}
	return out, nil
}

func storeTaoCandles(db *sql.DB, tf string, step int64, candles []taoCandle, now time.Time) (int, error) {
	if db == nil || tf == "" || step <= 0 || len(candles) == 0 {
		return 0, nil
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT OR IGNORE INTO tao_price_candles
		(timeframe, ts, source, open, high, low, close, fetched_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	added := 0
	for _, c := range candles {
		if c.T <= 0 || c.T+step > now.Unix() || !(c.Close > 0) {
			continue
		}
		src := c.Source
		if src == "" {
			src = sourceCoinGecko
		}
		res, err := stmt.Exec(tf, c.T, src, c.Open, c.High, c.Low, c.Close, now.Unix())
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			added++
		}
	}
	return added, tx.Commit()
}

func readTaoCandles(db *sql.DB, tf string) ([]taoCandle, error) {
	out := []taoCandle{}
	if db == nil {
		return out, nil
	}
	rows, err := db.Query(`SELECT ts, source, open, high, low, close, fetched_at
		FROM tao_price_candles WHERE timeframe = ? ORDER BY ts ASC, source ASC`, tf)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		c := taoCandle{Timeframe: tf}
		if err := rows.Scan(&c.T, &c.Source, &c.Open, &c.High, &c.Low, &c.Close, &c.FetchedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

type taoHistStatus struct {
	mu      sync.Mutex
	attempt time.Time
	fail    string
	fetched map[string]time.Time
}

var taoHistState = taoHistStatus{fetched: map[string]time.Time{}}

func fetchTaoOHLC(db *sql.DB, days int, tf string, now time.Time) (int, error) {
	step, ok := taoCandleSteps[tf]
	if !ok {
		return 0, fmt.Errorf("unknown tao timeframe %q", tf)
	}
	rawURL := taoOHLCBaseURL + "?vs_currency=usd&days=" + strconv.Itoa(days)
	host := restHost(rawURL)
	if until, blocked := restCooldowns.blocked(host, now); blocked {
		err := &restRateLimitedError{Host: host, Until: until}
		taoHistState.mu.Lock()
		taoHistState.attempt = now
		taoHistState.fail = err.Error()
		taoHistState.mu.Unlock()
		return 0, err
	}
	start := time.Now()
	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	dur := time.Since(start)
	if err != nil {
		sourceTelemetry.record("rest:coingecko", sanitizeHost(rawURL), "api", dur, err, now)
		taoHistState.mu.Lock()
		taoHistState.attempt = now
		taoHistState.fail = "tao history transport failed"
		taoHistState.mu.Unlock()
		return 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		sourceTelemetry.record("rest:coingecko", sanitizeHost(rawURL), "api", dur, err, now)
		return 0, err
	}
	if resp.StatusCode != http.StatusOK || bodyHasErrorKey(raw) {
		if limited, cool := restRateLimit(resp.StatusCode, resp.Header, raw, now); limited {
			until := now.Add(cool)
			restCooldowns.set(host, until)
			rerr := &restRateLimitedError{Host: host, Until: until, Fresh: true}
			sourceTelemetry.record("rest:coingecko", sanitizeHost(rawURL), "api", dur, rerr, now)
			taoHistState.mu.Lock()
			taoHistState.attempt = now
			taoHistState.fail = rerr.Error()
			taoHistState.mu.Unlock()
			return 0, rerr
		}
	}
	if resp.StatusCode != http.StatusOK {
		herr := fmt.Errorf("coingecko tao ohlc: HTTP %d", resp.StatusCode)
		sourceTelemetry.record("rest:coingecko", sanitizeHost(rawURL), "api", dur, herr, now)
		taoHistState.mu.Lock()
		taoHistState.attempt = now
		taoHistState.fail = herr.Error()
		taoHistState.mu.Unlock()
		return 0, herr
	}
	candles, err := parseCoinGeckoTaoOHLC(raw, tf, step, now)
	if err != nil {
		sourceTelemetry.record("rest:coingecko", sanitizeHost(rawURL), "api", dur, err, now)
		taoHistState.mu.Lock()
		taoHistState.attempt = now
		taoHistState.fail = err.Error()
		taoHistState.mu.Unlock()
		return 0, err
	}
	sourceTelemetry.record("rest:coingecko", sanitizeHost(rawURL), "api", dur, nil, now)
	added, err := storeTaoCandles(db, tf, step, candles, now)
	taoHistState.mu.Lock()
	taoHistState.attempt = now
	if err != nil {
		taoHistState.fail = err.Error()
	} else {
		taoHistState.fail = ""
		if taoHistState.fetched == nil {
			taoHistState.fetched = map[string]time.Time{}
		}
		taoHistState.fetched[tf] = now
	}
	taoHistState.mu.Unlock()
	return added, err
}

/*
startTaoPriceWarmer fills TAO/USD 30m (1d) and 4h (30d) history in the

	background, respecting CoinGecko rate limits and never probing on page load.
*/
func startTaoPriceWarmer(db *sql.DB) {
	go func() {
		specs := []struct {
			days int
			tf   string
			ttl  time.Duration
		}{
			{1, "30m", 15 * time.Minute},
			{30, "4h", 30 * time.Minute},
		}
		for {
			for _, sp := range specs {
				taoHistState.mu.Lock()
				last := taoHistState.fetched[sp.tf]
				taoHistState.mu.Unlock()
				if !last.IsZero() && time.Since(last) < sp.ttl {
					continue
				}
				if _, err := fetchTaoOHLC(db, sp.days, sp.tf, time.Now()); err != nil {
					fmt.Printf("[tao-price] %s fetch failed: %v\n", sp.tf, err)
				}
				time.Sleep(15 * time.Second)
			}
			time.Sleep(5 * time.Minute)
		}
	}()
}

/* ---------- TAO in-memory live tail --------------------------------------- */

type taoTailPoint struct {
	T      int64   `json:"t"`
	Close  float64 `json:"close"`
	Source string  `json:"source"`
}

type taoTailStore struct {
	mu          sync.Mutex
	points      []taoTailPoint
	lastChecked int64
}

var taoLiveTail = &taoTailStore{}

func taoSourceFromDoc(doc priceDoc) string {
	if s := strings.TrimSpace(doc.TAOUSDSource); s != "" {
		return s
	}
	if s := strings.TrimSpace(doc.Source); s != "" {
		return s
	}
	return sourceCoinGecko
}

func (s *taoTailStore) add(doc priceDoc, at time.Time) bool {
	if !(doc.TAOUSD > 0) || !finite(doc.TAOUSD) {
		return false
	}
	p := taoTailPoint{T: at.Unix(), Close: doc.TAOUSD, Source: taoSourceFromDoc(doc)}
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.T > s.lastChecked {
		s.lastChecked = p.T
	}
	if n := len(s.points); n > 0 {
		last := s.points[n-1]
		if last.T >= p.T || last.Close == p.Close {
			return false
		}
	}
	s.points = append(s.points, p)
	if len(s.points) > liveTailMax {
		s.points = append([]taoTailPoint(nil), s.points[len(s.points)-liveTailMax:]...)
	}
	return true
}

func (s *taoTailStore) since(t int64) []taoTailPoint {
	pts, _, _ := s.sinceSnapshot(t)
	return pts
}

func (s *taoTailStore) sinceSnapshot(t int64) (pts []taoTailPoint, lastChecked, lastChanged int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pts = []taoTailPoint{}
	for _, p := range s.points {
		if p.T >= t {
			pts = append(pts, p)
		}
	}
	lastChecked = s.lastChecked
	if n := len(s.points); n > 0 {
		lastChanged = s.points[n-1].T
	}
	return pts, lastChecked, lastChanged
}

func (s *taoTailStore) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.points = nil
	s.lastChecked = 0
}

/* ---------- read-only HTTP handlers (zero live fetches) ------------------- */

type taoArchivePayload struct {
	Asset            string         `json:"asset"`
	Timeframe        string         `json:"timeframe"`
	StepSeconds      int64          `json:"stepSeconds"`
	Count            int            `json:"count"`
	HasStoredHistory bool           `json:"hasStoredHistory"`
	StatusLabel      string         `json:"statusLabel,omitempty"`
	Sources          map[string]int `json:"sources"`
	Candles          []taoCandle    `json:"candles"`
	LastAttempt      int64          `json:"lastAttempt,omitempty"`
	LastError        string         `json:"lastError,omitempty"`
}

func handleTaoArchive(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		tf := strings.TrimSpace(r.URL.Query().Get("timeframe"))
		if tf == "" {
			tf = "30m"
		}
		step, ok := taoCandleSteps[tf]
		if !ok {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "timeframe must be 30m or 4h"})
			return
		}
		rows, err := readTaoCandles(db, tf)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "tao archive read failed"})
			return
		}
		sources := map[string]int{}
		for _, c := range rows {
			sources[c.Source]++
		}
		p := taoArchivePayload{
			Asset:            "TAO/USD",
			Timeframe:        tf,
			StepSeconds:      step,
			Count:            len(rows),
			HasStoredHistory: len(rows) > 0,
			Sources:          sources,
			Candles:          rows,
		}
		if len(rows) == 0 {
			p.StatusLabel = taoNoHistoryLabel
		}
		taoHistState.mu.Lock()
		if !taoHistState.attempt.IsZero() {
			p.LastAttempt = taoHistState.attempt.Unix()
		}
		p.LastError = taoHistState.fail
		taoHistState.mu.Unlock()
		_ = json.NewEncoder(w).Encode(p)
	}
}

func handleTaoLive(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodGet && r.URL.Query().Get("watch") == "1" {
		liveWatch.heartbeat(time.Now())
	}
	now := time.Now()
	since := now.Add(-6 * time.Hour).Unix()
	pts, lastChecked, lastChanged := taoLiveTail.sinceSnapshot(since)
	var current *taoTailPoint
	if doc, _, ok := peekPrice(); ok && doc.TAOUSD > 0 && finite(doc.TAOUSD) {
		at := doc.QuotedAt
		if at.IsZero() {
			at = now
		}
		cp := taoTailPoint{T: at.Unix(), Close: doc.TAOUSD, Source: taoSourceFromDoc(doc)}
		current = &cp
	}
	cgRec, hasCG := sourceTelemetry.get("rest:coingecko")
	var cgLatency *int64
	var cgChecked int64
	if hasCG {
		if cgRec.HasLatency {
			cgLatency = int64Ptr(cgRec.LatencyMs)
		}
		if !cgRec.CheckedAt.IsZero() {
			cgChecked = cgRec.CheckedAt.Unix()
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"asset":            "TAO/USD",
		"points":           pts,
		"current":          current,
		"intervalSeconds":  int(liveWatch.interval(now) / time.Second),
		"coingeckoLatency": cgLatency,
		"coingeckoChecked": cgChecked,
		"lastCheckedAt":    lastChecked,
		"lastChangedAt":    lastChanged,
	})
}
