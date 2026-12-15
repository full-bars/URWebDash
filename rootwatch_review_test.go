package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type rootwatchFailTransport struct{}

func (rootwatchFailTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("secret-user secret-path secret-query")
}
func TestRootwatchEndpointSecrets(t *testing.T) {
	endpoint := "https://secret-user:pass@example.com/secret-path?key=secret-query"
	if got := rootwatchEndpointIdentity(endpoint); got != "example.com" {
		t.Fatal(got)
	}
	cfg := defaultRootwatchConfig()
	cfg.RPCEndpoints = []string{endpoint}
	w := newRootWatcher(cfg, &http.Client{Transport: rootwatchFailTransport{}}, time.Now)
	snap := w.pollOnce(context.Background())
	for _, secret := range []string{"secret-user", "secret-path", "secret-query"} {
		if strings.Contains(snap.Error, secret) || strings.Contains(snap.RPCUsed, secret) {
			t.Fatal(snap)
		}
	}
}
func TestRootwatchSuccessfulEndpointIdentity(t *testing.T) {
	rpc := &fakeRPCState{headBlock: 9710894, headTimestamp: 1760000000, rootCount: 4, lastRootEpoch: 8, lastFundedEpoch: 9}
	srv := httptest.NewServer(rpc.handler())
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword("private-user", "private-pass")
	u.Path = "/private-path"
	u.RawQuery = "key=private-query"
	cfg := defaultRootwatchConfig()
	cfg.RPCEndpoints = []string{u.String()}
	snap := newRootWatcher(cfg, srv.Client(), time.Now).pollOnce(context.Background())
	if snap.RPCUsed != u.Hostname() {
		t.Fatalf("rpc_used = %q", snap.RPCUsed)
	}
}
func missedReviewSnapshot() rootwatchSnapshot {
	ep := rootwatchEpochStatus{Epoch: 9, State: "missed"}
	return rootwatchSnapshot{LatestClosed: &ep, Epochs: []rootwatchEpochStatus{ep}}
}
func TestRootwatchDeliveryRetryAndDedupe(t *testing.T) {
	old := sendDiscordWebhook
	defer func() { sendDiscordWebhook = old }()
	t.Setenv("DISCORD_WEBHOOK_URL", "")
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "store")
	a := newRootwatchAlerter(path, nil)
	snap := missedReviewSnapshot()
	a.handleSnapshot(snap)
	if a.store["9"].Missed {
		t.Fatal("unconfigured delivery recorded")
	}
	t.Setenv("DISCORD_WEBHOOK_URL", "https://example.com/webhook")
	calls := 0
	sendDiscordWebhook = func(string, string) (int, error) {
		calls++
		if calls == 1 {
			return 503, errors.New("rejected")
		}
		return 204, nil
	}
	a.handleSnapshot(snap)
	if a.store["9"].Missed {
		t.Fatal("rejected delivery recorded")
	}
	a.handleSnapshot(snap)
	a.handleSnapshot(snap)
	if calls != 2 || !a.store["9"].Missed {
		t.Fatalf("calls=%d store=%v", calls, a.store)
	}
	b := newRootwatchAlerter(path, nil)
	b.handleSnapshot(snap)
	if calls != 2 {
		t.Fatalf("duplicate after restart: %d", calls)
	}
}
func TestRootwatchStoreLoadAndSaveRetry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "store")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	calls := 0
	a := newRootwatchAlerter(path, func(string) bool { calls++; return true })
	snap := missedReviewSnapshot()
	a.handleSnapshot(snap)
	if a.loaded || calls != 0 {
		t.Fatal("unreadable store must block delivery")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	// A directory at the temporary save path forces a deterministic save failure.
	if err := os.Mkdir(path+".tmp", 0700); err != nil {
		t.Fatal(err)
	}
	a.handleSnapshot(snap)
	if calls != 1 || !a.dirty {
		t.Fatal("failed save must remain pending")
	}
	if err := os.Remove(path + ".tmp"); err != nil {
		t.Fatal(err)
	}
	a.handleSnapshot(snap)
	if calls != 1 || a.dirty {
		t.Fatal("save retry duplicated delivery or failed")
	}
	b := newRootwatchAlerter(path, func(string) bool { calls++; return true })
	b.handleSnapshot(snap)
	if calls != 1 {
		t.Fatal("persisted delivery duplicated")
	}
}
