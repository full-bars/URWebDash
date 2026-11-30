package main

// Regression tests for the PR 50 CodeRabbit findings on the Taostats pool
// source: a sample that cannot be placed in an interval is a failed read, not
// a window with no row, and the TAO/USD points of a window are read past the
// first page so a sample whose rate sits on page 2 is not left pending for
// good. The pool window is small enough that its rate pages fit the published
// minute budget.

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestTaostatsPoolsUnplaceableRowIsAFailedRead(t *testing.T) {
	now := time.Unix(1_700_100_000, 0)
	step := int64(3600)
	w := fillWindow{TF: "1h", Step: step, From: now.Unix() - 2*step, To: now.Unix() - step}
	good := fmt.Sprintf(`{"timestamp":%q,"price":"0.5"}`, time.Unix(w.To, 0).UTC().Format(time.RFC3339))
	for _, pools := range []string{
		`{"data":[null]}`,
		`{"data":[{"timestamp":"","price":"1.0"}]}`,
		`{"data":[` + good + `,null]}`,
	} {
		if _, err := parseTaostatsPools([]byte(pools), taostatsRateRead{raw: []byte(`{"data":[]}`), complete: true}, w, now); err == nil {
			t.Fatalf("%s was read as a window with no row", pools)
		}
	}

	/* an explicit empty list is still a real answer with nothing to store */
	res, err := parseTaostatsPools([]byte(`{"data":[]}`), taostatsRateRead{raw: []byte(`{"data":[]}`), complete: true}, w, now)
	if err != nil || len(res.Candles) != 0 || len(res.Pending) != 0 {
		t.Fatalf("an explicit empty list must stay an answer: %+v err=%v", res, err)
	}
}

func TestFetchTaostatsWindowReadsEveryRatePage(t *testing.T) {
	now := time.Unix(1_700_100_000, 0)
	step := int64(86400)
	base := (now.Unix()/step)*step - 3*step
	w := fillWindow{TF: "1d", Step: step, From: base, To: base + 2*step}
	at := func(i int) string {
		return time.Unix(base+int64(i)*step+3600, 0).UTC().Format(time.RFC3339)
	}
	var poolRows []string
	for i := 0; i < 3; i++ {
		poolRows = append(poolRows, fmt.Sprintf(`{"timestamp":%q,"price":"10.0"}`, at(i)))
	}
	pools := `{"data":[` + strings.Join(poolRows, ",") + `]}`

	var asked []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/price") {
			_, _ = w.Write([]byte(pools))
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		asked = append(asked, page)
		if page > 1 {
			/* the matching points of the last two samples sit here */
			_, _ = w.Write([]byte(fmt.Sprintf(`{"data":[{"created_at":%q,"price":"2.0"},{"created_at":%q,"price":"2.0"}]}`,
				at(1), at(2))))
			return
		}
		/* a full page that only reaches the first hours of the window */
		var rows []string
		for i := 0; i < taostatsLimit; i++ {
			created := time.Unix(base-3600+int64(i)*60, 0).UTC().Format(time.RFC3339)
			rows = append(rows, fmt.Sprintf(`{"created_at":%q,"price":"2.0"}`, created))
		}
		_, _ = w.Write([]byte(`{"data":[` + strings.Join(rows, ",") + `],"pagination":{"next_page":2}}`))
	}))
	t.Cleanup(srv.Close)
	oldPools, oldPrice := taostatsPoolsURL, taostatsPriceURL
	taostatsPoolsURL, taostatsPriceURL = srv.URL+"/pools", srv.URL+"/price"
	t.Cleanup(func() { taostatsPoolsURL, taostatsPriceURL = oldPools, oldPrice })

	res, err := fetchTaostatsWindow(srv.Client(), "k", w, func() error { return nil }, now)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(asked) != 2 || asked[0] != 1 || asked[1] != 2 {
		t.Fatalf("price pages asked = %v, want page 1 then page 2", asked)
	}
	if len(res.Candles) != 3 || len(res.Pending) != 0 {
		t.Fatalf("candles=%d pending=%v, want every sample priced from its page", len(res.Candles), res.Pending)
	}
	for i, c := range res.Candles {
		if c.T != base+int64(i)*step || c.Close != 20 {
			t.Fatalf("candle %d = %+v, want $20 at %d", i, c, base+int64(i)*step)
		}
	}
}

func TestFetchTaostatsWindowStopsAtTheRatePageBudget(t *testing.T) {
	now := time.Unix(1_700_100_000, 0)
	step := int64(86400)
	base := (now.Unix()/step)*step - 2*step
	w := fillWindow{TF: "1d", Step: step, From: base, To: base}
	pools := fmt.Sprintf(`{"data":[{"timestamp":%q,"price":"10.0"}]}`,
		time.Unix(base+3600, 0).UTC().Format(time.RFC3339))
	var asked []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/price") {
			_, _ = w.Write([]byte(pools))
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		asked = append(asked, page)
		/* every page is full and offers the next one, and none reaches the
		   window end, so only the page budget can stop the read */
		var rows []string
		for i := 0; i < taostatsLimit; i++ {
			created := time.Unix(base-3600+int64(i)*10, 0).UTC().Format(time.RFC3339)
			rows = append(rows, fmt.Sprintf(`{"created_at":%q,"price":"2.0"}`, created))
		}
		_, _ = w.Write([]byte(fmt.Sprintf(`{"data":[%s],"pagination":{"next_page":%d}}`,
			strings.Join(rows, ","), page+1)))
	}))
	t.Cleanup(srv.Close)
	oldPools, oldPrice := taostatsPoolsURL, taostatsPriceURL
	taostatsPoolsURL, taostatsPriceURL = srv.URL+"/pools", srv.URL+"/price"
	t.Cleanup(func() { taostatsPoolsURL, taostatsPriceURL = oldPools, oldPrice })

	res, err := fetchTaostatsWindow(srv.Client(), "k", w, func() error { return nil }, now)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(asked) != taostatsRateMaxPages {
		t.Fatalf("price pages asked = %d %v, want the %d page budget", len(asked), asked, taostatsRateMaxPages)
	}
	for i, page := range asked {
		if page != i+1 {
			t.Fatalf("price pages asked = %v, want them in order", asked)
		}
	}
	/* the sample's point was never in the pages read: it stays askable */
	if len(res.Pending) != 1 || res.Pending[0] != w.From {
		t.Fatalf("pending = %v, want the unpriceable start to stay open", res.Pending)
	}
}

// The daily pool window is split small enough that the TAO/USD points it needs
// fit the page budget at the hourly cadence the endpoint serves.
func TestTaostatsPoolWindowsFitTheRatePages(t *testing.T) {
	var ts gapSource
	for _, s := range priceGapSources(http.DefaultClient, envOf(nil), time.Now) {
		if s.name == sourceTaostats {
			ts = s
		}
	}
	if ts.maxSlots != taostatsLimit {
		t.Fatalf("taostats maxSlots = %d, want the published page limit %d", ts.maxSlots, taostatsLimit)
	}
	step := candleSteps["1d"]
	for tf := range taostatsFrequency {
		if taostatsWindowSlots[tf] <= 0 {
			t.Fatalf("%s has no pool window cap, so its rate read could not fit the budget", tf)
		}
	}
	for tf, want := range taostatsWindowSlots {
		if got := ts.maxSlotsFor(tf); got != want {
			t.Fatalf("%s window = %d starts, want %d", tf, got, want)
		}
		/* one point an hour over the window, plus the skew on both sides */
		points := (int64(want)*candleSteps[tf] + 2*int64(taostatsRateMaxSkew/time.Second)) / 3600
		if points > int64(taostatsLimit*taostatsRateMaxPages) {
			t.Fatalf("%s window needs %d hourly points, more than %d pages hold",
				tf, points, taostatsRateMaxPages)
		}
	}
	missing := map[int64]bool{}
	for i := 0; i < 30; i++ {
		missing[int64(i)*step] = true
	}
	windows := splitWindows("1d", missing, ts.maxSlotsFor("1d"))
	if len(windows) != 5 {
		t.Fatalf("30 daily starts split into %d windows, want 5", len(windows))
	}
	for _, w := range windows {
		if w.slots() > taostatsWindowSlots["1d"] {
			t.Fatalf("window %d..%d holds %d starts", w.From, w.To, w.slots())
		}
	}
}

// A rate read the page budget cut short may hold a point closer to a sample
// than the nearest one fetched. The slot stays pending until the fetched range
// shows no later point can beat the rate, instead of closing the bucket with a
// rate that is inside the skew but not the nearest.
func TestParseTaostatsPoolsTruncatedRateReadKeepsTheSlotPending(t *testing.T) {
	now := time.Unix(1_700_100_000, 0)
	step := int64(3600)
	slot := (now.Unix()/step)*step - step
	sample := slot + 2400 /* 40 minutes into the slot */
	at := func(ts int64) string { return time.Unix(ts, 0).UTC().Format(time.RFC3339) }
	pools := fmt.Sprintf(`{"data":[{"timestamp":%q,"price":"0.002"}]}`, at(sample))
	/* the point fetched sits 40 minutes before the sample: inside the skew,
	   but the point 20 minutes after the sample is on the unread page */
	rates := fmt.Sprintf(`{"data":[{"created_at":%q,"price":"400"}]}`, at(slot))
	w := fillWindow{TF: "1h", Step: step, From: slot, To: slot}
	res, err := parseTaostatsPools([]byte(pools), taostatsRateRead{raw: []byte(rates), newest: slot}, w, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candles) != 0 || len(res.Pending) != 1 || res.Pending[0] != slot {
		t.Fatalf("candles %+v pending %v, want the slot open while a later page can hold a closer rate", res.Candles, res.Pending)
	}

	/* the same point prices the slot once the read is known complete */
	res, err = parseTaostatsPools([]byte(pools), taostatsRateRead{raw: []byte(rates), complete: true}, w, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candles) != 1 || res.Candles[0].T != slot || math.Abs(res.Candles[0].Close-0.8) > 1e-9 {
		t.Fatalf("candles %+v, want the 40-minute point to price the slot at 0.8 once no page is left", res.Candles)
	}

	/* a fetched range that reaches past the sample proves the point nearest */
	later := fmt.Sprintf(`{"data":[{"created_at":%q,"price":"400"},{"created_at":%q,"price":"500"}]}`,
		at(slot), at(sample+3000))
	res, err = parseTaostatsPools([]byte(pools), taostatsRateRead{raw: []byte(later), newest: sample + 3000}, w, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candles) != 1 || res.Candles[0].T != slot || math.Abs(res.Candles[0].Close-0.8) > 1e-9 {
		t.Fatalf("candles %+v, want the 40-minute point kept when the fetched range passes the sample", res.Candles)
	}
}

// The page budget must not close a bucket with a rate a page it never read can
// beat: a sample near the cut stays pending even though the point fetched for
// it sits inside the skew.
func TestFetchTaostatsWindowDoesNotPriceFromATruncatedRateRead(t *testing.T) {
	now := time.Unix(1_700_100_000, 0)
	step := int64(86400)
	base := (now.Unix()/step)*step - 2*step
	sample := base + 2400 /* 40 minutes into the slot */
	w := fillWindow{TF: "1d", Step: step, From: base, To: base}
	pools := fmt.Sprintf(`{"data":[{"timestamp":%q,"price":"10.0"}]}`,
		time.Unix(sample, 0).UTC().Format(time.RFC3339))
	/* four full pages of hourly points end at the slot start, 40 minutes
	   before the sample: the point 20 minutes after the sample is on page 5 */
	first := base - int64(taostatsRateMaxPages*taostatsLimit-1)*3600
	var asked []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/price") {
			_, _ = w.Write([]byte(pools))
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		asked = append(asked, page)
		var rows []string
		for i := 0; i < taostatsLimit; i++ {
			created := time.Unix(first+int64((page-1)*taostatsLimit+i)*3600, 0).UTC().Format(time.RFC3339)
			rows = append(rows, fmt.Sprintf(`{"created_at":%q,"price":"2.0"}`, created))
		}
		_, _ = w.Write([]byte(fmt.Sprintf(`{"data":[%s],"pagination":{"next_page":%d}}`,
			strings.Join(rows, ","), page+1)))
	}))
	t.Cleanup(srv.Close)
	oldPools, oldPrice := taostatsPoolsURL, taostatsPriceURL
	taostatsPoolsURL, taostatsPriceURL = srv.URL+"/pools", srv.URL+"/price"
	t.Cleanup(func() { taostatsPoolsURL, taostatsPriceURL = oldPools, oldPrice })

	res, err := fetchTaostatsWindow(srv.Client(), "k", w, func() error { return nil }, now)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(asked) != taostatsRateMaxPages {
		t.Fatalf("price pages asked = %v, want the %d page budget", asked, taostatsRateMaxPages)
	}
	if len(res.Candles) != 0 {
		t.Fatalf("candles %+v, want no close from a rate an unread page can beat", res.Candles)
	}
	if len(res.Pending) != 1 || res.Pending[0] != base {
		t.Fatalf("pending %v, want the slot open for the page that holds the closer rate", res.Pending)
	}
}
