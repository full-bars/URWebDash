package main

// Regression tests for the PR 50 CodeRabbit findings on the Taostats page
// loop: a later page's failure keeps the buckets the earlier pages completed,
// and a bucket larger than one minute's budget resumes where it stopped
// instead of restarting at page 1.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

/* taostatsPageServer answers page N of a fixed window with chunk rows */
type taostatsPageServer struct {
	t      *testing.T
	total  int
	at     func(i int) int64 /* created_at of row i */
	pages  []int
	bounds [][2]string  /* timestamp_start and timestamp_end of each request */
	refuse map[int]bool /* page -> answer 429 */
}

func (s *taostatsPageServer) serve(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	s.pages = append(s.pages, page)
	s.bounds = append(s.bounds, [2]string{
		r.URL.Query().Get("timestamp_start"), r.URL.Query().Get("timestamp_end"),
	})
	if s.refuse[page] {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":"rate limited"}`))
		return
	}
	start := (page - 1) * taostatsLimit
	end := start + taostatsLimit
	if end > s.total {
		end = s.total
	}
	var rows []map[string]string
	for i := start; i < end; i++ {
		rows = append(rows, map[string]string{
			"created_at": time.Unix(s.at(i), 0).UTC().Format(time.RFC3339),
			"price":      "1.25",
		})
	}
	body := map[string]any{"data": rows}
	if end < s.total {
		next := page + 1
		body["pagination"] = map[string]any{"next_page": next}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		s.t.Fatal(err)
	}
	_, _ = w.Write(raw)
}

func newTaostatsPageServer(t *testing.T, total int, at func(int) int64, refuse map[int]bool) (*taostatsPageServer, *httptest.Server) {
	s := &taostatsPageServer{t: t, total: total, at: at, refuse: refuse}
	srv := httptest.NewServer(http.HandlerFunc(s.serve))
	old := taostatsPriceURL
	taostatsPriceURL = srv.URL
	t.Cleanup(func() {
		taostatsPriceURL = old
		srv.Close()
	})
	return s, srv
}

// A 429 on a later page must not throw away the buckets the first page already
// completed: they are returned with the error, and the cut-off newest bucket
// stays out.
func TestTaostatsKeepsCompleteBucketsWhenALaterPageFails(t *testing.T) {
	restCooldowns.reset()
	taostatsForgetPage("30m")
	t.Cleanup(func() {
		restCooldowns.reset()
		taostatsForgetPage("30m")
	})
	const step = int64(1800)
	now := time.Unix(1_700_100_000, 0) /* exactly a 30m boundary */
	slotA, slotB := now.Unix()-7200, now.Unix()-3600
	/* page 1: 150 rows in bucket A, then 50 in bucket B, so B is cut mid-slot */
	at := func(i int) int64 {
		if i < 150 {
			return slotA + int64(i)
		}
		return slotB + int64(i-150)
	}
	_, srv := newTaostatsPageServer(t, taostatsLimit+10, at, map[int]bool{2: true})
	missing := []int64{slotA, slotB}

	got, _, err := fetchTaostatsTaoWindow(srv.Client(), "k", "30m", step, missing, now,
		func() error { return nil })
	if err == nil {
		t.Fatal("a 429 on page 2 was swallowed")
	}
	var fe *sourceFetchError
	if !errors.As(err, &fe) || fe.Status != http.StatusTooManyRequests {
		t.Fatalf("err = %v, want the 429 fetch error", err)
	}
	if len(got) != 1 || got[0].T != slotA {
		t.Fatalf("returned %+v, want only the completed bucket %d", got, slotA)
	}
	for _, c := range got {
		if c.T == slotB {
			t.Fatalf("the cut-off bucket %d was stored as a closed price", slotB)
		}
	}
}

// A bucket wider than a minute's budget must resume on the next fill, not ask
// page 1 again forever: the saved page and the rows already paid for are kept.
func TestTaostatsPagingResumesAfterTheBudgetRefills(t *testing.T) {
	restCooldowns.reset()
	taostatsForgetPage("30m")
	t.Cleanup(func() {
		restCooldowns.reset()
		taostatsForgetPage("30m")
	})
	const step = int64(1800)
	now := time.Unix(1_700_100_000, 0)
	slot := now.Unix() - 1800
	/* three pages of samples, all inside one 30-minute bucket */
	s, srv := newTaostatsPageServer(t, 2*taostatsLimit+60, func(i int) int64 {
		return slot + int64(i)
	}, nil)
	missing := []int64{slot}
	var budget int
	admit := func() error {
		if budget <= 0 {
			return errTaoBudgetExhausted
		}
		budget--
		return nil
	}

	/* two pages a minute: the third is refused before it is sent */
	budget = 2
	first, _, err := fetchTaostatsTaoWindow(srv.Client(), "k", "30m", step, missing, now, admit)
	if err != nil {
		t.Fatalf("first fill: %v", err)
	}
	if len(first) != 0 {
		t.Fatalf("an incomplete bucket was returned by the first fill: %+v", first)
	}
	if len(s.pages) != 2 || s.pages[0] != 1 || s.pages[1] != 2 {
		t.Fatalf("first fill asked pages %v, want 1 and 2", s.pages)
	}

	/* the budget refills: the fill resumes at page 3 and completes the bucket */
	budget = 3
	second, _, err := fetchTaostatsTaoWindow(srv.Client(), "k", "30m", step, missing, now, admit)
	if err != nil {
		t.Fatalf("second fill: %v", err)
	}
	if len(s.pages) != 3 || s.pages[2] != 3 {
		t.Fatalf("the resumed fill asked pages %v, want page 3 next and no page-1 restart", s.pages)
	}
	if len(second) != 1 || second[0].T != slot {
		t.Fatalf("second fill returned %+v, want the completed bucket %d", second, slot)
	}
	if !strings.EqualFold(second[0].Source, sourceTaostats) {
		t.Fatalf("source = %q", second[0].Source)
	}
}

// A page that reports another page follows but does not advance the cursor is
// a malformed answer, not the end of the window: the read stops with an error,
// the buckets the earlier pages completed are returned, and the place is kept
// so the next fill resumes at the page that stalled.
func TestTaostatsTaoPageThatDoesNotAdvanceIsRejected(t *testing.T) {
	restCooldowns.reset()
	taostatsForgetPage("30m")
	t.Cleanup(func() {
		restCooldowns.reset()
		taostatsForgetPage("30m")
	})
	const step = int64(1800)
	now := time.Unix(1_700_100_000, 0) /* exactly a 30m boundary */
	slotA, slotB, slotD := now.Unix()-3*step, now.Unix()-2*step, now.Unix()-step
	var pages atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		pages.Add(1)
		var rows []string
		at := func(n int) int64 {
			switch {
			case page > 1:
				/* the stalled page jumps to the newest bucket: trusting it
				   would make the bucket page 1 cut look complete */
				return slotD + int64(n)
			case n < 150:
				return slotA + int64(n)
			default:
				return slotB + int64(n-150)
			}
		}
		for i := 0; i < taostatsLimit; i++ {
			rows = append(rows, fmt.Sprintf(`{"created_at":%q,"price":"2.0"}`,
				time.Unix(at(i), 0).UTC().Format(time.RFC3339)))
		}
		/* every page says page 2 follows, so page 2 cannot advance */
		_, _ = w.Write([]byte(`{"data":[` + strings.Join(rows, ",") + `],"pagination":{"next_page":2}}`))
	}))
	t.Cleanup(srv.Close)
	old := taostatsPriceURL
	taostatsPriceURL = srv.URL
	t.Cleanup(func() { taostatsPriceURL = old })

	got, _, err := fetchTaostatsTaoWindow(srv.Client(), "k", "30m", step, []int64{slotA, slotB, slotD}, now,
		func() error { return nil })
	if err == nil || !strings.Contains(err.Error(), "does not advance") {
		t.Fatalf("err = %v, want the stalled cursor named", err)
	}
	if pages.Load() != 2 {
		t.Fatalf("pages asked = %d, want the stalled page read once", pages.Load())
	}
	/* the stalled page is not trusted: only the bucket page 1 completed is
	   kept, and the bucket it cut stays out */
	if len(got) != 1 || got[0].T != slotA {
		t.Fatalf("returned %+v, want only the completed bucket %d", got, slotA)
	}
	/* the place is kept, so the next fill resumes at the stalled page */
	if page, _, _, _, _ := taostatsResume("30m", slotA, slotD+step-1); page != 2 {
		t.Fatalf("resume = page %d, want the stalled page kept", page)
	}
}

// A paged source that fails part way through a window reports its completed
// buckets with the error, and the fill stores them: the rows are real even
// though the attempt failed, and the failed attempt is still on record.
func TestTaoFillStoresCompletedBucketsFromAFailedPage(t *testing.T) {
	taoResetGlobals(t)
	db := taoTestDB(t)
	now := time.Unix(1_700_100_000, 0)
	slot, _, ok := taoExpectedWindow("30m", now)
	if !ok {
		t.Fatal("no 30m window")
	}
	src := taoHistorySource{
		ID: "paged:history", Source: sourceTaostats, Endpoint: "/paged",
		Kind: taoKindPriceSample, Verified: true, ClosedFinal: true,
		PerMinLimit: 30, MaxSlotsPerCall: 10,
		SupportsTF: func(string) bool { return true },
		Fetch: func(client *http.Client, tf string, step int64, missing []int64, at time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
			if err := admit(); err != nil {
				return nil, 0, err
			}
			return []taoCandle{{
					T: missing[0], Timeframe: tf, Source: sourceTaostats, Endpoint: "/paged",
					Kind: taoKindPriceSample, Open: 1, High: 1, Low: 1, Close: 1, FetchedAt: at.Unix(),
				}}, 0,
				&sourceFetchError{Source: sourceTaostats, Status: http.StatusTooManyRequests,
					Detail: "HTTP 429", RetryAfter: time.Minute}
		},
	}
	rep, err := fillTaoTimeframe(db, nil, []taoHistorySource{src}, "30m", now)
	if err != nil {
		t.Fatalf("fill: %v", err)
	}
	if rep.Stored != 1 {
		t.Fatalf("stored %d rows from the completed bucket, want 1", rep.Stored)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM tao_price_candles WHERE timeframe = '30m' AND ts = ? AND source = ?`,
		slot, sourceTaostats).Scan(&n); err != nil || n != 1 {
		t.Fatalf("completed bucket in the archive: %d rows, %v", n, err)
	}
	attempts, _, _ := taoHistState.getAttempts("30m")
	failed := false
	for _, a := range attempts {
		if a.Outcome == "failed" && strings.Contains(a.Reason, "429") {
			failed = true
		}
	}
	if !failed {
		t.Fatalf("the 429 is not on record: attempts %+v", attempts)
	}
}

// A paged source that reaches the published budget after some pages returns
// their completed buckets with the quota outcome: the fill stores them on the
// quota path too, so nothing already paid for is lost and the attempt is still
// reported as a quota skip rather than success.
func TestTaoFillStoresCompletedBucketsFromTheQuotaPath(t *testing.T) {
	taoResetGlobals(t)
	db := taoTestDB(t)
	now := time.Unix(1_700_100_000, 0)
	missing := taoWindowSlots(t, "30m", now)
	slot := missing[0]
	src := taoHistorySource{
		ID: "quota:history", Source: sourceTaostats, Endpoint: "/quota",
		Kind: taoKindPriceSample, Verified: true, ClosedFinal: true,
		PerMinLimit: 30, MaxSlotsPerCall: 10,
		SupportsTF: func(string) bool { return true },
		Fetch: func(client *http.Client, tf string, step int64, missing []int64, at time.Time, admit func() error) ([]taoCandle, time.Duration, error) {
			if err := admit(); err != nil {
				return nil, 0, err
			}
			return []taoCandle{{
				T: slot, Timeframe: tf, Source: sourceTaostats, Endpoint: "/quota",
				Kind: taoKindPriceSample, Open: 1, High: 1, Low: 1, Close: 1, FetchedAt: at.Unix(),
			}}, 0, errTaoBudgetExhausted
		},
	}
	rep, err := fillTaoTimeframe(db, nil, []taoHistorySource{src}, "30m", now)
	if err != nil {
		t.Fatalf("fill: %v", err)
	}
	if rep.Stored != 1 {
		t.Fatalf("stored %d rows from the completed bucket, want 1", rep.Stored)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM tao_price_candles WHERE timeframe = '30m' AND ts = ? AND source = ?`,
		slot, sourceTaostats).Scan(&n); err != nil || n != 1 {
		t.Fatalf("completed bucket in the archive: %d rows, %v", n, err)
	}
	attempts, _, _ := taoHistState.getAttempts("30m")
	skipped := false
	for _, a := range attempts {
		if a.Outcome == "skipped" && strings.Contains(a.Reason, "rate limit") {
			skipped = true
		}
	}
	if !skipped {
		t.Fatalf("the quota stop is not on record as a skip: attempts %+v", attempts)
	}
}

// A short page is only the end of the window when it carries no continuation.
// A short page that advertises another page without advancing its cursor is
// rejected, so the bucket cut at it is not stored as a closed price and a later
// fill retries the stalled page.
func TestTaostatsTaoShortPageWithStalledContinuationIsRejected(t *testing.T) {
	restCooldowns.reset()
	taostatsForgetPage("30m")
	t.Cleanup(func() {
		restCooldowns.reset()
		taostatsForgetPage("30m")
	})
	const step = int64(1800)
	now := time.Unix(1_700_100_000, 0) /* exactly a 30m boundary */
	slotA, slotB, slotD := now.Unix()-3*step, now.Unix()-2*step, now.Unix()-step
	var pages atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		pages.Add(1)
		at := func(ts int64) string { return time.Unix(ts, 0).UTC().Format(time.RFC3339) }
		if page == 1 {
			/* a full page: 150 rows in A, then 50 in B, so B is cut mid-slot */
			var rows []string
			for i := 0; i < taostatsLimit; i++ {
				ts := slotA + int64(i)
				if i >= 150 {
					ts = slotB + int64(i-150)
				}
				rows = append(rows, `{"created_at":"`+at(ts)+`","price":"2.0"}`)
			}
			_, _ = w.Write([]byte(`{"data":[` + strings.Join(rows, ",") + `],"pagination":{"next_page":2}}`))
			return
		}
		/* one row that belongs to the bucket page 1 cut, and the same page
		   number advertised again */
		_, _ = w.Write([]byte(`{"data":[{"created_at":"` + at(slotB+150) + `","price":"2.0"}],"pagination":{"next_page":2}}`))
	}))
	t.Cleanup(srv.Close)
	old := taostatsPriceURL
	taostatsPriceURL = srv.URL
	t.Cleanup(func() { taostatsPriceURL = old })

	got, _, err := fetchTaostatsTaoWindow(srv.Client(), "k", "30m", step, []int64{slotA, slotB, slotD}, now,
		func() error { return nil })
	if err == nil || !strings.Contains(err.Error(), "does not advance") {
		t.Fatalf("err = %v, want the stalled continuation named", err)
	}
	if pages.Load() != 2 {
		t.Fatalf("pages asked = %d, want the stalled page read once", pages.Load())
	}
	/* the stalled page is not trusted: only the bucket page 1 completed is
	   kept, and the bucket it cut stays out */
	if len(got) != 1 || got[0].T != slotA {
		t.Fatalf("returned %+v, want only the completed bucket %d", got, slotA)
	}
	/* the place is kept, so the next fill resumes at the stalled page */
	if page, _, _, _, _ := taostatsResume("30m", slotA, slotD+step-1); page != 2 {
		t.Fatalf("resume = page %d, want the stalled page kept", page)
	}
}

// A short page that still advertises the next page is not the end of the
// window: the read follows the continuation instead of ending on it.
func TestTaostatsTaoShortPageWithAContinuationIsFollowed(t *testing.T) {
	restCooldowns.reset()
	taostatsForgetPage("30m")
	t.Cleanup(func() {
		restCooldowns.reset()
		taostatsForgetPage("30m")
	})
	const step = int64(1800)
	now := time.Unix(1_700_100_000, 0) /* exactly a 30m boundary */
	slotA, slotB := now.Unix()-3*step, now.Unix()-2*step
	slotC := slotB + step
	var pages []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		pages = append(pages, page)
		at := func(ts int64) string { return time.Unix(ts, 0).UTC().Format(time.RFC3339) }
		var rows []string
		switch page {
		case 1:
			for i := 0; i < taostatsLimit; i++ {
				ts := slotA + int64(i)
				if i >= 150 {
					ts = slotB + int64(i-150)
				}
				rows = append(rows, `{"created_at":"`+at(ts)+`","price":"2.0"}`)
			}
			_, _ = w.Write([]byte(`{"data":[` + strings.Join(rows, ",") + `],"pagination":{"next_page":2}}`))
		case 2:
			/* short, but it names the page that completes the read */
			for i := 0; i < 60; i++ {
				rows = append(rows, `{"created_at":"`+at(slotB+150+int64(i))+`","price":"2.0"}`)
			}
			_, _ = w.Write([]byte(`{"data":[` + strings.Join(rows, ",") + `],"pagination":{"next_page":3}}`))
		default:
			/* the last page of the window: short and with no continuation */
			for i := 0; i < 5; i++ {
				rows = append(rows, `{"created_at":"`+at(slotC+int64(i))+`","price":"2.0"}`)
			}
			_, _ = w.Write([]byte(`{"data":[` + strings.Join(rows, ",") + `]}`))
		}
	}))
	t.Cleanup(srv.Close)
	old := taostatsPriceURL
	taostatsPriceURL = srv.URL
	t.Cleanup(func() { taostatsPriceURL = old })

	got, _, err := fetchTaostatsTaoWindow(srv.Client(), "k", "30m", step, []int64{slotA, slotB, slotC}, now,
		func() error { return nil })
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(pages) != 3 || pages[0] != 1 || pages[1] != 2 || pages[2] != 3 {
		t.Fatalf("pages asked = %v, want the continuation followed to page 3", pages)
	}
	if len(got) != 3 || got[0].T != slotA || got[1].T != slotB || got[2].T != slotC {
		t.Fatalf("returned %+v, want buckets %d, %d and %d", got, slotA, slotB, slotC)
	}
}
