package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// uninstallSafePath returns a PATH directory with the tools uninstall.sh
// needs and no systemctl, so a test run as root cannot touch host units.
func uninstallSafePath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"bash", "sh", "id", "grep", "rm"} {
		p, err := exec.LookPath(name)
		if err != nil {
			if name == "bash" {
				t.Fatalf("bash not found on PATH: %v", err)
			}
			continue
		}
		if err := os.Symlink(p, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// runUninstall runs uninstall.sh with HOME set to home. When tty is true it
// runs under script(1) so the interactive data question reads input.
// uninstallEnv is the whole environment for an uninstall run. Nothing comes
// from the host, so a real STATS_DB or unit directory can never be reached.
func uninstallEnv(t *testing.T, home string) []string {
	t.Helper()
	return []string{"HOME=" + home, "PATH=" + uninstallSafePath(t), "URWEBDASH_UNIT_DIR=" + t.TempDir()}
}

func runUninstall(t *testing.T, home, input string, tty bool) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	scriptBin, lookErr := exec.LookPath("script")
	var cmd *exec.Cmd
	if tty {
		if lookErr != nil {
			t.Skipf("script(1) not available: %v", lookErr)
		}
		scriptPath := filepath.Join(wd, "uninstall.sh")
		cmd = exec.Command(scriptBin, "-q", "-e", "-c", "bash '"+strings.ReplaceAll(scriptPath, "'", `'\''`)+"'", "/dev/null")
	} else {
		cmd = exec.Command("bash", "uninstall.sh")
	}
	cmd.Env = uninstallEnv(t, home)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("uninstall.sh: %v\n%s", err, out)
	}
	return string(out)
}

// The safe PATH used by the uninstall tests never exposes systemctl.
func TestUninstallSafePathExcludesSystemctl(t *testing.T) {
	bin := t.TempDir()
	for _, name := range []string{"systemctl", "id", "bash"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(filepath.ListSeparator)+os.Getenv("PATH"))
	dir := uninstallSafePath(t)
	if _, err := os.Stat(filepath.Join(dir, "systemctl")); !os.IsNotExist(err) {
		t.Fatal("safe PATH still exposes systemctl")
	}
	for _, want := range []string{"id", "bash"} {
		if _, err := os.Stat(filepath.Join(dir, want)); err != nil {
			t.Fatalf("safe PATH missing %s: %v", want, err)
		}
	}
}

// Deleting data removes the dashboard-owned key file and still tells the user
// to revoke the key at ur.io.
func TestUninstallDeletesAPIKeyFileAndSaysRevoke(t *testing.T) {
	home := t.TempDir()
	keyDir := filepath.Join(home, ".urwebdash")
	if err := os.MkdirAll(keyDir, 0700); err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(keyDir, "api_key")
	key := testAPIKey('U')
	if err := os.WriteFile(keyFile, []byte(key), 0600); err != nil {
		t.Fatal(err)
	}
	out := runUninstall(t, home, "y\n", true)
	if _, err := os.Stat(keyFile); !os.IsNotExist(err) {
		t.Fatalf("saved API key file still exists: %v", err)
	}
	for _, want := range []string{
		keyFile,
		"Deleted saved API key file " + keyFile,
		"Remove the API key at https://ur.io/app/account/api-keys",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("uninstall output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, key) {
		t.Fatalf("uninstall output printed the key:\n%s", out)
	}
}

// Keeping the key file prints its path and tells the user to revoke the key.
func TestUninstallKeepsAPIKeyFileAndPrintsPath(t *testing.T) {
	home := t.TempDir()
	keyDir := filepath.Join(home, ".urwebdash")
	if err := os.MkdirAll(keyDir, 0700); err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(keyDir, "api_key")
	key := testAPIKey('K')
	if err := os.WriteFile(keyFile, []byte(key), 0600); err != nil {
		t.Fatal(err)
	}
	out := runUninstall(t, home, "", false)
	if b, err := os.ReadFile(keyFile); err != nil || string(b) != key {
		t.Fatalf("kept API key file = %q, %v; want the original", b, err)
	}
	for _, want := range []string{
		"Kept saved API key file " + keyFile,
		"Remove the API key at https://ur.io/app/account/api-keys",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("uninstall output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, key) {
		t.Fatalf("uninstall output printed the key:\n%s", out)
	}
}

// Credentials in the legacy data directory and nested state directories get
// the same revocation notices as the main state directory.
func TestUninstallLegacyAndNestedCredentialMessages(t *testing.T) {
	home := t.TempDir()
	legacyData := filepath.Join(home, ".urnetwork")
	state := filepath.Join(home, "custom-state")
	nested := filepath.Join(state, ".urnetwork")
	for _, d := range []string{legacyData, nested} {
		if err := os.MkdirAll(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	keyPaths := []string{filepath.Join(legacyData, "api_key"), filepath.Join(nested, "api_key")}
	tokenPaths := []string{filepath.Join(legacyData, "password_session_token"), filepath.Join(nested, "password_session_token")}
	for _, p := range keyPaths {
		if err := os.WriteFile(p, []byte(testAPIKey('L')), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range tokenPaths {
		if err := os.WriteFile(p, []byte("h.e30.s"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	out := runUninstallExtra(t, home, []string{"URWEBDASH_HOME=" + state, "API_KEY_PATH="}, "y\n", true)
	for _, p := range append(append([]string{}, keyPaths...), tokenPaths...) {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("%s still exists: %v", p, err)
		}
	}
	for _, p := range keyPaths {
		if !strings.Contains(out, "Deleted saved API key file "+p) {
			t.Errorf("missing API key delete message for %s:\n%s", p, out)
		}
	}
	for _, p := range tokenPaths {
		if !strings.Contains(out, "Deleted saved password sign-in token "+p) {
			t.Errorf("missing token delete message for %s:\n%s", p, out)
		}
	}
	for _, want := range []string{
		"Remove the API key at https://ur.io/app/account/api-keys",
		"Remove the password sign-in token's session",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing revocation notice %q:\n%s", want, out)
		}
	}
}
