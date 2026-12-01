package main

// Regression tests for the PR 50 data-integrity findings: a row that is not a
// candle must never be stored or served, a slot that no source truly answered
// must not be closed for good, and the archive must survive a second process
// and a JSON encoder failure.

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

/* btcRow builds one bittensor.ai candle with raw JSON values */
func btcRow(at string, open, high, low, close, volume string) string {
	return fmt.Sprintf(`{"open_at":%q,"open_price_usd":%s,"high_price_usd":%s,"low_price_usd":%s,"close_price_usd":%s,"volume_usd":%s,"trades":1,"final":true,"closed":true}`,
		at, open, high, low, close, volume)
}

// A row is a candle only with finite OHLC values above zero and a high at or
// above its low. Inf, NaN and an out-of-range number are not prices, and a
// non-finite volume is stored as unset instead of failing the whole payload.
func TestParseBittensorAICandlesRejectsBadPrices(t *testing.T) {
	at := func(h int) string { return time.Unix(hourTs(h), 0).UTC().Format(time.RFC3339) }
	rows := []string{
		btcRow(at(0), `"0.7"`, `"0.8"`, `"0.6"`, `"0.75"`, `"12.5"`),
		btcRow(at(1), `"0.7"`, `"0.8"`, `"0.6"`, `"0.75"`, `"NaN"`),
		btcRow(at(2), `"0.7"`, `"0.8"`, `"0.6"`, `"0.75"`, `1e999`),
		btcRow(at(3), `"0.7"`, `"0.8"`, `"0.6"`, `"Inf"`, `"1"`),
		btcRow(at(4), `"0.7"`, `"0.8"`, `"0.6"`, `"NaN"`, `"1"`),
		btcRow(at(5), `"0.7"`, `"0.8"`, `"0.6"`, `1e999`, `"1"`),
		btcRow(at(6), `"0.7"`, `"0.8"`, `"0.6"`, `"1e999"`, `"1"`),
		btcRow(at(7), `"0"`, `"0.8"`, `"0.6"`, `"0.75"`, `"1"`),
		btcRow(at(8), `"0.7"`, `"0.8"`, `"-0.5"`, `"0.75"`, `"1"`),
		btcRow(at(9), `"0.7"`, `"0.6"`, `"0.7"`, `"0.75"`, `"1"`),
		btcRow(at(10), `"-1e999"`, `"0.8"`, `"0.6"`, `"0.75"`, `"1"`),
	}
	p, err := parseBittensorAICandles([]byte(`{"data":[`+strings.Join(rows, ",")+`]}`), 3600, srcNow)
	if err != nil {
		t.Fatalf("one bad row must not fail the payload: %v", err)
	}
	if len(p.Candles) != 3 || p.Skipped != 8 {
		t.Fatalf("kept %d rows, skipped %d; want 3 kept and 8 skipped", len(p.Candles), p.Skipped)
	}
	for _, c := range p.Candles {
		if !finite(c.Close) || c.Close <= 0 || !finite(c.Volume) {
			t.Errorf("a bad value reached a stored row: %+v", c)
		}
	}
	if p.Candles[0].Close != 0.75 || p.Candles[0].Volume != 12.5 {
		t.Errorf("good row: %+v", p.Candles[0])
	}
	if p.Candles[1].T != hourTs(1) || p.Candles[1].Volume != 0 || p.Candles[2].Volume != 0 {
		t.Errorf("a non-finite volume must be stored as unset: %+v %+v", p.Candles[1], p.Candles[2])
	}
	/* an unusable price is not a pending interval: the row is an answer */
	if len(p.Pending) != 0 {
		t.Errorf("bad-price rows marked pending: %v", p.Pending)
	}
}

// The archive refuses a row that is not a candle, so a source that skips the
// parser check cannot write a zero, negative or non-finite price either. A
// non-finite volume is stored as unset.
func TestStoreSourceCandlesRejectsBadPrices(t *testing.T) {
	db := priceArchiveDB(t)
	now := time.Unix(1_000_000_000, 0)
	base := now.Unix() - 10*3600
	rows := []priceCandle{
		{T: base, Open: 1, High: 2, Low: 0.5, Close: 1.5, Volume: 10},
		{T: base + 3600, Open: 1, High: 2, Low: 0.5, Close: 0},
		{T: base + 2*3600, Open: 1, High: 2, Low: 0.5, Close: math.Inf(1)},
		{T: base + 3*3600, Open: math.NaN(), High: 2, Low: 0.5, Close: 1},
		{T: base + 4*3600, Open: 1, High: 2, Low: math.Inf(-1), Close: 1},
		{T: base + 5*3600, Open: 1, High: 0.5, Low: 1, Close: 1},
		{T: base + 6*3600, Open: -1, High: 2, Low: 0.5, Close: 1},
		{T: base + 7*3600, Open: 1, High: 2, Low: 0.5, Close: 1.5, Volume: math.NaN()},
	}
	if n, err := storeSourceCandles(db, sourceGecko, "1h", 3600, rows, now); err != nil || n != 2 {
		t.Fatalf("stored %d rows, err %v; want the 2 usable ones", n, err)
	}
	got, err := readCandles(db, "1h")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("archive holds %d rows, want 2: %+v", len(got), got)
	}
	if got[0].Close != 1.5 || got[1].Close != 1.5 || got[1].Volume != 0 {
		t.Errorf("stored rows: %+v", got)
	}
}

// A stored row whose OHLC values are non-finite (a legacy row the one-time
// migration copied) must not reach the JSON encoder: it is not a candle, so
// the read path drops it and the archive still serves every other row.
func TestPriceArchiveDropsNonFiniteStoredRows(t *testing.T) {
	db := priceArchiveDB(t)
	now := time.Unix(2_000_000_000, 0)
	slot := now.Unix() - 86400
	if _, err := db.Exec(`INSERT INTO price_candles (timeframe, ts, source, open, high, low, close, volume, fetched_at)
		VALUES ('1d', ?, 'geckoterminal', 1, 1, 1, 1, 1, ?)`, slot, now.Unix()); err != nil {
		t.Fatal(err)
	}
	/* a finite positive close with an infinite high: the encoder used to fail */
	if _, err := db.Exec(`INSERT INTO price_candles (timeframe, ts, source, open, high, low, close, volume, fetched_at)
		VALUES ('1d', ?, 'bittensor.ai', 1, ?, 1, 1, 1, ?)`, slot-86400, math.Inf(1), now.Unix()); err != nil {
		t.Fatal(err)
	}
	/* an infinite close is dropped too */
	if _, err := db.Exec(`INSERT INTO price_candles (timeframe, ts, source, open, high, low, close, volume, fetched_at)
		VALUES ('1d', ?, 'taostats', 1, 1, 1, ?, 1, ?)`, slot-2*86400, math.Inf(1), now.Unix()); err != nil {
		t.Fatal(err)
	}
	/* a non-finite volume would break the encoder too: it is served as unset */
	if _, err := db.Exec(`INSERT INTO price_candles (timeframe, ts, source, open, high, low, close, volume, fetched_at)
		VALUES ('1d', ?, 'geckoterminal', 1, 1, 1, 1, ?, ?)`, slot-3*86400, math.Inf(1), now.Unix()); err != nil {
		t.Fatal(err)
	}
	clock := func() time.Time { return now }
	merged := archiveRequest(t, db, clock, "/api/price-archive?timeframe=1d")
	if merged.Count != 2 || len(merged.Candles) != 2 || merged.Candles[1].Close != 1 {
		t.Fatalf("merged view served %+v, want the usable rows only", merged.Candles)
	}
	if merged.Candles[0].Volume != 0 {
		t.Fatalf("non-finite volume served as %v, want it unset", merged.Candles[0].Volume)
	}
	rec := httptest.NewRecorder()
	handlePriceArchiveFill(db, envOf(nil), nil, clock)(rec, httptest.NewRequest("GET", "/api/price-archive?timeframe=1d&view=all", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("all view: code %d body %q, want the usable rows", rec.Code, rec.Body.String())
	}
	var all priceArchivePayload
	if err := json.Unmarshal(rec.Body.Bytes(), &all); err != nil {
		t.Fatal(err)
	}
	if all.Count != 2 || len(all.Candles) != 2 {
		t.Fatalf("all view served %+v, want the usable rows only", all.Candles)
	}
}

// A legacy row with a non-finite high is replaceable by a real answer: the
// upsert must match it, or the archive would keep the bad row forever.
func TestStoreSourceCandlesReplacesNonFiniteRow(t *testing.T) {
	db := priceArchiveDB(t)
	now := time.Unix(1_000_000_000, 0)
	ts := now.Unix() - 7200
	if _, err := db.Exec(`INSERT INTO price_candles (timeframe, ts, source, open, high, low, close, volume, fetched_at)
		VALUES ('1h', ?, ?, 1, ?, 1, 1.5, 1, ?)`, ts, sourceGecko, math.Inf(1), now.Unix()); err != nil {
		t.Fatal(err)
	}
	n, err := storeSourceCandles(db, sourceGecko, "1h", 3600,
		[]priceCandle{{T: ts, Open: 1, High: 2, Low: 0.5, Close: 1.5}}, now)
	if err != nil || n != 1 {
		t.Fatalf("stored %d rows, err %v; want the bad row replaced", n, err)
	}
	rows, err := readCandles(db, "1h")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].High != 2 {
		t.Fatalf("archive holds %+v, want the repaired row", rows)
	}
}

// A traded row with no usable close is never served as a traded interval. The
// fallback can only be a carried row that holds a real price; an interval with
// nothing else is served by nobody, so the gap filler can replace it.
func TestValidationFallbackOnlyUsableCarried(t *testing.T) {
	tradedZero := vrow(settledSlot, sourceBittensorAI, 0, 1)
	carriedOK := vrow(settledSlot, sourceGecko, 1.2, 1)
	carriedOK.Carried = true
	carriedZero := vrow(settledSlot, sourceGecko, 0, 1)
	carriedZero.Carried = true

	for _, tc := range []struct {
		name  string
		rows  []priceCandle
		serve bool
		want  priceCandle
	}{
		{"zero-traded-only", []priceCandle{tradedZero}, false, priceCandle{}},
		{"zero-carried-only", []priceCandle{carriedZero}, false, priceCandle{}},
		{"falls-back-to-carried", []priceCandle{tradedZero, carriedOK}, true, carriedOK},
	} {
		all, merged, _ := validateRows(tc.rows, "1h", valNow)
		if len(all) != len(tc.rows) {
			t.Errorf("%s: rows dropped from the listing: %d", tc.name, len(all))
		}
		if !tc.serve {
			if len(merged) != 0 {
				t.Errorf("%s: served %+v", tc.name, merged)
			}
			continue
		}
		if len(merged) != 1 {
			t.Fatalf("%s: served %d rows, want 1", tc.name, len(merged))
		}
		got := merged[0]
		if got.Source != tc.want.Source || got.Close != tc.want.Close || !got.Carried || got.Agreed != 0 || got.Compared != 0 {
			t.Errorf("%s: %+v", tc.name, got)
		}
	}
}

// A start whose only stored rows have no usable close stays missing, so the
// filler can replace them. A usable close counts as coverage from any source,
// a carried row too.
func TestFindGapsUnusableCloseStaysMissing(t *testing.T) {
	hourlyWindow(t)
	db := priceArchiveDB(t)
	storeHours(t, db, allButHours(4, 5, 6, 7)...)
	/* slot 4: a zero close; slot 5: carried with a real close; slot 7: Inf */
	if _, err := db.Exec(`INSERT INTO price_candles (timeframe, ts, source, open, high, low, close, volume, fetched_at)
		VALUES ('1h', ?, 'geckoterminal', 1, 1, 1, 0, 1, ?)`, slotH(4), keysNow.Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := storeSourceCandles(db, sourceBittensorAI, "1h", 3600,
		[]priceCandle{{T: slotH(5), Open: 1, High: 1, Low: 1, Close: 1, Carried: true}}, keysNow); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO price_candles (timeframe, ts, source, open, high, low, close, volume, fetched_at)
		VALUES ('1h', ?, 'geckoterminal', 1, 1, 1, ?, 1, ?)`, slotH(7), math.Inf(1), keysNow.Unix()); err != nil {
		t.Fatal(err)
	}
	gaps, err := findGaps(db, "1h", keysNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(gaps) != 2 || gaps[0].From != slotH(4) || gaps[0].To != slotH(4) ||
		gaps[1].From != slotH(6) || gaps[1].To != slotH(7) {
		t.Fatalf("gaps %+v, want slot 4 and slots 6-7", gaps)
	}
	/* the carried row is an answer: its slot must not be a gap */
	for _, g := range gaps {
		if g.From <= slotH(5) && slotH(5) <= g.To {
			t.Errorf("a carried interval was listed as a gap: %+v", g)
		}
	}
}

// A fetch that starts before a candle boundary and returns after it must not
// archive that candle: the cutoff is the request start, with a short grace for
// late trades, while fetched_at stays the time the answer was stored.
func TestFetchOHLCVRequestStartCutoff(t *testing.T) {
	restCooldowns.reset()
	t.Cleanup(restCooldowns.reset)
	db := priceArchiveDB(t)
	/* the handler writes its fixture, the test reads it after the fetch: the
	   values travel through a channel so the two goroutines are synchronized */
	type fixture struct {
		started time.Time
		closed  int64
		older   int64
	}
	fixtures := make(chan fixture, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		time.Sleep(120 * time.Millisecond)
		/* newest first, like the pool endpoint: the first closed 30 seconds
		   before the request, the second ten minutes before */
		justClosed := started.Unix() - 30 - 3600
		older := started.Unix() - 600 - 3600
		fixtures <- fixture{started: started, closed: justClosed, older: older}
		fmt.Fprintf(w, `{"data":{"attributes":{"ohlcv_list":[[%d,1,1,1,1,10],[%d,2,2,2,2,20]]}}}`,
			justClosed, older)
	}))
	t.Cleanup(srv.Close)
	old := ohlcvBaseURL
	ohlcvBaseURL = srv.URL + "/"
	t.Cleanup(func() { ohlcvBaseURL = old })

	pts, err := fetchOHLCV(db, ohlcvRanges["24h"])
	if err != nil || len(pts) != 2 {
		t.Fatalf("chart points %d, err %v", len(pts), err)
	}
	var fx fixture
	select {
	case fx = <-fixtures:
	case <-time.After(5 * time.Second):
		t.Fatal("the fixture handler did not report its timestamps")
	}
	rows, err := readCandles(db, "1h")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].T != fx.older {
		t.Fatalf("stored %+v, want only the candle that closed before the grace", rows)
	}
	if rows[0].FetchedAt < fx.started.Unix() {
		t.Errorf("fetched_at %d is before the request start %d, want the store time", rows[0].FetchedAt, fx.started.Unix())
	}
	if rows[0].FetchedAt <= rows[0].T+3600 {
		t.Errorf("fetched_at is not a later store time: %+v", rows[0])
	}
}

// A pool sample with no TAO/USD rate near it, and a sample in an interval that
// has not ended, come back as pending: the pool endpoint answered for those
// intervals, so they must not be recorded as having no row.
func TestParseTaostatsPoolsMarksPending(t *testing.T) {
	at := func(ts int64) string { return time.Unix(ts, 0).UTC().Format("2006-01-02T15:04:05.000Z") }
	pools := fmt.Sprintf(`{"data":[
		{"timestamp":%q,"price":"0.002"},
		{"timestamp":%q,"price":"0.002"},
		{"timestamp":%q,"price":"0.002"}]}`,
		at(hourTs(6)+300), at(hourTs(7)+600), at(hourTs(12)))
	rates := fmt.Sprintf(`{"data":[{"created_at":%q,"price":"400"}]}`, at(hourTs(6)+300))
	w := fillWindow{TF: "1h", Step: 3600, From: hourTs(6), To: hourTs(12)}
	res, err := parseTaostatsPools([]byte(pools), taostatsRateRead{raw: []byte(rates), complete: true}, w, srcNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candles) != 1 || res.Candles[0].T != hourTs(6) || res.Candles[0].Close != 0.8 {
		t.Fatalf("candles %+v, want the 06:00 sample priced at 0.8", res.Candles)
	}
	if len(res.Pending) != 2 || res.Pending[0] != hourTs(7) || res.Pending[1] != hourTs(12) {
		t.Fatalf("pending %v, want the unpriced and the open interval", res.Pending)
	}
}

// The latest pool sample decides the interval. When it cannot be priced (no
// TAO/USD point near it) the slot stays pending instead of being closed with
// the older sample's price; another slot with one priceable sample still
// returns a candle.
func TestParseTaostatsPoolsUsesLatestSampleBeforeRate(t *testing.T) {
	at := func(ts int64) string { return time.Unix(ts, 0).UTC().Format("2006-01-02T15:04:05.000Z") }
	slot := hourTs(6)
	/* the rate is exactly one skew before the early sample: usable for it,
	   farther than the skew from the late one */
	skew := int64(taostatsRateMaxSkew / time.Second)
	early, late := slot+1000, slot+3000
	pools := fmt.Sprintf(`{"data":[
		{"timestamp":%q,"price":"0.002"},
		{"timestamp":%q,"price":"0.002"},
		{"timestamp":%q,"price":"0.004"}]}`,
		at(early), at(late), at(hourTs(5)+10))
	rates := fmt.Sprintf(`{"data":[
		{"created_at":%q,"price":"400"},
		{"created_at":%q,"price":"400"}]}`,
		at(early-skew), at(hourTs(5)+20))
	w := fillWindow{TF: "1h", Step: 3600, From: hourTs(5), To: slot}
	res, err := parseTaostatsPools([]byte(pools), taostatsRateRead{raw: []byte(rates), complete: true}, w, srcNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candles) != 1 || res.Candles[0].T != hourTs(5) || math.Abs(res.Candles[0].Close-1.6) > 1e-9 {
		t.Fatalf("candles %+v, want the priceable 05:00 sample at 1.6", res.Candles)
	}
	if len(res.Pending) != 1 || res.Pending[0] != slot {
		t.Fatalf("pending %v, want the interval whose latest sample cannot be priced", res.Pending)
	}
}

// A later sample with no usable price is still the sample the interval must
// use: an older priceable sample must not close the slot in its place.
func TestParseTaostatsPoolsLatestUnpricedSampleStaysPending(t *testing.T) {
	at := func(ts int64) string { return time.Unix(ts, 0).UTC().Format("2006-01-02T15:04:05.000Z") }
	slot := hourTs(6)
	pools := fmt.Sprintf(`{"data":[
		{"timestamp":%q,"price":"0.002"},
		{"timestamp":%q,"price":null}]}`, at(slot+1000), at(slot+2000))
	rates := fmt.Sprintf(`{"data":[{"created_at":%q,"price":"400"}]}`, at(slot+1000))
	w := fillWindow{TF: "1h", Step: 3600, From: slot, To: slot}
	res, err := parseTaostatsPools([]byte(pools), taostatsRateRead{raw: []byte(rates), complete: true}, w, srcNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candles) != 0 || len(res.Pending) != 1 || res.Pending[0] != slot {
		t.Fatalf("candles %+v pending %v, want the slot pending on its latest sample", res.Candles, res.Pending)
	}
}

// A pool sample whose numeric field is not a number is an unusable value, not
// a failed read: the slot stays pending and the other slots of the same answer
// are still closed, instead of the whole window erroring.
func TestParseTaostatsPoolsUnusablePriceKeepsTheWindow(t *testing.T) {
	at := func(ts int64) string { return time.Unix(ts, 0).UTC().Format("2006-01-02T15:04:05.000Z") }
	pools := fmt.Sprintf(`{"data":[
		{"timestamp":%q,"price":"0.002"},
		{"timestamp":%q,"price":"N/A"}]}`, at(hourTs(6)+300), at(hourTs(7)+300))
	rates := fmt.Sprintf(`{"data":[{"created_at":%q,"price":"400"}]}`, at(hourTs(6)+300))
	w := fillWindow{TF: "1h", Step: 3600, From: hourTs(6), To: hourTs(7)}
	res, err := parseTaostatsPools([]byte(pools), taostatsRateRead{raw: []byte(rates), complete: true}, w, srcNow)
	if err != nil {
		t.Fatalf("one unusable price must not fail the window: %v", err)
	}
	if len(res.Candles) != 1 || res.Candles[0].T != hourTs(6) || res.Candles[0].Close != 0.8 {
		t.Fatalf("candles %+v, want the 06:00 slot priced and kept", res.Candles)
	}
	if len(res.Pending) != 1 || res.Pending[0] != hourTs(7) {
		t.Fatalf("pending %v, want the slot with the unusable price", res.Pending)
	}
}

// A Taostats slot the pool answered but no rate priced yet stays open: no "no
// row" check is written for it, and a later run stores it once the rate is
// there.
func TestTaostatsPendingSlotAskedAgain(t *testing.T) {
	hourlyWindow(t)
	raiseDailyBudget(t)
	db := priceArchiveDB(t)
	var ratesReady atomic.Bool
	srv := &sourceServer{ts: func(r *http.Request) (int, http.Header, []byte) {
		if strings.HasSuffix(r.URL.Path, "/price/history") && !ratesReady.Load() {
			return 0, nil, []byte(`{"data":[]}`)
		}
		q := r.URL.Query()
		start, _ := strconv.ParseInt(q.Get("timestamp_start"), 10, 64)
		end, _ := strconv.ParseInt(q.Get("timestamp_end"), 10, 64)
		var rows []string
		for h := start - start%3600; h <= end; h += 3600 {
			at := time.Unix(h+420, 0).UTC().Format("2006-01-02T15:04:05.000Z")
			if strings.HasSuffix(r.URL.Path, "/pools/history") {
				rows = append(rows, `{"netuid":25,"timestamp":"`+at+`","price":"0.002"}`)
				continue
			}
			rows = append(rows, `{"created_at":"`+at+`","price":"400"}`)
		}
		return 0, nil, []byte(`{"pagination":{},"data":[` + strings.Join(rows, ",") + `]}`)
	}}
	startSourceServer(t, srv)
	storeHours(t, db, allButHours(7)...)
	env := map[string]string{"TAOSTATS_API_KEY": tsKey}
	c := &clock{keysNow}
	fillWith(t, db, env, c)

	var n int
	if err := db.QueryRow(`SELECT count(*) FROM price_slot_checks WHERE timeframe = '1h' AND ts = ? AND source = ?`,
		slotH(7), sourceTaostats).Scan(&n); err != nil || n != 0 {
		t.Fatalf("taostats slot checks for the unpriced interval: %d %v, want 0", n, err)
	}
	if countCandles(t, db, "1h") != 23 {
		t.Fatalf("stored %d rows after the first run, want 23", countCandles(t, db, "1h"))
	}

	/* the rate arrives: the slot must be asked again and stored */
	ratesReady.Store(true)
	c.t = keysNow.Add(time.Minute)
	fillWith(t, db, env, c)
	p := archiveOf(t, db, env, "1h")
	if p.Candles[7].Source != sourceTaostats || p.Candles[7].Close != 0.8 {
		t.Fatalf("the pending interval was not stored later: %+v", p.Candles[7])
	}
}

// A rate-limit code in a long error body is still classified: the reader takes
// up to 16 KiB, so a marker past the old 512-byte prefix is seen, and no part
// of the body reaches the error text.
func TestClassifySourceResponseReadsLongBody(t *testing.T) {
	pad := strings.Repeat("x", 600)
	body := `{"padding":"` + pad + `","code":429}`
	if i := strings.Index(body, `"code"`); i <= 512 {
		t.Fatalf("the fixture does not test a body past 512 bytes: marker at %d", i)
	}
	rec := httptest.NewRecorder()
	rec.WriteHeader(http.StatusServiceUnavailable)
	_, _ = rec.WriteString(body)
	e := classifySourceResponse(sourceTaostats, rec.Result(), time.Now())
	if e.Status != http.StatusServiceUnavailable || e.RetryAfter != restRateLimitCooldown {
		t.Fatalf("classified as %+v, want a 503 rate limit with the default cooldown", e)
	}
	if strings.Contains(e.Detail, pad[:32]) || strings.Contains(e.Error(), pad[:32]) {
		t.Errorf("the response body reached the error text: %q", e.Detail)
	}
}

// The schema setup on an already migrated table rebuilds nothing: every row
// keeps its source and carried flag, and two sources on one interval do not
// collide on the primary key. A second process that saw the old layout before
// another one migrated it must not clobber the table.
func TestPriceArchiveMigrationKeepsMigratedRows(t *testing.T) {
	db := priceArchiveDB(t)
	now := time.Unix(1_000_000_000, 0)
	ts := now.Unix() - 7200
	if _, err := storeSourceCandles(db, sourceBittensorAI, "1h", 3600,
		[]priceCandle{{T: ts, Open: 1, High: 1, Low: 1, Close: 1, Carried: true}}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := storeCandles(db, "1h", 3600, []priceCandle{{T: ts, Open: 2, High: 2, Low: 2, Close: 2}}, now); err != nil {
		t.Fatal(err)
	}
	if err := migratePriceCandlesSource(db); err != nil {
		t.Fatalf("a migrated table must not be rebuilt: %v", err)
	}
	if err := ensurePriceArchiveSchema(db); err != nil {
		t.Fatal(err)
	}
	rows, err := readCandles(db, "1h")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("rows %+v, want both sources kept", rows)
	}
	bySource := map[string]priceCandle{}
	for _, r := range rows {
		bySource[r.Source] = r
	}
	if r := bySource[sourceBittensorAI]; !r.Carried || r.Close != 1 {
		t.Errorf("the carried bittensor.ai row lost its flag: %+v", r)
	}
	if r := bySource[sourceGecko]; r.Carried || r.Close != 2 {
		t.Errorf("the geckoterminal row changed: %+v", r)
	}
}

// A row that cannot be assigned to an interval is a malformed answer, not an
// empty one: returning success with no candles makes the filler record every
// requested start as a durable "no row". An explicit empty list stays valid.
func TestParseBittensorAICandlesRejectsRowWithoutInterval(t *testing.T) {
	for _, body := range []string{
		`{"data":[{}]}`,
		`[{}]`,
		`{"data":[{"open_at":"","final":true,"closed":true,"open_price_usd":1,"high_price_usd":1,"low_price_usd":1,"close_price_usd":1}]}`,
	} {
		if _, err := parseBittensorAICandles([]byte(body), 3600, srcNow); err == nil {
			t.Fatalf("%s parsed as an empty answer", body)
		}
	}
	p, err := parseBittensorAICandles([]byte(`{"data":[]}`), 3600, srcNow)
	if err != nil || len(p.Candles) != 0 || len(p.Pending) != 0 {
		t.Fatalf("an explicit empty list = %+v, %v; want a valid empty answer", p, err)
	}
}
