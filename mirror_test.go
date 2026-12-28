package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type docTransport func(*http.Request) (*http.Response, error)

func (f docTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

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
	s.client.Transport = docTransport(func(*http.Request) (*http.Response, error) {
		t.Error("invalid request reached upstream")
		return nil, errors.New("unexpected")
	})
	for _, tc := range []struct {
		method, target string
		status         int
	}{{"POST", "/mirror/urio/outages", 405}, {"GET", "/mirror/evil/path", 400}, {"GET", "/mirror/urio/a/../b", 400}, {"GET", "/mirror/urio/a?" + strings.Repeat("x", 1025), 400}} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(tc.method, tc.target, nil))
		if w.Code != tc.status || w.Header().Get("Content-Security-Policy") != "sandbox allow-scripts allow-popups" {
			t.Fatalf("%+v: %d", tc, w.Code)
		}
	}
}

func TestMirrorCacheBounds(t *testing.T) {
	s := newMirrorServer()
	s.dir = t.TempDir()
	s.client.Transport = docTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/plain"}}, Body: io.NopCloser(strings.NewReader(strings.Repeat("x", 1024)))}, nil
	})
	for i := 0; i < mirrorCacheEntries+10; i++ {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("GET", fmt.Sprintf("/mirror/urio/a?x=%d", i), nil))
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
	}
	files, err := os.ReadDir(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	var size int64
	for _, f := range files {
		info, err := f.Info()
		if err != nil {
			t.Fatal(err)
		}
		size += info.Size()
	}
	if len(files) > mirrorCacheEntries || size > mirrorCacheBytes {
		t.Fatalf("cache: %d entries %d bytes", len(files), size)
	}
}

func TestMirrorConcurrentKeysAndFailureBackoff(t *testing.T) {
	s := newMirrorServer()
	s.dir = t.TempDir()
	entered := make(chan struct{})
	release := make(chan struct{})
	calls := 0
	s.client.Transport = docTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/slow" {
			close(entered)
			<-release
			return nil, errors.New("offline")
		}
		calls++
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/plain"}}, Body: io.NopCloser(strings.NewReader("ok"))}, nil
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/mirror/urio/slow", nil))
	}()
	<-entered
	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("GET", "/mirror/urio/fast", nil))
	if w.Code != 200 || calls != 1 {
		t.Fatal("other key blocked or failed")
	}
	close(release)
	<-done
	w = httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest("GET", "/mirror/urio/slow", nil))
	if w.Code != 502 {
		t.Fatal(w.Code)
	}
}

func TestMirrorLinksFinalBaseAndFragments(t *testing.T) {
	base, _ := url.Parse("https://ur.io/reports/new/")
	b, err := rewriteHTML([]byte(`<a href="/outages">index</a><a href="/outages/a#time%20line">report</a><a href="#local">local</a><link href="asset.css">`), "ur.io", "/mirror/urio", base, time.Unix(0, 0), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`href="/mirror/urio/outages"`, `href="/mirror/urio/outages/a#time%20line"`, `href="#local"`, `href="/mirror/urio/reports/new/asset.css"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %s: %s", want, b)
		}
	}
}

func TestSandboxOriginCannotPost(t *testing.T) {
	db := testDB(t)
	handlers := map[string]http.HandlerFunc{
		"/api/refresh":             handleRefresh("token", db),
		"/api/refresh-payout":      handleRefreshPayout("token"),
		"/api/refresh-epochs":      handleRefreshEpochs(db, "token"),
		"/api/webhook":             handleWebhook,
		"/api/webhook-test":        handleWebhookTest,
		"/api/spike-threshold":     handleSpikeThreshold,
		"/api/webhook-style":       handleWebhookStyle,
		"/api/webhook-payout-here": handleWebhookPayoutHere,
		"/api/timezone":            handleTimezone,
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

func TestDashboardBoundaryRejectsOpaqueOrigin(t *testing.T) {
	touched := false
	dashboard := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { touched = true })
	mirror := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	h := dashboardBoundary(dashboard, mirror)
	for _, method := range []string{"GET", "POST"} {
		r := httptest.NewRequest(method, "/api/price-archive", nil)
		r.Header.Set("Origin", "null")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 403 || touched {
			t.Fatal("opaque origin reached dashboard", method, w.Code)
		}
	}
	r := httptest.NewRequest("GET", "/mirror/urio/a", nil)
	r.Header.Set("Origin", "null")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 204 {
		t.Fatal(w.Code)
	}
}

func TestMirrorRedirectBasePersistsOnCacheAndRevalidation(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := newMirrorServer()
	s.dir = t.TempDir()
	s.now = func() time.Time { return now }
	calls := 0
	s.client.Transport = docTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Path == "/old" {
			return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"/reports/new/"}}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
		}
		if r.Header.Get("If-None-Match") == "tag" {
			return &http.Response{StatusCode: 304, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/html"}, "Etag": {"tag"}}, Body: io.NopCloser(strings.NewReader(`<link href="asset.css">`)), Request: r}, nil
	})
	for i := 0; i < 3; i++ {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("GET", "/mirror/urio/old", nil))
		if w.Code != 200 || !strings.Contains(w.Body.String(), "/mirror/urio/reports/new/asset.css") {
			t.Fatal(w.Code, w.Body.String())
		}
		if i == 1 {
			now = now.Add(time.Hour)
		}
	}
	if calls != 4 {
		t.Fatal("redirect and conditional request count", calls)
	}
}

func TestMirrorStaleFailureBackoff(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := newMirrorServer()
	s.dir = t.TempDir()
	s.now = func() time.Time { return now }
	calls := 0
	s.client.Transport = docTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls > 1 {
			return nil, errors.New("offline")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/plain"}}, Body: io.NopCloser(strings.NewReader("cached"))}, nil
	})
	get := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest("GET", "/mirror/urio/a", nil))
		return w
	}
	get()
	now = now.Add(time.Hour)
	for i := 0; i < 3; i++ {
		w := get()
		if w.Code != 200 || w.Body.String() != "cached" || w.Header().Get("X-Mirror-Stale") != "true" {
			t.Fatal(w)
		}
	}
	if calls != 2 {
		t.Fatal("failure retried during backoff", calls)
	}
}

func TestMirrorCacheTotalSizeEvicts(t *testing.T) {
	s := newMirrorServer()
	s.dir = t.TempDir()
	for i := 0; i < 8; i++ {
		f, err := os.Create(filepath.Join(s.dir, fmt.Sprintf("%d.json", i)))
		if err != nil {
			t.Fatal(err)
		}
		if err = f.Truncate(8 << 20); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	s.persistEntry(filepath.Join(s.dir, "new.json"), mirrorEntry{Body: []byte("ok"), Fetched: time.Now()})
	files, err := os.ReadDir(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	var size int64
	for _, f := range files {
		info, e := f.Info()
		if e != nil {
			t.Fatal(e)
		}
		size += info.Size()
	}
	if size > mirrorCacheBytes || len(files) != 8 {
		t.Fatal(len(files), size)
	}
}
