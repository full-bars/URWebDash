package main

import (
	"os"
	"testing"
	"time"
)

// Saving a password session forces the binding file owner-only even when a
// looser file already sits at that path.
func TestStoredPasswordBindingMode0600(t *testing.T) {
	resetCredentialGlobals(t)
	e := newSecretTestEnv(t)
	if err := os.MkdirAll(e.stateDir, 0755); err != nil {
		t.Fatal(err)
	}
	binding := passwordCredentialBinding("synthetic-user@example.invalid", "synthetic-password-value")
	if err := os.WriteFile(passwordSessionAccountPath(), []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(passwordSessionAccountPath(), 0644); err != nil {
		t.Fatal(err)
	}
	token := syntheticSessionToken("synthetic-net", "user-1", time.Now().Add(30*24*time.Hour))
	if err := writeStoredPasswordSession(token, binding); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(passwordSessionAccountPath())
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0600 {
		t.Fatalf("binding mode = %o, want 0600", fi.Mode().Perm())
	}
}

// A failed binding write leaves the previous token on disk untouched, so the
// save needs no rollback write to keep it.
func TestFailedBindingWriteKeepsPreviousToken(t *testing.T) {
	resetCredentialGlobals(t)
	e := newSecretTestEnv(t)
	if err := os.MkdirAll(e.stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	oldToken := syntheticSessionToken("synthetic-net", "user-1", time.Now().Add(30*24*time.Hour))
	if err := writeStoredPasswordToken(oldToken); err != nil {
		t.Fatal(err)
	}
	/* an obstruction at the binding path makes that write fail before the
	   token path is touched */
	if err := os.Mkdir(passwordSessionAccountPath(), 0700); err != nil {
		t.Fatal(err)
	}
	newToken := syntheticSessionTokenID("network-2", "synthetic-net", "user-1", time.Now().Add(31*24*time.Hour))
	binding := passwordCredentialBinding("synthetic-user@example.invalid", "synthetic-password-value")
	if err := writeStoredPasswordSession(newToken, binding); err == nil {
		t.Fatal("binding write into a directory succeeded")
	}
	if got, err := readStoredPasswordToken(); err != nil || got != oldToken {
		t.Fatalf("token after failed save = %q, %v; want the previous token", got, err)
	}
	if fi, err := os.Stat(passwordSessionAccountPath()); err != nil || !fi.IsDir() {
		t.Fatalf("binding path after failed save = %v, %v; want the obstruction left in place", fi, err)
	}
	if err := os.Remove(passwordSessionAccountPath()); err != nil {
		t.Fatal(err)
	}
	if err := writeStoredPasswordSession(newToken, binding); err != nil {
		t.Fatal(err)
	}
	if tok, bound, err := readStoredPasswordSession(); err != nil || tok != newToken || bound != binding {
		t.Fatalf("stored session after retry = %q/%q, %v; want the new bound token", tok, bound, err)
	}
}
