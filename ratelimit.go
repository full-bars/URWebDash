package main

// Rate-limit detection shared by the REST sources and the WebSocket JSON-RPC
// endpoints.
//
// A rate limit is recognised from the HTTP status (429), from a Retry-After
// header (seconds or an HTTP date), and from the error codes and messages that
// providers put in a JSON body or a JSON-RPC error object (code 429,
// "RATE_LIMITED", "rate limit", "too many requests"). A rate-limited endpoint
// gets a cooldown: the Retry-After when the server sent one, else
// wsRateLimitCooldown for a WebSocket endpoint and restRateLimitCooldown for a
// REST source. The cooldown only stops reuse of that endpoint. The caller moves
// on to the next one at once and never waits inside the cooldown.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	wsRateLimitCooldown   = 60 * time.Second
	restRateLimitCooldown = 5 * time.Minute
	/*
		the shortest cooldown a REST answer may start. A host that answers
		"wait one second" has just spent its per-minute window, so a one
		second park expires before the next poll and the app re-dials a host
		that is still rate limiting. Short hints are raised to a real window.
	*/
	restRetryFloor = 30 * time.Second
)

/*
maxRetryHint caps the wait a server may ask for. A cooldown lives as long as the
process, so a wrong hint (a date years ahead, a number that overflows) would
otherwise park a source until someone restarts the app.
*/
const maxRetryHint = 6 * time.Hour

/* retrySeconds turns a hint in seconds into a wait of at most maxRetryHint */
func retrySeconds(n float64) time.Duration {
	if n >= maxRetryHint.Seconds() {
		return maxRetryHint
	}
	return time.Duration(n * float64(time.Second))
}

/* restCooldown keeps a retry hint honest: never shorter than one rate window */
func restCooldown(d time.Duration) time.Duration {
	if d < restRetryFloor {
		return restRetryFloor
	}
	return d
}

/*
rateLimitWords are matched case-insensitively in codes and messages; a bare

	429 is handled by rateLimitCodeToken, so a block height or a tx id that
	happens to contain those digits is not a rate limit
*/
var rateLimitWords = []string{"rate limit", "rate-limit", "ratelimit", "rate_limit", "too many requests"}

/*
rateLimitCodeToken tells whether s carries 429 as its own token: "429",

	"HTTP 429", "code:429", " 429 " and "code429" do, while "4291837" or
	"tx4290000" are one number and do not
*/
func rateLimitCodeToken(s string) bool {
	for i := 0; i+3 <= len(s); i++ {
		if s[i:i+3] != "429" {
			continue
		}
		beforeDigit := i > 0 && s[i-1] >= '0' && s[i-1] <= '9'
		afterDigit := i+3 < len(s) && s[i+3] >= '0' && s[i+3] <= '9'
		if !beforeDigit && !afterDigit {
			return true
		}
	}
	return false
}

/* textIsRateLimit tells whether a code or message names a rate limit */
func textIsRateLimit(s string) bool {
	s = strings.ToLower(s)
	for _, w := range rateLimitWords {
		if strings.Contains(s, w) {
			return true
		}
	}
	return rateLimitCodeToken(s)
}

/*
retryAfterValue reads a Retry-After value: whole seconds or an HTTP date. ok is

	false when the value is missing or unusable, so the caller picks its own
	default.
*/
func retryAfterValue(v string, now time.Time) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		return retrySeconds(float64(n)), true
	}
	if t, err := http.ParseTime(v); err == nil {
		if t.After(now) {
			return min(t.Sub(now), maxRetryHint), true
		}
		return 0, true
	}
	return 0, false
}

/*
jsonRateLimit looks for a rate-limit marker in a JSON body and for a retry

	hint next to it. It reads the shapes the price providers use:
	{"error":{"code":"RATE_LIMITED"}}, {"code":429}, {"status":{"error_code":429}},
	{"errors":[{"status":"429"}]} and plain message strings. Only the fields
	named here are read, never the whole body as text.
*/
func jsonRateLimit(body []byte) (limited bool, retry time.Duration, hasRetry bool) {
	var v any
	if json.Unmarshal(body, &v) != nil {
		return false, 0, false
	}
	var walk func(x any, depth int)
	walk = func(x any, depth int) {
		if depth > 4 {
			return
		}
		switch t := x.(type) {
		case map[string]any:
			for k, val := range t {
				lk := strings.ToLower(k)
				switch lk {
				case "code", "error_code", "errorcode", "status", "type", "error", "message", "error_message", "msg", "detail", "title":
					switch s := val.(type) {
					case string:
						if textIsRateLimit(s) {
							limited = true
						}
					case float64:
						if s == 429 {
							limited = true
						}
					}
				case "retry_after", "retryafter", "retry-after", "retry_after_seconds":
					if n, ok := val.(float64); ok && n >= 0 {
						retry, hasRetry = retrySeconds(n), true
					} else if s, ok := val.(string); ok {
						if n, err := strconv.ParseFloat(s, 64); err == nil && n >= 0 {
							retry, hasRetry = retrySeconds(n), true
						}
					}
				}
				walk(val, depth+1)
			}
		case []any:
			for _, val := range t {
				walk(val, depth+1)
			}
		}
	}
	walk(v, 0)
	return limited, retry, hasRetry
}

/*
restRateLimit classifies one REST answer. A 429 status always counts. Any

	other status counts when the body carries a rate-limit marker. The cooldown
	is the Retry-After header, else a retry hint in the body, else
	restRateLimitCooldown. A header or body hint shorter than restRetryFloor is
	raised to it, so the cooldown never ends before the host's window resets.
*/
func restRateLimit(status int, header http.Header, head []byte, now time.Time) (bool, time.Duration) {
	bodyLimited, bodyRetry, bodyHas := jsonRateLimit(head)
	if status != http.StatusTooManyRequests && !bodyLimited {
		return false, 0
	}
	if d, ok := retryAfterValue(header.Get("Retry-After"), now); ok {
		return true, restCooldown(d)
	}
	if bodyHas {
		return true, restCooldown(bodyRetry)
	}
	return true, restRateLimitCooldown
}

/*
rpcErrorRateLimit tells whether a JSON-RPC error object is a rate limit and

	returns its cooldown: a retry hint in data, else wsRateLimitCooldown.
*/
func rpcErrorRateLimit(e *rpcError) (bool, time.Duration) {
	if e == nil {
		return false, 0
	}
	limited := e.Code == 429 || textIsRateLimit(e.Message)
	var retry time.Duration
	var hasRetry bool
	if len(e.Data) > 0 {
		var s string
		if json.Unmarshal(e.Data, &s) == nil {
			if textIsRateLimit(s) {
				limited = true
			}
		} else {
			l, r, h := jsonRateLimit(e.Data)
			limited = limited || l
			retry, hasRetry = r, h
		}
	}
	if !limited {
		return false, 0
	}
	if hasRetry {
		return true, retry
	}
	return true, wsRateLimitCooldown
}

/* errRESTCooldown is returned without a request while a REST host cools down */
type restRateLimitedError struct {
	Host  string
	Until time.Time
	Fresh bool /* this request got the rate limit, as opposed to being skipped */
}

func (e *restRateLimitedError) Error() string {
	if e.Fresh {
		return fmt.Sprintf("%s: rate limited, cooldown until %s", e.Host, e.Until.UTC().Format(time.RFC3339))
	}
	return fmt.Sprintf("%s: rate limited, skipped until %s", e.Host, e.Until.UTC().Format(time.RFC3339))
}

/*
restCooldowns holds the cooldown of each REST host this process has seen

	rate-limited. A request to a host inside its cooldown is not sent.
*/
type restCooldownMap struct {
	mu    sync.Mutex
	until map[string]time.Time
}

var restCooldowns = &restCooldownMap{}

func restHost(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
		return u.Host
	}
	return rawURL
}

/* blocked returns the end of the host's cooldown when it is still running */
func (m *restCooldownMap) blocked(host string, now time.Time) (time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.until[host]
	if !ok || !now.Before(t) {
		return time.Time{}, false
	}
	return t, true
}

/*
set parks a host until the given deadline. Two requests to one host can be in

	flight at once and answer out of order: the later deadline wins, so a short
	cooldown cannot cut a longer retry window another answer already started.
	An expired entry is still replaced by a fresh one.
*/
func (m *restCooldownMap) set(host string, until time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.until == nil {
		m.until = map[string]time.Time{}
	}
	if cur, ok := m.until[host]; ok && cur.After(until) {
		return
	}
	m.until[host] = until
}

func (m *restCooldownMap) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.until = nil
}
