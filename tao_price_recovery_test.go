package main

// CoinGecko TAO history regressions: the OHLC close time is converted to the
// interval start, a one-time purge removes rows stored in the old layout, and a
// refused key no longer blocks CoinGecko TAO history until someone edits the DB.

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// CoinGecko reports the close time of each OHLC candle. The stored timestamp
// must be closeTime - step, a row not aligned to step is skipped, and a row
// whose interval has not closed is dropped; a row closing exactly at now is
// kept.
func TestParseTaoOHLCStoresIntervalStart(t *testing.T) {
	step := int64(1800)
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	closeSec := now.Unix()
	body, err := json.Marshal([][]float64{
		{float64(closeSec) * 1000, 280, 285, 275, 281},          /* closes exactly at now: kept */
		{float64(closeSec-step) * 1000, 279, 284, 274, 280},     /* kept */
		{float64(closeSec+step) * 1000, 281, 286, 276, 282},     /* closes after now: dropped */
		{float64(closeSec-step+900) * 1000, 280, 285, 275, 281}, /* not aligned to step: dropped */
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseCoinGeckoTaoOHLC(body, "30m", step, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("parsed %d rows, want 2: %+v", len(got), got)
	}
	if got[0].T != closeSec-step || got[1].T != closeSec-2*step {
		t.Fatalf("slot starts = %d, %d; want %d, %d", got[0].T, got[1].T, closeSec-step, closeSec-2*step)
	}
	for _, c := range got {
		if c.Source != sourceCoinGecko || c.Endpoint != taoEndpointCoinGeckoOHLC || c.Kind != taoKindOHLC {
			t.Errorf("row labels = %+v", c)
		}
	}
	if got[0].Close != 281 || got[1].Close != 280 {
		t.Fatalf("closes = %v, %v", got[0].Close, got[1].Close)
	}
}

// The captured live fixture closes its last candle at the end of the file, so
// every row must land one step earlier than the timestamp CoinGecko sent.
func TestParseTaoOHLCShiftsTheLiveFixture(t *testing.T) {
	raw, err := os.ReadFile("testdata/coingecko_tao_ohlc_1d.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows [][]float64
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) == 0 {
		t.Fatal("empty fixture")
	}
	step := int64(1800)
	lastClose := int64(rows[len(rows)-1][0]) / 1000
	/* the last candle closes after this instant, so it is still open */
	now := time.Unix(lastClose-step, 0)
	got, err := parseCoinGeckoTaoOHLC(raw, "30m", step, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(rows)-1 {
		t.Fatalf("parsed %d rows, want %d: the row closing after now must be dropped, not stored", len(got), len(rows)-1)
	}
	if got[len(got)-1].T != lastClose-2*step {
		t.Fatalf("last slot start = %d, want %d", got[len(got)-1].T, lastClose-2*step)
	}
	for i, c := range got {
		if want := int64(rows[i][0])/1000 - step; c.T != want {
			t.Fatalf("row %d start = %d, want closeTime - step = %d", i, c.T, want)
		}
	}
}

// CoinGecko's 4-day candles sit one day off the epoch grid. Their real interval
// start is stored, not snapped, and a row off both grids is still skipped.
func TestParseTaoOHLCAcceptsCoinGecko4dOffsetGrid(t *testing.T) {
	raw, err := os.ReadFile("testdata/coingecko_tao_ohlc_4d_offset.json")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_765_843_200, 0)
	step := taoCandleSteps["4d"]
	got, err := parseCoinGeckoTaoOHLC(raw, "4d", step, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("parsed %d rows, want the 4 provider-grid candles: %+v", len(got), got)
	}
	for _, c := range got {
		if c.T%step != coingecko4dOffset {
			t.Errorf("interval start %d is not on the provider's 4-day grid", c.T)
		}
		if c.T+c.Granularity > now.Unix() {
			t.Errorf("open interval stored: %+v", c)
		}
	}

	/* the epoch grid is accepted too, and a row off both grids is dropped */
	body, err := json.Marshal([][]float64{
		{float64(1_764_633_600) * 1000, 1, 2, 0.5, 1.5},
		{float64(1_764_720_900) * 1000, 1, 2, 0.5, 1.5},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err = parseCoinGeckoTaoOHLC(body, "4d", step, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].T != 1_764_288_000 {
		t.Fatalf("parsed %+v, want the epoch-grid start %d only", got, int64(1_764_288_000))
	}
}

// Rows written by earlier builds of this branch stored the close time as the
// slot start. The schema setup purges them once and then leaves later rows
// alone.
func TestEnsureTaoSchemaPurgesCloseTimeOHLCRowsOnce(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "dev.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	/* the layout those builds wrote: every current column, no marker table */
	if _, err := db.Exec(`CREATE TABLE tao_price_candles (
		timeframe TEXT NOT NULL, ts INTEGER NOT NULL, source TEXT NOT NULL DEFAULT 'coingecko',
		endpoint TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL DEFAULT 'OHLC candle',
		open REAL NOT NULL, high REAL NOT NULL, low REAL NOT NULL, close REAL NOT NULL,
		fetched_at INTEGER NOT NULL, carried INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (timeframe, ts, source))`); err != nil {
		t.Fatal(err)
	}
	insert := func(ts int64, endpoint, kind string) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO tao_price_candles
			(timeframe, ts, source, endpoint, kind, open, high, low, close, fetched_at, carried)
			VALUES ('30m', ?, 'coingecko', ?, ?, 280, 285, 275, 281, ?, 0)`, ts, endpoint, kind, ts); err != nil {
			t.Fatal(err)
		}
	}
	insert(1795993200, taoEndpointCoinGeckoOHLC, taoKindOHLC)
	insert(1795990000, taoEndpointCoinGeckoMarketChart, taoKindPriceSample) /* a sample row is not affected */

	if err := ensureTaoPriceSchema(db); err != nil {
		t.Fatal(err)
	}
	var ohlc, samples int
	if err := db.QueryRow(`SELECT count(*) FROM tao_price_candles WHERE source = 'coingecko' AND kind = ?`, taoKindOHLC).Scan(&ohlc); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM tao_price_candles WHERE source = 'coingecko' AND kind = ?`, taoKindPriceSample).Scan(&samples); err != nil {
		t.Fatal(err)
	}
	if ohlc != 0 {
		t.Fatalf("%d close-time OHLC rows survived the cleanup", ohlc)
	}
	if samples != 1 {
		t.Fatalf("the price sample row was purged: %d", samples)
	}

	/* one-time: a row stored by this build keeps its place on the next start */
	insert(1795991400, taoEndpointCoinGeckoOHLC, taoKindOHLC)
	if err := ensureTaoPriceSchema(db); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM tao_price_candles WHERE source = 'coingecko' AND kind = ?`, taoKindOHLC).Scan(&ohlc); err != nil {
		t.Fatal(err)
	}
	if ohlc != 1 {
		t.Fatalf("the cleanup ran twice: %d OHLC rows left, want 1", ohlc)
	}
}

// A 401 marks CoinGecko unavailable with a six-hour expire and the configured
// key's fingerprint. The same key is not asked again; a changed key clears the
// block at once and the fetch succeeds.
func TestCoinGeckoBlockLiftsOnKeyChange(t *testing.T) {
	db := taoTestDB(t)
	restCooldowns.reset()
	sourceTelemetry.reset()
	taoHistState.reset()
	t.Cleanup(func() {
		restCooldowns.reset()
		sourceTelemetry.reset()
		taoHistState.reset()
	})

	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	step := taoCandleSteps["30m"]
	var mode atomic.Int32 /* 0 = 401, 1 = ok */
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/ohlc"):
			hits.Add(1)
			if mode.Load() == 0 {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"status":{"error_code":401,"error_message":"invalid api key"}}`))
				return
			}
			rows := make([][]float64, 0, 48)
			for i := 48; i > 0; i-- {
				closeSec := now.Unix() - int64(i-1)*step
				rows = append(rows, []float64{float64(closeSec) * 1000, 280, 285, 275, 281})
			}
			b, _ := json.Marshal(rows)
			_, _ = w.Write(b)
		case strings.Contains(r.URL.Path, "/market_chart"):
			hits.Add(1)
			_, _ = w.Write([]byte(`{"prices":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	oldOHLC, oldMC := taoOHLCBaseURL, taoMarketChartBaseURL
	oldCB, oldKR := taoCoinbaseBaseURL, taoKrakenBaseURL
	taoOHLCBaseURL, taoMarketChartBaseURL = srv.URL+"/ohlc", srv.URL+"/market_chart"
	taoCoinbaseBaseURL, taoKrakenBaseURL = srv.URL+"/products/TAO-USD/candles", srv.URL+"/0/public/OHLC"
	t.Cleanup(func() {
		taoOHLCBaseURL, taoMarketChartBaseURL = oldOHLC, oldMC
		taoCoinbaseBaseURL, taoKrakenBaseURL = oldCB, oldKR
	})

	/* Keep the keyless endpoints out of this key-recovery test: a stored block
	   is a clean skip, so only the CoinGecko key path is exercised. */
	for _, src := range []string{sourceCoinbase, sourceKraken} {
		setTaoSourceState(db, sourceState{
			Source: src, State: stateUnavailable, Detail: "test block",
			Until: now.Add(time.Hour).Unix(), UpdatedAt: now.Unix(),
		})
	}

	envFor := func(key string) func(string) string {
		return func(k string) string {
			if k == "COINGECKO_API_KEY" {
				return key
			}
			return ""
		}
	}

	/* the refused key blocks the source, with an expiry and a fingerprint */
	if _, err := fillTaoTimeframe(db, srv.Client(), defaultTaoHistorySources(envFor("old-key")), "30m", now); err == nil {
		t.Fatal("a 401 must fail the fill")
	}
	st, ok := getTaoSourceState(db, sourceCoinGecko)
	if !ok || st.State != stateUnavailable {
		t.Fatalf("state after 401 = %+v", st)
	}
	/* the block's expiry is counted from the answer that caused it, not from
	   the fill's own start */
	if at := time.Now(); st.Until < at.Add(taoBlockedCooldown-time.Minute).Unix() ||
		st.Until > at.Add(taoBlockedCooldown+time.Minute).Unix() {
		t.Fatalf("block expires at %d, want %v from now", st.Until, taoBlockedCooldown)
	}
	if fp := taoKeyFingerprintIn(st.Detail); fp != keyFingerprint("old-key") {
		t.Fatalf("fingerprint = %q, want %q", fp, keyFingerprint("old-key"))
	}
	if strings.Contains(st.Detail, "old-key") || strings.Contains(st.Detail, "new-key") {
		t.Fatalf("the key itself reached the state row: %q", st.Detail)
	}

	/* the same key is not asked again */
	before := hits.Load()
	if _, err := fillTaoTimeframe(db, srv.Client(), defaultTaoHistorySources(envFor("old-key")), "30m", now); err != nil {
		t.Fatalf("a blocked source must be a clean skip: %v", err)
	}
	if hits.Load() != before {
		t.Fatalf("the blocked source was asked %d more times", hits.Load()-before)
	}

	/* a new key clears the block and the fetch stores the window */
	mode.Store(1)
	rep, err := fillTaoTimeframe(db, srv.Client(), defaultTaoHistorySources(envFor("new-key")), "30m", now)
	if err != nil {
		t.Fatalf("fill with the new key: %v", err)
	}
	if rep.Stored == 0 {
		t.Fatalf("nothing stored with the new key: %+v", rep)
	}
	if st, ok := getTaoSourceState(db, sourceCoinGecko); !ok || st.State != stateOK {
		t.Fatalf("state after the successful fetch = %+v", st)
	}
	rows, err := readTaoCandles(db, "30m")
	if err != nil || len(rows) == 0 {
		t.Fatalf("stored rows = %d, err = %v", len(rows), err)
	}
}

// A stored block also lifts when its expiry passes, and COINGECKO_REFRESH=1 is
// an explicit way past it, as the Taostats source has.
func TestCoinGeckoBlockExpiresAndRefreshes(t *testing.T) {
	db := taoTestDB(t)
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	step := taoCandleSteps["30m"]
	env := func(k string) string {
		if k == "COINGECKO_API_KEY" {
			return "same-key"
		}
		return ""
	}
	setTaoSourceState(db, sourceState{
		Source: sourceCoinGecko, State: stateUnavailable,
		Detail:    "HTTP 401 (access refused) [key " + keyFingerprint("same-key") + "]",
		Until:     now.Add(-time.Second).Unix(),
		UpdatedAt: now.Add(-taoBlockedCooldown).Unix(),
	})
	ranked, skipped, _ := rankTaoCandidates(db, defaultTaoHistorySources(env), "30m", step, []int64{now.Unix() - step}, now)
	if len(ranked) == 0 {
		t.Fatalf("an expired block kept every source out: %+v", skipped)
	}
	if _, ok := getTaoSourceState(db, sourceCoinGecko); ok {
		t.Fatal("the expired block was not cleared")
	}

	/* COINGECKO_REFRESH=1 bypasses a live block on both CoinGecko endpoints */
	setTaoSourceState(db, sourceState{
		Source: sourceCoinGecko, State: stateUnavailable, Detail: "HTTP 403 (access refused)",
		Until: now.Add(time.Hour).Unix(), UpdatedAt: now.Unix(),
	})
	refreshEnv := func(k string) string {
		switch k {
		case "COINGECKO_API_KEY":
			return "same-key"
		case "COINGECKO_REFRESH":
			return "1"
		}
		return ""
	}
	refreshed := defaultTaoHistorySources(refreshEnv)
	seen := 0
	for _, s := range refreshed {
		if s.Source != sourceCoinGecko {
			continue
		}
		seen++
		if !s.Refresh {
			t.Errorf("%s does not honour COINGECKO_REFRESH", s.ID)
		}
	}
	if seen != 2 {
		t.Fatalf("CoinGecko sources = %d, want 2", seen)
	}
	if ranked, _, _ := rankTaoCandidates(db, refreshed, "30m", step, []int64{now.Unix() - step}, now); len(ranked) == 0 {
		t.Fatal("COINGECKO_REFRESH=1 did not bypass the block")
	}
}
