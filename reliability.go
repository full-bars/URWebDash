package main

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

/*
Network reliability.

The server reports a rolling window of about 15 days in 15 minute buckets. The
poller (the `run` command) fetches it, keeps the newest raw window for the first
graph, and saves every real bucket for the second graph, which reaches back up
to 90 days. The page reads only the local database. The token never reaches the
browser.
*/

const (
	reliabilityURL        = "https://api.bringyour.com/network/reliability"
	reliabilityKeepDays   = 90
	reliabilityPollOK     = 15 * time.Minute
	reliabilityPollFailed = 5 * time.Minute
	/* a window older than this is called old on the page: four buckets */
	reliabilityStaleAfter = time.Hour
	/* the history graph never draws more groups than this */
	reliabilityMaxGroups = 360
)

var reliabilityRanges = map[int]bool{15: true, 30: true, 60: true, 90: true}

// reliabilityWindow is the part of the server's ReliabilityWindow we use.
type reliabilityWindow struct {
	MeanReliabilityWeight float64   `json:"mean_reliability_weight"`
	MinTimeUnixMilli      int64     `json:"min_time_unix_milli"`
	MinBucketNumber       int64     `json:"min_bucket_number"`
	BucketDurationSeconds int       `json:"bucket_duration_seconds"`
	ReliabilityWeights    []float64 `json:"reliability_weights"`
	ClientCounts          []int     `json:"client_counts"`
	TotalClientCounts     []int     `json:"total_client_counts"`
	Excused               []bool    `json:"excused"`
}

type reliabilityResponse struct {
	Window *reliabilityWindow `json:"reliability_window"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// parseReliability reads and checks a response body. An error body, an empty
// window and arrays of different lengths are all errors, so nothing is saved
// from them.
func parseReliability(body []byte) (*reliabilityWindow, error) {
	var r reliabilityResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	if r.Error != nil {
		msg := r.Error.Message
		if msg == "" {
			msg = "unspecified error"
		}
		return nil, errors.New("API error: " + msg)
	}
	w := r.Window
	if w == nil {
		return nil, errors.New("no reliability window in the response")
	}
	n := len(w.ReliabilityWeights)
	if n == 0 {
		return nil, errors.New("empty reliability window")
	}
	if w.BucketDurationSeconds <= 0 {
		return nil, errors.New("bad bucket duration")
	}
	if len(w.ClientCounts) != n || len(w.TotalClientCounts) != n {
		return nil, errors.New("reliability arrays differ in length")
	}
	if len(w.Excused) != 0 && len(w.Excused) != n {
		return nil, errors.New("excused array differs in length")
	}
	return w, nil
}

func fetchReliability(token string) (*reliabilityWindow, []byte, error) {
	req, err := http.NewRequest("GET", reliabilityURL, nil)
	if err != nil {
		return nil, nil, err
	}
	bearer := bearerToken(token)
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "*/*")
	start := time.Now()
	resp, err := httpClient.Do(req)
	dur := time.Since(start)
	if err != nil {
		sourceTelemetry.record("rest:urnetwork", sanitizeHost(reliabilityURL), "api", dur, err, time.Now())
		return nil, nil, fmt.Errorf("http: %w", err)
	}
	defer resp.Body.Close()
	noteAuthRefused(bearer, resp.StatusCode)
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		sourceTelemetry.record("rest:urnetwork", sanitizeHost(reliabilityURL), "api", dur, err, time.Now())
		return nil, nil, fmt.Errorf("read body: %w", err)
	}
	if resp.StatusCode != 200 {
		herr := fmt.Errorf("API %d", resp.StatusCode)
		sourceTelemetry.record("rest:urnetwork", sanitizeHost(reliabilityURL), "api", dur, herr, time.Now())
		return nil, nil, herr
	}
	w, err := parseReliability(body)
	sourceTelemetry.record("rest:urnetwork", sanitizeHost(reliabilityURL), "api", dur, err, time.Now())
	return w, body, err
}

// reliabilityUserKey names the account the rows belong to. A JWT carries its
// user id; an API key's id comes from GET /network/user once fetched, and
// until then the old key-fingerprint key is used so saved history is found.
func reliabilityUserKey(token string) string {
	if isAPIKeyCredential(token) {
		if id := apiKeyIdentityCached(token); id.UserID != "" {
			return id.UserID
		}
		/* an API key is opaque and secret: key the rows by a hash prefix, so a
		   different key (another account) gets its own history and the key
		   itself is never stored */
		return apiKeyLegacyKey(token)
	}
	parts := strings.Split(token, ".")
	if len(parts) >= 2 {
		if payload, err := base64.RawURLEncoding.DecodeString(parts[1]); err == nil {
			var c map[string]any
			if json.Unmarshal(payload, &c) == nil {
				for _, k := range []string{"user_id", "network_id", "network_name"} {
					if s, ok := c[k].(string); ok && s != "" {
						return s
					}
				}
			}
		}
	}
	return "default"
}

// apiKeyLegacyKey is the history key an API key used before rows were keyed
// by the account user id.
func apiKeyLegacyKey(token string) string {
	return "api_key:" + apiKeyFingerprint(token)[:16]
}

// reliabilityUser resolves the history key for token and moves rows saved
// under the old API-key fingerprint key to the account user id, so history
// saved under either form stays together and is not lost.
func reliabilityUser(db *sql.DB, token string) string {
	if !isAPIKeyCredential(token) {
		return reliabilityUserKey(token)
	}
	/* non-blocking: uses the cached user id or starts one lookup, and falls
	   back to the old fingerprint key until the lookup answers */
	apiKeyIdentityFor(token)
	user := reliabilityUserKey(token)
	legacy := apiKeyLegacyKey(token)
	if user == legacy || db == nil {
		return user
	}
	if err := mergeReliabilityUser(db, legacy, user); err != nil {
		return legacy
	}
	return user
}

// mergeReliabilityUser copies rows saved under the old API-key fingerprint key
// to the account user id. The old rows are kept, so a concurrent reader that
// falls back to the fingerprint key never loses them; existing target rows win
// on a shared bucket, and the newer latest window wins.
func mergeReliabilityUser(db *sql.DB, from, to string) error {
	if from == "" || to == "" || from == to {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	/* Excuses and rows from both keys are compared by when they were saved, so
	   the newer observation of a bucket wins. */
	for _, step := range []struct {
		stmt string
		args []any
	}{
		{`INSERT INTO reliability_excused(user_key, bucket, time_ms, saved_ms)
			SELECT ?, bucket, time_ms, saved_ms FROM reliability_excused WHERE user_key = ?
			ON CONFLICT(user_key, bucket) DO UPDATE SET saved_ms=MAX(saved_ms, excluded.saved_ms)`, []any{to, from}},
		{`DELETE FROM reliability_excused WHERE user_key = ? AND EXISTS (SELECT 1 FROM reliability_buckets b
			WHERE b.user_key IN (?, ?) AND b.bucket = reliability_excused.bucket AND b.saved_ms > reliability_excused.saved_ms)`, []any{to, from, to}},
		{`DELETE FROM reliability_buckets WHERE user_key IN (?, ?)
			AND bucket IN (SELECT bucket FROM reliability_excused WHERE user_key = ?)`, []any{from, to, to}},
		{`INSERT OR IGNORE INTO reliability_buckets(user_key, bucket, time_ms, bucket_seconds, weight, clients, total_clients, saved_ms)
			SELECT ?, bucket, time_ms, bucket_seconds, weight, clients, total_clients, saved_ms
			FROM reliability_buckets WHERE user_key = ?`, []any{to, from}},
	} {
		if _, err := tx.Exec(step.stmt, step.args...); err != nil {
			return err
		}
	}
	/* the latest window is one row per account: keep the newer attempt */
	var fBody, fErr string
	var fFetched, fAttempt int64
	ferr := tx.QueryRow(`SELECT body, fetched_ms, attempt_ms, last_error FROM reliability_latest WHERE user_key = ?`, from).
		Scan(&fBody, &fFetched, &fAttempt, &fErr)
	if ferr != nil && !errors.Is(ferr, sql.ErrNoRows) {
		return ferr
	}
	if ferr == nil {
		var tFetched, tAttempt int64
		terr := tx.QueryRow(`SELECT fetched_ms, attempt_ms FROM reliability_latest WHERE user_key = ?`, to).
			Scan(&tFetched, &tAttempt)
		if terr != nil && !errors.Is(terr, sql.ErrNoRows) {
			return terr
		}
		if errors.Is(terr, sql.ErrNoRows) || fFetched > tFetched || (fFetched == tFetched && fAttempt > tAttempt) {
			if _, err := tx.Exec(`INSERT INTO reliability_latest(user_key, body, fetched_ms, attempt_ms, last_error) VALUES(?,?,?,?,?)
				ON CONFLICT(user_key) DO UPDATE SET body=excluded.body, fetched_ms=excluded.fetched_ms,
				attempt_ms=excluded.attempt_ms, last_error=excluded.last_error`,
				to, fBody, fFetched, fAttempt, fErr); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func ensureReliabilitySchema(db *sql.DB) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS reliability_buckets (
			user_key TEXT NOT NULL,
			bucket INTEGER NOT NULL,
			time_ms INTEGER NOT NULL,
			bucket_seconds INTEGER NOT NULL,
			weight REAL NOT NULL,
			clients INTEGER NOT NULL,
			total_clients INTEGER NOT NULL,
			saved_ms INTEGER NOT NULL,
			PRIMARY KEY (user_key, bucket)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_reliability_time ON reliability_buckets(user_key, time_ms)`,
		`CREATE TABLE IF NOT EXISTS reliability_latest (
			user_key TEXT PRIMARY KEY,
			body TEXT NOT NULL DEFAULT '',
			fetched_ms INTEGER NOT NULL DEFAULT 0,
			attempt_ms INTEGER NOT NULL DEFAULT 0,
			last_error TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS reliability_excused (
			user_key TEXT NOT NULL,
			bucket INTEGER NOT NULL,
			time_ms INTEGER NOT NULL,
			saved_ms INTEGER NOT NULL,
			PRIMARY KEY (user_key, bucket)
		)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("reliability schema: %w", err)
		}
	}
	return nil
}

// storeReliability upserts the real buckets of a window and the raw window,
// then drops rows older than the keep period. An excused bucket is a platform
// event whose values are copied from a neighbour, so it is not saved. A later
// fetch of the same bucket wins. It returns the number of buckets written.
func storeReliability(db *sql.DB, user string, w *reliabilityWindow, raw []byte, now time.Time) (int, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT INTO reliability_buckets(user_key, bucket, time_ms, bucket_seconds, weight, clients, total_clients, saved_ms)
		VALUES(?,?,?,?,?,?,?,?)
		ON CONFLICT(user_key, bucket) DO UPDATE SET
			time_ms=excluded.time_ms, bucket_seconds=excluded.bucket_seconds, weight=excluded.weight,
			clients=excluded.clients, total_clients=excluded.total_clients, saved_ms=excluded.saved_ms`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()
	step := int64(w.BucketDurationSeconds) * 1000
	n := 0
	for i, weight := range w.ReliabilityWeights {
		bucket := w.MinBucketNumber + int64(i)
		if len(w.Excused) > 0 && w.Excused[i] {
			if _, err := tx.Exec(`DELETE FROM reliability_buckets WHERE user_key = ? AND bucket = ?`, user, bucket); err != nil {
				return 0, err
			}
			if _, err := tx.Exec(`INSERT INTO reliability_excused(user_key, bucket, time_ms, saved_ms) VALUES(?,?,?,?)
				ON CONFLICT(user_key, bucket) DO UPDATE SET time_ms=excluded.time_ms, saved_ms=excluded.saved_ms`,
				user, bucket, w.MinTimeUnixMilli+int64(i)*step, now.UnixMilli()); err != nil {
				return 0, err
			}
			continue
		}
		if math.IsNaN(weight) || math.IsInf(weight, 0) {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM reliability_excused WHERE user_key = ? AND bucket = ?`, user, bucket); err != nil {
			return 0, err
		}
		if _, err := stmt.Exec(user, bucket,
			w.MinTimeUnixMilli+int64(i)*step,
			w.BucketDurationSeconds, weight, w.ClientCounts[i], w.TotalClientCounts[i], now.UnixMilli()); err != nil {
			return 0, err
		}
		n++
	}
	cut := now.Add(-reliabilityKeepDays * 24 * time.Hour).UnixMilli()
	if _, err := tx.Exec(`DELETE FROM reliability_buckets WHERE time_ms < ?`, cut); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`DELETE FROM reliability_excused WHERE time_ms < ?`, cut); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`INSERT INTO reliability_latest(user_key, body, fetched_ms, attempt_ms, last_error) VALUES(?,?,?,?, '')
		ON CONFLICT(user_key) DO UPDATE SET body=excluded.body, fetched_ms=excluded.fetched_ms, attempt_ms=excluded.attempt_ms, last_error=''`,
		user, string(raw), now.UnixMilli(), now.UnixMilli()); err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

// noteReliabilityFailure records a failed attempt. The saved window and
// buckets stay as they were.
func noteReliabilityFailure(db *sql.DB, user string, cause error, now time.Time) {
	msg := shortErr(cause)
	db.Exec(`INSERT INTO reliability_latest(user_key, attempt_ms, last_error) VALUES(?,?,?)
		ON CONFLICT(user_key) DO UPDATE SET attempt_ms=excluded.attempt_ms, last_error=excluded.last_error`,
		user, now.UnixMilli(), msg)
}

// pollReliability does one fetch and save. Any failure is recorded and
// returned, and never touches data that was saved before.
func pollReliability(db *sql.DB, token string, fetch func(string) (*reliabilityWindow, []byte, error), now time.Time) error {
	if isAPIKeyCredential(token) {
		if _, err := apiKeyIdentityResolve(token); err != nil {
			fmt.Printf("[reliability] API key user lookup failed: %v\n", err)
		}
	}
	user := reliabilityUser(db, token)
	w, raw, err := fetch(token)
	if err != nil {
		noteReliabilityFailure(db, user, err, now)
		return err
	}
	if _, err := storeReliability(db, user, w, raw, now); err != nil {
		noteReliabilityFailure(db, user, err, now)
		return err
	}
	return nil
}

// runReliabilityPoller runs for the life of the poller process. It runs on its
// own timer, so a slow or failing request cannot delay the stats poll.
func runReliabilityPoller(db *sql.DB, token string) {
	for {
		wait := reliabilityPollOK
		if err := pollReliability(db, token, fetchReliability, time.Now()); err != nil {
			fmt.Printf("[reliability] poll: %v\n", err)
			wait = reliabilityPollFailed
		}
		time.Sleep(wait)
	}
}

// ---- reading ----

type reliabilityGroup struct {
	T     int64    `json:"t"`
	N     int      `json:"n"`
	W     *float64 `json:"w"`
	WMin  *float64 `json:"wMin"`
	WMax  *float64 `json:"wMax"`
	C     *float64 `json:"c"`
	CMin  *int     `json:"cMin"`
	CMax  *int     `json:"cMax"`
	TC    *float64 `json:"tc"`
	TCMin *int     `json:"tcMin"`
	TCMax *int     `json:"tcMax"`
}

type reliabilityHistory struct {
	Days          int                `json:"days"`
	BucketSeconds int                `json:"bucketSeconds"`
	Group         int                `json:"group"`
	FromMillis    int64              `json:"fromMillis"`
	ToMillis      int64              `json:"toMillis"`
	Saved         int                `json:"saved"`
	Groups        []reliabilityGroup `json:"groups"`
}

type reliabilityRow struct {
	timeMs  int64
	weight  float64
	clients int
	total   int
}

// thinReliability folds rows into equal time groups of group buckets each.
// A group keeps the mean and the min and max of every series, so a short
// spike stays visible. A group with no row is left empty: it is a gap, never a
// zero.
func thinReliability(rows []reliabilityRow, fromMs, toMs int64, bucketSeconds, group int) []reliabilityGroup {
	span := int64(bucketSeconds) * 1000 * int64(group)
	if span <= 0 || toMs <= fromMs {
		return []reliabilityGroup{}
	}
	// Groups start on fixed boundaries, so a refresh does not move buckets
	// between groups.
	fromMs -= fromMs % span
	count := int((toMs - fromMs + span - 1) / span)
	out := make([]reliabilityGroup, count)
	type acc struct {
		sumW, sumC, sumT float64
	}
	accs := make([]acc, count)
	for i := range out {
		out[i].T = fromMs + int64(i)*span
	}
	for _, r := range rows {
		i := int((r.timeMs - fromMs) / span)
		if r.timeMs < fromMs || i < 0 || i >= count {
			continue
		}
		g := &out[i]
		a := &accs[i]
		w, c, t := r.weight, r.clients, r.total
		if g.N == 0 {
			w1, c1, t1 := w, c, t
			w2, c2, t2 := w, c, t
			g.WMin, g.WMax = &w1, &w2
			g.CMin, g.CMax = &c1, &c2
			g.TCMin, g.TCMax = &t1, &t2
		} else {
			if w < *g.WMin {
				*g.WMin = w
			}
			if w > *g.WMax {
				*g.WMax = w
			}
			if c < *g.CMin {
				*g.CMin = c
			}
			if c > *g.CMax {
				*g.CMax = c
			}
			if t < *g.TCMin {
				*g.TCMin = t
			}
			if t > *g.TCMax {
				*g.TCMax = t
			}
		}
		g.N++
		a.sumW += w
		a.sumC += float64(c)
		a.sumT += float64(t)
	}
	for i := range out {
		if out[i].N == 0 {
			continue
		}
		n := float64(out[i].N)
		w, c, t := accs[i].sumW/n, accs[i].sumC/n, accs[i].sumT/n
		out[i].W, out[i].C, out[i].TC = &w, &c, &t
	}
	return out
}

// reliabilityGroupSize is the number of buckets folded into one drawn point.
func reliabilityGroupSize(days, bucketSeconds int) int {
	if bucketSeconds <= 0 {
		bucketSeconds = 900
	}
	n := days * 86400 / bucketSeconds
	g := (n + reliabilityMaxGroups - 1) / reliabilityMaxGroups
	if g < 1 {
		g = 1
	}
	return g
}

type reliabilityPayload struct {
	Available bool                `json:"available"`
	FetchedMs int64               `json:"fetchedMillis"`
	AttemptMs int64               `json:"attemptMillis"`
	LastError string              `json:"lastError"`
	Stale     bool                `json:"stale"`
	NowMs     int64               `json:"nowMillis"`
	Window    *reliabilityWindow  `json:"window"`
	History   *reliabilityHistory `json:"history"`
}

func buildReliabilityPayload(db *sql.DB, user string, days int, now time.Time) (reliabilityPayload, error) {
	p := reliabilityPayload{NowMs: now.UnixMilli()}
	var body string
	err := db.QueryRow(`SELECT body, fetched_ms, attempt_ms, last_error FROM reliability_latest WHERE user_key=?`, user).
		Scan(&body, &p.FetchedMs, &p.AttemptMs, &p.LastError)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return p, err
	}
	if body != "" {
		if w, perr := parseReliability([]byte(body)); perr == nil {
			p.Window = w
		}
	}
	p.Stale = p.FetchedMs == 0 || now.Sub(time.UnixMilli(p.FetchedMs)) > reliabilityStaleAfter
	toMs := now.UnixMilli()
	fromMs := now.Add(-time.Duration(days) * 24 * time.Hour).UnixMilli()
	rows, err := db.Query(`SELECT b.time_ms, b.bucket_seconds, b.weight, b.clients, b.total_clients FROM reliability_buckets b
		WHERE b.user_key=? AND b.time_ms >= ? AND b.time_ms < ?
		  AND NOT EXISTS (SELECT 1 FROM reliability_excused e WHERE e.user_key = b.user_key AND e.bucket = b.bucket)
		ORDER BY b.time_ms`, user, fromMs, toMs)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	var list []reliabilityRow
	bucketSeconds := 900
	for rows.Next() {
		var r reliabilityRow
		var bs int
		if err := rows.Scan(&r.timeMs, &bs, &r.weight, &r.clients, &r.total); err != nil {
			return p, err
		}
		if bs > 0 {
			bucketSeconds = bs
		}
		list = append(list, r)
	}
	if err := rows.Err(); err != nil {
		return p, err
	}
	g := reliabilityGroupSize(days, bucketSeconds)
	p.History = &reliabilityHistory{
		Days: days, BucketSeconds: bucketSeconds, Group: g, FromMillis: fromMs, ToMillis: toMs,
		Saved: len(list), Groups: thinReliability(list, fromMs, toMs, bucketSeconds, g),
	}
	p.Available = p.Window != nil || len(list) > 0
	return p, nil
}

func handleReliability(db *sql.DB, token string, nowFn func() time.Time) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			http.Error(w, "method not allowed", 405)
			return
		}
		days := 30
		if s := r.URL.Query().Get("days"); s != "" {
			d, err := strconv.Atoi(s)
			if err != nil || !reliabilityRanges[d] {
				http.Error(w, "days must be 15, 30, 60 or 90", 400)
				return
			}
			days = d
		}
		p, err := buildReliabilityPayload(db, reliabilityUser(db, token), days, nowFn())
		if err != nil {
			http.Error(w, "reliability read failed", 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(p)
	}
}
