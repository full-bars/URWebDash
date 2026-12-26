package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runUninstallExtra(t *testing.T, home string, extraEnv []string, input string, tty bool) string {
	t.Helper()
	var cmd *exec.Cmd
	if tty {
		scriptBin, err := exec.LookPath("script")
		if err != nil {
			t.Skipf("script(1) not available: %v", err)
		}
		wd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		scriptPath := filepath.Join(wd, "uninstall.sh")
		cmd = exec.Command(scriptBin, "-q", "-e", "-c", "bash '"+strings.ReplaceAll(scriptPath, "'", `'\''`)+"'", "/dev/null")
	} else {
		cmd = exec.Command("bash", "uninstall.sh")
	}
	cmd.Env = append(os.Environ(), "HOME="+home)
	cmd.Env = append(cmd.Env, extraEnv...)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("uninstall.sh: %v\n%s", err, out)
	}
	return string(out)
}

// The current state directory (default or URWEBDASH_HOME), its settings, and
// a custom saved key path are on the explicit removal list and are shown
// before the prompt.
func TestUninstallRemovesCurrentStateAndCustomPaths(t *testing.T) {
	home := t.TempDir()
	state := filepath.Join(home, "custom-state")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	stateNames := []string{
		"password_signin.json", "discord_webhook", "spike_threshold", "webhook_style",
		"timezone", "rootwatch_notified.json", "password_session_account",
		"password_signin.lock", "wallet_stats.db",
	}
	for _, name := range stateNames {
		if err := os.WriteFile(filepath.Join(state, name), []byte("synthetic-setting-value"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	customKey := filepath.Join(home, "custom-key", "api_key")
	if err := os.MkdirAll(filepath.Dir(customKey), 0700); err != nil {
		t.Fatal(err)
	}
	key := testAPIKey('C')
	if err := os.WriteFile(customKey, []byte(key), 0600); err != nil {
		t.Fatal(err)
	}
	out := runUninstallExtra(t, home, []string{"URWEBDASH_HOME=" + state, "API_KEY_PATH=" + customKey}, "y\n", true)
	promptAt := strings.Index(out, "Delete these URWebDash files?")
	if promptAt < 0 {
		t.Fatalf("missing prompt:\n%s", out)
	}
	for _, name := range stateNames {
		path := filepath.Join(state, name)
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s still exists: %v", path, err)
		}
		idx := strings.Index(out, path)
		if idx < 0 || idx > promptAt {
			t.Fatalf("path %s was not listed before the prompt:\n%s", path, out)
		}
	}
	if _, err := os.Stat(customKey); !os.IsNotExist(err) {
		t.Fatalf("custom key file %s still exists: %v", customKey, err)
	}
	if !strings.Contains(out, "Deleted saved API key file "+customKey) {
		t.Fatalf("missing custom key delete message:\n%s", out)
	}
	if strings.Contains(out, "synthetic-setting-value") || strings.Contains(out, key) {
		t.Fatalf("uninstall output printed file contents:\n%s", out)
	}
}

// A supplied secret file that happens to sit at the default saved key path is
// protected: it is not in the removal list and is never deleted.
func TestUninstallProtectsSuppliedSecretAtKeyPath(t *testing.T) {
	home := t.TempDir()
	state := filepath.Join(home, ".urwebdash")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(state, "api_key")
	key := testAPIKey('U')
	if err := os.WriteFile(keyPath, []byte(key), 0600); err != nil {
		t.Fatal(err)
	}
	webhook := filepath.Join(state, "discord_webhook")
	if err := os.WriteFile(webhook, []byte("https://discord.com/api/webhooks/synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	out := runUninstallExtra(t, home, []string{apiKeyFileEnv + "=" + keyPath}, "y\n", true)
	if b, err := os.ReadFile(keyPath); err != nil || string(b) != key {
		t.Fatalf("supplied secret file was touched: %q, %v", b, err)
	}
	if _, err := os.Stat(webhook); !os.IsNotExist(err) {
		t.Fatalf("state webhook still exists: %v", err)
	}
	if !strings.Contains(out, "were not touched") {
		t.Fatalf("missing supplied-secret message:\n%s", out)
	}
	if strings.Contains(out, "Deleted saved API key file "+keyPath) {
		t.Fatalf("claimed to delete the supplied secret:\n%s", out)
	}
	if strings.Contains(out, key) {
		t.Fatalf("output printed the key:\n%s", out)
	}
	if promptAt := strings.Index(out, "Delete these URWebDash files?"); promptAt < 0 {
		t.Fatalf("missing prompt for the other state file:\n%s", out)
	} else if idx := strings.Index(out, keyPath+"\n"); idx >= 0 && idx < promptAt {
		t.Fatalf("supplied secret path was listed for removal:\n%s", out)
	}
}

// Provider JWTs and JWT_PATH are protected even when a custom API_KEY_PATH
// variable points at the same file.
func TestUninstallProtectsProviderJWT(t *testing.T) {
	home := t.TempDir()
	legacy := filepath.Join(home, ".urnetwork")
	if err := os.MkdirAll(legacy, 0700); err != nil {
		t.Fatal(err)
	}
	jwtFile := filepath.Join(legacy, "jwt")
	if err := os.WriteFile(jwtFile, []byte("h.e30.synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(home, ".urwebdash")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "password_signin.json"), []byte(`{"failures":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	out := runUninstallExtra(t, home, []string{"API_KEY_PATH=" + jwtFile}, "y\n", true)
	if b, err := os.ReadFile(jwtFile); err != nil || string(b) != "h.e30.synthetic" {
		t.Fatalf("provider JWT was touched: %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(state, "password_signin.json")); !os.IsNotExist(err) {
		t.Fatalf("current state file still exists: %v", err)
	}
	if strings.Contains(out, "Deleted saved API key file "+jwtFile) {
		t.Fatalf("claimed to delete the provider JWT:\n%s", out)
	}
}
