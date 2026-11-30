package main

// Regression tests for the PR 50 CodeRabbit finding on the Taostats pool
// sample read: a 200 without a sample list is a failed read, not a window that
// had no samples. Only an explicit empty list is a real empty answer.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestFetchTaostatsWindowRejectsMissingSampleList(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		wantNoList bool
	}{
		{"null data", `{"data":null}`, true},
		{"no data field", `{"pagination":{"next_page":2}}`, true},
		{"data is an object", `{"data":{"price":"1.0"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rates int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/price") {
					atomic.AddInt32(&rates, 1)
					_, _ = w.Write([]byte(`{"data":[]}`))
					return
				}
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			oldPools, oldRates := taostatsPoolsURL, taostatsPriceURL
			taostatsPoolsURL, taostatsPriceURL = srv.URL+"/pools", srv.URL+"/price"
			t.Cleanup(func() { taostatsPoolsURL, taostatsPriceURL = oldPools, oldRates })

			now := time.Unix(1_700_100_000, 0)
			w := fillWindow{TF: "1h", Step: 3600, From: now.Unix() - 3600, To: now.Unix() - 3600}
			_, err := fetchTaostatsWindow(srv.Client(), "k", w, func() error { return nil }, now)
			if err == nil {
				t.Fatalf("%s reached the filler as a successful empty answer", tc.body)
			}
			if tc.wantNoList && !strings.Contains(err.Error(), "no sample list") {
				t.Fatalf("err = %v, want a missing sample list for %s", err, tc.body)
			}
			if n := atomic.LoadInt32(&rates); n != 0 {
				t.Fatalf("the TAO/USD request was sent %d times for a failed read", n)
			}
		})
	}
}

func TestFetchTaostatsWindowAcceptsAnExplicitEmptySampleList(t *testing.T) {
	var rates int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/price") {
			atomic.AddInt32(&rates, 1)
			_, _ = w.Write([]byte(`{"data":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer srv.Close()
	oldPools, oldRates := taostatsPoolsURL, taostatsPriceURL
	taostatsPoolsURL, taostatsPriceURL = srv.URL+"/pools", srv.URL+"/price"
	t.Cleanup(func() { taostatsPoolsURL, taostatsPriceURL = oldPools, oldRates })

	now := time.Unix(1_700_100_000, 0)
	w := fillWindow{TF: "1h", Step: 3600, From: now.Unix() - 3600, To: now.Unix() - 3600}
	res, err := fetchTaostatsWindow(srv.Client(), "k", w, func() error { return nil }, now)
	if err != nil {
		t.Fatalf("an explicit empty list is a real answer: %v", err)
	}
	if len(res.Candles) != 0 || len(res.Pending) != 0 {
		t.Fatalf("result = %+v, want an empty answer", res)
	}
	if n := atomic.LoadInt32(&rates); n != 0 {
		t.Fatalf("the TAO/USD request was sent %d times for an empty window", n)
	}
}
