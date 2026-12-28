package main

import (
	"database/sql"
	"testing"
	"time"
)

// Real samples around the block 26 to 27 reset at Sunday 00:00 UTC
// (16:00 PST). The figures are in tenths of a gigabyte.
var (
	rollReset      = time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC)
	rollBlock26    = rollReset.Add(-7 * 24 * time.Hour)
	rollS1At       = rollReset.Add(-(4*time.Hour + 49*time.Minute)) // 11:11 PST
	rollS2At       = rollReset.Add(-(3*time.Hour + 46*time.Minute)) // 12:14 PST
	rollPartialAt  = rollReset.Add(-(2*time.Hour + 45*time.Minute)) // 13:15 PST
	rollS4At       = rollReset.Add(22 * time.Minute)                // 16:22 PST
	rollTailBytes  = tenthsGB(671)                                  // 67.1 GB
	rollNewBytes   = tenthsGB(82)                                   // 8.2 GB
	rollPreBytes   = tenthsGB(31067)                                // 3106.7 GB
	rollFinalBytes = tenthsGB(31738)                                // 3173.8 GB
)

// tenthsGB converts a figure with one decimal place in gigabytes into bytes.
func tenthsGB(tenths int64) int64 { return tenths * 100_000_000 }

func rollPtr(v int64) *int64 { return &v }

func rollTimePtr(t time.Time) *time.Time { return &t }

func rollSampleAt(blockStart time.Time, block, blockEpoch int64, asOf time.Time, blockBytes, epoch, epochBytes int64, epochAsOf *time.Time) servedSample {
	s := servedSample{
		AsOfMillis:       asOf.UnixMilli(),
		BlockNumber:      block,
		BlockStartMillis: blockStart.UnixMilli(),
		BlockEndMillis:   blockStart.Add(7 * 24 * time.Hour).UnixMilli(),
		BlockEpoch:       blockEpoch,
		BlockBytes:       blockBytes,
		Epoch:            rollPtr(epoch),
		EpochBytes:       rollPtr(epochBytes),
	}
	if epochAsOf != nil {
		v := epochAsOf.UnixMilli()
		s.EpochAsOfMillis = &v
	}
	return s
}

func rollS1() servedSample {
	return rollSampleAt(rollBlock26, 26, 12, rollS1At, tenthsGB(30890), 12, tenthsGB(30890), rollTimePtr(rollS1At))
}

func rollS2() servedSample {
	return rollSampleAt(rollBlock26, 26, 12, rollS2At, tenthsGB(31067), 12, tenthsGB(31067), rollTimePtr(rollS2At))
}

func rollS3() servedSample {
	return rollSampleAt(rollReset, 27, 13, rollReset, 0, 12, tenthsGB(31276), rollTimePtr(rollPartialAt))
}

func rollS4() servedSample {
	return rollSampleAt(rollReset, 27, 13, rollS4At, tenthsGB(82), 12, tenthsGB(31738), rollTimePtr(rollReset))
}

// The tail between the last old-block reading and the reset is the final
// epoch figure minus the last block figure. A partial epoch figure that is
// still counted before the reset gives nothing.
func TestServedRolloverFillMeasuresTheTailFromTheEpochFigure(t *testing.T) {
	got := servedIntervals([]servedSample{rollS1(), rollS2(), rollS3(), rollS4()})
	if len(got) != 3 {
		t.Fatalf("intervals = %d, want 3: %+v", len(got), got)
	}
	if got[0].Kind != servedKindInterval || got[0].Bytes == nil || *got[0].Bytes != tenthsGB(177) {
		t.Fatalf("first interval = %+v, want 17.7 GB", got[0])
	}
	if got[0].Estimated {
		t.Fatalf("measured old-block interval must not be estimated: %+v", got[0])
	}
	tail := got[1]
	if tail.Kind != servedKindInterval || tail.Bytes == nil || *tail.Bytes != rollTailBytes {
		t.Fatalf("tail = %+v, want %d bytes", tail, rollTailBytes)
	}
	if !tail.Estimated {
		t.Fatalf("tail must be marked estimated: %+v", tail)
	}
	if tail.FromMillis != rollS2At.UnixMilli() || tail.ToMillis != rollReset.UnixMilli() || tail.BlockNumber != 26 {
		t.Fatalf("tail span = %+v, want the last old-block reading to the reset", tail)
	}
	wantRate := float64(rollTailBytes) / (3*time.Hour + 46*time.Minute).Seconds()
	if tail.BytesPerSec != wantRate {
		t.Fatalf("tail rate = %v, want %v", tail.BytesPerSec, wantRate)
	}
	if got[2].Kind != servedKindInterval || got[2].Bytes == nil || *got[2].Bytes != rollNewBytes ||
		got[2].FromMillis != rollReset.UnixMilli() || got[2].ToMillis != rollS4At.UnixMilli() {
		t.Fatalf("new block interval = %+v, want 8.2 GB over 22 minutes", got[2])
	}
	if got[2].Estimated {
		t.Fatalf("new block head must not be estimated: %+v", got[2])
	}
}

// When the first new-block reading lands after the reset, the fill also
// carries the new block's own bytes from its start to that reading.
func TestServedRolloverFillSplitsAtTheBlockStart(t *testing.T) {
	got := servedIntervals([]servedSample{rollS1(), rollS2(), rollS4()})
	if len(got) != 3 {
		t.Fatalf("intervals = %d, want 3: %+v", len(got), got)
	}
	if tail := got[1]; tail.Kind != servedKindInterval || tail.Bytes == nil || *tail.Bytes != rollTailBytes ||
		tail.FromMillis != rollS2At.UnixMilli() || tail.ToMillis != rollReset.UnixMilli() {
		t.Fatalf("tail = %+v", tail)
	}
	head := got[2]
	if head.Kind != servedKindInterval || head.Bytes == nil || *head.Bytes != rollNewBytes ||
		head.FromMillis != rollReset.UnixMilli() || head.ToMillis != rollS4At.UnixMilli() || head.BlockNumber != 27 {
		t.Fatalf("head = %+v", head)
	}
	wantRate := float64(rollNewBytes) / (22 * time.Minute).Seconds()
	if head.BytesPerSec != wantRate {
		t.Fatalf("head rate = %v, want %v", head.BytesPerSec, wantRate)
	}
}

// Rows stored before epoch_as_of_millis existed have none. The highest figure
// of the closed epoch reported after the reset stands in once a later reading
// shows the epoch closed.
func TestServedRolloverFillWithNullEpochAsOfUsesTheHighestFigure(t *testing.T) {
	prev := rollS2()
	prev.EpochAsOfMillis = nil
	curAt := rollReset.Add(10 * time.Minute)
	cur := rollSampleAt(rollReset, 27, 13, curAt, tenthsGB(10), 12, tenthsGB(31300), nil)
	midAt := rollReset.Add(30 * time.Minute)
	mid := rollSampleAt(rollReset, 27, 13, midAt, tenthsGB(31), 12, tenthsGB(31700), nil)
	finAt := rollReset.Add(40 * time.Minute)
	fin := rollSampleAt(rollReset, 27, 13, finAt, tenthsGB(32), 12, tenthsGB(31738), nil)
	closedAt := rollReset.Add(50 * time.Minute)
	closed := rollSampleAt(rollReset, 27, 13, closedAt, tenthsGB(33), 13, tenthsGB(31740), nil)

	got := servedIntervals([]servedSample{prev, cur, mid, fin, closed})
	if len(got) != 5 {
		t.Fatalf("intervals = %d, want 5: %+v", len(got), got)
	}
	tail := got[0]
	if tail.Kind != servedKindInterval || tail.Bytes == nil || *tail.Bytes != rollTailBytes || !tail.Estimated ||
		tail.FromMillis != rollS2At.UnixMilli() || tail.ToMillis != rollReset.UnixMilli() {
		t.Fatalf("tail = %+v, want the estimated 67.1 GB from the highest figure after the reset", tail)
	}
	if head := got[1]; head.Kind != servedKindInterval || head.Bytes == nil || *head.Bytes != tenthsGB(10) ||
		head.FromMillis != rollReset.UnixMilli() || head.ToMillis != curAt.UnixMilli() {
		t.Fatalf("head = %+v, want the new block bytes to the first new reading", head)
	}
}

// A reading with no epoch_as_of_millis right after the reset may carry a
// partial figure and must not be taken as final until the epoch is shown
// closed or the figure has settled past the reset.
func TestServedRolloverFinalWithNullEpochAsOfNeedsClosureOrSettle(t *testing.T) {
	earlyAt := rollReset.Add(10 * time.Minute)
	early := rollSampleAt(rollReset, 27, 13, earlyAt, tenthsGB(10), 12, tenthsGB(31300), nil)
	if v, ok, proven := servedRolloverFinal([]servedSample{early}, 12, rollReset.UnixMilli()); ok || proven {
		t.Fatalf("early nil-as-of row = (%d, %v, %v), want not final", v, ok, proven)
	}
	settledAt := rollReset.Add(4 * time.Hour)
	settled := rollSampleAt(rollReset, 27, 13, settledAt, tenthsGB(40), 12, tenthsGB(31738), nil)
	v, ok, proven := servedRolloverFinal([]servedSample{early, settled}, 12, rollReset.UnixMilli())
	if !ok || v != tenthsGB(31738) || proven {
		t.Fatalf("settled nil-as-of rows = (%d, %v, %v), want %d final but not proven", v, ok, proven, tenthsGB(31738))
	}
	closedAt := rollReset.Add(20 * time.Minute)
	closed := rollSampleAt(rollReset, 27, 13, closedAt, tenthsGB(11), 13, tenthsGB(31740), nil)
	v, ok, proven = servedRolloverFinal([]servedSample{early, closed}, 12, rollReset.UnixMilli())
	if !ok || v != tenthsGB(31300) || !proven {
		t.Fatalf("closed epoch with nil-as-of row = (%d, %v, %v), want %d final and proven", v, ok, proven, tenthsGB(31300))
	}
	/* a later row with an explicit partial as-of means the epoch never reached the reset */
	partialAt := rollReset.Add(30 * time.Minute)
	partial := rollSampleAt(rollReset, 27, 13, partialAt, tenthsGB(12), 12, tenthsGB(31276), rollTimePtr(rollPartialAt))
	if v, ok, proven := servedRolloverFinal([]servedSample{early, partial}, 12, rollReset.UnixMilli()); ok || proven {
		t.Fatalf("nil row before an explicit partial row = (%d, %v, %v), want not final", v, ok, proven)
	}
	if v, ok, proven := servedRolloverFinal([]servedSample{partial, early}, 12, rollReset.UnixMilli()); ok || proven {
		t.Fatalf("nil row after an explicit partial row = (%d, %v, %v), want not final", v, ok, proven)
	}
}

// A pair whose counters did not agree, a final figure below the last block
// figure, a partial-only epoch figure and a gap wider than one week all stay
// unknown.
func TestServedRolloverStaysUnknownWithoutProof(t *testing.T) {
	rollover := func(name string, samples []servedSample, from, to int64) {
		t.Helper()
		var found *servedInterval
		for _, iv := range servedIntervals(samples) {
			if iv.FromMillis == from && iv.ToMillis == to {
				v := iv
				found = &v
			}
		}
		if found == nil || found.Kind != servedKindRollover || found.Bytes != nil {
			t.Errorf("%s: rollover = %+v, want an unmeasured rollover", name, found)
		}
	}

	partialOnly := []servedSample{rollS1(), rollS2(), rollS3()}
	rollover("partial only", partialOnly, rollS2At.UnixMilli(), rollReset.UnixMilli())

	notEqual := rollS2()
	notEqual.EpochBytes = rollPtr(tenthsGB(31000))
	rollover("counters not equal", []servedSample{notEqual, rollS3(), rollS4()}, rollS2At.UnixMilli(), rollReset.UnixMilli())

	lower := rollS4()
	lower.EpochBytes = rollPtr(tenthsGB(31000))
	rollover("final below the last block figure", []servedSample{rollS2(), rollS3(), lower}, rollS2At.UnixMilli(), rollReset.UnixMilli())

	gapStart := rollReset.Add(7 * 24 * time.Hour)
	gapAt := gapStart.Add(22 * time.Minute)
	gapCur := rollSampleAt(gapStart, 28, 14, gapAt, rollNewBytes, 12, rollFinalBytes, rollTimePtr(rollReset))
	rollover("block gap wider than one week", []servedSample{rollS2(), gapCur}, rollS2At.UnixMilli(), gapAt.UnixMilli())

	/* an epoch that spans two blocks: the block change does not switch epoch,
	   so the epoch figure would include the new block's bytes too */
	sameEpoch := rollSampleAt(rollReset, 27, 12, rollReset.Add(10*time.Minute), tenthsGB(10), 12, rollFinalBytes, rollTimePtr(rollReset))
	rollover("block change in the same epoch", []servedSample{rollS2(), sameEpoch}, rollS2At.UnixMilli(), rollReset.Add(10*time.Minute).UnixMilli())

	/* a new-block reading whose as-of sits before its own block start would
	   overlap the tail interval once it lands */
	earlyCur := rollSampleAt(rollReset, 27, 13, rollReset.Add(-10*time.Minute), tenthsGB(0), 12, rollFinalBytes, rollTimePtr(rollReset))
	rollover("new-block as-of before the block start", []servedSample{rollS2(), earlyCur}, rollS2At.UnixMilli(), rollReset.Add(-10*time.Minute).UnixMilli())
}

// Rows stored before block_epoch was kept give only the epoch end as the
// boundary. An epoch that ends after the reset spans both blocks, so its
// counter can include the new block's bytes; the rollover stays unknown.
func TestServedRolloverLegacyEpochEndAfterResetStaysUnknown(t *testing.T) {
	prev := rollS2()
	prev.BlockEpoch = 0
	end := rollReset.Add(24 * time.Hour).UnixMilli()
	prev.EpochEndMillis = &end
	cur := rollS4()
	cur.BlockEpoch = 0

	got := servedIntervals([]servedSample{prev, cur})
	if len(got) != 1 || got[0].Kind != servedKindRollover || got[0].Bytes != nil ||
		got[0].FromMillis != rollS2At.UnixMilli() || got[0].ToMillis != rollS4At.UnixMilli() {
		t.Fatalf("intervals = %+v, want one unmeasured rollover", got)
	}
}

// An epoch that ends at or before the reset excludes new-block bytes, so the
// legacy row still fills.
func TestServedRolloverLegacyEpochEndAtResetFills(t *testing.T) {
	prev := rollS2()
	prev.BlockEpoch = 0
	end := rollReset.UnixMilli()
	prev.EpochEndMillis = &end
	cur := rollS4()
	cur.BlockEpoch = 0

	got := servedIntervals([]servedSample{prev, cur})
	if len(got) != 2 {
		t.Fatalf("intervals = %d, want 2: %+v", len(got), got)
	}
	tail := got[0]
	if tail.Kind != servedKindInterval || tail.Bytes == nil || *tail.Bytes != rollTailBytes ||
		tail.FromMillis != rollS2At.UnixMilli() || tail.ToMillis != rollReset.UnixMilli() || !tail.Estimated {
		t.Fatalf("tail = %+v, want the estimated %d byte tail", tail, rollTailBytes)
	}
	head := got[1]
	if head.Kind != servedKindInterval || head.Bytes == nil || *head.Bytes != rollNewBytes ||
		head.FromMillis != rollReset.UnixMilli() || head.ToMillis != rollS4At.UnixMilli() {
		t.Fatalf("head = %+v, want the new block head", head)
	}
}

// checkServedSpike must not alert on a filled rollover tail. The tail alone is
// one measured interval far over the threshold, and only the block change
// guard keeps it quiet.
func TestServedSpikeStaysQuietForAFilledRolloverTail(t *testing.T) {
	old := notifySendJSON
	sent := 0
	notifySendJSON = func(url, body string) { sent++ }
	t.Cleanup(func() { notifySendJSON = old })
	t.Setenv("DISCORD_WEBHOOK_URL", "http://127.0.0.1:1/hook")
	t.Setenv("SPIKE_THRESHOLD", "1GB")
	t.Setenv("STATS_INTERVAL", "")
	db := servedTestDB(t)

	s2 := rollS2()
	cur := rollS3()
	/* the new-block reading at the reset already carries the final epoch figure */
	cur.EpochBytes = rollPtr(rollFinalBytes)
	cur.EpochAsOfMillis = rollPtr(rollReset.UnixMilli())
	rollStore(t, db, s2)
	rollStore(t, db, cur)

	ivs := servedIntervals([]servedSample{s2, cur})
	if len(ivs) != 1 || ivs[0].Kind != servedKindInterval || ivs[0].Bytes == nil || *ivs[0].Bytes != rollTailBytes {
		t.Fatalf("the pair must fill to one measured tail: %+v", ivs)
	}
	checkServedSpike(db, cur.AsOfMillis, servedT0)
	if sent != 0 {
		t.Fatalf("alerts = %d, want none for a filled rollover tail", sent)
	}
}

// The alert sample skips a filled rollover tail, which can never fire as an
// alert, and shows the newest measured interval of one block instead.
func TestServedAlertSampleSkipsAFilledRolloverTail(t *testing.T) {
	db := servedTestDB(t)
	s1, s2 := rollS1(), rollS2()
	cur := rollS3()
	cur.EpochBytes = rollPtr(rollFinalBytes)
	cur.EpochAsOfMillis = rollPtr(rollReset.UnixMilli())
	for _, s := range []servedSample{s1, s2, cur} {
		rollStore(t, db, s)
	}

	a, err := buildAlertSample(db)
	if err != nil {
		t.Fatal(err)
	}
	if !a.OK || a.DeltaGB != 17.7 || a.TotalGB != 3106.7 || a.Span != "1h03m" {
		t.Fatalf("alert sample = %+v, want the 17.7 GB interval of 3106.7 GB over 1h03m", a)
	}

	/* with only the filled tail there is no measured poll interval to show */
	db2 := servedTestDB(t)
	for _, s := range []servedSample{s2, cur} {
		rollStore(t, db2, s)
	}
	a, err = buildAlertSample(db2)
	if err != nil {
		t.Fatal(err)
	}
	if a.OK {
		t.Fatalf("alert sample = %+v, want the example figures when only a filled tail exists", a)
	}
}

// A days range that ends at the reset still fills the old week's tail, and
// carries no interval that starts after the range end.
func TestServedDaysFillsARolloverAtTheRangeEnd(t *testing.T) {
	db := servedTestDB(t)
	for _, s := range []servedSample{rollS1(), rollS2(), rollS3(), rollS4()} {
		rollStore(t, db, s)
	}
	p, err := buildServedDaysPayload(db, rollBlock26.UnixMilli(), rollReset.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, iv := range p.Intervals {
		if iv.FromMillis > rollReset.UnixMilli() {
			t.Errorf("interval starts after the range end: %+v", iv)
		}
		if iv.FromMillis == rollS2At.UnixMilli() && iv.ToMillis == rollReset.UnixMilli() {
			found = true
			if iv.Kind != servedKindInterval || iv.Bytes == nil || *iv.Bytes != rollTailBytes {
				t.Errorf("tail = %+v, want %d bytes", iv, rollTailBytes)
			}
		}
	}
	if !found {
		t.Fatalf("no filled tail in the payload: %+v", p.Intervals)
	}
}

// When the first reading after the range end only carries a partial epoch
// figure, the final figure that lands a poll later is still reached and the
// tail fills. Intervals that start past the end stay out of the answer.
func TestServedDaysFillsARolloverFromAReadingPastTheEdge(t *testing.T) {
	db := servedTestDB(t)
	partialAt := rollReset.Add(5 * time.Minute)
	partial := rollSampleAt(rollReset, 27, 13, partialAt, tenthsGB(20), 12, tenthsGB(31276), rollTimePtr(rollPartialAt))
	for _, s := range []servedSample{rollS1(), rollS2(), partial, rollS4()} {
		rollStore(t, db, s)
	}
	p, err := buildServedDaysPayload(db, rollBlock26.UnixMilli(), rollReset.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, iv := range p.Intervals {
		if iv.FromMillis > rollReset.UnixMilli() {
			t.Errorf("interval starts after the range end: %+v", iv)
		}
		if iv.FromMillis == rollS2At.UnixMilli() && iv.ToMillis == rollReset.UnixMilli() {
			found = true
			if iv.Kind != servedKindInterval || iv.Bytes == nil || *iv.Bytes != rollTailBytes || !iv.Estimated {
				t.Errorf("tail = %+v, want the estimated %d byte tail", iv, rollTailBytes)
			}
		}
	}
	if !found {
		t.Fatalf("no filled tail in the payload: %+v", p.Intervals)
	}
}

// A reading without epoch_as_of_millis right after the reset can carry a
// partial figure. Lookahead must pull the later reading that reached the reset
// instead of trusting the edge row as final.
func TestServedDaysLookaheadPastANullEpochAsOfPartialRow(t *testing.T) {
	db := servedTestDB(t)
	partialAt := rollReset.Add(5 * time.Minute)
	partial := rollSampleAt(rollReset, 27, 13, partialAt, tenthsGB(20), 12, tenthsGB(31276), nil)
	finalAt := rollReset.Add(15 * time.Minute)
	final := rollSampleAt(rollReset, 27, 13, finalAt, tenthsGB(30), 12, rollFinalBytes, rollTimePtr(rollReset))
	for _, s := range []servedSample{rollS1(), rollS2(), partial, final} {
		rollStore(t, db, s)
	}
	p, err := buildServedDaysPayload(db, rollBlock26.UnixMilli(), rollReset.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, iv := range p.Intervals {
		if iv.FromMillis > rollReset.UnixMilli() {
			t.Errorf("interval starts after the range end: %+v", iv)
		}
		if iv.FromMillis == rollS2At.UnixMilli() && iv.ToMillis == rollReset.UnixMilli() {
			found = true
			if iv.Kind != servedKindInterval || iv.Bytes == nil || *iv.Bytes != rollTailBytes || !iv.Estimated {
				t.Errorf("tail = %+v, want the estimated %d byte tail", iv, rollTailBytes)
			}
		}
	}
	if !found {
		t.Fatalf("no filled tail in the payload: %+v", p.Intervals)
	}
}

// servedDaysLookahead mirrors the fill's block-change checks so a block change
// that stays in the same epoch or a reading whose as-of sits before its block
// start never triggers the lookahead query.
func TestServedDaysLookaheadMirrorsTheFillChecks(t *testing.T) {
	cases := []struct {
		name string
		cur  servedSample
	}{
		{"same epoch", rollSampleAt(rollReset, 27, 12, rollReset.Add(5*time.Minute), tenthsGB(10), 12, tenthsGB(31276), rollTimePtr(rollPartialAt))},
		{"as-of before block start", rollSampleAt(rollReset, 27, 13, rollReset.Add(-5*time.Minute), tenthsGB(10), 12, tenthsGB(31276), rollTimePtr(rollPartialAt))},
	}
	for _, tc := range cases {
		db := servedTestDB(t)
		later := rollSampleAt(rollReset, 27, 13, rollReset.Add(15*time.Minute), tenthsGB(20), 12, rollFinalBytes, rollTimePtr(rollReset))
		rollStore(t, db, later)
		out, err := servedDaysLookahead(db, []servedSample{rollS1(), rollS2(), tc.cur})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(out) != 3 {
			t.Fatalf("%s: lookahead appended %d rows, want none", tc.name, len(out)-3)
		}
	}
}

func rollStore(t *testing.T, db *sql.DB, s servedSample) {
	t.Helper()
	blk := servedBlockWire{
		BlockNumber: s.BlockNumber, StartMillis: s.BlockStartMillis, EndMillis: s.BlockEndMillis,
		ServedByteCount: s.BlockBytes, AsOfMillis: s.AsOfMillis, Epoch: s.BlockEpoch,
	}
	var cur *servedEpochWire
	if s.Epoch != nil && s.EpochBytes != nil {
		cur = &servedEpochWire{Epoch: *s.Epoch, ServedByteCount: *s.EpochBytes}
		if s.EpochAsOfMillis != nil {
			cur.AsOfMillis = *s.EpochAsOfMillis
		}
	}
	if _, err := storeServedSample(db, blk, cur, servedT0); err != nil {
		t.Fatalf("store sample: %v", err)
	}
}

// A legacy edge row without epoch_as_of_millis cannot be proven final until a
// later row shows the epoch closed. That closure row belongs to the next
// epoch, so the lookahead query must not filter it out by epoch.
func TestServedDaysLookaheadClosesNullEpochAsOfRow(t *testing.T) {
	db := servedTestDB(t)
	edgeAt := rollReset.Add(5 * time.Minute)
	edge := rollSampleAt(rollReset, 27, 13, edgeAt, tenthsGB(82), 12, rollFinalBytes, nil)
	closeAt := rollReset.Add(15 * time.Minute)
	closed := rollSampleAt(rollReset, 27, 13, closeAt, tenthsGB(90), 13, tenthsGB(90), rollTimePtr(closeAt))
	for _, s := range []servedSample{rollS1(), rollS2(), edge, closed} {
		rollStore(t, db, s)
	}
	p, err := buildServedDaysPayload(db, rollBlock26.UnixMilli(), rollReset.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, iv := range p.Intervals {
		if iv.FromMillis > rollReset.UnixMilli() {
			t.Errorf("interval starts after the range end: %+v", iv)
		}
		if iv.FromMillis == rollS2At.UnixMilli() && iv.ToMillis == rollReset.UnixMilli() {
			found = true
			if iv.Kind != servedKindInterval || iv.Bytes == nil || *iv.Bytes != rollTailBytes || !iv.Estimated {
				t.Errorf("tail = %+v, want the estimated %d byte tail", iv, rollTailBytes)
			}
		}
	}
	if !found {
		t.Fatalf("no filled tail in the payload: %+v", p.Intervals)
	}
}
