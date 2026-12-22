package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
