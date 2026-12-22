package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func captureAlerts(t *testing.T, fail *bool) *[]string {
	t.Helper()
	resetNotifyStore(t, filepath.Join(t.TempDir(), "notified.json"))
	sent := &[]string{}
	old := payoutSend
	payoutSend = func(content string) error {
		*sent = append(*sent, content)
		if fail != nil && *fail {
			return errors.New("down")
		}
		return nil
	}
	t.Cleanup(func() { payoutSend = old })
	return sent
}

func TestFirstPaymentAfterEmptyHistoryIsAnnounced(t *testing.T) {
	sent := captureAlerts(t, nil)
	syncPayoutNotifyStore(nil)
	old := payoutRecord{PaymentID: "old", TxHash: "a", Completed: true, CreateTime: "2020-01-01T00:00:00Z"}
	first := payoutRecord{PaymentID: "new", TxHash: "b", Completed: true, CreateTime: time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
	syncPayoutNotifyStore([]payoutRecord{old, first})
	syncPayoutNotifyStore([]payoutRecord{old, first})
	if len(*sent) != 1 {
		t.Fatalf("want one alert for the new payment, got %v", *sent)
	}
}

func TestCanceledPaymentSendsNoAlert(t *testing.T) {
	sent := captureAlerts(t, nil)
	syncPayoutNotifyStore(notifyTestPayouts())
	syncPayoutNotifyStore(append(notifyTestPayouts(), payoutRecord{PaymentID: "c", TxHash: "c", Canceled: true}))
	if len(*sent) != 0 {
		t.Fatalf("canceled payment alerted: %v", *sent)
	}
}

func TestCompletionHasItsOwnRetryBudget(t *testing.T) {
	fail := false
	sent := captureAlerts(t, &fail)
	syncPayoutNotifyStore(notifyTestPayouts())
	p := payoutRecord{PaymentID: "q", TxHash: "q"}
	fail = true
	for i := 0; i < maxPayoutAlertAttempts-1; i++ {
		syncPayoutNotifyStore([]payoutRecord{p})
	}
	p.Completed = true
	syncPayoutNotifyStore([]payoutRecord{p})
	fail = false
	syncPayoutNotifyStore([]payoutRecord{p})
	if len(*sent) != maxPayoutAlertAttempts+1 {
		t.Fatalf("the completion was not retried: %d sends", len(*sent))
	}
}

func TestServicesAreEnabledAtBoot(t *testing.T) {
	for _, hasToken := range []bool{true, false} {
		var got []string
		for _, c := range serviceCommands(hasToken) {
			got = append(got, c[0])
		}
		want := "enable"
		if hasToken {
			want = "enable restart"
		}
		if strings.Join(got, " ") != want {
			t.Fatalf("token=%v: %v", hasToken, got)
		}
	}
}

func TestShortUpgradeAnswerDoesNotReplay(t *testing.T) {
	sent := captureAlerts(t, nil)
	all := notifyTestPayouts()
	syncPayoutNotifyStore(nil)
	syncPayoutNotifyStore(all)
	if len(*sent) != 0 {
		t.Fatalf("history replayed after an empty first answer: %v", *sent)
	}
}

func TestDamagedAlertStoreIsSetAside(t *testing.T) {
	sent := captureAlerts(t, nil)
	if err := os.WriteFile(notifyStoreFile(), []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	syncPayoutNotifyStore(notifyTestPayouts())
	if _, err := os.Stat(notifyStoreFile() + ".bad"); err != nil || len(*sent) != 0 {
		t.Fatalf("damaged store: %v %v", err, *sent)
	}
}

func TestDuplicateRowAlertsOnce(t *testing.T) {
	sent := captureAlerts(t, nil)
	syncPayoutNotifyStore(nil)
	p := payoutRecord{PaymentID: "d", TxHash: "d", CreateTime: time.Now().UTC().Format(time.RFC3339)}
	syncPayoutNotifyStore([]payoutRecord{p, p})
	if len(*sent) != 1 {
		t.Fatalf("want one alert, got %v", *sent)
	}
}
