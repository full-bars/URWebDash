package main

import "testing"

func TestPublicLeaderboardEarners(t *testing.T) {
	rows := []leaderboardDataEarner{
		{NetworkName: "private"},
		{NetworkName: "public", IsPublic: true},
		{NetworkName: "flagged", IsPublic: true, ContainsProfanity: true},
	}
	got := publicLeaderboardEarners(rows)
	if len(got) != 2 || got[0].NetworkName != "public" || got[1].NetworkName != "" {
		t.Fatalf("unexpected filtered rows: %+v", got)
	}
	if rows[2].NetworkName != "flagged" {
		t.Fatal("input was mutated")
	}
}
