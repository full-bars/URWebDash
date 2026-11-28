package main

// Shared rules for the keyed price sources (bittensor.ai and Taostats).
//
// Every install brings its own API keys through its own process environment
// (BITTENSOR_AI_API_KEY, TAOSTATS_API_KEY). No key is bundled, stored, logged
// or shared. The request log and the source state below live in this install's
// own SQLite database (STATS_DB or URWEBDASH_HOME), so two installs on one box
// never share a budget, a block or a key.
//
// The limits protect the provider's free tier and other users behind the same
// IP: a daily request budget per source that holds across restarts, the
// Retry-After of a 429, and a stored "unavailable" state after 401, 403 or a
// Cloudflare 1010 block, which only an explicit refresh clears.

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
)

/* the most requests one keyed source may get from this install in 24 hours */
const sourceDailyBudget = 4

/* used when a 429 has no usable Retry-After */
const defaultRetryAfter = time.Hour

/* the states a keyed source can be in, as served to the page */
const (
	stateNoKey       = "no key"
	stateOK          = "ok"
	stateUnavailable = "unavailable"
	stateRateLimited = "rate limited"
	stateError       = "error"
)

/* sourceFetchError is a failed request, sorted into what the caller should do */
type sourceFetchError struct {
	Source     string
	Status     int
	Detail     string
	Blocked    bool          /* 401, 403 or Cloudflare 1010: no retry until an explicit refresh */
	RetryAfter time.Duration /* set on a 429 */
}

func (e *sourceFetchError) Error() string { return e.Source + ": " + e.Detail }

/*
classifySourceResponse turns a non-200 response into a sourceFetchError. Only

	the status and a short body prefix are read. The body is never logged as a
	whole, and the request (with its auth header) is never part of the error.
*/
func classifySourceResponse(source string, resp *http.Response, now time.Time) *sourceFetchError {
	head, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	e := &sourceFetchError{Source: source, Status: resp.StatusCode}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		e.RetryAfter = parseRetryAfter(resp.Header.Get("Retry-After"), now)
		e.Detail = fmt.Sprintf("HTTP 429, retry after %s", e.RetryAfter)
	case resp.StatusCode == http.StatusForbidden && strings.Contains(string(head), "1010"):
		e.Blocked = true
		e.Detail = fmt.Sprintf("HTTP %d, Cloudflare 1010 (this install is blocked)", resp.StatusCode)
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		e.Blocked = true
		e.Detail = fmt.Sprintf("HTTP %d (key refused)", resp.StatusCode)
	default:
		e.Detail = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return e
}

/* parseRetryAfter reads seconds or an HTTP date, and falls back to one hour */
func parseRetryAfter(v string, now time.Time) time.Duration {
	v = strings.TrimSpace(v)
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return defaultRetryAfter
}

func ensureSourceStateSchema(db *sql.DB) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS price_source_requests (
			source TEXT NOT NULL,
			at INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS price_source_requests_at ON price_source_requests (source, at)`,
		`CREATE TABLE IF NOT EXISTS price_source_state (
			source TEXT PRIMARY KEY,
			state TEXT NOT NULL,
			detail TEXT NOT NULL,
			until INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL
		)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("price source state schema: %w", err)
		}
	}
	return nil
}

/* sourceRequestsSince counts the requests made to one source since a time */
func sourceRequestsSince(db *sql.DB, source string, since time.Time) int {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM price_source_requests WHERE source = ? AND at > ?`,
		source, since.Unix()).Scan(&n); err != nil {
		/* an unreadable log counts as a spent budget, so a fault never means more requests */
		return sourceDailyBudget
	}
	return n
}

/* recordSourceRequest is written before the request is sent, so a crash cannot hide one */
func recordSourceRequest(db *sql.DB, source string, at time.Time) error {
	if _, err := db.Exec(`INSERT INTO price_source_requests (source, at) VALUES (?, ?)`, source, at.Unix()); err != nil {
		return err
	}
	/* the log only needs the last day */
	_, _ = db.Exec(`DELETE FROM price_source_requests WHERE source = ? AND at < ?`, source, at.Add(-48*time.Hour).Unix())
	return nil
}

/* sourceState is what the page shows about one source */
type sourceState struct {
	Source string `json:"source"`
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
	/* unix seconds: the end of a Retry-After wait, else 0 */
	Until     int64 `json:"until,omitempty"`
	UpdatedAt int64 `json:"updatedAt,omitempty"`
}

func setSourceState(db *sql.DB, s sourceState) {
	_, _ = db.Exec(`INSERT INTO price_source_state (source, state, detail, until, updated_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(source) DO UPDATE SET state = excluded.state, detail = excluded.detail,
		until = excluded.until, updated_at = excluded.updated_at`,
		s.Source, s.State, s.Detail, s.Until, s.UpdatedAt)
}

func getSourceState(db *sql.DB, source string) (sourceState, bool) {
	s := sourceState{Source: source}
	err := db.QueryRow(`SELECT state, detail, until, updated_at FROM price_source_state WHERE source = ?`, source).
		Scan(&s.State, &s.Detail, &s.Until, &s.UpdatedAt)
	return s, err == nil
}

/*
sourceGate tells whether one more request to a source is allowed now. A

	stored block stops automatic runs, and only an explicit refresh may try
	again. A Retry-After wait and the daily budget hold even for a refresh.
*/
func sourceGate(db *sql.DB, source string, refresh bool, now time.Time) (bool, string) {
	if st, ok := getSourceState(db, source); ok {
		if st.State == stateUnavailable && !refresh {
			return false, "unavailable for this install (" + st.Detail + "), set the refresh flag to try again"
		}
		if st.Until > now.Unix() {
			return false, "waiting for Retry-After until " + time.Unix(st.Until, 0).UTC().Format(time.RFC3339)
		}
	}
	if sourceRequestsSince(db, source, now.Add(-24*time.Hour)) >= sourceDailyBudget {
		return false, fmt.Sprintf("daily limit of %d requests reached", sourceDailyBudget)
	}
	return true, ""
}

/*
noteSourceFailure stores what a failed request means for the next start and

	tells whether the run must stop. A 429 or a block stops the run, any other
	failure only skips that interval.
*/
func noteSourceFailure(db *sql.DB, source string, err error, now time.Time) (stop bool) {
	var fe *sourceFetchError
	if !errors.As(err, &fe) {
		setSourceState(db, sourceState{Source: source, State: stateError, Detail: err.Error(), UpdatedAt: now.Unix()})
		return false
	}
	switch {
	case fe.RetryAfter > 0 || fe.Status == http.StatusTooManyRequests:
		setSourceState(db, sourceState{Source: source, State: stateRateLimited, Detail: fe.Detail,
			Until: now.Add(fe.RetryAfter).Unix(), UpdatedAt: now.Unix()})
		return true
	case fe.Blocked:
		setSourceState(db, sourceState{Source: source, State: stateUnavailable, Detail: fe.Detail, UpdatedAt: now.Unix()})
		return true
	default:
		setSourceState(db, sourceState{Source: source, State: stateError, Detail: fe.Detail, UpdatedAt: now.Unix()})
		return false
	}
}

/*
priceSourceStates lists every source in priority order for the page. A keyed

	source with no key in this install's environment is "no key", whatever an
	older run stored.
*/
func priceSourceStates(db *sql.DB, getenv func(string) string) []sourceState {
	out := []sourceState{}
	for _, src := range []struct{ name, env string }{
		{sourceBittensorAI, "BITTENSOR_AI_API_KEY"},
		{sourceTaostats, "TAOSTATS_API_KEY"},
	} {
		if strings.TrimSpace(getenv(src.env)) == "" {
			out = append(out, sourceState{Source: src.name, State: stateNoKey})
			continue
		}
		st, ok := sourceState{}, false
		if db != nil {
			st, ok = getSourceState(db, src.name)
		}
		if !ok {
			st = sourceState{Source: src.name, State: stateOK, Detail: "not asked yet"}
		}
		out = append(out, st)
	}
	return append(out, sourceState{Source: sourceGecko, State: stateOK, Detail: "live quote, no key needed"})
}

/*
startPriceSourceBackfill runs the keyed sources one after the other in one

	background goroutine. Each source reads its key from this process's own
	environment only. The refresh flags ask again within the daily budget.
*/
func startPriceSourceBackfill(db *sql.DB, getenv func(string) string) {
	bKey := strings.TrimSpace(getenv("BITTENSOR_AI_API_KEY"))
	tKey := strings.TrimSpace(getenv("TAOSTATS_API_KEY"))
	if bKey == "" && tKey == "" {
		return
	}
	bRefresh := getenv("BITTENSOR_AI_REFRESH") == "1"
	tRefresh := getenv("TAOSTATS_REFRESH") == "1"
	go func() {
		client := &http.Client{Timeout: 20 * time.Second}
		if bKey != "" {
			run, err := runBittensorAIBackfill(db, client, bKey, bRefresh, time.Now, time.Sleep)
			logSourceRun(sourceBittensorAI, run, err)
		}
		if tKey != "" {
			run, err := runTaostatsBackfill(db, client, tKey, tRefresh, time.Now, time.Sleep)
			logSourceRun(sourceTaostats, run, err)
		}
	}()
}

/* sourceAdapter is what one keyed source brings to the shared backfill loop */
type sourceAdapter struct {
	name       string
	timeframes []string
	spacing    time.Duration
	/* optional: one small request that must pass before any backfill request */
	probe func() error
	fetch func(tf string) ([]byte, error)
	parse func(raw []byte, tf string, now time.Time) (bittensorAIParse, error)
}

/* sourceRun is the outcome of one backfill run, for logs and tests */
type sourceRun struct {
	Requests int
	Stored   map[string]int
	/* why the run stopped before it asked for everything, if it did */
	Stopped string
}

/*
runSourceBackfill asks once for every interval size that has no finished

	backfill yet (or for all of them on a refresh). Every request goes through
	sourceGate first and is logged before it is sent. There is no retry: a
	failed interval size waits for the next start or refresh, and a 429 or a
	block ends the run.
*/
func runSourceBackfill(db *sql.DB, a sourceAdapter, refresh bool, now func() time.Time, sleep func(time.Duration)) (sourceRun, error) {
	run := sourceRun{Stored: map[string]int{}}
	var todo []string
	for _, tf := range a.timeframes {
		if refresh || !backfillDone(db, a.name, tf) {
			todo = append(todo, tf)
		}
	}
	if len(todo) == 0 {
		/* the cache is complete: no probe and no request */
		return run, nil
	}
	var errs []error
	ask := func(do func() error) (ok bool, stop bool) {
		if allowed, why := sourceGate(db, a.name, refresh, now()); !allowed {
			run.Stopped = why
			return false, true
		}
		if run.Requests > 0 {
			sleep(a.spacing)
		}
		if err := recordSourceRequest(db, a.name, now()); err != nil {
			run.Stopped = "request log not writable"
			errs = append(errs, err)
			return false, true
		}
		run.Requests++
		if err := do(); err != nil {
			errs = append(errs, err)
			if noteSourceFailure(db, a.name, err, now()) {
				run.Stopped = err.Error()
				return false, true
			}
			return false, false
		}
		return true, false
	}
	if a.probe != nil {
		if ok, _ := ask(a.probe); !ok {
			return run, errors.Join(errs...)
		}
	}
	for _, tf := range todo {
		var raw []byte
		ok, stop := ask(func() (err error) { raw, err = a.fetch(tf); return err })
		if stop {
			break
		}
		if !ok {
			continue
		}
		p, err := a.parse(raw, tf, now())
		if err != nil {
			errs = append(errs, err)
			continue
		}
		added, err := storeSourceCandles(db, a.name, tf, candleSteps[tf], p.Candles, now())
		if err != nil {
			errs = append(errs, fmt.Errorf("%s %s store: %w", a.name, tf, err))
			continue
		}
		run.Stored[tf] = added
		if _, err := db.Exec(`INSERT INTO price_source_backfill (source, timeframe, fetched_at, stored)
			VALUES (?, ?, ?, ?) ON CONFLICT(source, timeframe) DO UPDATE SET fetched_at = excluded.fetched_at, stored = excluded.stored`,
			a.name, tf, now().Unix(), added); err != nil {
			errs = append(errs, err)
		}
		setSourceState(db, sourceState{Source: a.name, State: stateOK, UpdatedAt: now().Unix()})
	}
	return run, errors.Join(errs...)
}

/* logSourceRun writes one line per run, and nothing when nothing was asked */
func logSourceRun(source string, run sourceRun, err error) {
	if run.Requests == 0 && run.Stopped == "" && err == nil {
		return
	}
	msg := fmt.Sprintf("[price] %s: %d requests, stored %v", source, run.Requests, run.Stored)
	if run.Stopped != "" {
		msg += ", stopped: " + run.Stopped
	}
	if err != nil {
		msg += ", error: " + err.Error()
	}
	log.Print(msg)
}
