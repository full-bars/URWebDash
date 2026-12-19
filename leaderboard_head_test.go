package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const testLeaderboardToken = "tok-SECRET-123"

// upstreamStub serves one fixed status and body and counts the requests it gets.
func upstreamStub(t *testing.T, status int, body string) (*httptest.Server, *int32) {
	t.Helper()
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		// Public boards send no token. Personal and Data calls must send it.
		public := r.URL.Path == "/sn/top" || r.URL.Path == "/stats/points-leaderboard"
		if got := r.Header.Get("Authorization"); !public && got != "Bearer "+testLeaderboardToken {
			t.Errorf("upstream Authorization = %q on %s, want bearer token", got, r.URL.Path)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func getHead(t *testing.T, base string) *httptest.ResponseRecorder {
	t.Helper()
	c := newLeaderboardClient(base, testLeaderboardToken)
	rec := httptest.NewRecorder()
	c.handler("head")(rec, httptest.NewRequest(http.MethodGet, "/api/leaderboard/head", nil))
	return rec
}

func decodeHead(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("response is not JSON: %v (%s)", err, rec.Body.String())
	}
	return out
}

func TestLeaderboardHeadHappyPath(t *testing.T) {
	srv, _ := upstreamStub(t, http.StatusOK, `{"in_head":true,"eligible":true,"measurable":true,"bound":true,"uid":7,"rank":12,"rank_estimate":11.5,"claim_prompt":true,"score":233.5,"floor":41.25,"cutoff":200,"epoch":11,"not_measurable_reason":"","hotkey":"5Secret","source":"chain-internal","error":null}`)
	rec := getHead(t, srv.URL)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	out := decodeHead(t, rec)
	want := map[string]any{"in_head": true, "eligible": true, "measurable": true, "bound": true, "uid": float64(7), "rank": float64(12), "rank_estimate": 11.5, "claim_prompt": true, "score": 233.5, "floor": 41.25, "cutoff": float64(200), "epoch": float64(11), "not_measurable_reason": ""}
	for k, v := range want {
		if out[k] != v {
			t.Errorf("%s = %v, want %v", k, out[k], v)
		}
	}
	if len(out) != len(want) {
		t.Errorf("response has %d fields, want only the %d browser fields: %v", len(out), len(want), out)
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	}
}

func TestLeaderboardHeadKeepsUIDZero(t *testing.T) {
	srv, _ := upstreamStub(t, http.StatusOK, `{"in_head":true,"eligible":false,"measurable":true,"bound":true,"uid":0,"rank":3,"claim_prompt":false}`)
	out := decodeHead(t, getHead(t, srv.URL))
	uid, ok := out["uid"]
	if !ok || uid != float64(0) {
		t.Fatalf("uid = %v (present %v), want 0", uid, ok)
	}
}

func TestLeaderboardHeadMissingUIDIsNull(t *testing.T) {
	srv, _ := upstreamStub(t, http.StatusOK, `{"in_head":false,"eligible":false,"measurable":false,"bound":false,"claim_prompt":false}`)
	out := decodeHead(t, getHead(t, srv.URL))
	if v, ok := out["uid"]; !ok || v != nil {
		t.Fatalf("uid = %v (present %v), want null", v, ok)
	}
	if v, ok := out["rank"]; !ok || v != nil {
		t.Fatalf("rank = %v (present %v), want null", v, ok)
	}
	if v, ok := out["rank_estimate"]; !ok || v != nil {
		t.Fatalf("rank_estimate = %v (present %v), want null", v, ok)
	}
}

func TestLeaderboardHeadUpstreamErrorFailsClosed(t *testing.T) {
	cases := map[string]string{
		"error field set":   `{"in_head":true,"bound":true,"uid":7,"error":"boom"}`,
		"bound not boolean": `{"in_head":true,"bound":"yes","uid":7}`,
		"in_head missing":   `{"bound":true,"uid":7}`,
		"bound missing":     `{"in_head":true,"uid":7}`,
		"malformed body":    `{"in_head":`,
		"uid not a number":  `{"in_head":true,"bound":true,"uid":"7"}`,
		"negative rank":     `{"in_head":true,"bound":true,"uid":7,"rank":-1}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			srv, _ := upstreamStub(t, http.StatusOK, body)
			rec := getHead(t, srv.URL)
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("status = %d, want 502", rec.Code)
			}
		})
	}
}

func TestLeaderboardHeadUpstreamStatusFailsClosed(t *testing.T) {
	srv, _ := upstreamStub(t, http.StatusInternalServerError, `{}`)
	if rec := getHead(t, srv.URL); rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
}

func TestLeaderboardHeadUpstreamUnauthorized(t *testing.T) {
	srv, _ := upstreamStub(t, http.StatusUnauthorized, `{}`)
	if rec := getHead(t, srv.URL); rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

func TestLeaderboardHeadTokenNeverInResponse(t *testing.T) {
	srv, _ := upstreamStub(t, http.StatusOK, `{"in_head":true,"bound":true,"uid":7,"source":"tok-SECRET-123","claim_prompt":true}`)
	rec := getHead(t, srv.URL)
	if strings.Contains(rec.Body.String(), testLeaderboardToken) {
		t.Fatalf("token leaked into body: %s", rec.Body.String())
	}
	for name, values := range rec.Header() {
		for _, v := range values {
			if strings.Contains(v, testLeaderboardToken) {
				t.Fatalf("token leaked into header %s", name)
			}
		}
	}
}

func TestLeaderboardHeadCacheHit(t *testing.T) {
	srv, hits := upstreamStub(t, http.StatusOK, `{"in_head":true,"bound":true,"uid":7}`)
	c := newLeaderboardClient(srv.URL, testLeaderboardToken)
	h := c.handler("head")
	for i := 0; i < 2; i++ {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodGet, "/api/leaderboard/head", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d: status = %d, want 200", i, rec.Code)
		}
	}
	if got := atomic.LoadInt32(hits); got != 1 {
		t.Fatalf("upstream hits = %d, want 1 (second call from cache)", got)
	}
}
