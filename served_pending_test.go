package main

import (
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"
)

/*
The closed epoch's figures in these tests are made up. They only need to be

	distinct so a wrong field shows.
*/
var (
	pendT0        = time.Date(2031, 3, 2, 9, 0, 0, 0, time.UTC)
	pendStart     = pendT0.Add(-7 * 24 * time.Hour).UnixMilli()
	pendEnd       = pendT0.Add(2 * time.Hour).UnixMilli()
	pendLastBytes = 41*gb + 123
)

// seedClosedEpoch stores two samples of epoch 12 while block epoch 12 is open,
// then one sample of the next block, epoch 13, that no longer carries epoch 12.
func seedClosedEpoch(t *testing.T, db *sql.DB) {
	t.Helper()
	cur := func(bytes int64, asOf time.Time) *servedEpochWire {
		return &servedEpochWire{Epoch: 12, StartMillis: pendStart, EndMillis: pendEnd, ServedByteCount: bytes, AsOfMillis: asOf.UnixMilli()}
	}
	blk := func(n, epoch, bytes int64, asOf time.Time) servedBlockWire {
		return servedBlockWire{BlockNumber: n, StartMillis: 1_000, EndMillis: 2_000, ServedByteCount: bytes, AsOfMillis: asOf.UnixMilli(), Epoch: epoch}
	}
	if _, err := storeServedSample(db, blk(5, 12, 30*gb, pendT0), cur(30*gb, pendT0), pendT0); err != nil {
		t.Fatal(err)
	}
	last := pendT0.Add(time.Hour)
	if _, err := storeServedSample(db, blk(5, 12, pendLastBytes, last), cur(pendLastBytes, last), last); err != nil {
		t.Fatal(err)
	}
	next := pendT0.Add(5 * time.Hour)
	if _, err := storeServedSample(db, blk(6, 13, 2*gb, next), nil, next); err != nil {
		t.Fatal(err)
	}
}

func TestServedPendingShowsClosedUnfinalizedEpoch(t *testing.T) {
	db := servedTestDB(t)
	seedClosedEpoch(t, db)
	p, err := buildServedPayload(db)
	if err != nil {
		t.Fatal(err)
	}
	want := servedPending{Epoch: 12, Bytes: pendLastBytes, AsOfMillis: pendT0.Add(time.Hour).UnixMilli(), StartMillis: pendStart, EndMillis: pendEnd}
	if p.Pending == nil || *p.Pending != want {
		t.Fatalf("pending = %+v, want %+v", p.Pending, want)
	}
}

func TestServedPendingKeptWhileEpochRowIsNotFinalized(t *testing.T) {
	db := servedTestDB(t)
	seedClosedEpoch(t, db)
	if _, err := db.Exec(`INSERT INTO epoch_stats (epoch, points, start_millis, end_millis, finalized, updated_at)
		VALUES (12, 0, ?, ?, 0, 'x')`, pendStart, pendEnd); err != nil {
		t.Fatal(err)
	}
	p, err := buildServedPayload(db)
	if err != nil || p.Pending == nil || p.Pending.Epoch != 12 {
		t.Fatalf("pending = %+v (%v), want epoch 12", p.Pending, err)
	}
}

func TestServedPendingOmittedOnceFinalized(t *testing.T) {
	db := servedTestDB(t)
	seedClosedEpoch(t, db)
	if _, err := db.Exec(`INSERT INTO epoch_stats (epoch, points, start_millis, end_millis, finalized, served_bytes, updated_at)
		VALUES (12, 5, ?, ?, 1, ?, 'x')`, pendStart, pendEnd, pendLastBytes); err != nil {
		t.Fatal(err)
	}
	p, err := buildServedPayload(db)
	if err != nil {
		t.Fatal(err)
	}
	if p.Pending != nil {
		t.Fatalf("pending = %+v, want nil once epoch 12 is finalized", p.Pending)
	}
}

func TestServedPendingOmittedWithoutOlderEpochSample(t *testing.T) {
	db := servedTestDB(t)
	// Only samples of the open epoch: nothing has closed yet.
	open := &servedEpochWire{Epoch: 13, StartMillis: pendStart, EndMillis: pendEnd, ServedByteCount: 9 * gb}
	blk := servedBlockWire{BlockNumber: 6, StartMillis: 1_000, EndMillis: 2_000, ServedByteCount: 9 * gb, AsOfMillis: pendT0.UnixMilli(), Epoch: 13}
	if _, err := storeServedSample(db, blk, open, pendT0); err != nil {
		t.Fatal(err)
	}
	// An older block with no epoch figure must not count either.
	old := servedBlockWire{BlockNumber: 5, StartMillis: 1_000, EndMillis: 2_000, ServedByteCount: gb, AsOfMillis: pendT0.Add(-time.Hour).UnixMilli(), Epoch: 12}
	if _, err := storeServedSample(db, old, nil, pendT0); err != nil {
		t.Fatal(err)
	}
	p, err := buildServedPayload(db)
	if err != nil {
		t.Fatal(err)
	}
	if p.Pending != nil {
		t.Fatalf("pending = %+v, want nil", p.Pending)
	}
	empty, err := buildServedPayload(servedTestDB(t))
	if err != nil || empty.Pending != nil {
		t.Fatalf("empty db pending = %+v (%v), want nil", empty.Pending, err)
	}
}

func TestServedPendingOnAPIAndDashboard(t *testing.T) {
	db := servedTestDB(t)
	seedClosedEpoch(t, db)
	rec := httptest.NewRecorder()
	handleServed(db)(rec, httptest.NewRequest("GET", "/api/served", nil))
	var got struct {
		Pending map[string]int64 `json:"pending"`
		Block   json.RawMessage  `json:"block"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Pending["epoch"] != 12 || got.Pending["bytes"] != pendLastBytes ||
		got.Pending["asOfMillis"] != pendT0.Add(time.Hour).UnixMilli() ||
		got.Pending["startMillis"] != pendStart || got.Pending["endMillis"] != pendEnd {
		t.Fatalf("/api/served pending = %v", got.Pending)
	}
	if len(got.Block) == 0 || string(got.Block) == "null" {
		t.Fatal("/api/served lost its block field")
	}
	d, _, _ := buildDashData(db, "")
	if d.Served.Pending == nil || d.Served.Pending.Epoch != 12 {
		t.Fatalf("dashboard served.pending = %+v", d.Served.Pending)
	}
}
