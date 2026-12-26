package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runUninstall runs uninstall.sh with HOME set to home. When tty is true it
// runs under script(1) so the interactive data question reads input.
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
	cmd.Env = append(os.Environ(), "HOME="+home)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("uninstall.sh: %v\n%s", err, out)
	}
	return string(out)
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
