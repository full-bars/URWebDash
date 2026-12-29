package main

import (
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"
)

// The range reader returns the last reading at or before the range start,
// every reading inside (start, end], and the first one after the end. The
// boundary readings are what let the calendar clip a day's coverage and see a
// span that crosses local midnight, without putting any bytes in a day the
// range did not ask for.
func TestServedDaysReadsBoundarySamples(t *testing.T) {
	db := servedTestDB(t)
	at := func(h int) time.Time { return servedT0.Add(time.Duration(h) * time.Hour) }
	bytes := []int64{10, 12, 14, 16, 18, 20, 22, 24}
	for h, b := range bytes {
		if _, err := storeServedSample(db, blockAt(1, b*gb, at(h)), nil, servedT0); err != nil {
			t.Fatal(err)
		}
	}
	start, end := at(2).UnixMilli(), at(5).UnixMilli()
	p, err := buildServedDaysPayload(db, start, end)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Intervals) != 4 {
		t.Fatalf("intervals = %d, want 4 (from the reading at start through the one after end): %+v", len(p.Intervals), p.Intervals)
	}
	if p.Intervals[0].FromMillis != start || p.Intervals[3].ToMillis != at(6).UnixMilli() {
		t.Fatalf("interval span = %d..%d, want the reading at start through the first reading after end",
			p.Intervals[0].FromMillis, p.Intervals[3].ToMillis)
	}
	for i, iv := range p.Intervals {
		if iv.Kind != servedKindInterval || iv.Bytes == nil || *iv.Bytes != 2*gb {
			t.Fatalf("interval %d = %+v, want 2 GB", i, iv)
		}
	}
	if p.FirstAsOf != at(0).UnixMilli() || p.LatestAsOf != at(7).UnixMilli() {
		t.Fatalf("bounds = %d..%d, want %d..%d", p.FirstAsOf, p.LatestAsOf, at(0).UnixMilli(), at(7).UnixMilli())
	}
}

// A reading before the range and the first one inside it pair into one
// interval that crosses the start edge, and a reading after the end closes the
// last day's coverage without adding bytes inside the range.
func TestServedDaysCarriesAcrossTheRangeEdge(t *testing.T) {
	db := servedTestDB(t)
	at := func(min int) time.Time { return servedT0.Add(time.Duration(min) * time.Minute) }
	storeServedSample(db, blockAt(1, 10*gb, at(0)), nil, servedT0)
	storeServedSample(db, blockAt(1, 13*gb, at(90)), nil, servedT0)   // inside
	storeServedSample(db, blockAt(1, 16*gb, at(200)), nil, servedT0)  // first after end
	storeServedSample(db, blockAt(1, 99*gb, at(4000)), nil, servedT0) // far outside
	p, err := buildServedDaysPayload(db, at(60).UnixMilli(), at(150).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Intervals) != 2 {
		t.Fatalf("intervals = %d, want 2: %+v", len(p.Intervals), p.Intervals)
	}
	first, trail := p.Intervals[0], p.Intervals[1]
	if first.FromMillis != at(0).UnixMilli() || first.ToMillis != at(90).UnixMilli() || first.Bytes == nil || *first.Bytes != 3*gb {
		t.Fatalf("the interval crossing the start = %+v, want 3 GB from the reading before the range", first)
	}
	if trail.FromMillis != at(90).UnixMilli() || trail.ToMillis != at(200).UnixMilli() || trail.Bytes == nil || *trail.Bytes != 3*gb {
		t.Fatalf("the interval crossing the end = %+v, want the reading after the range", trail)
	}
	if p.LatestAsOf != at(4000).UnixMilli() {
		t.Fatalf("latestAsOf = %d, want the newest reading on file", p.LatestAsOf)
	}
}

func TestServedDaysRangeBounds(t *testing.T) {
	db := servedTestDB(t)
	storeServedSample(db, blockAt(1, 10*gb, servedT0), nil, servedT0)
	day := int64(24 * time.Hour / time.Millisecond)
	for name, tc := range map[string][2]int64{
		"no start":            {0, day},
		"reversed":            {day, day / 2},
		"empty range":         {day, day},
		"longer than a month": {day, day + 36*day},
	} {
		if _, err := buildServedDaysPayload(db, tc[0], tc[1]); err != errServedDaysRange {
			t.Errorf("%s: err = %v, want the range refusal", name, err)
		}
	}
	rec := httptest.NewRecorder()
	handleServedDays(db)(rec, httptest.NewRequest("GET", "/api/served/days?start=x&end=y", nil))
	if rec.Code != 400 {
		t.Fatalf("non-numeric bounds = %d, want 400", rec.Code)
	}
	rec = httptest.NewRecorder()
	handleServedDays(db)(rec, httptest.NewRequest("GET", "/api/served/days", nil))
	if rec.Code != 400 {
		t.Fatalf("missing bounds = %d, want 400", rec.Code)
	}
}

// One month of local boundaries, which is what the page asks for, is accepted.
func TestServedDaysAcceptsAMonth(t *testing.T) {
	db := servedTestDB(t)
	storeServedSample(db, blockAt(1, 10*gb, servedT0), nil, servedT0)
	start := servedT0.UnixMilli()
	end := start + int64(31*24*time.Hour/time.Millisecond) + 3600e3 // 31 days and a DST shift
	if _, err := buildServedDaysPayload(db, start, end); err != nil {
		t.Fatalf("a month range was refused: %v", err)
	}
}

func TestServedDaysRouteAndEmptyDatabase(t *testing.T) {
	db := servedTestDB(t)
	resetArchiveEnd()
	t.Cleanup(resetArchiveEnd)

	rec := httptest.NewRecorder()
	handleServedDays(db)(rec, httptest.NewRequest("GET", "/api/served/days?start=1000&end=2000", nil))
	if rec.Code != 200 {
		t.Fatalf("empty database = %d: %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("headers = %q %q", rec.Header().Get("Content-Type"), rec.Header().Get("Cache-Control"))
	}
	var empty servedDaysPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &empty); err != nil {
		t.Fatal(err)
	}
	if empty.Intervals == nil || len(empty.Intervals) != 0 || empty.FirstAsOf != 0 || empty.LatestAsOf != 0 || empty.ArchiveEnd != 0 {
		t.Fatalf("empty database answer = %+v", empty)
	}
	if strings.Contains(rec.Body.String(), "null") {
		t.Errorf("intervals must be an empty list, not null: %s", rec.Body.String())
	}

	storeServedSample(db, blockAt(1, 10*gb, servedT0), nil, servedT0)
	storeServedSample(db, blockAt(1, 12*gb, servedT0.Add(time.Hour)), nil, servedT0)
	rec = httptest.NewRecorder()
	start := servedT0.UnixMilli() - 3600e3
	end := servedT0.UnixMilli() + 2*3600e3
	handleServedDays(db)(rec, httptest.NewRequest("GET", "/api/served/days?start="+itoa(start)+"&end="+itoa(end), nil))
	if rec.Code != 200 {
		t.Fatalf("range route = %d: %s", rec.Code, rec.Body.String())
	}
	var p servedDaysPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if len(p.Intervals) != 1 || p.Intervals[0].Bytes == nil || *p.Intervals[0].Bytes != 2*gb {
		t.Fatalf("range answer = %+v", p)
	}
	if p.FirstAsOf != servedT0.UnixMilli() || p.LatestAsOf != servedT0.Add(time.Hour).UnixMilli() {
		t.Fatalf("bounds = %d..%d", p.FirstAsOf, p.LatestAsOf)
	}
}

func itoa(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// The archive cutoff the old counters end at is carried as milliseconds.
func TestServedDaysCarriesTheArchiveCutoff(t *testing.T) {
	resetArchiveEnd()
	t.Cleanup(resetArchiveEnd)
	db := servedTestDB(t)
	put := func(at string, total int64) {
		if _, err := db.Exec("INSERT INTO wallet_stats(paid_bytes, unpaid_bytes, created_at, updated_at) VALUES(?,0,?,?)", total, at, at); err != nil {
			t.Fatal(err)
		}
	}
	put("2030-11-10T00:00:00Z", 100*gb)
	put("2030-11-10T10:00:00Z", 100*gb)
	put("2030-11-10T11:00:00Z", 90*gb)
	put("2030-11-10T12:00:00Z", 90*gb)
	put("2030-11-10T13:00:00Z", 90*gb)
	p, err := buildServedDaysPayload(db, 1, 1000)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := time.Parse(time.RFC3339, "2030-11-10T12:00:00Z")
	if p.ArchiveEnd != want.UnixMilli() {
		t.Fatalf("archiveEnd = %d, want %d (one row after the drop)", p.ArchiveEnd, want.UnixMilli())
	}
}

// A range with more readings than one response should carry is refused, not
// silently truncated.
func TestServedDaysRefusesTooManySamples(t *testing.T) {
	db := servedTestDB(t)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO block_samples
		(as_of_millis, block_number, block_start_millis, block_end_millis, block_epoch, block_bytes, fetched_at)
		VALUES(?, 1, 0, 0, 1, ?, '2030-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	base := servedT0.UnixMilli()
	for i := 0; i < servedDaysSamplesCap+1; i++ {
		if _, err := stmt.Exec(base+int64(i)*60000, i); err != nil {
			t.Fatal(err)
		}
	}
	stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	start, end := base+30000, base+int64(servedDaysSamplesCap)*60000
	if _, err := buildServedDaysPayload(db, start, end); err != errServedDaysTooMany {
		t.Fatalf("err = %v, want errServedDaysTooMany", err)
	}
	rec := httptest.NewRecorder()
	handleServedDays(db)(rec, httptest.NewRequest("GET", "/api/served/days?start="+itoa(start)+"&end="+itoa(end), nil))
	if rec.Code != 400 {
		t.Fatalf("status = %d, want 400 for an overfull range", rec.Code)
	}
}

// The one-year payload stays as it is: same constants, same fields.
func TestServedPayloadShapeUnchanged(t *testing.T) {
	if servedHistoryDays != 365 || servedSamplesCap != 10000 {
		t.Fatalf("payload bounds = %d days / %d samples, want 365 / 10000", servedHistoryDays, servedSamplesCap)
	}
	db := servedTestDB(t)
	storeServedSample(db, blockAt(1, 10*gb, servedT0), nil, servedT0)
	storeServedSample(db, blockAt(1, 12*gb, servedT0.Add(time.Hour)), nil, servedT0)
	body, err := json.Marshal(buildServedPayloadMust(t, db))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	want := "block intervals last24h pending samples total unlisted weeks"
	if got := strings.Join(keys, " "); got != want {
		t.Fatalf("payload fields = %q, want %q", got, want)
	}
}

func buildServedPayloadMust(t *testing.T, db *sql.DB) servedPayload {
	t.Helper()
	p, err := buildServedPayload(db)
	if err != nil {
		t.Fatal(err)
	}
	return p
}
