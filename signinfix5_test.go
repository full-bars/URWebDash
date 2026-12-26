package main

import (
	"net/http"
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

// A binding from an earlier account cannot authorize an older token left at
// the token path: startup signs in again instead.
func TestBindingDoesNotAuthorizeOlderToken(t *testing.T) {
	resetCredentialGlobals(t)
	e := newSecretTestEnv(t)
	const userAuth = "synthetic-user@example.invalid"
	const password = "synthetic-password-value"
	u, p := passwordSecretEnv(t, e, userAuth, password)
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	oldToken := syntheticSessionToken("synthetic-net", "user-a", now.Add(30*24*time.Hour))
	newToken := syntheticSessionToken("synthetic-net", "user-b", now.Add(30*24*time.Hour))
	if err := os.MkdirAll(e.stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeStoredPasswordToken(oldToken); err != nil {
		t.Fatal(err)
	}
	binding := passwordCredentialBinding(userAuth, password)
	/* the failed save left the new binding next to the older token */
	if err := writePrivateFile(passwordSessionAccountPath(), []byte(binding)); err != nil {
		t.Fatal(err)
	}
	srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
		writeSignInJSON(w, newToken)
	})
	coordBaseURL = srv.srv.URL
	passwordNow = func() time.Time { return now }
	got, err := passwordCredential(passwordSecretConfig{u, p}, now)
	if err != nil || got != newToken {
		t.Fatalf("passwordCredential = %q, %v; want the fresh sign-in token", got, err)
	}
	if srv.callCount() != 1 {
		t.Fatalf("sign-in calls = %d, want 1", srv.callCount())
	}
}

// A failed token write puts the previous binding back instead of leaving the
// new binding beside an older token.
func TestFailedTokenWriteRestoresPreviousBinding(t *testing.T) {
	resetCredentialGlobals(t)
	e := newSecretTestEnv(t)
	if err := os.MkdirAll(e.stateDir, 0700); err != nil {
		t.Fatal(err)
	}
	oldBinding := "old-binding\n" + passwordSessionTokenDigest("old-token")
	if err := writePrivateFile(passwordSessionAccountPath(), []byte(oldBinding)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(passwordTokenPath(), 0700); err != nil {
		t.Fatal(err)
	}
	newToken := syntheticSessionToken("synthetic-net", "user-1", time.Now().Add(30*24*time.Hour))
	newBinding := passwordCredentialBinding("synthetic-user@example.invalid", "synthetic-password-value")
	if err := writeStoredPasswordSession(newToken, newBinding); err == nil {
		t.Fatal("token write into a directory succeeded")
	}
	b, err := os.ReadFile(passwordSessionAccountPath())
	if err != nil || string(b) != oldBinding {
		t.Fatalf("binding after failed token write = %q, %v; want the previous binding", b, err)
	}
}
