package main

import (
	"database/sql"
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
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

// A poll that stores a row for the open epoch while the payload is being built
// must not become the finalizing row: candidates are limited to the payload's
// own as-of time, which is the newest reading the payload was built from.
func TestServedPendingIgnoresRowsNewerThanThePayload(t *testing.T) {
	db := servedTestDB(t)
	newest := servedSample{AsOfMillis: pendT0.UnixMilli(), BlockNumber: 7, BlockStartMillis: 1_000}
	/* the only epoch-bearing row is the open epoch, stored after the payload's
	   newest reading; no earlier reading names an epoch, so there is no epoch
	   bound to keep it out */
	openAt := pendT0.Add(5 * time.Hour).UnixMilli()
	if _, err := db.Exec(`INSERT INTO block_samples
		(as_of_millis, block_number, block_start_millis, block_end_millis, block_epoch, block_bytes,
		 epoch, epoch_bytes, epoch_start_millis, epoch_end_millis, fetched_at)
		VALUES (?, 8, 1000, 2000, 13, ?, 13, ?, ?, ?, 'x')`,
		openAt, 9*gb, 3*gb, pendStart, pendEnd); err != nil {
		t.Fatal(err)
	}
	p, err := servedPendingEpoch(db, newest)
	if err != nil {
		t.Fatal(err)
	}
	if p != nil {
		t.Fatalf("pending = %+v, want the row written after the payload excluded", p)
	}

	/* a closed epoch before the payload's time is still the answer, with a
	   reading of the open epoch as the bound */
	openBefore := pendT0.Add(-time.Minute).UnixMilli()
	if _, err := db.Exec(`INSERT INTO block_samples
		(as_of_millis, block_number, block_start_millis, block_end_millis, block_epoch, block_bytes,
		 epoch, epoch_bytes, epoch_start_millis, epoch_end_millis, fetched_at)
		VALUES (?, 6, 1000, 2000, 13, ?, 13, ?, ?, ?, 'x')`,
		openBefore, 3*gb, 3*gb, pendStart, pendEnd); err != nil {
		t.Fatal(err)
	}
	closedAt := pendT0.Add(-time.Hour).UnixMilli()
	if _, err := db.Exec(`INSERT INTO block_samples
		(as_of_millis, block_number, block_start_millis, block_end_millis, block_epoch, block_bytes,
		 epoch, epoch_bytes, epoch_start_millis, epoch_end_millis, fetched_at)
		VALUES (?, 5, 1000, 2000, 12, ?, 12, ?, ?, ?, 'x')`,
		closedAt, 4*gb, 2*gb, pendStart, pendEnd); err != nil {
		t.Fatal(err)
	}
	p, err = servedPendingEpoch(db, newest)
	if err != nil {
		t.Fatal(err)
	}
	if p == nil || p.Epoch != 12 || p.Bytes != 2*gb {
		t.Fatalf("pending = %+v, want the closed epoch 12", p)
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

// The server can send current_epoch and current_block with different as-of
// times. The pending row must say the epoch bytes are counted through the
// epoch's own as-of time.
func TestServedPendingUsesEpochAsOf(t *testing.T) {
	db := servedTestDB(t)
	blockAsOf := pendT0.Add(time.Hour)
	epochAsOf := pendT0.Add(40 * time.Minute)
	blk := servedBlockWire{BlockNumber: 5, StartMillis: 1_000, EndMillis: 2_000, ServedByteCount: pendLastBytes, AsOfMillis: blockAsOf.UnixMilli(), Epoch: 12}
	cur := &servedEpochWire{Epoch: 12, StartMillis: pendStart, EndMillis: pendEnd, ServedByteCount: pendLastBytes, AsOfMillis: epochAsOf.UnixMilli()}
	if _, err := storeServedSample(db, blk, cur, blockAsOf); err != nil {
		t.Fatal(err)
	}
	next := pendT0.Add(5 * time.Hour)
	nextBlk := servedBlockWire{BlockNumber: 6, StartMillis: 1_000, EndMillis: 2_000, ServedByteCount: gb, AsOfMillis: next.UnixMilli(), Epoch: 13}
	if _, err := storeServedSample(db, nextBlk, nil, next); err != nil {
		t.Fatal(err)
	}
	p, err := buildServedPayload(db)
	if err != nil {
		t.Fatal(err)
	}
	want := servedPending{Epoch: 12, Bytes: pendLastBytes, AsOfMillis: epochAsOf.UnixMilli(), StartMillis: pendStart, EndMillis: pendEnd}
	if p.Pending == nil || *p.Pending != want {
		t.Fatalf("pending = %+v, want %+v", p.Pending, want)
	}
	rec := httptest.NewRecorder()
	if err := json.NewEncoder(rec).Encode(p.Pending); err != nil {
		t.Fatal(err)
	}
	var wire map[string]int64
	if err := json.Unmarshal(rec.Body.Bytes(), &wire); err != nil {
		t.Fatal(err)
	}
	if wire["asOfMillis"] != epochAsOf.UnixMilli() {
		t.Fatalf("wire asOfMillis = %d, want the epoch as-of %d", wire["asOfMillis"], epochAsOf.UnixMilli())
	}
}

// A database written before epoch_as_of_millis existed migrates on open, and
// its rows fall back to the block as-of time.
func TestServedPendingLegacyRowFallsBackToBlockAsOf(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	blockAsOf := pendT0.Add(time.Hour).UnixMilli()
	next := pendT0.Add(5 * time.Hour).UnixMilli()
	for _, q := range []string{
		`CREATE TABLE block_samples (
			as_of_millis INTEGER PRIMARY KEY,
			block_number INTEGER NOT NULL,
			block_start_millis INTEGER NOT NULL DEFAULT 0,
			block_end_millis INTEGER NOT NULL DEFAULT 0,
			block_epoch INTEGER NOT NULL DEFAULT 0,
			block_bytes INTEGER NOT NULL,
			epoch INTEGER,
			epoch_bytes INTEGER,
			fetched_at TEXT NOT NULL,
			epoch_start_millis INTEGER,
			epoch_end_millis INTEGER)`,
	} {
		if _, err := legacy.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := legacy.Exec(`INSERT INTO block_samples
		(as_of_millis, block_number, block_epoch, block_bytes, epoch, epoch_bytes, epoch_start_millis, epoch_end_millis, fetched_at)
		VALUES (?, 5, 12, ?, 12, ?, ?, ?, 'x'), (?, 6, 13, ?, NULL, NULL, NULL, NULL, 'x')`,
		blockAsOf, pendLastBytes, pendLastBytes, pendStart, pendEnd, next, gb); err != nil {
		t.Fatal(err)
	}
	legacy.Close()

	t.Setenv("STATS_DB", path)
	db, err := openDB()
	if err != nil {
		t.Fatalf("openDB on legacy db: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	p, err := buildServedPayload(db)
	if err != nil {
		t.Fatal(err)
	}
	want := servedPending{Epoch: 12, Bytes: pendLastBytes, AsOfMillis: blockAsOf, StartMillis: pendStart, EndMillis: pendEnd}
	if p.Pending == nil || *p.Pending != want {
		t.Fatalf("pending = %+v, want %+v", p.Pending, want)
	}
	if p.Block == nil || p.Block.EpochAsOfMillis != nil {
		t.Fatalf("legacy block sample = %+v, want no epoch as-of", p.Block)
	}
}

// A reading that omits its own epoch must not filter every stored row out: the
// "finalizing" row would vanish for the one poll that carried no epoch.
func TestServedPendingSurvivesAnUnkeyedNewestSample(t *testing.T) {
	db := servedTestDB(t)
	seedClosedEpoch(t, db)

	/* the newest sample says nothing about the epoch it is in */
	newest := servedSample{AsOfMillis: pendT0.Add(6 * time.Hour).UnixMilli(), BlockNumber: 7, BlockStartMillis: 1_000}
	p, err := servedPendingEpoch(db, newest)
	if err != nil {
		t.Fatal(err)
	}
	if p == nil || p.Epoch != 12 || p.Bytes != pendLastBytes {
		t.Fatalf("pending = %+v, want the closed epoch 12", p)
	}

	/* the same through the payload the page reads */
	if _, err := db.Exec(`INSERT INTO block_samples
		(as_of_millis, block_number, block_start_millis, block_end_millis, block_epoch, block_bytes, fetched_at)
		VALUES (?, 7, 1000, 2000, 0, ?, ?)`,
		newest.AsOfMillis, 3*gb, pendT0.Add(6*time.Hour).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	payload, err := buildServedPayload(db)
	if err != nil {
		t.Fatal(err)
	}
	if payload.Pending == nil || payload.Pending.Epoch != 12 {
		t.Fatalf("payload pending = %+v, want epoch 12", payload.Pending)
	}

	/* a block with no epoch of its own still bounds by the open epoch, so an
	   open epoch is never shown as the finalizing one */
	openEpoch := int64(13)
	p, err = servedPendingEpoch(db, servedSample{AsOfMillis: newest.AsOfMillis, BlockNumber: 7, Epoch: &openEpoch})
	if err != nil {
		t.Fatal(err)
	}
	if p == nil || p.Epoch != 12 {
		t.Fatalf("pending with the open epoch known = %+v, want epoch 12", p)
	}
}

// A poll that omits both epoch identifiers must be bounded by the last reading
// that named an epoch. Unbounded, the query selects the open epoch's own row
// (it has running bytes) and shows it in place of the closed epoch.
func TestServedPendingUnkeyedNewestSkipsTheOpenEpoch(t *testing.T) {
	db := servedTestDB(t)
	seedClosedEpoch(t, db)
	/* a later poll still reports the open epoch 13 with running bytes, so the
	   newest epoch-carrying reading is the open epoch itself */
	at := pendT0.Add(5*time.Hour + 30*time.Minute)
	open := &servedEpochWire{Epoch: 13, StartMillis: pendStart, EndMillis: pendEnd, ServedByteCount: 3 * gb, AsOfMillis: at.UnixMilli()}
	blk := servedBlockWire{BlockNumber: 6, StartMillis: 1_000, EndMillis: 2_000, ServedByteCount: 3 * gb, AsOfMillis: at.UnixMilli(), Epoch: 13}
	if _, err := storeServedSample(db, blk, open, at); err != nil {
		t.Fatal(err)
	}
	/* the next poll drops both epoch identifiers */
	newest := servedSample{AsOfMillis: pendT0.Add(6 * time.Hour).UnixMilli(), BlockNumber: 7, BlockStartMillis: 1_000}
	p, err := servedPendingEpoch(db, newest)
	if err != nil {
		t.Fatal(err)
	}
	if p == nil || p.Epoch != 12 {
		t.Fatalf("pending = %+v, want the closed epoch 12, never the open 13", p)
	}
	/* the same through the payload the page reads */
	if _, err := db.Exec(`INSERT INTO block_samples
		(as_of_millis, block_number, block_start_millis, block_end_millis, block_epoch, block_bytes, fetched_at)
		VALUES (?, 7, 1000, 2000, 0, ?, ?)`,
		newest.AsOfMillis, 4*gb, time.UnixMilli(newest.AsOfMillis).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	payload, err := buildServedPayload(db)
	if err != nil {
		t.Fatal(err)
	}
	if payload.Pending == nil || payload.Pending.Epoch != 12 {
		t.Fatalf("payload pending = %+v, want epoch 12", payload.Pending)
	}
}

// The live coordinator numbers the block epoch one ahead of the epoch its
// served figure belongs to (block epoch 9 while the open epoch's figure is 8).
// Bounding the candidates by the block number made the OPEN epoch the
// finalizing row; the epoch the figure belongs to decides what is closed.
func TestServedPendingBoundByPayloadEpochNotBlockEpoch(t *testing.T) {
	db := servedTestDB(t)
	openStart := pendEnd
	openEnd := pendEnd + 2*time.Hour.Milliseconds()
	/* the reading that carries closed epoch 12 names block epoch 13, one ahead */
	if _, err := db.Exec(`INSERT INTO block_samples
		(as_of_millis, block_number, block_start_millis, block_end_millis, block_epoch, block_bytes,
		 epoch, epoch_bytes, epoch_start_millis, epoch_end_millis, fetched_at)
		VALUES (?, 5, 1000, 2000, 13, ?, 12, ?, ?, ?, 'x')`,
		pendT0.UnixMilli(), 30*gb, pendLastBytes, pendStart, pendEnd); err != nil {
		t.Fatal(err)
	}
	/* the newest reading is the OPEN epoch 13, whose block epoch is 14 */
	last := pendT0.Add(3 * time.Hour)
	if _, err := db.Exec(`INSERT INTO block_samples
		(as_of_millis, block_number, block_start_millis, block_end_millis, block_epoch, block_bytes,
		 epoch, epoch_bytes, epoch_start_millis, epoch_end_millis, epoch_as_of_millis, fetched_at)
		VALUES (?, 6, 1000, 2000, 14, ?, 13, ?, ?, ?, ?, 'x')`,
		last.UnixMilli(), 3*gb, 2*gb, openStart, openEnd, last.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	p, err := buildServedPayload(db)
	if err != nil {
		t.Fatal(err)
	}
	if p.Pending == nil || p.Pending.Epoch != 12 || p.Pending.Bytes != pendLastBytes {
		t.Fatalf("pending = %+v, want closed epoch 12, never the open epoch 13", p.Pending)
	}
}

func TestServedUnlistedEpochsKeepsLastRunningFigure(t *testing.T) {
	db := servedTestDB(t)
	cur := func(epoch, bytes int64, asOf time.Time) *servedEpochWire {
		return &servedEpochWire{Epoch: epoch, StartMillis: pendStart - int64(12-epoch)*7*86400000, EndMillis: pendStart - int64(11-epoch)*7*86400000,
			ServedByteCount: bytes, AsOfMillis: asOf.UnixMilli()}
	}
	blk := func(n, epoch, bytes int64, asOf time.Time) servedBlockWire {
		return servedBlockWire{BlockNumber: n, StartMillis: 1_000, EndMillis: 2_000, ServedByteCount: bytes, AsOfMillis: asOf.UnixMilli(), Epoch: epoch}
	}
	/* epoch 11 never finalizes in the listing: two readings, the later one wins.
	   epoch 10 is finalized and must not come back as unlisted. */
	for _, s := range []struct {
		epoch, bytes int64
		at           time.Time
	}{
		{10, 4 * gb, pendT0.Add(-30 * 24 * time.Hour)},
		{11, 5 * gb, pendT0.Add(-9 * 24 * time.Hour)},
		{11, 9 * gb, pendT0.Add(-8 * 24 * time.Hour)},
	} {
		if _, err := storeServedSample(db, blk(5, s.epoch, s.bytes, s.at), cur(s.epoch, s.bytes, s.at), s.at); err != nil {
			t.Fatal(err)
		}
	}
	seedClosedEpoch(t, db)
	if _, err := db.Exec(`INSERT INTO epoch_stats (epoch, points, share_bps, alpha_rao, settlement, start_millis, end_millis, finalized, served_bytes, updated_at)
		VALUES (10, 1, 1, NULL, 'v2', 0, 0, 1, ?, 'x')`, 4*gb); err != nil {
		t.Fatal(err)
	}
	p, err := buildServedPayload(db)
	if err != nil {
		t.Fatal(err)
	}
	if p.Pending == nil || p.Pending.Epoch != 12 {
		t.Fatalf("pending = %+v, want epoch 12", p.Pending)
	}
	if len(p.Unlisted) != 1 || p.Unlisted[0].Epoch != 11 || p.Unlisted[0].Bytes != 9*gb {
		t.Fatalf("unlisted = %+v, want epoch 11 with its last figure 9 GB", p.Unlisted)
	}
	if p.Unlisted[0].EndMillis <= p.Unlisted[0].StartMillis {
		t.Fatalf("unlisted dates not kept: %+v", p.Unlisted[0])
	}
}

func TestServedUnlistedIsEmptyWithoutPending(t *testing.T) {
	db := servedTestDB(t)
	p, err := buildServedPayload(db)
	if err != nil {
		t.Fatal(err)
	}
	if p.Unlisted != nil && len(p.Unlisted) != 0 {
		t.Fatalf("unlisted = %+v, want none", p.Unlisted)
	}
}
