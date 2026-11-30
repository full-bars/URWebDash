package main

// Regression tests for the PR 50 CodeRabbit findings on the Taostats page
// cursor: the warmer and the gap filler can read the same place, and the slower
// one must not save an earlier page over a newer one. The place and its
// generation belong to one window, so a fill of another window of the same
// timeframe must not clear or take over the cursor a fill is still using. A
// fill whose first missing slot has moved into a saved window resumes that
// window at its page instead of paying again for pages it already fetched.

import (
	"strconv"
	"testing"
	"time"
)

func TestTaostatsCursorCannotMoveBack(t *testing.T) {
	const tf = "1h"
	taostatsForgetPage(tf)
	t.Cleanup(func() { taostatsForgetPage(tf) })
	from := int64(1_700_000_000)
	to := from + 3600

	page, rows, gotFrom, gotTo, claim := taostatsResume(tf, from, to)
	if page != 1 || rows != nil || gotFrom != from || gotTo != to {
		t.Fatalf("fresh resume = page %d, %d rows, window (%d,%d); want page 1 of the asked window",
			page, len(rows), gotFrom, gotTo)
	}

	/* this fill reaches page 4 and saves it while the budget runs out */
	if !taostatsSavePage(tf, claim, taostatsPage{from: from, to: to, page: 4}) {
		t.Fatal("the first save of a fresh place must apply")
	}

	/* a slower fill that resumed from the same empty place must not put its
	   earlier page back */
	if taostatsSavePage(tf, claim, taostatsPage{from: from, to: to, page: 2}) {
		t.Fatal("a save from the version the place already moved past replaced a newer page")
	}
	page, _, _, _, claim2 := taostatsResume(tf, from, to)
	if page != 4 {
		t.Fatalf("resume = page %d, want the page the newer fill saved", page)
	}
	if claim2.token != claim.token {
		t.Fatal("saving the place changed the token that owns the window")
	}
	if claim2.gen == claim.gen {
		t.Fatal("the version did not move when the place was saved")
	}

	/* the place is per timeframe: saving one must not invalidate another */
	other := "30m"
	taostatsForgetPage(other)
	t.Cleanup(func() { taostatsForgetPage(other) })
	_, _, _, _, otherClaim := taostatsResume(other, from, to)
	if !taostatsSavePage(other, otherClaim, taostatsPage{from: from, to: to, page: 3}) {
		t.Fatal("a fresh place of another timeframe could not be saved")
	}
	if !taostatsSavePage(tf, claim2, taostatsPage{from: from, to: to, page: 5}) {
		t.Fatal("a save of another timeframe invalidated this timeframe's place")
	}
	if page, _, _, _, _ := taostatsResume(tf, from, to); page != 5 {
		t.Fatalf("resume = page %d, want the 1h save to apply", page)
	}
	if page, _, _, _, _ := taostatsResume(other, from, to); page != 3 {
		t.Fatalf("resume = page %d, want the other timeframe's save kept", page)
	}

	/* the owner of the window clears it, and the token it held is never
	   handed out again: it cannot clear the place a later fill starts */
	_, _, _, _, live := taostatsResume(tf, from, to)
	taostatsForgetPageGen(tf, from, live)
	if page, _, _, _, _ := taostatsResume(tf, from, to); page != 1 {
		t.Fatalf("the owned clear left page %d behind", page)
	}
	_, _, _, _, fresh := taostatsResume(tf, from, to)
	if fresh.token == live.token {
		t.Fatal("a token was handed out twice")
	}
	if !taostatsSavePage(tf, fresh, taostatsPage{from: from, to: to, page: 2}) {
		t.Fatal("the next fill of the window could not save its place")
	}
	taostatsForgetPageGen(tf, from, live)
	if page, _, _, _, _ := taostatsResume(tf, from, to); page != 2 {
		t.Fatalf("a claim from the cleared window dropped the next place: resume = page %d", page)
	}
}

// A fill that starts another window of the same timeframe starts at page 1 with
// its own generation: finishing it must not clear the cursor the other window
// saved, and the other window's in-flight fill must still be able to save.
func TestTaostatsCursorIsOwnedPerWindow(t *testing.T) {
	const tf = "4d"
	taostatsForgetPage(tf)
	t.Cleanup(func() { taostatsForgetPage(tf) })
	aFrom := int64(1_700_006_400)
	aTo := aFrom + 345599
	bFrom := aFrom + 345600
	bTo := bFrom + 345599

	/* window A reaches page 6 and saves its place */
	_, _, _, _, claimA0 := taostatsResume(tf, aFrom, aTo)
	if !taostatsSavePage(tf, claimA0, taostatsPage{from: aFrom, to: aTo, page: 6}) {
		t.Fatal("window A could not save its place")
	}
	_, _, _, _, claimA := taostatsResume(tf, aFrom, aTo)

	/* window B starts: page 1 of its own window, and not A's token */
	page, rows, gotFrom, _, claimB := taostatsResume(tf, bFrom, bTo)
	if page != 1 || rows != nil || gotFrom != bFrom {
		t.Fatalf("window B resumed at page %d, %d rows of (%d); want page 1 of its own window",
			page, len(rows), gotFrom)
	}
	if claimB.token == claimA.token {
		t.Fatal("window B inherited window A's token")
	}

	/* B finishes first: its clear must leave A's place alone */
	taostatsForgetPageGen(tf, bFrom, claimB)
	if page, _, _, _, _ := taostatsResume(tf, aFrom, aTo); page != 6 {
		t.Fatalf("window B's clear dropped window A's cursor: resume = page %d", page)
	}

	/* A's in-flight fill still owns its place and advances it */
	if !taostatsSavePage(tf, claimA, taostatsPage{from: aFrom, to: aTo, page: 7}) {
		t.Fatal("window A could not save next to window B")
	}
	if page, _, _, _, _ := taostatsResume(tf, aFrom, aTo); page != 7 {
		t.Fatalf("window A's save was lost: resume = page %d", page)
	}
	if page, _, _, _, _ := taostatsResume(tf, bFrom, bTo); page != 1 {
		t.Fatalf("window A's save moved window B's cursor: resume = page %d", page)
	}
}

// A fill that stored the buckets a saved window already completed must resume
// that window at its page: the first missing slot has moved past the saved
// start, and page 1 of the narrower window would pay again for pages the
// earlier fill already fetched.
func TestTaostatsResumeKeepsTheWindowAfterStoredBuckets(t *testing.T) {
	restCooldowns.reset()
	taostatsForgetPage("30m")
	t.Cleanup(func() {
		restCooldowns.reset()
		taostatsForgetPage("30m")
	})
	const step = int64(1800)
	now := time.Unix(1_700_100_000, 0) /* exactly a 30m boundary */
	slotA := now.Unix() - 3*step
	slotB := slotA + step
	slotC := slotB + step
	/* page 1 lands in bucket A, page 2 in bucket B, page 3 is the short end
	   of bucket C */
	at := func(i int) int64 {
		switch {
		case i < taostatsLimit:
			return slotA + int64(i)
		case i < 2*taostatsLimit:
			return slotB + int64(i-taostatsLimit)
		default:
			return slotC + int64(i-2*taostatsLimit)
		}
	}
	s, srv := newTaostatsPageServer(t, 2*taostatsLimit+60, at, nil)
	var budget int
	admit := func() error {
		if budget <= 0 {
			return errTaoBudgetExhausted
		}
		budget--
		return nil
	}

	/* the budget pays for two pages: A completes, and B is still cut off */
	budget = 2
	first, _, err := fetchTaostatsTaoWindow(srv.Client(), "k", "30m", step, []int64{slotA, slotB, slotC}, now, admit)
	if err != nil {
		t.Fatalf("first fill: %v", err)
	}
	if len(first) != 1 || first[0].T != slotA {
		t.Fatalf("first fill returned %+v, want only the completed bucket %d", first, slotA)
	}
	/* the fill stores A, so the next fill's first missing slot is B, inside
	   the window the saved place is pinned to */
	budget = 3
	second, _, err := fetchTaostatsTaoWindow(srv.Client(), "k", "30m", step, []int64{slotB, slotC}, now, admit)
	if err != nil {
		t.Fatalf("second fill: %v", err)
	}
	if len(s.pages) != 3 || s.pages[2] != 3 {
		t.Fatalf("the resumed fill asked pages %v, want page 3 with no page-1 restart", s.pages)
	}
	want := [2]string{strconv.FormatInt(slotA, 10), strconv.FormatInt(slotC+step-1, 10)}
	if got := s.bounds[2]; got != want {
		t.Fatalf("the resumed fill asked bounds %v, want the saved window %v", got, want)
	}
	seen := map[int64]bool{}
	for _, c := range second {
		seen[c.T] = true
	}
	for _, slot := range []int64{slotA, slotB, slotC} {
		if !seen[slot] {
			t.Fatalf("second fill returned %+v, missing bucket %d", second, slot)
		}
	}
}

// Two fills that start the same empty window share its token. When one reads
// the window to its end, the place it clears and the slower fill's in-flight
// save must not bring a cursor back: a later fill starts from page 1, and a
// token is never handed out again.
func TestTaostatsCompletedWindowCannotBeResumedByAStaleFill(t *testing.T) {
	const tf = "4h"
	taostatsForgetPage(tf)
	t.Cleanup(func() { taostatsForgetPage(tf) })
	from := int64(1_700_200_000)
	to := from + 14400 - 1

	/* both fills start before either saves: an empty window has no cursor,
	   so both hold the same token at version 0 */
	_, _, _, _, slow := taostatsResume(tf, from, to)
	_, _, _, _, fast := taostatsResume(tf, from, to)
	if slow.token == 0 || slow.token != fast.token || slow.gen != 0 || fast.gen != 0 {
		t.Fatalf("fresh claims %+v and %+v, want one shared non-zero token at version 0", slow, fast)
	}

	/* the fast fill reaches the end of the window: the window has no cursor
	   to resume, and the slower fill's save must not create one */
	taostatsForgetPageGen(tf, from, fast)
	if taostatsSavePage(tf, slow, taostatsPage{from: from, to: to, page: 3}) {
		t.Fatal("a fill that started before the window completed saved a cursor for it")
	}
	if page, _, _, _, _ := taostatsResume(tf, from, to); page != 1 {
		t.Fatalf("a completed window resumed at page %d, want page 1 with no cursor", page)
	}

	/* the next fill of the window gets a token of its own and saves it; the
	   stale fill still cannot move that place */
	_, _, _, _, next := taostatsResume(tf, from, to)
	if next.token == slow.token {
		t.Fatal("a token was handed out twice")
	}
	if !taostatsSavePage(tf, next, taostatsPage{from: from, to: to, page: 2}) {
		t.Fatal("the next fill could not save its place")
	}
	if taostatsSavePage(tf, slow, taostatsPage{from: from, to: to, page: 9}) {
		t.Fatal("a stale fill saved over the next fill's place")
	}
	if page, _, _, _, _ := taostatsResume(tf, from, to); page != 2 {
		t.Fatalf("resume = page %d, want the next fill's page 2", page)
	}
}

// A window that ends without saving a place leaves only its token, and the
// saved places are already bounded: a long backfill must not grow the token
// set one window at a time.
func TestTaostatsWindowTokensStayBounded(t *testing.T) {
	const tf = "4d"
	taostatsForgetPage(tf)
	t.Cleanup(func() { taostatsForgetPage(tf) })
	step := int64(345600)
	for i := int64(0); i < int64(taostatsTokenKeep)*4; i++ {
		from := 1_600_000_000 + i*step
		taostatsResume(tf, from, from+step-1)
	}
	taostatsPages.mu.Lock()
	kept := len(taostatsPages.tokens[tf])
	taostatsPages.mu.Unlock()
	if kept > taostatsTokenKeep {
		t.Fatalf("kept %d window tokens, want at most %d", kept, taostatsTokenKeep)
	}
}
