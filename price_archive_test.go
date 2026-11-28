package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func priceArchiveDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "archive.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := ensurePriceArchiveSchema(db); err != nil {
		t.Fatalf("schema: %v", err)
	}
	/* a second run on an existing database must be a no-op */
	if err := ensurePriceArchiveSchema(db); err != nil {
		t.Fatalf("schema again: %v", err)
	}
	return db
}

func countCandles(t *testing.T, db *sql.DB, tf string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM price_candles WHERE timeframe = ?`, tf).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The warmer refetches overlapping windows every few minutes, so storing the
// same candle again must neither add a row nor overwrite the first copy.
func TestStoreCandlesIdempotent(t *testing.T) {
	db := priceArchiveDB(t)
	now := time.Unix(1_000_000_000, 0)
	c := priceCandle{T: now.Unix() - 7200, Open: 1, High: 2, Low: 0.5, Close: 1.5, Volume: 10}

	if n, err := storeCandles(db, "1h", 3600, []priceCandle{c}, now); err != nil || n != 1 {
		t.Fatalf("first store: n=%d err=%v", n, err)
	}
	later := c
	later.Close = 9
	if n, err := storeCandles(db, "1h", 3600, []priceCandle{later, c}, now.Add(time.Hour)); err != nil || n != 0 {
		t.Fatalf("second store: n=%d err=%v, want 0 added", n, err)
	}
	got, err := readCandles(db, "1h")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Close != 1.5 || got[0].FetchedAt != now.Unix() {
		t.Fatalf("stored = %+v, want the first copy only", got)
	}
}

// The newest candle of a fetch is still open. Its close keeps moving, so it is
// not stored until its period has ended.
func TestStoreCandlesSkipsOpenCandle(t *testing.T) {
	db := priceArchiveDB(t)
	now := time.Unix(1_000_000_000, 0)
	closed := priceCandle{T: now.Unix() - 3600, Close: 1}
	open := priceCandle{T: now.Unix() - 1800, Close: 2}
	if n, err := storeCandles(db, "1h", 3600, []priceCandle{closed, open}, now); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v, want only the closed candle", n, err)
	}
	if n, _ := storeCandles(db, "1h", 3600, []priceCandle{open}, now.Add(30*time.Minute)); n != 1 {
		t.Fatalf("closed later: n=%d, want 1", n)
	}
}

func TestCandleTimeframe(t *testing.T) {
	for sel, want := range map[string]string{"1h": "5m", "24h": "1h", "7d": "1h", "30d": "1d"} {
		tf, step := candleTimeframe(ohlcvRanges[sel])
		if tf != want || step != candleSteps[want] {
			t.Errorf("%s: got %s/%d, want %s/%d", sel, tf, step, want, candleSteps[want])
		}
	}
}

/*
ohlcvFixtureServer answers like the OHLCV API from the testdata files and

	trims each answer to the requested limit, newest first.
*/
func ohlcvFixtureServer(t *testing.T, calls *int32) *httptest.Server {
	t.Helper()
	files := map[string]string{"hour": "testdata/ohlcv_hour_168.json", "day": "testdata/ohlcv_day_30.json"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(calls, 1)
		path, ok := files[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("fixture: %v", err)
			return
		}
		var doc struct {
			Data struct {
				Attributes struct {
					List [][]float64 `json:"ohlcv_list"`
				} `json:"attributes"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Errorf("fixture: %v", err)
			return
		}
		list := doc.Data.Attributes.List
		if n, _ := strconv.Atoi(r.URL.Query().Get("limit")); n > 0 && n < len(list) {
			list = list[:n]
		}
		doc.Data.Attributes.List = list
		_ = json.NewEncoder(w).Encode(doc)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// The warmer's own fetches fill the archive: the 7d range backfills a week of
// hourly candles and the 30d range a month of daily ones, with one request per
// range and nothing else.
func TestPriceArchiveBackfillFromFixture(t *testing.T) {
	db := priceArchiveDB(t)
	var calls int32
	srv := ohlcvFixtureServer(t, &calls)
	old := ohlcvBaseURL
	ohlcvBaseURL = srv.URL + "/"
	t.Cleanup(func() { ohlcvBaseURL = old })

	for round := 1; round <= 2; round++ {
		for sel, want := range map[string]int{"24h": 24, "7d": 168, "30d": 30} {
			pts, err := fetchOHLCV(db, ohlcvRanges[sel])
			if err != nil {
				t.Fatalf("%s: %v", sel, err)
			}
			/* the chart points keep their old shape: oldest first */
			if len(pts) != want || pts[0].T >= pts[len(pts)-1].T {
				t.Fatalf("%s: %d points, first %d last %d", sel, len(pts), pts[0].T, pts[len(pts)-1].T)
			}
		}
		if got := atomic.LoadInt32(&calls); got != int32(3*round) {
			t.Fatalf("round %d: %d HTTP calls, want %d", round, got, 3*round)
		}
		/* 24h and 7d overlap, and a second round adds nothing */
		if h, d := countCandles(t, db, "1h"), countCandles(t, db, "1d"); h != 168 || d != 30 {
			t.Fatalf("round %d: stored %d hourly and %d daily, want 168 and 30", round, h, d)
		}
	}

	hours, err := readCandles(db, "1h")
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < len(hours); i++ {
		if hours[i].T-hours[i-1].T != 3600 {
			t.Fatalf("hourly gap or order break at %d: %d -> %d", i, hours[i-1].T, hours[i].T)
		}
	}
	first := hours[0]
	if first.Open != 0.23 || first.Close <= 0 || first.High < first.Low || first.Volume != 1000 {
		t.Fatalf("oldest hourly candle = %+v", first)
	}
}

// A fetch without a database still serves the chart and stores nothing.
func TestFetchOHLCVWithoutArchive(t *testing.T) {
	var calls int32
	srv := ohlcvFixtureServer(t, &calls)
	old := ohlcvBaseURL
	ohlcvBaseURL = srv.URL + "/"
	t.Cleanup(func() { ohlcvBaseURL = old })
	if pts, err := fetchOHLCV(nil, ohlcvRanges["30d"]); err != nil || len(pts) != 30 {
		t.Fatalf("pts=%d err=%v", len(pts), err)
	}
}

func getArchive(t *testing.T, db *sql.DB, query string) (int, map[string]json.RawMessage, priceArchivePayload) {
	t.Helper()
	rec := httptest.NewRecorder()
	handlePriceArchive(db)(rec, httptest.NewRequest("GET", "/api/price-archive"+query, nil))
	var raw map[string]json.RawMessage
	var p priceArchivePayload
	_ = json.Unmarshal(rec.Body.Bytes(), &raw)
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	return rec.Code, raw, p
}

func TestPriceArchiveEndpoint(t *testing.T) {
	db := priceArchiveDB(t)

	/* empty: an explicit zero count and an empty list */
	code, raw, p := getArchive(t, db, "")
	if code != 200 || string(raw["count"]) != "0" || string(raw["candles"]) != "[]" || p.Timeframe != "1d" || p.StepSeconds != 86400 {
		t.Fatalf("empty: code=%d body=%v", code, raw)
	}

	now := time.Unix(2_000_000_000, 0)
	day := int64(86400)
	base := now.Unix() - 10*day
	/* stored out of order, with a missing day, plus an hourly candle that
	   must not leak into the daily answer */
	daily := []priceCandle{{T: base + 3*day, Close: 3}, {T: base, Close: 1}, {T: base + day, Close: 2}}
	if _, err := storeCandles(db, "1d", day, daily, now); err != nil {
		t.Fatal(err)
	}
	if _, err := storeCandles(db, "1h", 3600, []priceCandle{{T: base, Close: 7}}, now); err != nil {
		t.Fatal(err)
	}

	code, _, p = getArchive(t, db, "?timeframe=1d")
	if code != 200 || p.Count != 3 || len(p.Candles) != 3 {
		t.Fatalf("daily: code=%d payload=%+v", code, p)
	}
	for i, want := range []int64{base, base + day, base + 3*day} {
		if c := p.Candles[i]; c.T != want || c.Timeframe != "1d" || c.FetchedAt != now.Unix() {
			t.Fatalf("candle %d = %+v, want t=%d oldest first", i, c, want)
		}
	}

	if _, _, p = getArchive(t, db, "?timeframe=1h"); p.Count != 1 || p.Candles[0].Close != 7 || p.StepSeconds != 3600 {
		t.Fatalf("hourly: %+v", p)
	}
	if code, raw, _ = getArchive(t, db, "?timeframe=1w"); code != http.StatusBadRequest || raw["error"] == nil {
		t.Fatalf("bad timeframe: code=%d body=%v", code, raw)
	}
}

// The card sits on the Payout Report page, loads when the page opens, and
// carries no fixed price or date.
func TestIndexHTML_PriceArchiveCard(t *testing.T) {
	section := sliceBetween(t, indexHTML, `<div id="section-payouts" class="section">`, `<div id="section-webhook" class="section">`)
	for _, want := range []string{
		`<span class="chart-title">Price archive</span>`,
		`onclick="paDownload()"`,
		`id="pa-chart"`,
		`An interval that no source holds stays a gap in the line`,
	} {
		if strings.Count(section, want) != 1 {
			t.Errorf("payout section: want exactly one %q", want)
		}
	}
	if strings.Count(indexHTML, `if(name==='payouts' && typeof paLoad==='function') paLoad();`) != 1 {
		t.Error("the archive must load when the Payout Report page opens")
	}
	code := priceSourcesJS(t) + sliceBetween(t, indexHTML, "/* ---- price archive ---- */", "/* ---- end price archive ---- */")
	low := strings.ToLower(code + section)
	for _, banned := range []string{"forecast", "predict", "interpolat", "average"} {
		if strings.Contains(low, banned) {
			t.Errorf("price archive mentions %q", banned)
		}
	}
}

func TestPriceArchiveCSVAndChart(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	code := priceSourcesJS(t) + sliceBetween(t, indexHTML, "/* ---- price archive ---- */", "/* ---- end price archive ---- */")
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	runNode(t, node, `
const els = {};
const document = {getElementById(id){ return els[id] || (els[id] = {textContent: '', innerHTML: ''}); }, querySelectorAll(){ return []; }};
`+csvField+code+`
const assert = (ok, msg) => { if (!ok) throw Error(msg); };
const H = 3600, t0 = 1700000000 - (1700000000 % H);
const c = (t, close) => ({t, timeframe: '1h', open: close, high: close, low: close, close, volume: 12.5, fetchedAt: t + H});

/* CSV: fixed header, ISO times, one line per candle, final CRLF */
const rows = [c(t0, 0.25), c(t0 + H, 0.3)];
const csv = paCsv(rows).split('\r\n');
assert(csv[0] === 'timeframe,time_utc,open_usd,high_usd,low_usd,close_usd,volume_usd,fetched_at_utc,source,interval_state,source_choice,also_stored,trades,carried,endpoint,validation_status,sources_agreed', 'header: ' + csv[0]);
assert(csv.length === 4 && csv[3] === '', 'want 2 lines and a final CRLF: ' + JSON.stringify(csv));
const iso = s => new Date(s * 1000).toISOString();
assert(csv[1] === '1h,' + iso(t0) + ',0.25,0.25,0.25,0.25,12.5,' + iso(t0 + H) + ',,traded interval,,,,false,,,', 'line 1: ' + csv[1]);
assert(paCsv([]).split('\r\n').length === 2 && paCsv(null) === paCsv([]), 'empty CSV is the header only');

/* chart: one segment per run of candles, a gap starts a new one, a lone
   candle is a dot, and no point is invented in the gap */
const one = paPath([c(t0, 1), c(t0 + H, 2), c(t0 + 2 * H, 3)], H, 600, 160);
assert((one.match(/M/g) || []).length === 1 && (one.match(/L/g) || []).length === 2, 'continuous: ' + one);
const gapped = paPath([c(t0, 1), c(t0 + H, 2), c(t0 + 5 * H, 3), c(t0 + 9 * H, 2), c(t0 + 10 * H, 1)], H, 600, 160);
assert((gapped.match(/M/g) || []).length === 3 && (gapped.match(/L/g) || []).length === 2 && gapped.includes(' h0'), 'gaps: ' + gapped);
assert(paPath([], H, 600, 160) === '', 'no candles, no path');

/* render: empty state, then the stored series */
PA = {timeframe: '1h', stepSeconds: H, count: 0, candles: []};
paRender();
assert(els['pa-info'].textContent.startsWith('No intervals stored yet.') && els['pa-chart'].innerHTML === '', 'empty state: ' + els['pa-info'].textContent);
PA = {timeframe: '1h', stepSeconds: H, count: 2, candles: rows};
paRender();
assert(els['pa-chart'].innerHTML.includes('class="pa-line"') && els['pa-info'].textContent.startsWith('2 hourly intervals since'), 'render: ' + els['pa-info'].textContent);
assert(els['pa-range'].textContent.includes('$0.25') && els['pa-range'].textContent.includes('$0.3'), 'range: ' + els['pa-range'].textContent);
`)
}
