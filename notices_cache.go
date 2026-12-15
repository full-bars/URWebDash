package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// documentCache stores only the last successful response. Requests are serialized
// so opening several tabs cannot stampede the remote server.
type documentCache struct {
	convert     func(string) (string, error)
	mu          sync.Mutex
	url, path   string
	client      *http.Client
	now         func() time.Time
	doc         cachedDocument
	loaded      bool
	nextAttempt time.Time
}
type cachedDocument struct {
	Text    string    `json:"text"`
	ETag    string    `json:"etag,omitempty"`
	Fetched time.Time `json:"fetched"`
	Stale   bool      `json:"stale"`
}

func newDocumentCache(url, name string) *documentCache {
	return &documentCache{url: url, path: filepath.Join(stateDir(), name), now: time.Now, client: &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 || req.URL.Scheme != "https" || req.URL.Host != via[0].URL.Host {
			return http.ErrUseLastResponse
		}
		return nil
	}}}
}
func (c *documentCache) get() (cachedDocument, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.loaded {
		c.loaded = true
		if b, err := os.ReadFile(c.path); err == nil && len(b) <= 2<<20 {
			_ = json.Unmarshal(b, &c.doc)
		}
	}
	now := c.now()
	if now.Before(c.nextAttempt) && c.doc.Text == "" {
		return cachedDocument{}, errors.New("source temporarily unavailable")
	}
	if now.Before(c.nextAttempt) || (!c.doc.Stale && !c.doc.Fetched.IsZero() && now.Sub(c.doc.Fetched) < 30*time.Minute) {
		if c.doc.Text != "" {
			return c.doc, nil
		}
	}
	req, err := http.NewRequest(http.MethodGet, c.url, nil)
	if err == nil {
		if c.doc.ETag != "" {
			req.Header.Set("If-None-Match", c.doc.ETag)
		}
		var resp *http.Response
		resp, err = c.client.Do(req)
		if err == nil {
			defer resp.Body.Close()
			switch resp.StatusCode {
			case http.StatusNotModified:
				if c.doc.Text == "" {
					err = fmt.Errorf("empty cache for 304")
				} else {
					c.doc.Fetched = now
					c.doc.Stale = false
				}
			case http.StatusOK:
				var b []byte
				b, err = io.ReadAll(io.LimitReader(resp.Body, (2<<20)+1))
				if err == nil && (len(b) > 2<<20 || len(b) == 0) {
					err = fmt.Errorf("invalid document size")
				}
				if err == nil && c.convert != nil {
					var converted string
					converted, err = c.convert(string(b))
					b = []byte(converted)
				}
				if err == nil {
					c.doc = cachedDocument{Text: string(b), ETag: resp.Header.Get("ETag"), Fetched: now}
				}
			default:
				err = fmt.Errorf("source returned %s", resp.Status)
			}
		}
	}
	if err != nil {
		c.nextAttempt = now.Add(15 * time.Minute)
		if c.doc.Text == "" {
			return cachedDocument{}, err
		}
		c.doc.Stale = true
		return c.doc, nil
	}
	c.nextAttempt = time.Time{}
	if b, e := json.Marshal(c.doc); e == nil {
		if os.MkdirAll(filepath.Dir(c.path), 0700) == nil {
			tmp, e := os.CreateTemp(filepath.Dir(c.path), ".document-*")
			if e == nil {
				name := tmp.Name()
				if _, e = tmp.Write(b); e == nil {
					e = tmp.Close()
					if e == nil {
						e = os.Rename(name, c.path)
					}
				} else {
					_ = tmp.Close()
				}
				if e != nil {
					_ = os.Remove(name)
				}
			}
		}
	}
	return c.doc, nil
}
func (c *documentCache) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	d, err := c.get()
	if err != nil {
		http.Error(w, "Source unavailable", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(d)
}
