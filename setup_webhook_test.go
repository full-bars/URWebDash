package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const fakeSetupWebhook = "https://discord.com/api/webhooks/000000/FAKE-SETUP-TOKEN-abcdef"

// answers returns a prompt stub that gives the replies in order.
func answers(replies ...string) func(string) string {
	return func(string) string {
		if len(replies) == 0 {
			return ""
		}
		r := replies[0]
		replies = replies[1:]
		return r
	}
}

func checkNoWebhookURL(t *testing.T, out string) {
	t.Helper()
	if strings.Contains(out, "FAKE-SETUP-TOKEN") || strings.Contains(out, "/api/webhooks/") {
		t.Fatalf("setup output shows the webhook URL:\n%s", out)
	}
}

func TestSetupWebhook_SavesBoth(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URWEBDASH_HOME", dir)
	var out bytes.Buffer
	if !setupWebhookTo(&out, answers(fakeSetupWebhook, "500M")) {
		t.Fatalf("setup reported a failure:\n%s", out.String())
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "discord_webhook")); string(b) != fakeSetupWebhook {
		t.Errorf("webhook file = %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "spike_threshold")); string(b) != "500M" {
		t.Errorf("threshold file = %q", b)
	}
	got := out.String()
	if !strings.Contains(got, "webhook saved") || !strings.Contains(got, "threshold saved") {
		t.Errorf("output lacks the saved lines:\n%s", got)
	}
	checkNoWebhookURL(t, got)
}

func TestSetupWebhook_DirCreateFailure(t *testing.T) {
	/* the state dir would sit under a regular file, so it cannot be made */
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(file, "state")
	t.Setenv("URWEBDASH_HOME", dir)
	var out bytes.Buffer
	if setupWebhookTo(&out, answers(fakeSetupWebhook, "500M")) {
		t.Fatal("setup reported success for a state dir it could not create")
	}
	got := out.String()
	if strings.Contains(got, "saved") {
		t.Errorf("output claims a save:\n%s", got)
	}
	if !strings.Contains(got, "could not save the webhook to "+filepath.Join(dir, "discord_webhook")) ||
		!strings.Contains(got, "Fix the permissions on "+dir+" and run setup again") {
		t.Errorf("output lacks the path or the fix instruction:\n%s", got)
	}
	checkNoWebhookURL(t, got)
}

func TestSetupWebhook_WebhookWriteFailure(t *testing.T) {
	/* a directory in place of the file fails the write, even for root */
	dir := t.TempDir()
	t.Setenv("URWEBDASH_HOME", dir)
	whPath := filepath.Join(dir, "discord_webhook")
	if err := os.Mkdir(whPath, 0700); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if setupWebhookTo(&out, answers(fakeSetupWebhook, "500M")) {
		t.Fatal("setup reported success for a webhook it could not write")
	}
	got := out.String()
	if strings.Contains(got, "webhook saved") || strings.Contains(got, "threshold saved") {
		t.Errorf("output claims a save:\n%s", got)
	}
	if !strings.Contains(got, "could not save the webhook to "+whPath) || !strings.Contains(got, "run setup again") {
		t.Errorf("output lacks the path or the fix instruction:\n%s", got)
	}
	checkNoWebhookURL(t, got)
}

func TestSetupWebhook_ThresholdWriteFailure(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URWEBDASH_HOME", dir)
	thPath := filepath.Join(dir, "spike_threshold")
	if err := os.Mkdir(thPath, 0700); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if setupWebhookTo(&out, answers(fakeSetupWebhook, "500M")) {
		t.Fatal("setup reported success for a threshold it could not write")
	}
	got := out.String()
	if !strings.Contains(got, "webhook saved") {
		t.Errorf("the webhook write succeeded and should say so:\n%s", got)
	}
	if strings.Contains(got, "threshold saved") {
		t.Errorf("output claims the threshold was saved:\n%s", got)
	}
	if !strings.Contains(got, "could not save the spike threshold to "+thPath) || !strings.Contains(got, "run setup again") {
		t.Errorf("output lacks the path or the fix instruction:\n%s", got)
	}
	checkNoWebhookURL(t, got)
}
