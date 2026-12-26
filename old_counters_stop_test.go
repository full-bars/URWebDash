package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Manual refresh polls served bytes (/account/epochs), never hits
// /transfer/stats, and never inserts into or rewrites wallet_stats.
func TestHandleRefreshPollsServedAndNeverTouchesWalletStats(t *testing.T) {
	resetArchiveEnd()
	t.Cleanup(resetArchiveEnd)

	var (
		mu    sync.Mutex
		paths []string
	)
	asOf := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	blockStart := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		if r.URL.Path == "/transfer/stats" {
			t.Errorf("unexpected request to /transfer/stats")
			w.WriteHeader(http.StatusGone)
			return
		}
		fmt.Fprintf(w, `{"epochs":[],"current_block":{"block_number":77,"start_millis":%d,"end_millis":%d,"served_byte_count":5000000000,"as_of_millis":%d,"epoch":12}}`,
			blockStart.UnixMilli(), blockStart.Add(7*24*time.Hour).UnixMilli(), asOf.UnixMilli())
	}))
	defer srv.Close()

	oldCoord := coordBaseURL
	coordBaseURL = srv.URL
	defer func() { coordBaseURL = oldCoord }()

	t.Setenv("STATS_DB", filepath.Join(t.TempDir(), "test.db"))
	db, err := openDB()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Seed an existing historical row to prove refresh never alters or adds to wallet_stats.
	const seedTS = "2026-11-10T12:00:00Z"
	if _, err := db.Exec(`INSERT INTO wallet_stats(paid_bytes, unpaid_bytes, created_at, updated_at) VALUES(1000, 200, ?, ?)`, seedTS, seedTS); err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	handleRefresh("jwt", db)(w, httptest.NewRequest("POST", "/api/refresh", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	var resp map[string]any
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp["success"] != true {
		t.Fatalf("resp = %v, want success=true", resp)
	}

	mu.Lock()
	gotPaths := append([]string(nil), paths...)
	mu.Unlock()
	if len(gotPaths) != 1 || gotPaths[0] != "/account/epochs" {
		t.Fatalf("upstream paths = %v, want [/account/epochs]", gotPaths)
	}

	// wallet_stats must still have only the untouched seed row.
	var wsCount int
	var paid, unpaid int64
	if err := db.QueryRow(`SELECT COUNT(*), MIN(paid_bytes), MIN(unpaid_bytes) FROM wallet_stats`).Scan(&wsCount, &paid, &unpaid); err != nil {
		t.Fatal(err)
	}
	if wsCount != 1 || paid != 1000 || unpaid != 200 {
		t.Fatalf("wallet_stats changed: count=%d paid=%d unpaid=%d", wsCount, paid, unpaid)
	}

	// block_samples must have the newly polled served-byte sample.
	var bsCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM block_samples WHERE block_number = 77 AND block_bytes = 5000000000`).Scan(&bsCount); err != nil {
		t.Fatal(err)
	}
	if bsCount != 1 {
		t.Fatalf("block_samples count = %d, want 1", bsCount)
	}
}

// pollServedLoop polls /account/epochs on the STATS_INTERVAL grid, never calls
// /transfer/stats or writes wallet_stats, and emits gap-started and recovered
// notices when an outage skips one or more whole windows.
func TestPollServedLoopGapNoticesAndNoWalletStatsWrites(t *testing.T) {
	var (
		mu       sync.Mutex
		failMode = true
		asOfMs   = time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC).UnixMilli()
		paths    []string
	)
	blockStart := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		failing := failMode
		curAsOf := asOfMs
		mu.Unlock()
		if r.URL.Path == "/transfer/stats" {
			t.Errorf("unexpected request to /transfer/stats")
			w.WriteHeader(http.StatusGone)
			return
		}
		if failing {
			w.WriteHeader(http.StatusBadGateway)
			fmt.Fprint(w, "upstream down")
			return
		}
		fmt.Fprintf(w, `{"epochs":[],"current_block":{"block_number":80,"start_millis":%d,"end_millis":%d,"served_byte_count":9000000000,"as_of_millis":%d,"epoch":12}}`,
			blockStart.UnixMilli(), blockStart.Add(7*24*time.Hour).UnixMilli(), curAsOf)
	}))
	defer srv.Close()

	oldCoord := coordBaseURL
	coordBaseURL = srv.URL
	defer func() { coordBaseURL = oldCoord }()

	t.Setenv("STATS_DB", filepath.Join(t.TempDir(), "test.db"))
	db, err := openDB()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	interval := time.Hour
	clock := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var notices []string
	sleep := func(at time.Time) {
		clock = at
		// Fail across 12:00Z and 13:00Z (two full windows), then recover at 14:00Z.
		if !clock.Before(time.Date(2026, 12, 20, 14, 0, 0, 0, time.UTC)) {
			mu.Lock()
			failMode = false
			mu.Unlock()
		}
		// Stop once the 14:00Z window has succeeded and scheduled 15:00Z.
		if !clock.Before(time.Date(2026, 12, 20, 15, 0, 0, 0, time.UTC)) {
			cancel()
		}
	}

	pollServedLoop(ctx, interval, func() error { return pollServed(db, "jwt") }, func() time.Time { return clock }, sleep, func(msg string) {
		notices = append(notices, msg)
	})

	if len(notices) != 2 {
		t.Fatalf("got %d notices, want 2 (gap started + recovered): %q", len(notices), notices)
	}
	if !strings.Contains(notices[0], "Poll gap started") || !strings.Contains(notices[0], "12:00Z") {
		t.Fatalf("first notice = %q, want gap started at 12:00Z", notices[0])
	}
	for _, want := range []string{"Polling recovered", "2 windows skipped", "12:00Z to 13:00Z", "2h00m", "14:00Z"} {
		if !strings.Contains(notices[1], want) {
			t.Fatalf("recovery notice = %q, want %q", notices[1], want)
		}
	}

	// Never touched wallet_stats, and stored the recovered served sample.
	var wsCount, bsCount int
	db.QueryRow(`SELECT COUNT(*) FROM wallet_stats`).Scan(&wsCount)
	db.QueryRow(`SELECT COUNT(*) FROM block_samples`).Scan(&bsCount)
	if wsCount != 0 {
		t.Fatalf("wallet_stats rows = %d, want 0", wsCount)
	}
	if bsCount != 1 {
		t.Fatalf("block_samples rows = %d, want 1", bsCount)
	}

	mu.Lock()
	for _, p := range paths {
		if p == "/transfer/stats" {
			t.Fatalf("poller called /transfer/stats")
		}
	}
	mu.Unlock()
}

// A transient served-poll failure that recovers within the same window must
// not emit a missed-poll gap notice.
func TestPollServedLoopTransientFailureNoGapNotice(t *testing.T) {
	interval := time.Hour
	clock := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	calls := 0
	var notices []string
	pollServedLoop(ctx, interval, func() error {
		calls++
		if calls < 3 {
			return fmt.Errorf("temporary 502")
		}
		return nil
	}, func() time.Time { return clock }, func(at time.Time) {
		clock = at
		if !clock.Before(time.Date(2026, 12, 20, 13, 0, 0, 0, time.UTC)) {
			cancel()
		}
	}, func(msg string) {
		notices = append(notices, msg)
	})

	if calls != 3 {
		t.Fatalf("calls = %d, want 3", calls)
	}
	if len(notices) != 0 {
		t.Fatalf("unexpected gap notices for intra-window recovery: %q", notices)
	}
}

// A fresh install with zero wallet_stats rows still serves the dashboard,
// wallet archive endpoints, served payload, and cleanup cleanly.
func TestFreshInstallWithoutWalletStatsRows(t *testing.T) {
	resetArchiveEnd()
	t.Cleanup(resetArchiveEnd)

	t.Setenv("STATS_DB", filepath.Join(t.TempDir(), "fresh.db"))
	db, err := openDB()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if cut := archiveEnd(db); cut != "" {
		t.Fatalf("archiveEnd(empty) = %q, want empty", cut)
	}

	// /api/wallet-stats returns 200 with count 0.
	rec := httptest.NewRecorder()
	handleWalletStats(db)(rec, httptest.NewRequest("GET", "/api/wallet-stats", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("wallet-stats status = %d", rec.Code)
	}
	var ws struct {
		Count int `json:"count"`
		Total int `json:"total"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&ws); err != nil {
		t.Fatal(err)
	}
	if ws.Count != 0 || ws.Total != 0 {
		t.Fatalf("wallet-stats = %+v, want zeros", ws)
	}

	// buildDashData renders with empty traffic and zero rows.
	d, h, _ := buildDashData(db, "")
	if d.AsOf != "" || d.Traffic.PaidBytes != 0 || d.Traffic.UnpaidBytes != 0 || h.RowsTotal != 0 {
		t.Fatalf("unexpected fresh dash data: asOf=%q traffic=%+v rows=%d", d.AsOf, d.Traffic, h.RowsTotal)
	}

	// cleanupDB on empty wallet_stats succeeds without error.
	captureStdout(t, cleanupDB)
}
