package main

import (
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type docTransport func(*http.Request) (*http.Response, error)

func (f docTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestDocumentCacheAndStaleDisk(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	calls := 0
	fail := false
	c := newDocumentCache("https://ur.io/outages.md", "test")
	c.path = filepath.Join(t.TempDir(), "cache.json")
	c.now = func() time.Time { return now }
	c.client.Transport = docTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if fail {
			return nil, errors.New("offline")
		}
		if calls == 2 {
			if r.Header.Get("If-None-Match") != "tag" {
				t.Fatal("missing ETag")
			}
			return &http.Response{StatusCode: 304, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("# Outages")), Header: http.Header{"Etag": []string{"tag"}}}, nil
	})
	if d, e := c.get(); e != nil || d.Text != "# Outages" {
		t.Fatalf("%+v %v", d, e)
	}
	if _, e := c.get(); e != nil || calls != 1 {
		t.Fatal("cache miss", e, calls)
	}
	now = now.Add(time.Hour)
	if _, e := c.get(); e != nil || calls != 2 {
		t.Fatal("304", e, calls)
	}
	now = now.Add(time.Hour)
	fail = true
	d, e := c.get()
	if e != nil || !d.Stale {
		t.Fatal("stale", d, e)
	}
	c2 := newDocumentCache(c.url, "test")
	c2.path = c.path
	c2.now = c.now
	c2.client = c.client
	d, e = c2.get()
	if e != nil || !d.Stale || d.Text != "# Outages" {
		t.Fatal("disk fallback", d, e)
	}
}
