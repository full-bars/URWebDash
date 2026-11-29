package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Fixtures only: every row below is written by hand, no source is asked.

var valNow = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

/* liveSlot is the newest closed 1h interval at valNow, settled an old one */
var (
	liveSlot    = valNow.Unix() - 3600 - valNow.Unix()%3600
	settledSlot = liveSlot - 48*3600
)

func vrow(t int64, source string, close float64, fetchedAt int64) priceCandle {
	return priceCandle{T: t, Timeframe: "1h", Source: source, Open: close, High: close, Low: close, Close: close, FetchedAt: fetchedAt}
}

func served(t *testing.T, rows []priceCandle) []priceCandle {
	t.Helper()
	_, merged, _ := validateRows(rows, "1h", valNow)
	return merged
}

// A stale row in a live interval is labelled and never served. The next
// source fills the interval, and an interval with only stale rows is not
// served at all. A settled interval keeps its old fetch.
func TestValidationStaleSourceIgnored(t *testing.T) {
	fresh, old := valNow.Unix()-60, valNow.Unix()-3*3600 /* 1h TTL is 2 hours */
	rows := []priceCandle{
		vrow(settledSlot, sourceBittensorAI, 1.00, old-48*3600),
		vrow(liveSlot-3600, sourceBittensorAI, 1.00, old),
		vrow(liveSlot, sourceBittensorAI, 1.00, old),
		vrow(liveSlot, sourceGecko, 1.01, fresh),
	}
	all, merged, sum := validateRows(rows, "1h", valNow)
	if len(merged) != 2 {
		t.Fatalf("want 2 served intervals (the only-stale one dropped), got %d: %+v", len(merged), merged)
	}
	if merged[0].T != settledSlot || merged[0].Stale {
		t.Errorf("a settled interval is never stale: %+v", merged[0])
	}
	got := merged[1]
	if got.T != liveSlot || got.Source != sourceGecko || got.Close != 1.01 {
		t.Errorf("the stale bittensor.ai row must not be served: %+v", got)
	}
	if got.Choice != choiceStaleSkipped || len(got.Excluded) != 1 || got.Excluded[0] != sourceBittensorAI+" (stale)" {
		t.Errorf("choice %q excluded %v", got.Choice, got.Excluded)
	}
	if got.Agreed != 1 || got.Compared != 1 {
		t.Errorf("a stale row is not compared: %d of %d", got.Agreed, got.Compared)
	}
	stale := 0
	for _, c := range all {
		if c.Stale {
			stale++
		}
	}
	if stale != 2 || sum.Stale != 2 || sum.BySource[sourceBittensorAI].Stale != 2 || sum.StaleTTLSeconds != 7200 {
		t.Errorf("stale rows stay listed and counted: %d / %+v", stale, sum)
	}
}

// One of three sources is more than 5% off the median. It is kept and
// labelled but not served, so the next source in order is served.
func TestValidationOutlierAmongThreeExcluded(t *testing.T) {
	rows := []priceCandle{
		vrow(settledSlot, sourceBittensorAI, 1.30, 1),
		vrow(settledSlot, sourceGecko, 1.00, 1),
		vrow(settledSlot, sourceTaostats, 1.02, 1),
	}
	all, merged, sum := validateRows(rows, "1h", valNow)
	got := merged[0]
	if got.Source != sourceTaostats || got.Close != 1.02 || got.Outlier || got.Disputed {
		t.Fatalf("the outlier must be skipped for the next source in order: %+v", got)
	}
	if got.Choice != choiceOutlierSkipped || got.Agreed != 2 || got.Compared != 3 {
		t.Errorf("choice %q, %d of %d agree", got.Choice, got.Agreed, got.Compared)
	}
	if len(got.Excluded) != 1 || got.Excluded[0] != sourceBittensorAI+" (outlier)" {
		t.Errorf("excluded: %v", got.Excluded)
	}
	if len(all) != 3 || !all[0].Outlier || all[0].Close != 1.30 || all[1].Outlier || all[2].Outlier {
		t.Errorf("the outlier stays stored with its own value: %+v", all)
	}
	if sum.Outliers != 1 || sum.BySource[sourceBittensorAI].Outliers != 1 || len(sum.Disputed) != 0 {
		t.Errorf("summary: %+v", sum)
	}
}

// Two sources more than 5% apart have no majority: the higher-priority one is
// served as stored and the interval is disputed. Nothing is averaged.
func TestValidationTwoSourceDisagreementDisputed(t *testing.T) {
	rows := []priceCandle{
		vrow(settledSlot, sourceBittensorAI, 1.00, 1),
		vrow(settledSlot, sourceGecko, 1.08, 1),
	}
	all, merged, sum := validateRows(rows, "1h", valNow)
	got := merged[0]
	if got.Source != sourceBittensorAI || got.Close != 1.00 || !got.Disputed || got.Outlier {
		t.Fatalf("keep the higher-priority row, mark it disputed: %+v", got)
	}
	if got.Agreed != 1 || got.Compared != 2 || got.Choice != choicePriority {
		t.Errorf("%d of %d agree, choice %q", got.Agreed, got.Compared, got.Choice)
	}
	if !all[0].Disputed || !all[1].Disputed || all[1].Outlier {
		t.Errorf("every row of a disputed interval says so, none is an outlier: %+v", all)
	}
	if len(sum.Disputed) != 1 || sum.Disputed[0] != settledSlot {
		t.Errorf("disputed slots: %v", sum.Disputed)
	}
	/* three rows, all far apart: no majority either */
	three := served(t, []priceCandle{
		vrow(settledSlot, sourceBittensorAI, 1.00, 1), vrow(settledSlot, sourceTaostats, 1.10, 1), vrow(settledSlot, sourceGecko, 1.20, 1),
	})
	if three[0].Source != sourceBittensorAI || !three[0].Disputed || three[0].Outlier {
		t.Errorf("three-way spread: %+v", three[0])
	}
}

// The measured normal spread between sources is about 4%. That is neither an
// outlier nor a dispute.
func TestValidationNoFalseOutlierAtFourPercent(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows []priceCandle
	}{
		{"two", []priceCandle{vrow(settledSlot, sourceBittensorAI, 1.00, 1), vrow(settledSlot, sourceGecko, 1.04, 1)}},
		{"three", []priceCandle{vrow(settledSlot, sourceBittensorAI, 1.04, 1), vrow(settledSlot, sourceTaostats, 1.00, 1), vrow(settledSlot, sourceGecko, 0.98, 1)}},
		{"three-low", []priceCandle{vrow(settledSlot, sourceBittensorAI, 0.96, 1), vrow(settledSlot, sourceTaostats, 1.00, 1), vrow(settledSlot, sourceGecko, 1.00, 1)}},
	} {
		all, merged, sum := validateRows(tc.rows, "1h", valNow)
		got := merged[0]
		if got.Source != sourceBittensorAI || got.Disputed || got.Agreed != len(tc.rows) || got.Compared != len(tc.rows) {
			t.Errorf("%s: %+v", tc.name, got)
		}
		for _, c := range all {
			if c.Outlier || c.Disputed {
				t.Errorf("%s: false label on %+v", tc.name, c)
			}
		}
		if sum.Outliers != 0 || len(sum.Disputed) != 0 {
			t.Errorf("%s: summary %+v", tc.name, sum)
		}
	}
}

// An RPC row keeps its full source name, and the endpoint is read from it.
func TestValidationSourceLabelSurvives(t *testing.T) {
	src := rpcSourceLabel("openTensor archive")
	rows := []priceCandle{vrow(settledSlot, src, 1.00, 1), vrow(settledSlot+3600, taostatsRPCLabel, 1.00, 1), vrow(settledSlot+7200, sourceGecko, 1.00, 1)}
	all, merged, _ := validateRows(rows, "1h", valNow)
	want := []struct{ source, endpoint string }{{src, "openTensor archive"}, {taostatsRPCLabel, taostatsRPCLabel}, {sourceGecko, ""}}
	for i, w := range want {
		if merged[i].Source != w.source || merged[i].Endpoint != w.endpoint || all[i].Source != w.source || all[i].Endpoint != w.endpoint {
			t.Errorf("row %d: served %q/%q, listed %q/%q, want %+v", i, merged[i].Source, merged[i].Endpoint, all[i].Source, all[i].Endpoint, w)
		}
	}
}

type countingTransport struct{ n atomic.Int64 }

func (c *countingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.n.Add(1)
	return nil, http.ErrUseLastResponse
}

// The checks read stored rows only. The archive endpoint with stale, outlier
// and disputed rows makes no outbound request, and the payload carries the
// labels in the readout rows and the coverage summary.
func TestValidationMakesNoFetch(t *testing.T) {
	ct := &countingTransport{}
	orig := http.DefaultTransport
	http.DefaultTransport = ct
	t.Cleanup(func() { http.DefaultTransport = orig })

	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "v.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := ensurePriceArchiveSchema(db); err != nil {
		t.Fatal(err)
	}
	put := func(c priceCandle) {
		if _, err := db.Exec(`INSERT INTO price_candles (timeframe, ts, source, open, high, low, close, volume, fetched_at, carried)
			VALUES ('1h', ?, ?, ?, ?, ?, ?, 0, ?, 0)`, c.T, c.Source, c.Open, c.High, c.Low, c.Close, c.FetchedAt); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []priceCandle{
		vrow(settledSlot, sourceBittensorAI, 1.30, 1), vrow(settledSlot, sourceTaostats, 1.00, 1), vrow(settledSlot, sourceGecko, 1.01, 1),
		vrow(settledSlot+3600, sourceBittensorAI, 1.00, 1), vrow(settledSlot+3600, sourceGecko, 1.10, 1),
		vrow(liveSlot, sourceBittensorAI, 1.00, valNow.Unix()-3*3600), vrow(liveSlot, sourceGecko, 1.00, valNow.Unix()),
	} {
		put(c)
	}
	for _, src := range []string{sourceBittensorAI, sourceTaostats, sourceGecko} {
		if err := refreshCoverage(db, src, "1h"); err != nil {
			t.Fatal(err)
		}
	}
	clock := func() time.Time { return valNow }
	p := archiveRequest(t, db, clock, "/api/price-archive?timeframe=1h")
	all := archiveRequest(t, db, clock, "/api/price-archive?timeframe=1h&view=all")
	if n := ct.n.Load(); n != 0 {
		t.Fatalf("validation made %d outbound requests", n)
	}
	if p.Validation.Stale != 1 || p.Validation.Outliers != 1 || len(p.Validation.Disputed) != 1 || p.Validation.Disputed[0] != settledSlot+3600 {
		t.Errorf("validation: %+v", p.Validation)
	}
	byCov := map[string]coverageRow{}
	for _, c := range p.Coverage {
		byCov[c.Source] = c
	}
	if byCov[sourceBittensorAI].OutlierRows != 1 || byCov[sourceBittensorAI].StaleRows != 1 || byCov[sourceGecko].DisputedSlots != 1 {
		t.Errorf("coverage: %+v", p.Coverage)
	}
	if len(p.Candles) != 3 || p.Candles[0].Source != sourceTaostats || !p.Candles[1].Disputed || p.Candles[2].Source != sourceGecko {
		t.Errorf("served: %+v", p.Candles)
	}
	if all.View != "all" || len(all.Candles) != 7 || all.Candles[0].Choice != "" {
		t.Errorf("view=all lists every labelled row: %+v", all.Candles)
	}
}

func archiveRequest(t *testing.T, db *sql.DB, clock func() time.Time, url string) priceArchivePayload {
	t.Helper()
	rec := httptest.NewRecorder()
	handlePriceArchiveFill(db, envOf(nil), nil, clock)(rec, httptest.NewRequest("GET", url, nil))
	if rec.Code != 200 {
		t.Fatalf("archive: %d %s", rec.Code, rec.Body.String())
	}
	var p priceArchivePayload
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// The archive tip explains its chips. Markets renders the same source checks
// in the inspector and details panel, exercised in TestMarketsPriceViews.
func TestValidationReadoutAndCSV(t *testing.T) {
	for _, want := range []string{"Status chip: STALE", "DISPUTED (sources over 5% apart, no majority)"} {
		if strings.Count(indexHTML, want) != 1 {
			t.Errorf("archive legend must explain the chip: %q", want)
		}
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	src := priceSourcesJS(t)
	csvField := sliceBetween(t, indexHTML, "function prCsvField(v){", "function prCsv(rows){")
	pa := sliceBetween(t, indexHTML, "/* ---- price archive ---- */", "/* ---- end price archive ---- */")
	runNode(t, node, csvField+src+pa+`
const assert = (ok, msg) => { if (!ok) throw Error(msg); };
const d = {t: 1764316800, timeframe: '1h', source: 'bittensor.ai', close: 1, open: 1, high: 1, low: 1, volume: 0, fetchedAt: 1764320400,
  disputed: true, agreed: 1, compared: 2, choice: 'first in source order', alsoStored: ['geckoterminal']};
const r = {t: 1764320400, timeframe: '1h', source: 'bittensor-rpc (openTensor archive)', endpoint: 'openTensor archive', close: 1, open: 1, high: 1, low: 1,
  volume: 0, fetchedAt: 1764324000, agreed: 2, compared: 3, excluded: ['geckoterminal (outlier)'], choice: 'higher source is an outlier'};
assert(srcChips(d) === '<span class="src-chip src-disputed">DISPUTED</span>', 'chip: ' + srcChips(d));
assert(srcCheck(d).startsWith('disputed: sources differ by more than 5% with no majority'), 'check: ' + srcCheck(d));
assert(srcAgree(d) === '1 of 2 sources agree' && srcAgree(r) === '2 of 3 sources agree', 'agree');
assert(srcCheck(r) === 'excluded: geckoterminal (outlier)' && srcChips(r) === '', 'served row check: ' + srcCheck(r));
assert(srcCheck({source: 'x'}) === 'no conflict', 'no label');
const csv = paCsv([d, r]).split('\r\n');
assert(csv[1].endsWith(',bittensor.ai,traded interval,first in source order,geckoterminal,,false,,disputed,1/2'), 'disputed row: ' + csv[1]);
assert(csv[2].endsWith(',bittensor-rpc (openTensor archive),traded interval,higher source is an outlier,,,false,openTensor archive,,2/3'), 'rpc row: ' + csv[2]);
assert(srcValidation({validation: {stale: 1, outliers: 2, disputed: [5]}}) === 'Checks: 1 stale and 2 outlier rows kept but not served, 1 disputed interval.', srcValidation({validation: {stale: 1, outliers: 2, disputed: [5]}}));
console.log('ok');
`)
}
