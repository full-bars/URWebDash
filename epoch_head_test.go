package main

import (
	"strings"
	"testing"
	"time"
)

func epochGeometryForTest() snEpoch {
	return snEpoch{
		Epoch: 8, StartBlock: 9600028, CommitBlock: 9651628,
		Finalize: 9664828, TEpochBlock: 50400,
	}
}

func settledEpoch7(now time.Time, age time.Duration) epochView {
	root := 0.72
	return epochView{Epoch: 7, EndMillis: now.Add(-age).UnixMilli(), Alpha: &root}
}

// A block read from the chain is the measurement the card trusts first.
func TestEpochHeadPrefersTheLiveBlock(t *testing.T) {
	sn := epochGeometryForTest()
	now := time.Now()
	got := epochHeadFrom(sn, 9628000, 9610000, []epochView{settledEpoch7(now, 48*time.Hour)}, now, 12)
	if !got.Known || got.Block != 9628000 || got.Source != "the live chain quote" {
		t.Fatalf("head = %+v, want the live block", got)
	}
}

// Without a live block the served-bytes sample stands in: an older measurement
// beats an estimate.
func TestEpochHeadFallsBackToTheServedBlock(t *testing.T) {
	sn := epochGeometryForTest()
	now := time.Now()
	got := epochHeadFrom(sn, 0, 9615000, []epochView{settledEpoch7(now, 48*time.Hour)}, now, 12)
	if !got.Known || got.Block != 9615000 {
		t.Fatalf("head = %+v, want the served block", got)
	}
	if got.Source != "the served-bytes block sample" {
		t.Fatalf("source = %q", got.Source)
	}
}

// A block outside the epoch is not this epoch's position.
func TestEpochHeadIgnoresABlockOutsideTheEpoch(t *testing.T) {
	sn := epochGeometryForTest()
	now := time.Now()
	for _, b := range []int64{0, sn.StartBlock - 1, sn.Finalize + 1} {
		got := epochHeadFrom(sn, b, b, nil, now, 12)
		if got.Known {
			t.Fatalf("block %d: head = %+v, want unknown when nothing pins the window", b, got)
		}
	}
}

// The last resort is the previous epoch's end time, and only a settled one.
func TestEpochHeadEstimatesFromASettledPreviousEpoch(t *testing.T) {
	sn := epochGeometryForTest()
	now := time.Now()
	got := epochHeadFrom(sn, 0, 0, []epochView{settledEpoch7(now, 48*time.Hour)}, now, 12)
	if !got.Known {
		t.Fatal("a settled previous epoch should anchor the estimate")
	}
	if want := sn.StartBlock + 48*3600/12; got.Block != want {
		t.Fatalf("head = %d, want %d (two days of blocks past the start)", got.Block, want)
	}
	if got.Source != "the previous epoch's end time" {
		t.Fatalf("source = %q", got.Source)
	}
}

// A future end time is not an anchor: it would pin the head at the start block.
func TestEpochHeadIgnoresAFutureEndTime(t *testing.T) {
	sn := epochGeometryForTest()
	now := time.Now()
	got := epochHeadFrom(sn, 0, 0, []epochView{{Epoch: 7, EndMillis: now.Add(48 * time.Hour).UnixMilli()}}, now, 12)
	if got.Known {
		t.Fatalf("head = %+v, want unknown: a future end cannot anchor the estimate", got)
	}
}

// The note names a late finalize instead of leaving a silent gap.
func TestEpochNoteExplainsALateFinalize(t *testing.T) {
	sn := epochGeometryForTest()
	now := time.Now()
	got := epochHeadFrom(sn, 9628000, 0, nil, now, 12)
	unsettled := []epochView{{Epoch: 7, EndMillis: now.Add(-48 * time.Hour).UnixMilli()}}
	note := epochNote(sn, unsettled, got, now)
	if !strings.Contains(note, "has not settled yet") || !strings.Contains(note, "live chain quote") {
		t.Fatalf("note = %q, want it to name the late finalize and the source", note)
	}

	settled := []epochView{settledEpoch7(now, 48*time.Hour)}
	if n := epochNote(sn, settled, got, now); n != "" {
		t.Fatalf("note = %q, want none when the previous epoch settled", n)
	}
}

// An unknown position says so, and never claims a zero.
func TestEpochNoteExplainsAnUnknownPosition(t *testing.T) {
	sn := epochGeometryForTest()
	note := epochNote(sn, nil, epochHeadResult{}, time.Now())
	if !strings.Contains(note, "unknown") {
		t.Fatalf("note = %q, want it to name the unknown position", note)
	}
}

// The served-bytes sample is only used while it is recent.
func TestRecentServedBlockNeedsAFreshSample(t *testing.T) {
	db := testDB(t)
	if err := ensureServedSchema(db); err != nil {
		t.Fatalf("served schema: %v", err)
	}
	now := time.Now()
	insert := func(block int64, asOf time.Time) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO block_samples
			(as_of_millis, block_number, block_start_millis, block_end_millis, block_epoch, block_bytes, fetched_at)
			VALUES (?, ?, 0, 0, 0, 0, '')`, asOf.UnixMilli(), block); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	insert(9615000, now.Add(-40*time.Minute))
	if b := recentServedBlock(db, now); b != 0 {
		t.Fatalf("block = %d, want 0 for a sample older than half an hour", b)
	}
	insert(9616000, now.Add(-2*time.Minute))
	if b := recentServedBlock(db, now); b != 9616000 {
		t.Fatalf("block = %d, want the fresh sample 9616000", b)
	}
}

// An end time with no root is not a settled epoch: it is the late-finalize case,
// so it anchors nothing and the note has to say so.
func TestEpochAnEndTimeWithoutARootIsNotSettled(t *testing.T) {
	sn := epochGeometryForTest()
	now := time.Now()
	noRoot := epochView{Epoch: 7, EndMillis: now.Add(-48 * time.Hour).UnixMilli()}
	got := epochHeadFrom(sn, 0, 0, []epochView{noRoot}, now, 12)
	if got.Known {
		t.Fatalf("head = %+v, want unknown: a row without a root is not settlement", got)
	}
	live := epochHeadFrom(sn, 9628000, 0, []epochView{noRoot}, now, 12)
	if note := epochNote(sn, []epochView{noRoot}, live, now); !strings.Contains(note, "has not settled yet") {
		t.Fatalf("note = %q, want it to name the unsettled previous epoch", note)
	}
}

// A failed history read establishes nothing: the card must not claim the
// previous epoch is late when it simply has no rows to look at.
func TestEpochNoteSaysNothingWithoutHistory(t *testing.T) {
	sn := epochGeometryForTest()
	live := epochHeadFrom(sn, 9628000, 0, nil, time.Now(), 12)
	if note := epochNote(sn, nil, live, time.Now()); note != "" {
		t.Fatalf("note = %q, want none when the history was not read", note)
	}
}

// The block time is measured from two served-bytes samples, not assumed.
func TestServedBlockSecondsMeasuresTheChain(t *testing.T) {
	db := testDB(t)
	if err := ensureServedSchema(db); err != nil {
		t.Fatalf("served schema: %v", err)
	}
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	insert := func(block int64, asOf time.Time) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO block_samples
			(as_of_millis, block_number, block_bytes, fetched_at) VALUES (?, ?, 0, '')`,
			asOf.UnixMilli(), block); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	// 300 blocks in one hour: 12s each
	insert(1_000_000, now.Add(-time.Hour))
	insert(1_000_300, now)
	if got := servedBlockSeconds(db, now); got != 12 {
		t.Fatalf("block seconds = %d, want 12", got)
	}
	// 600 blocks in one hour: 6s each, the low edge of the plausible range
	if _, err := db.Exec(`UPDATE block_samples SET block_number = block_number * 2`); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got := servedBlockSeconds(db, now); got != 6 {
		t.Fatalf("block seconds = %d, want 6", got)
	}
	// a wild ratio falls back to the configured constant
	if _, err := db.Exec(`UPDATE block_samples SET block_number = 1`); err != nil {
		t.Fatalf("update: %v", err)
	}
	if got := servedBlockSeconds(db, now); got != blockSeconds {
		t.Fatalf("block seconds = %d, want the fallback %d", got, blockSeconds)
	}
}

// One sample cannot measure a rate: the constant stands.
func TestServedBlockSecondsNeedsTwoSamples(t *testing.T) {
	db := testDB(t)
	if err := ensureServedSchema(db); err != nil {
		t.Fatalf("served schema: %v", err)
	}
	now := time.Now()
	if _, err := db.Exec(`INSERT INTO block_samples
		(as_of_millis, block_number, block_bytes, fetched_at) VALUES (?, 1, 0, '')`,
		now.UnixMilli()); err != nil {
		t.Fatalf("insert: %v", err)
	}
	if got := servedBlockSeconds(db, now); got != blockSeconds {
		t.Fatalf("block seconds = %d, want the fallback %d", got, blockSeconds)
	}
}
