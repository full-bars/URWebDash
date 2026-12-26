package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type leaderboardEntry struct {
	body []byte
	at   time.Time
}

type leaderboardClient struct {
	base, token string
	http        *http.Client
	mu          sync.Mutex
	cache       map[string]leaderboardEntry
	flight      map[string]chan struct{}
	forced      map[string]time.Time
}

func newLeaderboardClient(base, token string) *leaderboardClient {
	return &leaderboardClient{base: strings.TrimRight(base, "/"), token: token, http: &http.Client{Timeout: 10 * time.Second, CheckRedirect: noRedirect}, cache: make(map[string]leaderboardEntry), flight: make(map[string]chan struct{}), forced: make(map[string]time.Time)}
}

// validateLeaderboard recursively checks numeric fields which cannot be negative.
// Margin and trend are signed values, and are intentionally excluded.
func validateLeaderboard(v any) error {
	switch x := v.(type) {
	case map[string]any:
		if e, ok := x["error"]; ok && e != nil {
			return errors.New("upstream error")
		}
		for k, value := range x {
			if n, ok := value.(float64); ok && n < 0 && k != "margin" && k != "trend" {
				return errors.New("negative value")
			}
			if err := validateLeaderboard(value); err != nil {
				return err
			}
		}
	case []any:
		for _, value := range x {
			if err := validateLeaderboard(value); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *leaderboardClient) fetch(kind, key, method, path string, body []byte, auth, force bool) ([]byte, int) {
	for {
		c.mu.Lock()
		now := time.Now()
		if force {
			if now.Sub(c.forced[kind]) < time.Minute {
				c.mu.Unlock()
				return nil, http.StatusTooManyRequests
			}
			c.forced[kind] = now
			force = false
		} else if entry, ok := c.cache[key]; ok && now.Sub(entry.at) < 5*time.Minute {
			c.mu.Unlock()
			return entry.body, http.StatusOK
		}
		if wait := c.flight[key]; wait != nil {
			c.mu.Unlock()
			<-wait
			continue
		}
		wait := make(chan struct{})
		c.flight[key] = wait
		c.mu.Unlock()
		result, status := c.request(kind, method, path, body, auth)
		c.mu.Lock()
		if status == http.StatusOK {
			if len(c.cache) >= 256 {
				for k := range c.cache {
					delete(c.cache, k)
					break
				}
			}
			c.cache[key] = leaderboardEntry{result, time.Now()}
		}
		delete(c.flight, key)
		close(wait)
		c.mu.Unlock()
		return result, status
	}
}

func (c *leaderboardClient) request(kind, method, path string, body []byte, auth bool) ([]byte, int) {
	if auth && c.token == "" {
		return nil, http.StatusUnauthorized
	}
	token := bearerToken(c.token)
	req, err := http.NewRequest(method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return nil, http.StatusBadGateway
	}
	if auth {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, http.StatusBadGateway
	}
	defer resp.Body.Close()
	if auth {
		noteAuthRefused(token, resp.StatusCode)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, http.StatusUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return nil, http.StatusBadGateway
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, http.StatusBadGateway
	}
	// The body is relayed as is for some kinds, so an upstream that echoes the token fails closed.
	if token != "" && bytes.Contains(raw, []byte(token)) {
		return nil, http.StatusBadGateway
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || obj == nil || validateLeaderboard(obj) != nil {
		return nil, http.StatusBadGateway
	}
	if kind == "data" {
		var data struct {
			Earners []leaderboardDataEarner `json:"earners"`
			Error   json.RawMessage         `json:"error"`
		}
		if json.Unmarshal(raw, &data) != nil || data.Earners == nil || len(data.Earners) > 100 {
			return nil, http.StatusBadGateway
		}
		data.Earners = publicLeaderboardEarners(data.Earners)
		raw, err = json.Marshal(data)
	} else if kind == "head" {
		// Only these fields reach the browser. Hotkey, source and error content are dropped.
		// UID and rank are pointers, so a missing value stays null and UID 0 stays 0.
		var head struct {
			InHead       *bool    `json:"in_head"`
			Eligible     bool     `json:"eligible"`
			Measurable   bool     `json:"measurable"`
			Bound        *bool    `json:"bound"`
			UID          *int64   `json:"uid"`
			Rank         *int64   `json:"rank"`
			RankEstimate *float64 `json:"rank_estimate"`
			ClaimPrompt  bool     `json:"claim_prompt"`
			Score        *float64 `json:"score"`
			Floor        *float64 `json:"floor"`
			Cutoff       *int64   `json:"cutoff"`
			Epoch        *uint64  `json:"epoch"`
			Reason       string   `json:"not_measurable_reason"`
		}
		if json.Unmarshal(raw, &head) != nil || head.InHead == nil || head.Bound == nil {
			return nil, http.StatusBadGateway
		}
		raw, err = json.Marshal(head)
	} else if kind == "protocol" || kind == "points" {
		if _, ok := obj["rows"].([]any); !ok {
			return nil, http.StatusBadGateway
		}
	} else if _, ok := obj["me"]; !ok {
		return nil, http.StatusBadGateway
	}
	if err != nil {
		return nil, http.StatusBadGateway
	}
	return raw, http.StatusOK
}

func (c *leaderboardClient) handler(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		cursor := q.Get("cursor")
		if len(cursor) > 2048 {
			http.Error(w, "invalid cursor", http.StatusBadRequest)
			return
		}
		var method, path string
		var body []byte
		auth := false
		switch kind {
		case "protocol":
			filter := q.Get("filter")
			if filter == "" {
				filter = "all"
			}
			if filter != "all" && filter != "claimed" && filter != "unclaimed" {
				http.Error(w, "invalid filter", http.StatusBadRequest)
				return
			}
			values := url.Values{"limit": {"50"}, "filter": {filter}}
			if cursor != "" {
				values.Set("cursor", cursor)
			}
			method, path = http.MethodGet, "/sn/top?"+values.Encode()
		case "me":
			method, path, auth = http.MethodGet, "/sn/top/me", true
		case "head":
			method, path, auth = http.MethodGet, "/sn/head", true
		case "points":
			sort := q.Get("sort")
			if sort == "" {
				sort = "points"
			}
			if sort != "points" && sort != "blocks" && sort != "streak" {
				http.Error(w, "invalid sort", http.StatusBadRequest)
				return
			}
			limit := 50
			if s := q.Get("limit"); s != "" {
				n, err := strconv.Atoi(s)
				if err != nil || n < 1 || n > 200 {
					http.Error(w, "invalid limit", http.StatusBadRequest)
					return
				}
				limit = n
			}
			body, _ = json.Marshal(map[string]any{"sort": sort, "cursor": cursor, "limit": limit})
			method, path = http.MethodPost, "/stats/points-leaderboard"
		case "data":
			method, path, body, auth = http.MethodPost, "/stats/leaderboard", []byte("{}"), true
		default:
			http.NotFound(w, r)
			return
		}
		key := kind + "|" + path + "|" + string(body)
		result, status := c.fetch(kind, key, method, path, body, auth, q.Get("refresh") == "1")
		if status != http.StatusOK {
			http.Error(w, http.StatusText(status), status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(result)
	}
}
