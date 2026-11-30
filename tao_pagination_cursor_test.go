package main

// Regression test for the PR 50 CodeRabbit finding on the Taostats page cursor:
// the warmer and the gap filler can read the same place, and the slower one must
// not save an earlier page over a newer one or clear a place it never owned.

import "testing"

func TestTaostatsCursorCannotMoveBack(t *testing.T) {
	const tf = "1h"
	taostatsForgetPage(tf)
	t.Cleanup(func() { taostatsForgetPage(tf) })
	from := int64(1_700_000_000)
	to := from + 3600

	page, rows, gotFrom, gotTo, gen := taostatsResume(tf, from, to)
	if page != 1 || rows != nil || gotFrom != from || gotTo != to {
		t.Fatalf("fresh resume = page %d, %d rows, window (%d,%d); want page 1 of the asked window",
			page, len(rows), gotFrom, gotTo)
	}

	/* this fill reaches page 4 and saves it while the budget runs out */
	if !taostatsSavePage(tf, gen, taostatsPage{from: from, to: to, page: 4}) {
		t.Fatal("the first save of a fresh place must apply")
	}

	/* a slower fill that resumed from the same empty place must not put its
	   earlier page back */
	if taostatsSavePage(tf, gen, taostatsPage{from: from, to: to, page: 2}) {
		t.Fatal("a save from an older generation replaced a newer page")
	}
	page, _, _, _, gen2 := taostatsResume(tf, from, to)
	if page != 4 {
		t.Fatalf("resume = page %d, want the page the newer fill saved", page)
	}
	if gen2 == gen {
		t.Fatal("the generation did not move when the place was saved")
	}

	/* a read that completed from the stale generation must not clear the place */
	taostatsForgetPageGen(tf, gen)
	if page, _, _, _, _ := taostatsResume(tf, from, to); page != 4 {
		t.Fatalf("a stale clear dropped the current place: resume = page %d", page)
	}
	/* the owner of the current generation clears it */
	taostatsForgetPageGen(tf, gen2)
	if page, _, _, _, _ := taostatsResume(tf, from, to); page != 1 {
		t.Fatalf("the owned clear left page %d behind", page)
	}

	/* the generation is per timeframe: saving one must not invalidate another */
	other := "30m"
	taostatsForgetPage(other)
	t.Cleanup(func() { taostatsForgetPage(other) })
	if _, _, _, _, genOther := taostatsResume(other, from, to); !taostatsSavePage(other, genOther,
		taostatsPage{from: from, to: to, page: 3}) {
		t.Fatal("a fresh place of another timeframe could not be saved")
	}
	_, _, _, _, genTF := taostatsResume(tf, from, to)
	if !taostatsSavePage(tf, genTF, taostatsPage{from: from, to: to, page: 5}) {
		t.Fatal("a save of another timeframe invalidated this timeframe's place")
	}
	if page, _, _, _, _ := taostatsResume(tf, from, to); page != 5 {
		t.Fatalf("resume = page %d, want the 1h save to apply", page)
	}
}
