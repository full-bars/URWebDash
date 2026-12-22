package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWriteFileAtomicKeepsModeAndLinkAndLeavesNoTemp(t *testing.T) {
	dir := t.TempDir()
	real, link := filepath.Join(dir, "real"), filepath.Join(dir, "link")
	if err := os.WriteFile(real, []byte("old"), 0o640); err != nil {
		t.Fatal(err)
	}
	os.Chmod(real, 0o640)
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(link, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(real)
	fi, _ := os.Stat(real)
	if string(b) != "new" || fi.Mode().Perm() != 0o640 {
		t.Fatalf("content %q mode %v", b, fi.Mode())
	}
	if li, _ := os.Lstat(link); li.Mode()&os.ModeSymlink == 0 {
		t.Fatal("the symlink was replaced")
	}
	if es, _ := os.ReadDir(dir); len(es) != 2 {
		t.Fatalf("temp file left behind: %v", es)
	}
}

// v0.0.37 wrote the store once and never moved it on. The first pass after the
// upgrade must not replay every payout since the install.
func TestStoreFromBeforeV38IsNotReplayed(t *testing.T) {
	sent := captureAlerts(t, nil)
	old, _ := json.Marshal(map[string]notifyRecord{"pay-1": {TxHash: "tx-old", Completed: true}, "pay-2": {TxHash: "tx-2"}})
	if err := os.WriteFile(notifyStoreFile(), old, 0o600); err != nil {
		t.Fatal(err)
	}
	fresh := []payoutRecord{{PaymentID: "pay-1", TxHash: "tx-old", Completed: true}, {PaymentID: "pay-2", TxHash: "tx-2", Completed: true}}
	for _, id := range []string{"a", "b", "c"} {
		fresh = append(fresh, payoutRecord{PaymentID: id, TxHash: id, Completed: true})
	}
	syncPayoutNotifyStore(fresh)
	if len(*sent) != 0 {
		t.Fatalf("replayed %d old payouts", len(*sent))
	}
	fresh = append(fresh, payoutRecord{PaymentID: "new", TxHash: "new"})
	syncPayoutNotifyStore(fresh)
	if len(*sent) != 1 {
		t.Fatalf("want one alert for the new payout, got %v", *sent)
	}
}

func TestFirstPaymentBookedBeforeInstallIsAnnounced(t *testing.T) {
	sent := captureAlerts(t, nil)
	p := payoutRecord{PaymentID: "p", CreateTime: "2026-12-01T00:00:00.5Z"}
	syncPayoutNotifyStore([]payoutRecord{p})
	p.TxHash, p.Completed = "tx", true
	syncPayoutNotifyStore([]payoutRecord{p})
	if len(*sent) != 1 {
		t.Fatalf("want one alert, got %v", *sent)
	}
}

func TestUnreadableStoreIsNotOverwritten(t *testing.T) {
	sent := captureAlerts(t, nil)
	path := notifyStoreFile()
	// a directory gives a read error that is not "missing", for root too
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	syncPayoutNotifyStore(notifyTestPayouts())
	os.Remove(path)
	store := `{"_poller":{},"pay-1":{"tx_hash":"` + notifyTestPayouts()[0].TxHash + `","completed":true}}`
	if err := os.WriteFile(path, []byte(store), 0o600); err != nil {
		t.Fatal(err)
	}
	syncPayoutNotifyStore(notifyTestPayouts())
	if len(*sent) != 1 || !strings.Contains((*sent)[0], "New Payout") {
		t.Fatalf("want the payout missed during the read error, got %v", *sent)
	}
}

func TestKeepRunningRestartsAPanickedJob(t *testing.T) {
	var waits []time.Duration
	old := restartSleep
	restartSleep = func(d time.Duration) { waits = append(waits, d) }
	defer func() { restartSleep = old }()
	runs := 0
	keepRunning("test", func() {
		if runs++; runs <= 7 {
			panic("bad answer")
		}
	})
	if runs != 8 || len(waits) != 7 || waits[0] != time.Minute || waits[1] != 2*time.Minute || waits[6] != restartWaitMax {
		t.Fatalf("runs=%d waits=%v", runs, waits)
	}
}

func TestPollForeverRetriesSoonerAfterAFailure(t *testing.T) {
	old := pollSleep
	defer func() { pollSleep = old }()
	var waits []time.Duration
	pollSleep = func(at time.Time) {
		waits = append(waits, time.Until(at).Round(time.Minute))
		if len(waits) == 3 {
			panic("stop")
		}
	}
	polls := 0
	panicked("test", func() {
		pollForever("test", func() error {
			if polls++; polls < 3 {
				return errors.New("down")
			}
			return nil
		}, func(now time.Time) time.Time { return now.Add(time.Hour) })
	})
	if fmt.Sprint(waits) != "[1m0s 2m0s 1h0m0s]" {
		t.Fatalf("waits = %v", waits)
	}
}

func TestNextPollAtNeverPassesTheSchedule(t *testing.T) {
	now := time.Unix(1000, 0)
	for _, c := range []struct {
		left  time.Duration
		fails int
		want  time.Duration
	}{{time.Hour, 0, time.Hour}, {time.Hour, 4, 8 * time.Minute}, {time.Hour, 500, 15 * time.Minute}, {30 * time.Second, 1, 30 * time.Second}} {
		if got := nextPollAt(now, now.Add(c.left), c.fails).Sub(now); got != c.want {
			t.Errorf("%+v: got %s", c, got)
		}
	}
}

func TestWarmWithinDoesNotWaitForAStuckFetch(t *testing.T) {
	stuck := make(chan struct{})
	defer close(stuck)
	ran := false
	warmWithin(time.Hour, func() { ran = true }, func() { panic("bad answer") })
	if !ran {
		t.Fatal("returned before the jobs were done")
	}
	warmWithin(time.Millisecond, func() { <-stuck }) // hangs here on a regression
}

func TestServerDropsStuckClients(t *testing.T) {
	s := newHTTPServer("x", nil)
	if s.ReadHeaderTimeout <= 0 || s.ReadTimeout <= 0 || s.IdleTimeout <= 0 || s.WriteTimeout != 0 {
		t.Fatalf("%+v", s)
	}
}

func fakeToken(claims string) string {
	return "h." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".s"
}

func TestTokenFileChangeIsFollowed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jwt")
	t.Setenv("JWT_PATH", path)
	put := func(s string) {
		if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	first := fakeToken(`{"user_id":"u","network_id":"n","exp":1}`)
	renewed := fakeToken(`{"user_id":"u","network_id":"n","exp":2}`)
	other := fakeToken(`{"user_id":"u","network_id":"n2","exp":3}`)
	var f tokenFollower
	f.start(first)
	now := time.Now()
	step := func() time.Time { now = now.Add(time.Minute); return now }
	for _, c := range []struct{ name, file, want string }{
		{"renewed", renewed, renewed},
		{"half written", "h.x", renewed},
		{"empty", "", renewed},
		{"other account", other, renewed},
		{"back", first, first},
	} {
		put(c.file)
		if got := f.get(first, step()); got != c.want {
			t.Errorf("%s: got %q", c.name, got)
		}
	}
	os.Remove(path)
	if got := f.get(first, step()); got != first {
		t.Errorf("missing file: got %q", got)
	}
	if got := f.get("another", step()); got != "another" {
		t.Errorf("a token that is not the startup token must pass through: %q", got)
	}
}

func TestDamagedRootwatchStoreStartsOver(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store")
	if err := os.WriteFile(path, nil, 0o600); err != nil { // as after a power loss
		t.Fatal(err)
	}
	calls := 0
	a := newRootwatchAlerter(path, func(string) bool { calls++; return true })
	a.handleSnapshot(missedReviewSnapshot())
	a.handleSnapshot(missedReviewSnapshot())
	if calls != 1 {
		t.Fatalf("alerts = %d, want 1", calls)
	}
	if _, err := os.Stat(path + ".bad"); err != nil {
		t.Fatal(err)
	}
}

func TestPayoutStatsNamesNoTimeBeforeTheFirstRead(t *testing.T) {
	payoutCacheMu.Lock()
	payoutCache, payoutCacheTime, payoutLastUpdate, payoutLastError = nil, time.Time{}, "", ""
	payoutCacheMu.Unlock()
	payoutPrimeMu.Lock()
	payoutPrimeLast = time.Now() // no fetch is due
	payoutPrimeMu.Unlock()
	defer func() {
		payoutPrimeMu.Lock()
		payoutPrimeLast = time.Time{}
		payoutPrimeMu.Unlock()
	}()
	w := httptest.NewRecorder()
	handlePayoutStats("x")(w, httptest.NewRequest("GET", "/api/payout-stats", nil))
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got["cached_at"] != "" {
		t.Fatalf("cached_at = %v, %v", got["cached_at"], err)
	}
}

func TestPriceRefreshSurvivesAPanic(t *testing.T) {
	oldPool, oldEps := rpcLivePool, rpcEndpoints
	priceCache.mu.Lock()
	oldFX, oldFXAt := priceCache.fx, priceCache.fxAt
	priceCache.fx, priceCache.fxAt = geckoFX{Bittensor: map[string]float64{"usd": 300}}, time.Now()
	priceCache.mu.Unlock()
	defer func() {
		rpcLivePool, rpcEndpoints = oldPool, oldEps
		priceCache.mu.Lock()
		priceCache.fx, priceCache.fxAt = oldFX, oldFXAt
		priceCache.mu.Unlock()
	}()
	t.Setenv("PRICE_RPC", "")
	rpcEndpoints = []rpcEndpoint{ep("A", "fake://a", true)}
	rpcLivePool = &rpcPool{eps: func() []rpcEndpoint { panic("bad answer") }}
	if !panicked("test", func() { refreshPriceNow() }) {
		t.Fatal("the test did not reach the panic")
	}
	priceCache.mu.Lock()
	defer priceCache.mu.Unlock()
	if priceCache.refreshing {
		t.Fatal("no later call can fetch a price")
	}
}

func TestHungWalletLookupDoesNotHoldThePage(t *testing.T) {
	var s walletLookupState
	good := func(string) dashWallet { return dashWallet{Coldkey: "ck"} }
	if w := s.get("t", time.Hour, good); w.Coldkey != "ck" {
		t.Fatalf("a quick lookup must be waited for: %+v", w)
	}
	release, runs := make(chan struct{}), 0
	hung := func(string) dashWallet { runs++; <-release; return dashWallet{Coldkey: "new"} }
	for i := 0; i < 2; i++ {
		if w := s.get("t", time.Millisecond, hung); w.Coldkey != "ck" {
			t.Fatalf("want the last figures, got %+v", w)
		}
	}
	s.mu.Lock()
	done := s.flight
	s.mu.Unlock()
	close(release)
	<-done
	if runs != 1 || s.last.Coldkey != "new" {
		t.Fatalf("runs=%d last=%+v", runs, s.last)
	}
}

func TestWalletKeepsStoredFiguresTheLookupLacks(t *testing.T) {
	got := dashWallet{Coldkey: "ck", ThroughEpoch: 9}.withStored(dashWallet{Payout: "p", FromEpoch: 4, ThroughEpoch: 8})
	if got != (dashWallet{Coldkey: "ck", Payout: "p", FromEpoch: 4, ThroughEpoch: 9}) {
		t.Fatalf("%+v", got)
	}
}
