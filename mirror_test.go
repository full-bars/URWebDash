package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMirrorCacheIsolationAndRewrite(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	calls := 0
	offline := false
	s := newMirrorServer()
	s.dir = t.TempDir()
	s.now = func() time.Time { return now }
	s.client.Transport = docTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Host != "ur.io" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Fatal("upstream request leaked", r)
		}
		if offline {
			return nil, errors.New("offline")
		}
		if calls == 2 {
			if r.Header.Get("If-None-Match") != "tag" {
				t.Fatal("missing etag")
			}
			return &http.Response{StatusCode: 304, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/html"}, "Etag": {"tag"}, "Set-Cookie": {"x=y"}}, Body: io.NopCloser(strings.NewReader(`<link href="/a.css"><astro-island component-url="/_astro/a.js"></astro-island><a href="/outages/report">report</a><a href="/about">about</a>`))}, nil
	})
	get := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/mirror/urio/outages", nil)
		r.Header.Set("Cookie", "secret")
		r.Header.Set("Authorization", "secret")
		s.ServeHTTP(w, r)
		return w
	}
	w := get()
	if w.Code != 200 || w.Header().Get("Set-Cookie") != "" || w.Header().Get("Content-Security-Policy") != "sandbox allow-scripts allow-popups" || w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatal(w)
	}
	for _, v := range []string{`href="/mirror/urio/a.css"`, `component-url="/mirror/urio/_astro/a.js"`, `href="/mirror/urio/outages/report"`, `href="https://ur.io/about" target="_blank"`} {
		if !strings.Contains(w.Body.String(), v) {
			t.Errorf("missing %s in %s", v, w.Body.String())
		}
	}
	get()
	if calls != 1 {
		t.Fatal(calls)
	}
	now = now.Add(time.Hour)
	get()
	if calls != 2 {
		t.Fatal(calls)
	}
	now = now.Add(time.Hour)
	offline = true
	w = get()
	if w.Header().Get("X-Mirror-Stale") != "true" || w.Code != 200 {
		t.Fatal(w)
	}
}
func TestMirrorRejectsUnsafeRequests(t *testing.T) {
	s := newMirrorServer()
	for _, tc := range []struct{ method, url string }{{"POST", "/mirror/urio/outages"}, {"GET", "/mirror/evil/path"}, {"GET", "/mirror/urio/a/../b"}} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(tc.method, tc.url, nil))
		if w.Code < 400 || w.Header().Get("Content-Security-Policy") != "sandbox allow-scripts allow-popups" {
			t.Fatalf("%+v: %d", tc, w.Code)
		}
	}
}

func TestSandboxOriginCannotPost(t *testing.T) {
	db := testDB(t)
	handlers := map[string]http.HandlerFunc{
		"/api/refresh":         handleRefresh("token", db),
		"/api/refresh-payout":  handleRefreshPayout("token"),
		"/api/refresh-epochs":  handleRefreshEpochs(db, "token"),
		"/api/webhook":         handleWebhook,
		"/api/webhook-test":    handleWebhookTest,
		"/api/spike-threshold": handleSpikeThreshold,
		"/api/webhook-style":   handleWebhookStyle,
		"/api/timezone":        handleTimezone,
	}
	for p, h := range handlers {
		t.Run(p, func(t *testing.T) {
			r := httptest.NewRequest("POST", p, strings.NewReader(`{}`))
			r.Header.Set("Origin", "null")
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h(w, r)
			if w.Code != http.StatusForbidden {
				t.Fatalf("status %d: %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestMirrorCSSAndRedirectPolicy(t *testing.T) {
	s := newMirrorServer()
	s.dir = t.TempDir()
	s.client.Transport = docTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/css"}}, Body: io.NopCloser(strings.NewReader(`a{background:url('/images/a.png')}@font-face{src:url(https://ur.io/fonts/a.woff2)}`))}, nil
	})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("GET", "/mirror/urio/a.css", nil))
	if !strings.Contains(w.Body.String(), "/mirror/urio/images/a.png") || !strings.Contains(w.Body.String(), "/mirror/urio/fonts/a.woff2") {
		t.Fatal(w.Body.String())
	}
	prev := httptest.NewRequest("GET", "https://ur.io/a", nil)
	off := httptest.NewRequest("GET", "https://evil.example/a", nil)
	if s.client.CheckRedirect(off, []*http.Request{prev}) != http.ErrUseLastResponse {
		t.Fatal("external redirect allowed")
	}
}
