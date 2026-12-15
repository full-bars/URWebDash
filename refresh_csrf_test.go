package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// The dashboard posts the refresh endpoints without a body, so the browser
// sends no Content-Type. Those requests must keep working, while a request
// that a foreign page drives is still refused.
func TestRefreshCSRFCheck(t *testing.T) {
	cases := []struct {
		name   string
		ct     string
		origin string
		want   bool
	}{
		{"bodyless loopback post", "", "", true},
		{"bodyless same-host origin", "", "http://example.com", true},
		{"bodyless foreign origin", "", "https://evil.example", false},
		{"sandboxed origin", "", "null", false},
		{"form content type", "application/x-www-form-urlencoded", "", false},
		{"json content type", "application/json", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/api/refresh", nil)
			if tc.ct != "" {
				r.Header.Set("Content-Type", tc.ct)
			}
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			if got := refreshCSRFCheck(httptest.NewRecorder(), r); got != tc.want {
				t.Fatalf("refreshCSRFCheck = %v, want %v", got, tc.want)
			}
		})
	}
}

// A cross-site request must be refused before the handler touches the
// network or writes a row, not after the work has already happened.
func TestRefreshHandlersRejectCrossOrigin(t *testing.T) {
	t.Run("refresh", func(t *testing.T) {
		t.Setenv("STATS_DB", filepath.Join(t.TempDir(), "test.db"))
		db, err := openDB()
		if err != nil {
			t.Fatalf("openDB: %v", err)
		}
		defer db.Close()

		var hits int32
		orig := httpClient.Transport
		httpClient.Transport = roundTripperFunc(func(*http.Request) (*http.Response, error) {
			atomic.AddInt32(&hits, 1)
			return nil, errors.New("upstream must not be called")
		})
		defer func() { httpClient.Transport = orig }()

		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/api/refresh", nil)
		r.Header.Set("Origin", "https://evil.example")
		handleRefresh("jwt", db)(w, r)

		if w.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403, body %s", w.Code, w.Body.String())
		}
		if n := atomic.LoadInt32(&hits); n != 0 {
			t.Fatalf("upstream calls = %d, want 0", n)
		}
		var stored int
		if err := db.QueryRow("SELECT COUNT(*) FROM wallet_stats").Scan(&stored); err != nil {
			t.Fatalf("count wallet_stats: %v", err)
		}
		if stored != 0 {
			t.Fatalf("wallet_stats rows = %d, want 0", stored)
		}
	})

	t.Run("refresh-payout", func(t *testing.T) {
		payoutCacheMu.Lock()
		payoutCache = nil
		payoutCacheTime = time.Time{}
		payoutCacheMu.Unlock()

		var hits int32
		orig := httpClient.Transport
		httpClient.Transport = roundTripperFunc(func(*http.Request) (*http.Response, error) {
			atomic.AddInt32(&hits, 1)
			return nil, errors.New("upstream must not be called")
		})
		defer func() { httpClient.Transport = orig }()

		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/api/refresh-payout", nil)
		r.Header.Set("Origin", "https://evil.example")
		handleRefreshPayout("jwt")(w, r)

		if w.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403, body %s", w.Code, w.Body.String())
		}
		if n := atomic.LoadInt32(&hits); n != 0 {
			t.Fatalf("upstream calls = %d, want 0", n)
		}
		payoutCacheMu.RLock()
		cached := payoutCache == nil
		payoutCacheMu.RUnlock()
		if !cached {
			t.Fatal("payout cache filled by a rejected request")
		}
	})

	t.Run("refresh-epochs", func(t *testing.T) {
		var hits int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&hits, 1)
			json.NewEncoder(w).Encode(map[string]any{})
		}))
		defer srv.Close()
		old := coordBaseURL
		coordBaseURL = srv.URL
		defer func() { coordBaseURL = old }()

		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/api/refresh-epochs", nil)
		r.Header.Set("Origin", "https://evil.example")
		handleRefreshEpochs(testDB(t), "jwt")(w, r)

		if w.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403, body %s", w.Code, w.Body.String())
		}
		if n := atomic.LoadInt32(&hits); n != 0 {
			t.Fatalf("coordinator calls = %d, want 0", n)
		}
	})
}

// The page's own bodyless POST to the same endpoints still passes the check
// and reaches the handler (which then fails on the stubbed upstream, not on
// the CSRF gate).
func TestRefreshHandlersAllowBodylessLoopbackPost(t *testing.T) {
	t.Setenv("STATS_DB", filepath.Join(t.TempDir(), "test.db"))
	db, err := openDB()
	if err != nil {
		t.Fatalf("openDB: %v", err)
	}
	defer db.Close()

	orig := httpClient.Transport
	httpClient.Transport = roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("upstream must not be called")
	})
	defer func() { httpClient.Transport = orig }()

	w := httptest.NewRecorder()
	handleRefresh("jwt", db)(w, httptest.NewRequest("POST", "/api/refresh", nil))
	if w.Code == http.StatusForbidden {
		t.Fatalf("bodyless loopback POST was refused by the CSRF gate: %s", w.Body.String())
	}
}
