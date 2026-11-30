package main

// Regression tests for the PR 50 CodeRabbit findings on the Taostats history
// reads: the SN25 window read and the TAO/USD history read share one endpoint,
// so a Retry-After either path got must stop the other before it reserves a
// request, and the wait starts when the response arrives rather than when the
// read started; a page with no point list is a failed read, not the end of the
// window; and a full page with no pagination object is not an end either.

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The SN25 window read and the TAO/USD history read ask one endpoint: a
// Retry-After either path got must stop the other before it reserves a request,
// and neither may send a second request inside the wait.
func TestTaostatsRateLimitIsSharedBetweenBothHistoryPaths(t *testing.T) {
	taostatsRateForgetAll()
	t.Cleanup(taostatsRateForgetAll)
	restCooldowns.reset()
	t.Cleanup(restCooldowns.reset)
	now := time.Unix(1_700_100_000, 0)
	step := int64(3600)
	w := fillWindow{TF: "1h", Step: step, From: now.Unix() - 2*step, To: now.Unix() - step}
	/* the wait is measured from the arrival: this test answers at once */
	oldResp := taostatsResponseNow
	taostatsResponseNow = func(time.Time) time.Time { return now }
	t.Cleanup(func() { taostatsResponseNow = oldResp })
	var hits, asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		rw.Header().Set("Retry-After", "120")
		rw.WriteHeader(http.StatusTooManyRequests)
		_, _ = rw.Write([]byte(`{"message":"Too Many Requests"}`))
	}))
	t.Cleanup(srv.Close)
	oldPools, oldPrice := taostatsPoolsURL, taostatsPriceURL
	taostatsPoolsURL, taostatsPriceURL = srv.URL+"/pools", srv.URL+"/price"
	t.Cleanup(func() { taostatsPoolsURL, taostatsPriceURL = oldPools, oldPrice })
	missing := []int64{now.Unix() - 4*step, now.Unix() - 3*step}
	ask := func() error { asked.Add(1); return nil }

	/* the SN25 window read takes the 429 first */
	if _, err := fetchTaostatsWindow(srv.Client(), "k", w, ask, now); err == nil {
		t.Fatal("the pool 429 was not reported")
	}
	if hits.Load() != 1 || asked.Load() != 1 {
		t.Fatalf("hits %d asks %d, want one refused request", hits.Load(), asked.Load())
	}
	/* the TAO/USD history read shares the host: no request, and its caller
	   sees the same wait instead of a silent skip */
	_, _, err := fetchTaostatsTaoWindow(srv.Client(), "k", "1h", step, missing, now, ask)
	var rl *restRateLimitedError
	if !errors.As(err, &rl) {
		t.Fatalf("tao history err = %v, want the shared host cooldown", err)
	}
	if hits.Load() != 1 || asked.Load() != 1 {
		t.Fatalf("hits %d asks %d, want no request inside the shared cooldown", hits.Load(), asked.Load())
	}
	if got := rl.Until.Sub(now); got != 120*time.Second {
		t.Fatalf("cooldown = %s, want the 120s Retry-After", got)
	}

	/* the reverse direction: a 429 on the TAO/USD read stops the SN25 window */
	restCooldowns.reset()
	if _, _, err := fetchTaostatsTaoWindow(srv.Client(), "k", "1h", step, missing, now, ask); err == nil {
		t.Fatal("the tao price 429 was not reported")
	}
	if hits.Load() != 2 || asked.Load() != 2 {
		t.Fatalf("hits %d asks %d, want the tao history request refused", hits.Load(), asked.Load())
	}
	if _, err := fetchTaostatsWindow(srv.Client(), "k", w, ask, now); err == nil {
		t.Fatal("the pool read inside the shared cooldown was not refused")
	}
	if hits.Load() != 2 || asked.Load() != 2 {
		t.Fatalf("hits %d asks %d, want no request inside the shared cooldown", hits.Load(), asked.Load())
	}
}

// A full page followed by a 200 with no point list is a failed read, not the
// end of the window: the pages already fetched must not be marked complete.
func TestTaostatsRatePagesRejectAMissingPointList(t *testing.T) {
	taostatsRateForgetAll()
	t.Cleanup(taostatsRateForgetAll)
	now := time.Unix(1_700_100_000, 0)
	base := (now.Unix()/3600)*3600 - 5*3600
	windowEnd := base + 86399 + int64(taostatsRateMaxSkew/time.Second)
	var pages atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		pages.Add(1)
		if page > 1 {
			_, _ = w.Write([]byte(`{"data":null}`))
			return
		}
		var rows []string
		for i := 0; i < taostatsLimit; i++ {
			created := time.Unix(base-int64(taostatsLimit-1-i)*60, 0).UTC().Format(time.RFC3339)
			rows = append(rows, fmt.Sprintf(`{"created_at":%q,"price":"2.0"}`, created))
		}
		_, _ = w.Write([]byte(`{"data":[` + strings.Join(rows, ",") + `],"pagination":{"next_page":2}}`))
	}))
	t.Cleanup(srv.Close)
	oldPrice := taostatsPriceURL
	taostatsPriceURL = srv.URL + "/price"
	t.Cleanup(func() { taostatsPriceURL = oldPrice })

	_, err := taostatsRatePages(srv.Client(), "k", url.Values{}, "1h",
		taostatsRateStart{from: base, to: windowEnd, page: 1}, func() error { return nil }, now)
	if err == nil || !strings.Contains(err.Error(), "no point list") {
		t.Fatalf("err = %v, want a missing point list", err)
	}
	if pages.Load() != 2 {
		t.Fatalf("pages asked = %d, want the failed second page read", pages.Load())
	}
}

// A full page with no pagination object may be cut before the window does: the
// next page is asked, and a closer point there prices the sample.
func TestTaostatsRatePagesAskPastAFullPageWithoutPagination(t *testing.T) {
	taostatsRateForgetAll()
	t.Cleanup(taostatsRateForgetAll)
	now := time.Unix(1_700_100_000, 0)
	step := int64(86400)
	base := (now.Unix()/step)*step - 2*step
	sample := base + 2400 /* 40 minutes into the slot */
	w := fillWindow{TF: "1d", Step: step, From: base, To: base}
	pools := fmt.Sprintf(`{"data":[{"timestamp":%q,"price":"10.0"}]}`,
		time.Unix(sample, 0).UTC().Format(time.RFC3339))
	first := base - int64(taostatsLimit-1)*3600
	var pages atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/price") {
			_, _ = rw.Write([]byte(pools))
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		pages.Add(1)
		if page > 1 {
			/* the closer point, 20 minutes after the sample */
			_, _ = rw.Write([]byte(fmt.Sprintf(`{"data":[{"created_at":%q,"price":"500"}]}`,
				time.Unix(base+3600, 0).UTC().Format(time.RFC3339))))
			return
		}
		/* a full page that ends 40 minutes before the sample, with no
		   pagination object to say whether the window continues */
		var rows []string
		for i := 0; i < taostatsLimit; i++ {
			created := time.Unix(first+int64(i)*3600, 0).UTC().Format(time.RFC3339)
			rows = append(rows, fmt.Sprintf(`{"created_at":%q,"price":"400"}`, created))
		}
		_, _ = rw.Write([]byte(`{"data":[` + strings.Join(rows, ",") + `]}`))
	}))
	t.Cleanup(srv.Close)
	oldPools, oldPrice := taostatsPoolsURL, taostatsPriceURL
	taostatsPoolsURL, taostatsPriceURL = srv.URL+"/pools", srv.URL+"/price"
	t.Cleanup(func() { taostatsPoolsURL, taostatsPriceURL = oldPools, oldPrice })

	res, err := fetchTaostatsWindow(srv.Client(), "k", w, func() error { return nil }, now)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if pages.Load() != 2 {
		t.Fatalf("price pages asked = %d, want the page after the full one", pages.Load())
	}
	if len(res.Candles) != 1 || res.Candles[0].T != base || math.Abs(res.Candles[0].Close-5000) > 1e-9 {
		t.Fatalf("candles %+v, want the closer point of the second page to price the slot", res.Candles)
	}
}

// An explicit terminal page still ends the read, and a page the server repeats
// instead of moving on cannot reach the window end: the slot stays pending.
func TestTaostatsRatePagesTerminalPageAndRepeatedPage(t *testing.T) {
	taostatsRateForgetAll()
	t.Cleanup(taostatsRateForgetAll)
	now := time.Unix(1_700_100_000, 0)
	step := int64(86400)
	base := (now.Unix()/step)*step - 2*step
	sample := base + 2400
	w := fillWindow{TF: "1d", Step: step, From: base, To: base}
	pools := fmt.Sprintf(`{"data":[{"timestamp":%q,"price":"10.0"}]}`,
		time.Unix(sample, 0).UTC().Format(time.RFC3339))
	first := base - int64(taostatsLimit-1)*3600
	var rows []string
	for i := 0; i < taostatsLimit; i++ {
		created := time.Unix(first+int64(i)*3600, 0).UTC().Format(time.RFC3339)
		rows = append(rows, fmt.Sprintf(`{"created_at":%q,"price":"400"}`, created))
	}
	full := `{"data":[` + strings.Join(rows, ",") + `]`
	for _, tc := range []struct {
		name  string
		page  string
		wantC float64
		wantP bool
	}{
		{"explicit terminal page", full + `,"pagination":{"next_page":null}}`, 4000, false},
		{"repeated page", full + `}`, 0, true},
		{"repeated page with a cursor", full + `,"pagination":{"next_page":2}}`, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var pages atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				if !strings.Contains(r.URL.Path, "/price") {
					_, _ = rw.Write([]byte(pools))
					return
				}
				pages.Add(1)
				_, _ = rw.Write([]byte(tc.page))
			}))
			t.Cleanup(srv.Close)
			oldPools, oldPrice := taostatsPoolsURL, taostatsPriceURL
			taostatsPoolsURL, taostatsPriceURL = srv.URL+"/pools", srv.URL+"/price"
			t.Cleanup(func() { taostatsPoolsURL, taostatsPriceURL = oldPools, oldPrice })

			res, err := fetchTaostatsWindow(srv.Client(), "k", w, func() error { return nil }, now)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if tc.wantP {
				if len(res.Candles) != 0 || len(res.Pending) != 1 || res.Pending[0] != base {
					t.Fatalf("candles %+v pending %v, want the slot open", res.Candles, res.Pending)
				}
				if pages.Load() != 2 {
					t.Fatalf("pages asked = %d, want the repeat seen once", pages.Load())
				}
				return
			}
			if pages.Load() != 1 {
				t.Fatalf("pages asked = %d, want the terminal page to end the read", pages.Load())
			}
			if len(res.Candles) != 1 || res.Candles[0].T != base || math.Abs(res.Candles[0].Close-tc.wantC) > 1e-9 {
				t.Fatalf("candles %+v, want the first page's point to price the slot", res.Candles)
			}
		})
	}
}

// A Retry-After a later page asks for starts when that page answers, not when
// the window read started: the other history path must stay parked for the
// whole wait, and the host is free once it has run out.
func TestTaostatsRetryAfterStartsWhenTheResponseArrives(t *testing.T) {
	taostatsRateForgetAll()
	t.Cleanup(taostatsRateForgetAll)
	restCooldowns.reset()
	t.Cleanup(restCooldowns.reset)
	readStart := time.Unix(1_700_100_000, 0)
	/* the page answers thirty seconds into the read */
	arrived := readStart.Add(30 * time.Second)
	oldResp := taostatsResponseNow
	taostatsResponseNow = func(time.Time) time.Time { return arrived }
	t.Cleanup(func() { taostatsResponseNow = oldResp })
	var hits, asked atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		rw.Header().Set("Retry-After", "120")
		rw.WriteHeader(http.StatusTooManyRequests)
		_, _ = rw.Write([]byte(`{"message":"Too Many Requests"}`))
	}))
	t.Cleanup(srv.Close)
	oldPools, oldPrice := taostatsPoolsURL, taostatsPriceURL
	taostatsPoolsURL, taostatsPriceURL = srv.URL+"/pools", srv.URL+"/price"
	t.Cleanup(func() { taostatsPoolsURL, taostatsPriceURL = oldPools, oldPrice })
	step := int64(3600)
	w := fillWindow{TF: "1h", Step: step, From: readStart.Unix() - 2*step, To: readStart.Unix() - step}
	ask := func() error { asked.Add(1); return nil }
	if _, err := fetchTaostatsWindow(srv.Client(), "k", w, ask, readStart); err == nil {
		t.Fatal("the 429 was not reported")
	}
	host := restHost(srv.URL)
	/* 119 seconds after the response the 120 second wait still holds, which it
	   would not if the wait had started with the read thirty seconds earlier */
	if until, blocked := restCooldowns.blocked(host, arrived.Add(119*time.Second)); !blocked || !until.Equal(arrived.Add(120*time.Second)) {
		t.Fatalf("cooldown until %s (blocked %v), want the response's 120s wait", until, blocked)
	}
	/* the other history path cannot send inside the wait */
	missing := []int64{readStart.Unix() - 4*step}
	_, _, err := fetchTaostatsTaoWindow(srv.Client(), "k", "1h", step, missing, arrived.Add(119*time.Second), ask)
	var rl *restRateLimitedError
	if !errors.As(err, &rl) {
		t.Fatalf("tao history err = %v, want the shared host wait", err)
	}
	if hits.Load() != 1 || asked.Load() != 1 {
		t.Fatalf("hits %d asks %d, want no request inside the wait", hits.Load(), asked.Load())
	}
	/* and the host is free once the wait has run out */
	if _, blocked := restCooldowns.blocked(host, arrived.Add(120*time.Second)); blocked {
		t.Fatal("the cooldown outlived the wait the response asked for")
	}
}
