package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// leaderboardRoute maps a handler kind to the URL the browser calls for it.
type leaderboardRoute struct {
	kind, url string
}

var leaderboardRoutes = []leaderboardRoute{
	{"protocol", "/api/leaderboard/protocol"},
	{"me", "/api/leaderboard/protocol/me"},
	{"points", "/api/leaderboard/points"},
	{"data", "/api/leaderboard/data"},
}

func serveLeaderboard(t *testing.T, c *leaderboardClient, kind, target string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	c.handler(kind)(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

const (
	protocolFixture = `{"snapshot":{"computed_at":"2026-12-18T00:00:00Z","head_seats":5},"rows":[{"position":1,"name":"alpha","projected_score":12.5,"margin":-2,"trend":-1,"measurable":true}],"next":"c2"}`
	meFixture       = `{"snapshot":{"computed_at":"2026-12-18T00:00:00Z"},"me":{"row":{"position":4},"history":[{"day":"2026-12-17","rank":4,"score":9.5}]}}`
	pointsFixture   = `{"rows":[{"network_name":"alpha","total_points":120,"blocks_with_points":4,"streak":2}],"next_cursor":"p2"}`
	dataFixture     = `{"earners":[{"network_id":"n1","network_name":"Public Net","net_mib_count":5,"is_public":true},{"network_id":"n2","network_name":"Private Net","net_mib_count":9,"is_public":false}],"error":null}`
)

func fixtureFor(kind string) string {
	switch kind {
	case "protocol":
		return protocolFixture
	case "me":
		return meFixture
	case "points":
		return pointsFixture
	default:
		return dataFixture
	}
}

func TestLeaderboardHandlersHappyPath(t *testing.T) {
	for _, r := range leaderboardRoutes {
		t.Run(r.kind, func(t *testing.T) {
			srv, _ := upstreamStub(t, http.StatusOK, fixtureFor(r.kind))
			c := newLeaderboardClient(srv.URL, testLeaderboardToken)
			rec := serveLeaderboard(t, c, r.kind, r.url)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (%s)", rec.Code, rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type = %q", ct)
			}
			var out map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("response is not JSON: %v", err)
			}
		})
	}
}

func TestLeaderboardHandlersUpstreamFailuresFailClosed(t *testing.T) {
	bodies := map[string]string{
		"upstream 500":         "",
		"malformed body":       `{"rows":`,
		"negative count":       `{"rows":[{"total_points":-1}],"earners":[{"net_mib_count":-3}],"me":{}}`,
		"upstream error field": `{"rows":[],"me":{},"earners":[],"error":"boom"}`,
	}
	for _, r := range leaderboardRoutes {
		for name, body := range bodies {
			t.Run(r.kind+"/"+name, func(t *testing.T) {
				status := http.StatusOK
				if name == "upstream 500" {
					status = http.StatusInternalServerError
				}
				srv, _ := upstreamStub(t, status, body)
				c := newLeaderboardClient(srv.URL, testLeaderboardToken)
				rec := serveLeaderboard(t, c, r.kind, r.url)
				if rec.Code != http.StatusBadGateway {
					t.Fatalf("status = %d, want 502", rec.Code)
				}
			})
		}
	}
}

func TestLeaderboardProtocolSignedMarginAndTrendAllowed(t *testing.T) {
	srv, _ := upstreamStub(t, http.StatusOK, protocolFixture)
	c := newLeaderboardClient(srv.URL, testLeaderboardToken)
	if rec := serveLeaderboard(t, c, "protocol", "/api/leaderboard/protocol"); rec.Code != http.StatusOK {
		t.Fatalf("negative margin and trend rejected: status = %d", rec.Code)
	}
}

func TestLeaderboardMissingMeKeyRejected(t *testing.T) {
	srv, _ := upstreamStub(t, http.StatusOK, `{"snapshot":{}}`)
	c := newLeaderboardClient(srv.URL, testLeaderboardToken)
	if rec := serveLeaderboard(t, c, "me", "/api/leaderboard/protocol/me"); rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
}

func TestLeaderboardDataDropsPrivateEarners(t *testing.T) {
	srv, _ := upstreamStub(t, http.StatusOK, dataFixture)
	c := newLeaderboardClient(srv.URL, testLeaderboardToken)
	rec := serveLeaderboard(t, c, "data", "/api/leaderboard/data")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "Private Net") || strings.Contains(rec.Body.String(), `"n2"`) {
		t.Fatalf("private earner reached the browser: %s", rec.Body.String())
	}
	var out struct {
		Earners []leaderboardDataEarner `json:"earners"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Earners) != 1 || out.Earners[0].NetworkName != "Public Net" {
		t.Fatalf("earners = %+v, want only the public row", out.Earners)
	}
}

func TestLeaderboardTokenNeverInBrowserResponse(t *testing.T) {
	for _, r := range leaderboardRoutes {
		t.Run(r.kind, func(t *testing.T) {
			// The upstream echoes the token in an unknown field. It must not reach the browser.
			body := fixtureFor(r.kind)
			body = strings.Replace(body, "{", `{"debug":"`+testLeaderboardToken+`",`, 1)
			srv, _ := upstreamStub(t, http.StatusOK, body)
			c := newLeaderboardClient(srv.URL, testLeaderboardToken)
			rec := serveLeaderboard(t, c, r.kind, r.url)
			if strings.Contains(rec.Body.String(), testLeaderboardToken) {
				t.Fatal("token appeared in the browser response body")
			}
			for _, values := range rec.Header() {
				for _, v := range values {
					if strings.Contains(v, testLeaderboardToken) {
						t.Fatal("token appeared in a response header")
					}
				}
			}
		})
	}
}

func TestLeaderboardCacheHitWithinFiveMinutes(t *testing.T) {
	srv, hits := upstreamStub(t, http.StatusOK, protocolFixture)
	c := newLeaderboardClient(srv.URL, testLeaderboardToken)
	for i := 0; i < 3; i++ {
		if rec := serveLeaderboard(t, c, "protocol", "/api/leaderboard/protocol"); rec.Code != http.StatusOK {
			t.Fatalf("call %d: status = %d", i, rec.Code)
		}
	}
	if got := atomic.LoadInt32(hits); got != 1 {
		t.Fatalf("upstream hits = %d, want 1", got)
	}
}

func TestLeaderboardForcedRefreshIsRateLimited(t *testing.T) {
	srv, hits := upstreamStub(t, http.StatusOK, protocolFixture)
	c := newLeaderboardClient(srv.URL, testLeaderboardToken)
	if rec := serveLeaderboard(t, c, "protocol", "/api/leaderboard/protocol?refresh=1"); rec.Code != http.StatusOK {
		t.Fatalf("first refresh: status = %d, want 200", rec.Code)
	}
	if rec := serveLeaderboard(t, c, "protocol", "/api/leaderboard/protocol?refresh=1"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second refresh inside a minute: status = %d, want 429", rec.Code)
	}
	if got := atomic.LoadInt32(hits); got != 1 {
		t.Fatalf("upstream hits = %d, want 1 (limited refresh must not reach upstream)", got)
	}
}

func TestLeaderboardInvalidInputRejected(t *testing.T) {
	srv, _ := upstreamStub(t, http.StatusOK, pointsFixture)
	c := newLeaderboardClient(srv.URL, testLeaderboardToken)
	long := strings.Repeat("x", 2049)
	cases := map[string]string{
		"protocol filter": "/api/leaderboard/protocol?filter=everyone",
		"points sort":     "/api/leaderboard/points?sort=rank",
		"limit zero":      "/api/leaderboard/points?limit=0",
		"limit too big":   "/api/leaderboard/points?limit=201",
		"limit not int":   "/api/leaderboard/points?limit=abc",
		"long cursor":     "/api/leaderboard/points?cursor=" + long,
	}
	for name, target := range cases {
		t.Run(name, func(t *testing.T) {
			kind := "points"
			if strings.Contains(target, "protocol") {
				kind = "protocol"
			}
			if rec := serveLeaderboard(t, c, kind, target); rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
		})
	}
}

func TestLeaderboardRejectsNonGET(t *testing.T) {
	c := newLeaderboardClient("http://127.0.0.1:1", testLeaderboardToken)
	rec := httptest.NewRecorder()
	c.handler("points")(rec, httptest.NewRequest(http.MethodPost, "/api/leaderboard/points", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}
