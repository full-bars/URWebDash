package main

import (
	"testing"
	"time"
)

func epochGeometryForTest() snEpoch {
	return snEpoch{
		Epoch: 8, StartBlock: 9600028, CommitBlock: 9651628,
		Finalize: 9664828, TEpochBlock: 50400,
	}
}

// The live quote's block is a real read: when it sits inside the epoch it is
// the head, not an estimate.
func TestEpochHeadUsesTheLiveBlock(t *testing.T) {
	sn := epochGeometryForTest()
	head := epochHead(sn, nil, 9628000, time.Now(), 12)
	if head != 9628000 {
		t.Fatalf("head = %d, want the live block 9628000", head)
	}
}

// A block outside the epoch is not this epoch's head: the estimate takes over.
func TestEpochHeadIgnoresABlockOutsideTheEpoch(t *testing.T) {
	sn := epochGeometryForTest()
	for _, b := range []int64{0, sn.StartBlock - 1, sn.Finalize + 1} {
		head := epochHead(sn, nil, b, time.Now(), 12)
		if head != sn.StartBlock {
			t.Fatalf("live block %d: head = %d, want the start block when nothing anchors it", b, head)
		}
	}
}

// The previous epoch's end time anchors the estimate, which is how the head is
// derived when the live quote has no block.
func TestEpochHeadEstimatesFromThePreviousEpochEnd(t *testing.T) {
	sn := epochGeometryForTest()
	end := time.Date(2026, 11, 27, 9, 25, 0, 0, time.UTC)
	epochs := []epochView{{Epoch: 7, EndMillis: end.UnixMilli()}}
	now := end.Add(48 * time.Hour) /* two days of 12s blocks */
	head := epochHead(sn, epochs, 0, now, 12)
	if want := sn.StartBlock + 48*3600/12; head != want {
		t.Fatalf("head = %d, want %d (two days of blocks past the start)", head, want)
	}
}
