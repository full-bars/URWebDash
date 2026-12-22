package main

// Trade mix: buys and sells on the SN25 pool.
//
// The public pool endpoint reports, for each rolling window (5 minutes to 24
// hours), how many buy and sell transactions there were, how many distinct
// buyers, sellers and traders, and the USD volume. It gives only the current
// windows, so nothing older than the first fetch can be stored. A snapshot is
// taken about once a minute and kept per UTC minute: a second fetch in the same
// minute is dropped, and a window the feed leaves out is not stored at all.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

/* vars so tests can point them at a fixture server and a short cadence */
var (
	tradeFlowURL       = "https://api.geckoterminal.com/api/v2/networks/bittensor/pools/0-25?include=base_token,quote_token"
	tradeFlowTradesURL = "https://api.geckoterminal.com/api/v2/networks/bittensor/pools/0-25/trades"
	tradeFlowEvery     = time.Minute
)

const (
	tradeFlowSourceLabel   = "geckoterminal pool 0-25"
	tradeFlowTradesSource  = "geckoterminal pool 0-25/trades"
	tradeFlowPoolLabel     = "SN25 / TAO (0-25)"
	taostatsExtrinsicBase  = "https://taostats.io/extrinsic/"
	livePoolTradesMaxItems = 25
)

/* verified Bittensor extrinsic ID pattern: {block_number}-{ext_idx:04} */
var taostatsExtrinsicRe = regexp.MustCompile(`^\d+-\d{4}$`)

/* the rolling windows the feed reports, shortest first */
var tradeFlowWindows = []string{"m5", "m15", "m30", "h1", "h6", "h24"}

const (
	tradeFlowDefaultHours = 24
	tradeFlowMaxHours     = 168
)

/* a nil count or volume is one the feed did not report; it is never a zero */
type tradeFlowWindow struct {
	Window        string   `json:"window"`
	Buys          *int64   `json:"buys"`
	Sells         *int64   `json:"sells"`
	Buyers        *int64   `json:"buyers"`
	Sellers       *int64   `json:"sellers"`
	UniqueTraders *int64   `json:"uniqueTraders"`
	VolumeUSD     *float64 `json:"volumeUsd"`
}

type tradeFlowSnapshot struct {
	T         int64             `json:"t"`
	FetchedAt int64             `json:"fetchedAt"`
	Windows   []tradeFlowWindow `json:"windows"`
}

/* one window of one stored snapshot, for the history chart */
type tradeFlowPoint struct {
	T int64 `json:"t"`
	tradeFlowWindow
}

func ensureTradeFlowSchema(db *sql.DB) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS trade_flow (
			ts INTEGER NOT NULL,
			win TEXT NOT NULL,
			buys INTEGER,
			sells INTEGER,
			buyers INTEGER,
			sellers INTEGER,
			unique_traders INTEGER,
			volume_usd REAL,
			fetched_at INTEGER NOT NULL,
			PRIMARY KEY (ts, win)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_trade_flow_win ON trade_flow(win, ts)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("trade flow schema: %w", err)
		}
	}
	return nil
}

/* counts must be whole and not negative; anything else is unknown */
func tradeFlowCount(raw json.RawMessage) *int64 {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return nil
	}
	n, err := strconv.ParseInt(strings.Trim(s, `"`), 10, 64)
	if err != nil || n < 0 {
		return nil
	}
	return &n
}

/*
parseTradeFlow reads one pool document. The snapshot time is the UTC minute

	of the fetch. A document with no known window is an error, so a broken
	response never becomes an empty snapshot.
*/
func parseTradeFlow(raw []byte, now time.Time) (tradeFlowSnapshot, error) {
	var doc struct {
		Data struct {
			Attributes struct {
				Transactions map[string]map[string]json.RawMessage `json:"transactions"`
				Volume       map[string]json.RawMessage            `json:"volume_usd"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return tradeFlowSnapshot{}, fmt.Errorf("trade flow: %w", err)
	}
	a := doc.Data.Attributes
	snap := tradeFlowSnapshot{T: now.UTC().Truncate(time.Minute).Unix(), FetchedAt: now.Unix(), Windows: []tradeFlowWindow{}}
	for _, name := range tradeFlowWindows {
		tx, hasTx := a.Transactions[name]
		vol, hasVol := a.Volume[name]
		if !hasTx && !hasVol {
			continue
		}
		w := tradeFlowWindow{Window: name}
		if hasTx {
			w.Buys = tradeFlowCount(tx["buys"])
			w.Sells = tradeFlowCount(tx["sells"])
			w.Buyers = tradeFlowCount(tx["buyers"])
			w.Sellers = tradeFlowCount(tx["sellers"])
			w.UniqueTraders = tradeFlowCount(tx["unique_traders"])
		}
		if hasVol {
			var s string
			if json.Unmarshal(vol, &s) != nil {
				s = string(vol)
			}
			if f, ok := parseFloat(s); ok && finite(f) && f >= 0 {
				w.VolumeUSD = &f
			}
		}
		if w.Buys == nil && w.Sells == nil && w.Buyers == nil && w.Sellers == nil && w.UniqueTraders == nil && w.VolumeUSD == nil {
			continue
		}
		snap.Windows = append(snap.Windows, w)
	}
	if len(snap.Windows) == 0 {
		return snap, fmt.Errorf("trade flow: no window in the response")
	}
	return snap, nil
}

/* storeTradeFlow keeps the first snapshot of each minute and reports whether it stored one */
func storeTradeFlow(db *sql.DB, snap tradeFlowSnapshot) (bool, error) {
	if db == nil || len(snap.Windows) == 0 {
		return false, nil
	}
	tx, err := db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var seen int
	if err := tx.QueryRow(`SELECT count(*) FROM trade_flow WHERE ts = ?`, snap.T).Scan(&seen); err != nil {
		return false, err
	}
	if seen > 0 {
		return false, nil
	}
	stmt, err := tx.Prepare(`INSERT INTO trade_flow
		(ts, win, buys, sells, buyers, sellers, unique_traders, volume_usd, fetched_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return false, err
	}
	defer stmt.Close()
	for _, w := range snap.Windows {
		if _, err := stmt.Exec(snap.T, w.Window, w.Buys, w.Sells, w.Buyers, w.Sellers, w.UniqueTraders, w.VolumeUSD, snap.FetchedAt); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

/*
tradeFlowStoreRetryDelays spaces the retries of a busy trade-flow write. A cold
start has several writers opening the same SQLite file at once, and SQLite
refuses a write that upgrades a read transaction after another writer has
committed, so the first snapshot of a boot can fail while nothing is wrong.
The waits are short and the list is finite: a permanent failure is returned,
never swallowed.
*/
var tradeFlowStoreRetryDelays = []time.Duration{100 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond}

/* storeTradeFlowRetry stores one snapshot, waiting out a busy database */
func storeTradeFlowRetry(db *sql.DB, snap tradeFlowSnapshot) (bool, error) {
	return retryBusyWrite(tradeFlowStoreRetryDelays, func() (bool, error) {
		return storeTradeFlow(db, snap)
	})
}

/* retryBusyWrite runs store once, then again after each delay while SQLite reports busy */
func retryBusyWrite(delays []time.Duration, store func() (bool, error)) (bool, error) {
	stored, err := store()
	for _, d := range delays {
		if err == nil || !isBusyDB(err) {
			return stored, err
		}
		time.Sleep(d)
		stored, err = store()
	}
	return stored, err
}

/* isBusyDB tells whether SQLite refused a write because another connection held the file */
func isBusyDB(err error) bool {
	if err == nil {
		return false
	}
	var coder interface{ Code() int }
	if errors.As(err, &coder) {
		switch coder.Code() {
		case 5, 6: /* SQLITE_BUSY, SQLITE_LOCKED */
			return true
		}
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "database is locked") || strings.Contains(s, "database table is locked") || strings.Contains(s, "sqlite_busy")
}

type tradeFlowScanner interface{ Scan(...any) error }

func scanTradeFlowRow(r tradeFlowScanner, ts *int64, w *tradeFlowWindow, fetched *int64) error {
	var buys, sells, buyers, sellers, traders sql.NullInt64
	var vol sql.NullFloat64
	if err := r.Scan(ts, &w.Window, &buys, &sells, &buyers, &sellers, &traders, &vol, fetched); err != nil {
		return err
	}
	ptr := func(n sql.NullInt64) *int64 {
		if !n.Valid {
			return nil
		}
		v := n.Int64
		return &v
	}
	w.Buys, w.Sells, w.Buyers, w.Sellers, w.UniqueTraders = ptr(buys), ptr(sells), ptr(buyers), ptr(sellers), ptr(traders)
	if vol.Valid {
		v := vol.Float64
		w.VolumeUSD = &v
	}
	return nil
}

/* latestTradeFlow returns the newest stored snapshot, or nil when none is stored */
func latestTradeFlow(db *sql.DB) (*tradeFlowSnapshot, error) {
	if db == nil {
		return nil, nil
	}
	rows, err := db.Query(`SELECT ts, win, buys, sells, buyers, sellers, unique_traders, volume_usd, fetched_at
		FROM trade_flow WHERE ts = (SELECT max(ts) FROM trade_flow)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byName := map[string]tradeFlowWindow{}
	var snap *tradeFlowSnapshot
	for rows.Next() {
		var ts, fetched int64
		var w tradeFlowWindow
		if err := scanTradeFlowRow(rows, &ts, &w, &fetched); err != nil {
			return nil, err
		}
		if snap == nil {
			snap = &tradeFlowSnapshot{T: ts, FetchedAt: fetched}
		}
		byName[w.Window] = w
	}
	if err := rows.Err(); err != nil || snap == nil {
		return nil, err
	}
	snap.Windows = []tradeFlowWindow{}
	for _, name := range tradeFlowWindows {
		if w, ok := byName[name]; ok {
			snap.Windows = append(snap.Windows, w)
		}
	}
	return snap, nil
}

/* readTradeFlow returns one window of every snapshot at or after since, oldest first */
func readTradeFlow(db *sql.DB, window string, since int64) ([]tradeFlowPoint, error) {
	out := []tradeFlowPoint{}
	if db == nil {
		return out, nil
	}
	rows, err := db.Query(`SELECT ts, win, buys, sells, buyers, sellers, unique_traders, volume_usd, fetched_at
		FROM trade_flow WHERE win = ? AND ts >= ? ORDER BY ts ASC`, window, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p tradeFlowPoint
		var fetched int64
		if err := scanTradeFlowRow(rows, &p.T, &p.tradeFlowWindow, &fetched); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

/* the last fetch attempt, so the page can say when the feed is failing */
type tradeFlowStatus struct {
	mu      sync.Mutex
	attempt time.Time
	fail    string
}

var tradeFlowState tradeFlowStatus

/*
livePoolTrade is one individual swap transaction reported by GeckoTerminal

	pool 0-25/trades. Kept strictly in memory and never written to price_candles.
*/
type livePoolTrade struct {
	ID          string   `json:"id"`
	T           int64    `json:"t"`
	TimeISO     string   `json:"timeIso"`
	Block       int64    `json:"block,omitempty"`
	Direction   string   `json:"direction"` /* "buy" or "sell" */
	AlphaAmount *float64 `json:"alphaAmount"`
	TaoAmount   *float64 `json:"taoAmount"`
	VolumeUSD   *float64 `json:"volumeUsd"`
	PriceUSD    *float64 `json:"priceUsd"`
	Trader      string   `json:"trader,omitempty"`
	Pool        string   `json:"pool"`
	TxID        string   `json:"txId,omitempty"`
	ExplorerURL string   `json:"explorerUrl,omitempty"`
	Source      string   `json:"source"`
}

/*
taostatsExtrinsicURL builds the verified Taostats extrinsic detail link only

	when txID matches {block_number}-{ext_idx:04} (and agrees with block if set).
	Never guesses a hash-based explorer URL.
*/
func taostatsExtrinsicURL(txID string, block int64) string {
	txID = strings.TrimSpace(txID)
	if !taostatsExtrinsicRe.MatchString(txID) {
		return ""
	}
	if block > 0 {
		prefix, _, ok := strings.Cut(txID, "-")
		if !ok || prefix != strconv.FormatInt(block, 10) {
			return ""
		}
	}
	return taostatsExtrinsicBase + txID
}

func parsePoolTrades(raw []byte) ([]livePoolTrade, error) {
	var doc struct {
		/* a pointer, so an error envelope without a data array is not read as
		   an empty trade list that would replace the cached trades */
		Data *[]struct {
			ID         string `json:"id"`
			Attributes struct {
				BlockNumber      int64  `json:"block_number"`
				BlockTimestamp   string `json:"block_timestamp"`
				TxHash           string `json:"tx_hash"`
				TxFromAddress    string `json:"tx_from_address"`
				Kind             string `json:"kind"`
				FromTokenAddress string `json:"from_token_address"`
				ToTokenAddress   string `json:"to_token_address"`
				FromTokenAmount  string `json:"from_token_amount"`
				ToTokenAmount    string `json:"to_token_amount"`
				PriceFromUSD     string `json:"price_from_in_usd"`
				PriceToUSD       string `json:"price_to_in_usd"`
				VolumeUSD        string `json:"volume_in_usd"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("pool trades: %w", err)
	}
	if doc.Data == nil {
		return nil, fmt.Errorf("pool trades: no data array")
	}
	out := make([]livePoolTrade, 0, len(*doc.Data))
	for _, item := range *doc.Data {
		a := item.Attributes
		kind := strings.ToLower(strings.TrimSpace(a.Kind))
		if kind != "buy" && kind != "sell" {
			continue
		}
		ts, err := time.Parse(time.RFC3339, strings.TrimSpace(a.BlockTimestamp))
		if err != nil {
			continue
		}
		var alphaAmt, taoAmt, priceUSD *float64
		fromAmt, fromOK := parseFloat(a.FromTokenAmount)
		toAmt, toOK := parseFloat(a.ToTokenAmount)
		fromPx, fromPxOK := parseFloat(a.PriceFromUSD)
		toPx, toPxOK := parseFloat(a.PriceToUSD)
		switch {
		case a.FromTokenAddress == "0" && a.ToTokenAddress == "25":
			taoAmt = floatPtrIfFinite(fromAmt, fromOK && fromAmt >= 0)
			alphaAmt = floatPtrIfFinite(toAmt, toOK && toAmt >= 0)
			priceUSD = floatPtrIfFinite(toPx, toPxOK && toPx > 0)
		case a.FromTokenAddress == "25" && a.ToTokenAddress == "0":
			alphaAmt = floatPtrIfFinite(fromAmt, fromOK && fromAmt >= 0)
			taoAmt = floatPtrIfFinite(toAmt, toOK && toAmt >= 0)
			priceUSD = floatPtrIfFinite(fromPx, fromPxOK && fromPx > 0)
		default:
			if kind == "buy" {
				taoAmt = floatPtrIfFinite(fromAmt, fromOK && fromAmt >= 0)
				alphaAmt = floatPtrIfFinite(toAmt, toOK && toAmt >= 0)
				priceUSD = floatPtrIfFinite(toPx, toPxOK && toPx > 0)
			} else {
				alphaAmt = floatPtrIfFinite(fromAmt, fromOK && fromAmt >= 0)
				taoAmt = floatPtrIfFinite(toAmt, toOK && toAmt >= 0)
				priceUSD = floatPtrIfFinite(fromPx, fromPxOK && fromPx > 0)
			}
		}
		vol, volOK := parseFloat(a.VolumeUSD)
		txID := strings.TrimSpace(a.TxHash)
		out = append(out, livePoolTrade{
			ID:          strings.TrimSpace(item.ID),
			T:           ts.UTC().Unix(),
			TimeISO:     ts.UTC().Format(time.RFC3339),
			Block:       a.BlockNumber,
			Direction:   kind,
			AlphaAmount: alphaAmt,
			TaoAmount:   taoAmt,
			VolumeUSD:   floatPtrIfFinite(vol, volOK && vol >= 0),
			PriceUSD:    priceUSD,
			Trader:      strings.TrimSpace(a.TxFromAddress),
			Pool:        tradeFlowPoolLabel,
			TxID:        txID,
			ExplorerURL: taostatsExtrinsicURL(txID, a.BlockNumber),
			Source:      tradeFlowTradesSource,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].T != out[j].T {
			return out[i].T > out[j].T
		}
		return out[i].Block > out[j].Block
	})
	if len(out) > livePoolTradesMaxItems {
		out = out[:livePoolTradesMaxItems]
	}
	return out, nil
}

type poolTradesState struct {
	mu      sync.Mutex
	trades  []livePoolTrade
	asOf    time.Time
	attempt time.Time
	fail    string
}

var livePoolTrades poolTradesState

func (s *poolTradesState) set(trades []livePoolTrade, at time.Time) {
	s.mu.Lock()
	cp := make([]livePoolTrade, len(trades))
	copy(cp, trades)
	s.trades = cp
	s.asOf = at
	s.attempt = at
	s.fail = ""
	s.mu.Unlock()
}

func (s *poolTradesState) noteError(at time.Time, err error) {
	s.mu.Lock()
	s.attempt = at
	if err != nil {
		s.fail = err.Error()
	} else {
		s.fail = ""
	}
	s.mu.Unlock()
}

func (s *poolTradesState) snapshot() ([]livePoolTrade, int64, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]livePoolTrade, len(s.trades))
	copy(out, s.trades)
	var asOf int64
	if !s.asOf.IsZero() {
		asOf = s.asOf.Unix()
	}
	return out, asOf, s.fail
}

func (s *poolTradesState) reset() {
	s.mu.Lock()
	s.trades = nil
	s.asOf = time.Time{}
	s.attempt = time.Time{}
	s.fail = ""
	s.mu.Unlock()
}

/* fetchPoolTrades reads the newest individual pool swaps into memory only. */
func fetchPoolTrades(now time.Time) error {
	host := restHost(tradeFlowTradesURL)
	if until, blocked := restCooldowns.blocked(host, now); blocked {
		err := &restRateLimitedError{Host: host, Until: until}
		livePoolTrades.noteError(now, err)
		return err
	}
	start := time.Now()
	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequest("GET", tradeFlowTradesURL, nil)
	if err != nil {
		livePoolTrades.noteError(now, err)
		return err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	dur := time.Since(start)
	/* the cooldown starts when the answer arrived, not when the request left */
	recv := time.Now()
	if err != nil {
		sourceTelemetry.record("rest:geckoterminal", sanitizeHost(tradeFlowTradesURL), "api", dur, err, now)
		livePoolTrades.noteError(now, err)
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		sourceTelemetry.record("rest:geckoterminal", sanitizeHost(tradeFlowTradesURL), "api", dur, err, now)
		livePoolTrades.noteError(now, err)
		return err
	}
	if resp.StatusCode != http.StatusOK || bodyHasErrorKey(raw) {
		if limited, cool := restRateLimit(resp.StatusCode, resp.Header, raw, recv); limited {
			until := recv.Add(cool)
			restCooldowns.set(host, until)
			rerr := &restRateLimitedError{Host: host, Until: until, Fresh: true}
			sourceTelemetry.record("rest:geckoterminal", sanitizeHost(tradeFlowTradesURL), "api", dur, rerr, now)
			livePoolTrades.noteError(now, rerr)
			return rerr
		}
	}
	if resp.StatusCode != http.StatusOK {
		herr := fmt.Errorf("pool trades: HTTP %d", resp.StatusCode)
		sourceTelemetry.record("rest:geckoterminal", sanitizeHost(tradeFlowTradesURL), "api", dur, herr, now)
		livePoolTrades.noteError(now, herr)
		return herr
	}
	trades, err := parsePoolTrades(raw)
	if err != nil {
		sourceTelemetry.record("rest:geckoterminal", sanitizeHost(tradeFlowTradesURL), "api", dur, err, now)
		livePoolTrades.noteError(now, err)
		return err
	}
	sourceTelemetry.record("rest:geckoterminal", sanitizeHost(tradeFlowTradesURL), "api", dur, nil, now)
	livePoolTrades.set(trades, now)
	return nil
}

/* fetchTradeFlow takes and stores one snapshot */
func fetchTradeFlow(db *sql.DB, now time.Time) (bool, error) {
	stored, err := func() (bool, error) {
		host := restHost(tradeFlowURL)
		if until, blocked := restCooldowns.blocked(host, now); blocked {
			return false, &restRateLimitedError{Host: host, Until: until}
		}
		start := time.Now()
		client := &http.Client{Timeout: 15 * time.Second}
		req, err := http.NewRequest("GET", tradeFlowURL, nil)
		if err != nil {
			return false, err
		}
		req.Header.Set("Accept", "application/json")
		resp, err := client.Do(req)
		dur := time.Since(start)
		/* the cooldown starts when the answer arrived, not when the request left */
		recv := time.Now()
		if err != nil {
			sourceTelemetry.record("rest:geckoterminal", sanitizeHost(tradeFlowURL), "api", dur, err, now)
			return false, err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			sourceTelemetry.record("rest:geckoterminal", sanitizeHost(tradeFlowURL), "api", dur, err, now)
			return false, err
		}
		if resp.StatusCode != http.StatusOK || bodyHasErrorKey(raw) {
			if limited, cool := restRateLimit(resp.StatusCode, resp.Header, raw, recv); limited {
				until := recv.Add(cool)
				restCooldowns.set(host, until)
				rerr := &restRateLimitedError{Host: host, Until: until, Fresh: true}
				sourceTelemetry.record("rest:geckoterminal", sanitizeHost(tradeFlowURL), "api", dur, rerr, now)
				return false, rerr
			}
		}
		if resp.StatusCode != http.StatusOK {
			herr := fmt.Errorf("trade flow: HTTP %d", resp.StatusCode)
			sourceTelemetry.record("rest:geckoterminal", sanitizeHost(tradeFlowURL), "api", dur, herr, now)
			return false, herr
		}
		snap, err := parseTradeFlow(raw, now)
		if err != nil {
			sourceTelemetry.record("rest:geckoterminal", sanitizeHost(tradeFlowURL), "api", dur, err, now)
			return false, err
		}
		sourceTelemetry.record("rest:geckoterminal", sanitizeHost(tradeFlowURL), "api", dur, nil, now)
		return storeTradeFlowRetry(db, snap)
	}()
	tradeFlowState.mu.Lock()
	tradeFlowState.attempt = now
	tradeFlowState.fail = ""
	if err != nil {
		tradeFlowState.fail = err.Error()
	}
	tradeFlowState.mu.Unlock()
	return stored, err
}

/* startTradeFlowPoller fetches once at start and then on every tick, on its own timer */
func startTradeFlowPoller(db *sql.DB) {
	go keepRunning("trade flow", func() {
		poll := func() {
			if _, err := fetchTradeFlow(db, time.Now()); err != nil {
				fmt.Printf("[trade-flow] fetch failed: %v\n", err)
			}
			if err := fetchPoolTrades(time.Now()); err != nil {
				fmt.Printf("[trade-flow] pool trades fetch failed: %v\n", err)
			}
		}
		poll()
		t := time.NewTicker(tradeFlowEvery)
		defer t.Stop()
		for range t.C {
			poll()
		}
	})
}

type tradeFlowPayload struct {
	Window          string             `json:"window"`
	Windows         []string           `json:"windows"`
	Hours           int                `json:"hours"`
	IntervalSeconds int64              `json:"intervalSeconds"`
	Source          string             `json:"source"`
	Pool            string             `json:"pool"`
	Latest          *tradeFlowSnapshot `json:"latest"`
	Count           int                `json:"count"`
	History         []tradeFlowPoint   `json:"history"`
	LastAttempt     int64              `json:"lastAttempt"`
	LastError       string             `json:"lastError"`
	Trades          []livePoolTrade    `json:"trades"`
	TradesAsOf      int64              `json:"tradesAsOf,omitempty"`
	TradesSource    string             `json:"tradesSource"`
	TradesError     string             `json:"tradesError,omitempty"`
}

/*
handleTradeFlow serves the latest snapshot with every window, the stored
history of one window (h1 by default) for the last hours (24 by default,
at most a week), oldest first, and the newest in-memory individual pool swaps.
Nothing stored is latest null, count 0 and empty lists.
*/
func handleTradeFlow(db *sql.DB, now func() time.Time) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		bad := func(msg string) {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": msg})
		}
		q := r.URL.Query()
		win := strings.TrimSpace(q.Get("window"))
		if win == "" {
			win = "h1"
		}
		known := false
		for _, name := range tradeFlowWindows {
			known = known || name == win
		}
		if !known {
			bad("window must be one of " + strings.Join(tradeFlowWindows, ", "))
			return
		}
		hours := tradeFlowDefaultHours
		if h := strings.TrimSpace(q.Get("hours")); h != "" {
			n, err := strconv.Atoi(h)
			if err != nil || n < 1 || n > tradeFlowMaxHours {
				bad(fmt.Sprintf("hours must be 1 to %d", tradeFlowMaxHours))
				return
			}
			hours = n
		}
		latest, err := latestTradeFlow(db)
		var hist []tradeFlowPoint
		if err == nil {
			hist, err = readTradeFlow(db, win, now().Unix()-int64(hours)*3600)
		}
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "trade flow read failed"})
			return
		}
		trades, tradesAsOf, tradesErr := livePoolTrades.snapshot()
		p := tradeFlowPayload{
			Window: win, Windows: tradeFlowWindows, Hours: hours,
			IntervalSeconds: int64(tradeFlowEvery / time.Second),
			Source:          tradeFlowSourceLabel, Pool: tradeFlowPoolLabel,
			Latest: latest, Count: len(hist), History: hist,
			Trades: trades, TradesAsOf: tradesAsOf, TradesSource: tradeFlowTradesSource, TradesError: tradesErr,
		}
		tradeFlowState.mu.Lock()
		if !tradeFlowState.attempt.IsZero() {
			p.LastAttempt = tradeFlowState.attempt.Unix()
		}
		p.LastError = tradeFlowState.fail
		tradeFlowState.mu.Unlock()
		_ = json.NewEncoder(w).Encode(p)
	}
}
