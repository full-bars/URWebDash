package main

// Stored status and measured latency of every external source/endpoint.
//
// This module NEVER performs a live probe or opens a network connection on
// page render. It only records durations and sanitized error classes from real
// requests the dashboard already sends (warm RPC lookups, gap fill, warmer,
// trade flow, CoinGecko FX/OHLC, and URNetwork poller/payout/epoch/wallet
// calls), and merges them with persisted source state and in-memory cooldowns.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

/*
shippedRPCEndpoints preserves the verified WebSocket endpoint catalogue even when

	TestMain clears rpcEndpoints to guarantee zero live network calls in tests.
*/
var shippedRPCEndpoints = append([]rpcEndpoint(nil), rpcEndpoints...)

const (
	sourceCoinGecko = "coingecko"
	sourceCoinbase  = "coinbase"
	sourceKraken    = "kraken"
	sourceURNetwork = "urnetwork"
)

const cooldownMeaningText = "A cooldown is a per-endpoint reuse ban, never a failover delay. " +
	"When an endpoint fails or hits a rate limit, the dashboard immediately moves to the next healthy endpoint " +
	"and simply avoids reusing the cooling endpoint until its timer expires."

type sourceCallRecord struct {
	CheckedAt      time.Time
	LatencyMs      int64
	HasLatency     bool
	LatencyKind    string /* "api" or "rpc-rtt" */
	OK             bool
	LastErrorClass string
	CooldownUntil  time.Time
	RateLimited    bool
	Host           string
}

type sourceTelemetryStore struct {
	mu      sync.Mutex
	records map[string]*sourceCallRecord
}

var sourceTelemetry = &sourceTelemetryStore{}

func (s *sourceTelemetryStore) record(id, host, latencyKind string, dur time.Duration, err error, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records == nil {
		s.records = map[string]*sourceCallRecord{}
	}
	r := s.records[id]
	if r == nil {
		r = &sourceCallRecord{}
		s.records[id] = r
	}
	r.CheckedAt = now
	if host != "" {
		r.Host = host
	}
	if latencyKind != "" {
		r.LatencyKind = latencyKind
	}
	if dur > 0 {
		ms := dur.Milliseconds()
		if ms == 0 {
			ms = 1
		}
		r.LatencyMs = ms
		r.HasLatency = true
	}
	if err == nil {
		r.OK = true
		r.LastErrorClass = ""
		r.RateLimited = false
		r.CooldownUntil = time.Time{}
		return
	}
	r.OK = false
	cls, limited, until := classifyErrorForStatus(err, now)
	r.LastErrorClass = cls
	r.RateLimited = limited
	if !until.IsZero() {
		r.CooldownUntil = until
	}
}

func (s *sourceTelemetryStore) get(id string) (sourceCallRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records == nil {
		return sourceCallRecord{}, false
	}
	r, ok := s.records[id]
	if !ok || r == nil {
		return sourceCallRecord{}, false
	}
	return *r, true
}

func (s *sourceTelemetryStore) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = nil
}

/* sanitizeHost strips scheme, credentials, path and query strings, returning only host[:port]. */
func sanitizeHost(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Hostname()
}

/*
classifyErrorForStatus maps an error into a short, safe error class with no

	credentials, tokens, full URLs or raw provider response bodies.
*/
func classifyErrorForStatus(err error, now time.Time) (class string, rateLimited bool, until time.Time) {
	if err == nil {
		return "", false, time.Time{}
	}
	var rl *restRateLimitedError
	if errors.As(err, &rl) {
		return "rate_limited", true, rl.Until
	}
	var fe *sourceFetchError
	if errors.As(err, &fe) {
		switch {
		case fe.RetryAfter > 0 || fe.Status == http.StatusTooManyRequests:
			return "rate_limited", true, now.Add(fe.RetryAfter)
		case fe.Status == http.StatusForbidden && strings.Contains(fe.Detail, "1010"):
			return "cloudflare_1010", false, time.Time{}
		case fe.Status == http.StatusUnauthorized || fe.Status == http.StatusForbidden:
			return "auth_refused", false, time.Time{}
		case fe.Status >= 500:
			return "http_5xx", false, time.Time{}
		case fe.Status >= 400:
			return "http_4xx", false, time.Time{}
		default:
			return "http_error", false, time.Time{}
		}
	}
	var he *rpcHandshakeError
	if errors.As(err, &he) {
		switch {
		case he.Status == http.StatusTooManyRequests:
			return "rate_limited", true, time.Time{}
		case he.Status == http.StatusForbidden && strings.Contains(he.Head, "1010"):
			return "cloudflare_1010", false, time.Time{}
		case he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden:
			return "auth_refused", false, time.Time{}
		case he.Status >= 500:
			return "http_5xx", false, time.Time{}
		default:
			return "ws_handshake", false, time.Time{}
		}
	}
	var re *rpcError
	if errors.As(err, &re) {
		if ok, _ := rpcErrorRateLimit(re); ok {
			return "rate_limited", true, time.Time{}
		}
		return "rpc_error", false, time.Time{}
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded"):
		return "timeout", false, time.Time{}
	case strings.Contains(msg, "rate limit") || strings.Contains(msg, "429") || strings.Contains(msg, "too many requests"):
		return "rate_limited", true, time.Time{}
	case strings.Contains(msg, "1010"):
		return "cloudflare_1010", false, time.Time{}
	case strings.Contains(msg, "401") || strings.Contains(msg, "403") || strings.Contains(msg, "unauthorized") || strings.Contains(msg, "forbidden"):
		return "auth_refused", false, time.Time{}
	case strings.Contains(msg, "http 5") || strings.Contains(msg, "api 5") || strings.Contains(msg, "502") || strings.Contains(msg, "503") || strings.Contains(msg, "504"):
		return "http_5xx", false, time.Time{}
	case strings.Contains(msg, "http 4") || strings.Contains(msg, "api 4"):
		return "http_4xx", false, time.Time{}
	case strings.Contains(msg, "parse") || strings.Contains(msg, "json") || strings.Contains(msg, "unmarshal"):
		return "parse_error", false, time.Time{}
	case strings.Contains(msg, "syncing") || strings.Contains(msg, "not healthy"):
		return "unhealthy_node", false, time.Time{}
	default:
		return "transport", false, time.Time{}
	}
}

func classifyStoredErrorDetail(detail string) string {
	d := strings.ToLower(strings.TrimSpace(detail))
	if d == "" {
		return ""
	}
	switch {
	case strings.Contains(d, "1010"):
		return "cloudflare_1010"
	case strings.Contains(d, "rate limit") || strings.Contains(d, "429"):
		return "rate_limited"
	case strings.Contains(d, "401") || strings.Contains(d, "403") || strings.Contains(d, "key refused"):
		return "auth_refused"
	case strings.Contains(d, "http 5") || strings.Contains(d, "502") || strings.Contains(d, "503") || strings.Contains(d, "504"):
		return "http_5xx"
	case strings.Contains(d, "http 4"):
		return "http_4xx"
	case strings.Contains(d, "timeout") || strings.Contains(d, "deadline"):
		return "timeout"
	case strings.Contains(d, "rpc error"):
		return "rpc_error"
	case strings.Contains(d, "syncing") || strings.Contains(d, "not healthy"):
		return "unhealthy_node"
	default:
		return "transport"
	}
}

/* sourceStatusRow is one row rendered on the Sources status page. */
type sourceStatusRow struct {
	ID             string `json:"id"`
	Family         string `json:"family"`
	Endpoint       string `json:"endpoint"`
	Host           string `json:"host"`
	Capability     string `json:"capability"`
	LastCheckedAt  int64  `json:"lastCheckedAt"`
	LatencyMs      *int64 `json:"latencyMs"`
	LatencyKind    string `json:"latencyKind,omitempty"`
	State          string `json:"state"`
	CooldownUntil  int64  `json:"cooldownUntil,omitempty"`
	LastErrorClass string `json:"lastErrorClass,omitempty"`
	PoolRole       string `json:"poolRole,omitempty"`
	Note           string `json:"note,omitempty"`
}

type sourcesStatusPayload struct {
	AsOf            int64             `json:"asOf"`
	CooldownMeaning string            `json:"cooldownMeaning"`
	Sources         []sourceStatusRow `json:"sources"`
}

func int64Ptr(v int64) *int64 { return &v }

/*
buildSourcesStatus assembles stored status for every configured endpoint and

	provider without making any external request.
*/
func buildSourcesStatus(db *sql.DB, getenv func(string) string, now time.Time) sourcesStatusPayload {
	out := sourcesStatusPayload{
		AsOf:            now.Unix(),
		CooldownMeaning: cooldownMeaningText,
		Sources:         []sourceStatusRow{},
	}

	/* 1. All verified WebSocket RPC endpoints */
	eps := rpcEndpoints
	if len(eps) == 0 {
		eps = shippedRPCEndpoints
	}
	rpcOff := strings.EqualFold(strings.TrimSpace(getenv("PRICE_RPC")), "off")
	pool := rpcLivePool.status()
	rpcSel.mu.Lock()
	healthCopy := make(map[string]rpcHealth, len(rpcSel.health))
	for k, v := range rpcSel.health {
		if v != nil {
			healthCopy[k] = *v
		}
	}
	rpcSel.mu.Unlock()

	for _, ep := range eps {
		capStr := "live"
		if ep.Archive {
			capStr = "live / archive"
		}
		role := ""
		if pool.Active == ep.Label {
			role = "active"
		} else if pool.Standby == ep.Label {
			role = "standby"
		}
		row := sourceStatusRow{
			ID:          "ws:" + ep.Label,
			Family:      sourceBittensorRPC,
			Endpoint:    ep.Label,
			Host:        sanitizeHost(ep.URL),
			Capability:  capStr,
			LatencyKind: "rpc-rtt",
			PoolRole:    role,
			State:       "never checked",
		}
		h, seen := healthCopy[ep.URL]
		if seen {
			checked := h.ProbedAt
			if h.LastLookupAt.After(checked) {
				checked = h.LastLookupAt
			}
			if !checked.IsZero() {
				row.LastCheckedAt = checked.Unix()
			}
			rtt := h.RTT
			if h.LastLookupAt.After(h.ProbedAt) && h.LookupRTT > 0 {
				rtt = h.LookupRTT
			} else if rtt <= 0 && h.LookupRTT > 0 {
				rtt = h.LookupRTT
			}
			if rtt > 0 {
				ms := rtt.Milliseconds()
				if ms == 0 {
					ms = 1
				}
				row.LatencyMs = int64Ptr(ms)
			}
			if h.LastErr != "" {
				row.LastErrorClass = classifyStoredErrorDetail(h.LastErr)
			}
		}
		switch {
		case rpcOff:
			row.State = "unavailable"
			row.LastErrorClass = "disabled"
			row.Note = "PRICE_RPC=off"
		case seen && now.Before(h.Down):
			row.CooldownUntil = h.Down.Unix()
			if h.RateLimited {
				row.State = "rate-limited"
				if row.LastErrorClass == "" {
					row.LastErrorClass = "rate_limited"
				}
			} else {
				row.State = "cooldown"
			}
		case seen && h.LastErr != "":
			row.State = "unavailable"
		case seen && (!h.ProbedAt.IsZero() || !h.LastLookupAt.IsZero()):
			row.State = "healthy"
		default:
			row.State = "never checked"
		}
		out.Sources = append(out.Sources, row)
	}

	/* helper to build a REST provider row from telemetry + persisted DB state + restCooldowns */
	restRow := func(id, family, label, rawURL, capability, dbSource, keyEnv string) sourceStatusRow {
		host := sanitizeHost(rawURL)
		row := sourceStatusRow{
			ID:          id,
			Family:      family,
			Endpoint:    label,
			Host:        host,
			Capability:  capability,
			LatencyKind: "api",
			State:       "never checked",
		}
		rec, hasRec := sourceTelemetry.get(id)
		if hasRec {
			if !rec.CheckedAt.IsZero() {
				row.LastCheckedAt = rec.CheckedAt.Unix()
			}
			if rec.HasLatency {
				row.LatencyMs = int64Ptr(rec.LatencyMs)
			}
			row.LastErrorClass = rec.LastErrorClass
		}

		var dbSt sourceState
		var hasDB bool
		if db != nil && dbSource != "" {
			dbSt, hasDB = getSourceState(db, dbSource)
			/* a state whose write is still pending is the newest truth: the
			   page must not show an older state while the gate refuses it */
			if pending, pok := pendingSourceState(dbSource); pok {
				dbSt, hasDB = pending, true
			}
			if hasDB && dbSt.UpdatedAt > row.LastCheckedAt {
				row.LastCheckedAt = dbSt.UpdatedAt
			}
		}

		if keyEnv != "" && strings.TrimSpace(getenv(keyEnv)) == "" {
			row.State = "unavailable"
			row.LastErrorClass = "no_key"
			row.Note = "API key not configured in environment"
			return row
		}

		/* Check live host rate-limit cooldown first */
		if until, blocked := restCooldowns.blocked(host, now); blocked {
			row.State = "rate-limited"
			row.CooldownUntil = until.Unix()
			row.LastErrorClass = "rate_limited"
			return row
		}

		/* Check telemetry cooldown */
		if hasRec && !rec.CooldownUntil.IsZero() && now.Before(rec.CooldownUntil) {
			row.CooldownUntil = rec.CooldownUntil.Unix()
			if rec.RateLimited {
				row.State = "rate-limited"
			} else {
				row.State = "cooldown"
			}
			return row
		}

		/* Check persisted DB source state (bittensor.ai / taostats / geckoterminal) */
		if hasDB {
			if dbSt.Until > now.Unix() {
				row.State = "rate-limited"
				row.CooldownUntil = dbSt.Until
				row.LastErrorClass = "rate_limited"
				return row
			}
			if dbSt.State == stateUnavailable && (!hasRec || dbSt.UpdatedAt >= rec.CheckedAt.Unix()) {
				row.State = "unavailable"
				if cls := classifyStoredErrorDetail(dbSt.Detail); cls != "" {
					row.LastErrorClass = cls
				}
				return row
			}
			if dbSt.State == stateError && (!hasRec || dbSt.UpdatedAt >= rec.CheckedAt.Unix()) {
				row.State = "unavailable"
				if cls := classifyStoredErrorDetail(dbSt.Detail); cls != "" {
					row.LastErrorClass = cls
				}
				return row
			}
		}

		if hasRec {
			if rec.OK {
				row.State = "healthy"
			} else {
				row.State = "unavailable"
			}
			return row
		}
		if hasDB && dbSt.State == stateOK && dbSt.UpdatedAt > 0 {
			row.State = "healthy"
			return row
		}
		return row
	}

	/* 2. bittensor.ai REST */
	out.Sources = append(out.Sources, restRow(
		"rest:bittensor.ai", "bittensor.ai REST", "bittensor.ai candles",
		bittensorAIBaseURL, "history / archive", sourceBittensorAI, "BITTENSOR_AI_API_KEY",
	))

	/* 3. Taostats REST */
	out.Sources = append(out.Sources, restRow(
		"rest:taostats", "Taostats REST", "Taostats pools & price history",
		taostatsPoolsURL, "history / archive", sourceTaostats, "TAOSTATS_API_KEY",
	))

	/* 4. GeckoTerminal REST */
	geckoRow := restRow(
		"rest:geckoterminal", "GeckoTerminal REST", "GeckoTerminal pool 0-25",
		geckoPoolURL, "live / history / archive", sourceGecko, "",
	)
	/* Also incorporate tradeFlowState if no newer telemetry was recorded */
	tradeFlowState.mu.Lock()
	tfAt, tfErr := tradeFlowState.attempt, tradeFlowState.fail
	tradeFlowState.mu.Unlock()
	if !tfAt.IsZero() && tfAt.Unix() > geckoRow.LastCheckedAt {
		geckoRow.LastCheckedAt = tfAt.Unix()
		if tfErr != "" && geckoRow.State != "rate-limited" {
			geckoRow.State = "unavailable"
			geckoRow.LastErrorClass = classifyStoredErrorDetail(tfErr)
		} else if tfErr == "" && geckoRow.State == "never checked" {
			geckoRow.State = "healthy"
		}
	}
	out.Sources = append(out.Sources, geckoRow)

	/* 5. CoinGecko REST (TAO/USD conversion, FX rates & TAO OHLC history) */
	out.Sources = append(out.Sources, restRow(
		"rest:coingecko", "CoinGecko REST", "CoinGecko TAO/USD & FX",
		geckoFXURL, "live / history", "", "",
	))

	/* 6. URNetwork API (poller / payout / epoch / wallet calls) */
	urRow := restRow(
		"rest:urnetwork", "URNetwork API", "URNetwork coordinator API",
		coordBaseURL, "live / history", "", "",
	)
	if db != nil {
		if epAt, epErr := readEpochAttempt(db); !epAt.IsZero() && epAt.Unix() > urRow.LastCheckedAt {
			urRow.LastCheckedAt = epAt.Unix()
			if epErr != "" {
				urRow.State = "unavailable"
				urRow.LastErrorClass = classifyStoredErrorDetail(epErr)
			} else if urRow.State == "never checked" {
				urRow.State = "healthy"
			}
		}
	}
	out.Sources = append(out.Sources, urRow)

	return out
}

/*
handleSourcesStatus serves stored status and measured latency from real checks.

	It NEVER performs a live probe or opens any external connection.
*/
func handleSourcesStatus(db *sql.DB, getenv func(string) string, clock func() time.Time) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(buildSourcesStatus(db, getenv, clock()))
	}
}
