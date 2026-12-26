package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A secret written by setup stays owner-only in the temporary file while it
// holds the new value, even when a wider placeholder already sits at the
// destination. writeFileAtomic copies an existing file's mode; the private
// writer must not.
func TestSetupSecretWriteStaysPrivateInTemp(t *testing.T) {
	oldHook := writeFileAtomicCheck
	defer func() { writeFileAtomicCheck = oldHook }()

	var observedMode os.FileMode
	var observedContent string
	var observed bool
	writeFileAtomicCheck = func(path string) {
		fi, err := os.Stat(path)
		if err != nil {
			t.Errorf("stat temp %s: %v", path, err)
			return
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("read temp %s: %v", path, err)
			return
		}
		observed = true
		observedMode = fi.Mode().Perm()
		observedContent = string(b)
	}

	dir := t.TempDir()
	keyPath := filepath.Join(dir, "api_key")
	if err := os.WriteFile(keyPath, []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(keyPath, 0644); err != nil {
		t.Fatal(err)
	}
	key := testAPIKey('J')
	valid := map[string]string{"URNETWORK_API_KEY": key}
	var out bytes.Buffer
	err := setupTokenTo(setupTokenDeps{
		path:       filepath.Join(dir, "credential"),
		apiKeyPath: keyPath,
		out:        &out,
		ask: func(string) string {
			t.Error("setup prompted with an environment key set")
			return ""
		},
		getenv: func(name string) string { return valid[name] },
		exchange: func(string) (string, error) {
			t.Error("setup exchanged with an environment key set")
			return "", nil
		},
		write: writeTokenFile,
	})
	if err != nil {
		t.Fatalf("setupTokenTo: %v", err)
	}
	if !observed {
		t.Fatal("private writer did not create a temporary file")
	}
	if observedMode != 0600 {
		t.Fatalf("temporary key file mode = %o, want 0600 while it holds the secret", observedMode)
	}
	if observedContent != key {
		t.Fatalf("temporary key file did not hold the new key while private (len %d)", len(observedContent))
	}
	fi, err := os.Stat(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0600 {
		t.Fatalf("key file mode = %o, want 0600", fi.Mode().Perm())
	}
	if b, _ := os.ReadFile(keyPath); string(b) != key {
		t.Fatal("key file does not hold the new key")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "api_key.tmp") {
			t.Fatalf("temporary key file left behind: %s", e.Name())
		}
	}

	/* the shared private writer used for other secrets behaves the same */
	observed = false
	whPath := filepath.Join(dir, "discord_webhook")
	if err := os.WriteFile(whPath, []byte("old-url"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFile(whPath, []byte("https://discord.com/api/webhooks/a/b")); err != nil {
		t.Fatal(err)
	}
	if !observed || observedMode != 0600 {
		t.Fatalf("shared private writer temp mode = %o (observed %v), want 0600", observedMode, observed)
	}
	if fi, err := os.Stat(whPath); err != nil || fi.Mode().Perm() != 0600 {
		t.Fatalf("webhook file mode = %v, %v; want 0600", fi, err)
	}
}

// A failed API key save in Docker must leave the previously saved key intact
// and remove the private temporary file. ulimit -f 0 makes the write fail.
func TestEntrypointFailedKeyWriteKeepsSavedKey(t *testing.T) {
	root := t.TempDir()
	stub := filepath.Join(root, "id")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\necho 1000\n"), 0755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(root, "state")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(state, "api_key")
	oldKey := "urn_" + strings.Repeat("O", 52)
	if err := os.WriteFile(keyFile, []byte(oldKey), 0600); err != nil {
		t.Fatal(err)
	}
	newKey := "urn_" + strings.Repeat("N", 52)
	// Ignore SIGXFSZ so the write returns an error, as on a full disk. Under
	// dash the signal would kill the shell before its cleanup runs.
	cmd := exec.Command("sh", "-c", `trap "" XFSZ; ulimit -f 0; exec sh "$1" true`, "sh", entrypointScript)
	cmd.Env = append(os.Environ(),
		"PATH="+root+":"+os.Getenv("PATH"),
		"JWT_PATH="+filepath.Join(root, "jwt"),
		"API_KEY_PATH="+keyFile,
		"URNETWORK_API_KEY="+newKey,
		"URNETWORK_AUTH_CODE=")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("entrypoint succeeded with a zero file-size limit:\n%s", out)
	}
	if strings.Contains(string(out), newKey) || strings.Contains(string(out), oldKey) {
		t.Fatalf("entrypoint printed a key: %s", out)
	}
	b, readErr := os.ReadFile(keyFile)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(b) != oldKey {
		t.Fatalf("failed save changed the saved key (len %d), want the previous key intact", len(b))
	}
	if fi, err := os.Stat(keyFile); err != nil || fi.Mode().Perm() != 0600 {
		t.Fatalf("saved key file mode = %v, %v; want 0600", fi, err)
	}
	entries, err := os.ReadDir(state)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".api_key.") {
			t.Fatalf("temporary key file left behind after failed save: %s", e.Name())
		}
	}
}
