package main

// Regression tests for the PR 50 CodeRabbit finding on the live tail: a held
// quote is the pool's last accepted block served again, so it is a heartbeat at
// any block. The tail cannot tell by comparing the last plotted block, because
// an unchanged price never becomes a point.

import (
	"testing"
	"time"
)

func TestLiveTailHeldQuoteAtAnUnplottedBlockIsAHeartbeat(t *testing.T) {
	liveTail.reset()
	t.Cleanup(liveTail.reset)
	at := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

	/* block 100 plots, block 101 carries the same price, so no point is
	   plotted for it: the tail's last block stays 100 */
	if !liveTail.add(priceDoc{AlphaUSD: 0.5, Block: 100, Source: "bittensor-rpc (A)"}, at) {
		t.Fatal("the first quote must plot")
	}
	if liveTail.add(priceDoc{AlphaUSD: 0.5, Block: 101, Source: "bittensor-rpc (A)"}, at.Add(30*time.Second)) {
		t.Fatal("an unchanged price must not plot")
	}
	pts, _, _ := liveTail.snapshot()
	if len(pts) != 1 || pts[0].Block != 100 {
		t.Fatalf("tail = %+v, want the single point at block 100", pts)
	}

	/* the pool holds block 101 and the FX rate moves the USD close: the block
	   differs from the last plotted one, but this is not a new observation */
	held := priceDoc{AlphaUSD: 0.6, Block: 101, Source: "bittensor-rpc (A)", Held: true}
	if liveTail.add(held, at.Add(60*time.Second)) {
		t.Fatalf("a held quote plotted a conversion move as a new observation: %+v", liveTail.since(0))
	}
	pts, lastChecked, lastChanged := liveTail.snapshot()
	if len(pts) != 1 || pts[0].Close != 0.5 {
		t.Fatalf("tail = %+v, want the held quote kept out", pts)
	}
	if lastChecked != at.Add(60*time.Second).Unix() || lastChanged != at.Unix() {
		t.Fatalf("checked=%d changed=%d, want the heartbeat time and the last real change", lastChecked, lastChanged)
	}

	/* a genuine move still plots: the next accepted block arrives un-held */
	if !liveTail.add(priceDoc{AlphaUSD: 0.55, Block: 102, Source: "bittensor-rpc (A)"}, at.Add(90*time.Second)) {
		t.Fatal("a real price change from a non-held quote must plot")
	}
	pts, _, _ = liveTail.snapshot()
	if len(pts) != 2 || pts[1].Close != 0.55 || pts[1].Block != 102 {
		t.Fatalf("tail after the real move = %+v", pts)
	}
}
