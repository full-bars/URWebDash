package main

import (
	"testing"
	"time"
)

// Old samples are thinned to one per half hour and recent ones are all kept.
func TestServedHistoryThinsOldSamples(t *testing.T) {
	db := servedTestDB(t)
	old := servedT0
	recent := old.Add(40 * 24 * time.Hour)
	for i := 0; i < 12; i++ {
		at := old.Add(time.Duration(i) * 5 * time.Minute)
		storeServedSample(db, blockAt(1, int64(10+i)*gb, at), nil, at)
	}
	for i := 0; i < 12; i++ {
		at := recent.Add(time.Duration(i) * 5 * time.Minute)
		storeServedSample(db, blockAt(7, int64(10+i)*gb, at), nil, at)
	}
	got, err := readServedSamplesSince(db, servedHistoryDays, servedSamplesCap)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2+12 {
		t.Fatalf("got %d samples, want 2 thinned and 12 recent", len(got))
	}
}
