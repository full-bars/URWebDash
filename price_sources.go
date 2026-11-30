package main

// Shared rules for the keyed price sources (bittensor.ai and Taostats).
//
// Every install brings its own API keys through its own process environment
// (BITTENSOR_AI_API_KEY, TAOSTATS_API_KEY). No key is bundled, stored, logged
// or shared. The request log and the source state below live in this install's
// own SQLite database (STATS_DB or URWEBDASH_HOME), so two installs on one box
// never share a budget, a block or a key.
//
// Requests are made only to fill a stored gap (price_coverage.go). The limits
// protect the provider's free tier and other users behind the same
// IP: a daily request budget per source that holds across restarts, a rolling
// one-minute budget at the provider's published rate (Taostats 5, bittensor.ai
// 10), the Retry-After of a 429 (five minutes when it has none), and a stored "unavailable" state after 401,
// 403 or a Cloudflare 1010 block, which only an explicit refresh clears.

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
)

/* the most requests one keyed source may get from this install in 24 hours */
var sourceDailyBudget = 4

/*
sourceMinuteBudget is the most requests one source may get from this install

	in any rolling 60 seconds, from the provider's published limits. A spent
	minute budget skips the source for the rest of the run, with no wait.
*/
var sourceMinuteBudget = map[string]int{sourceTaostats: 5, sourceBittensorAI: 10}

/* used when a 429 has no usable Retry-After */
const defaultRetryAfter = restRateLimitCooldown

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

/* how much of a failed answer is read to classify it */
const sourceErrorBodyMax = 16 << 10

/*
classifySourceResponse turns a non-200 response into a sourceFetchError. The
body is read up to sourceErrorBodyMax for classification: a provider can wrap
a rate-limit code in a long JSON error, and a 512 byte prefix would not parse.
The body is never logged as a whole, and the request (with its auth header) is
never part of the error.
*/
func classifySourceResponse(source string, resp *http.Response, now time.Time) *sourceFetchError {
	head, _ := io.ReadAll(io.LimitReader(resp.Body, sourceErrorBodyMax))
	e := &sourceFetchError{Source: source, Status: resp.StatusCode}
	limited, cool := restRateLimit(resp.StatusCode, resp.Header, head, now)
	switch {
	case limited:
		/* a 429, or a rate-limit code in the error body of another status.
		   restRateLimit never returns a cooldown under restRetryFloor */
		e.RetryAfter = cool
		e.Detail = fmt.Sprintf("HTTP %d, rate limited, retry after %s", resp.StatusCode, e.RetryAfter)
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

/* Some sources return a rate-limit error object with HTTP 200. */
func classifySourceBodyRateLimit(source string, header http.Header, body []byte, now time.Time) *sourceFetchError {
	if !bodyHasErrorKey(body) {
		return nil
	}
	limited, cool := restRateLimit(http.StatusOK, header, body, now)
	if !limited {
		return nil
	}
	return &sourceFetchError{Source: source, Status: http.StatusOK, RetryAfter: cool,
		Detail: fmt.Sprintf("HTTP 200, rate limited, retry after %s", cool)}
}

/* parseRetryAfter reads seconds or an HTTP date, and falls back to restRateLimitCooldown */
func parseRetryAfter(v string, now time.Time) time.Duration {
	if d, ok := retryAfterValue(v, now); ok && d > 0 {
		return d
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
	/* the TAO/USD history path logs its Taostats requests separately, and this
	   path's per-minute check reads that log: the budget is shared */
	return ensureTaoRequestLog(db)
}

/* sourceRequestsSince counts the requests made to one source since a time */
func sourceRequestsSince(db *sql.DB, source string, since time.Time) int {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM price_source_requests WHERE source = ? AND at > ?`,
		source, since.Unix()).Scan(&n); err != nil {
		/* an unreadable log counts as a spent budget, so a fault never means more requests */
		return math.MaxInt32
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
	/* the sub-second part of a TAO provider state stamp, so two writes made in
	   one second still keep their order; whole-second stamps leave it 0. It is
	   plumbing for the TAO fill, not part of the source status JSON. */
	UpdatedNS int64 `json:"-"`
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
	again. A Retry-After wait and the daily and minute budgets hold even
	for a refresh.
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
	/* the daily budget belongs to the SN25 archive path: it is the path that
	   only logs into price_source_requests */
	if sourceRequestsSince(db, source, now.Add(-24*time.Hour)) >= sourceDailyBudget {
		return false, fmt.Sprintf("daily limit of %d requests reached", sourceDailyBudget)
	}
	/* a request exactly 60 seconds old no longer counts */
	if limit, ok := sourceMinuteBudget[source]; ok {
		used := sourceRequestsSince(db, source, now.Add(-time.Minute))
		if source == sourceTaostats {
			/* the TAO/USD history path logs its Taostats requests in its own
			   table: the published minute budget is one shared counter */
			used = taoRequestsUsedSince(db, source, now.Add(-time.Minute))
		}
		if used >= limit {
			return false, fmt.Sprintf("per-minute limit of %d requests reached", limit)
		}
	}
	return true, ""
}

/*
noteSourceFailure stores what a failed request means for the next start and

	tells whether the run must stop. A 429 or a block stops the run, any other
	failure only skips that interval. A request skipped inside a shared host
	cooldown is a rate limit too: the wait is already running, so the source
	stops for the run with that same end.
*/
func noteSourceFailure(db *sql.DB, source string, err error, now time.Time) (stop bool) {
	var rl *restRateLimitedError
	if errors.As(err, &rl) {
		setSourceState(db, sourceState{Source: source, State: stateRateLimited, Detail: rl.Error(),
			Until: rl.Until.Unix(), UpdatedAt: now.Unix()})
		return true
	}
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
	gecko, ok := sourceState{}, false
	if db != nil {
		gecko, ok = getSourceState(db, sourceGecko)
	}
	if !ok {
		gecko = sourceState{Source: sourceGecko, State: stateOK, Detail: "history, and the live quote when no RPC endpoint answers, no key needed"}
	}
	/* the chain source is live only, so it is listed after the history sources */
	return append(out, gecko, rpcSourceState(time.Now()))
}
