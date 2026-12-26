package main

import (
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// The running password follower never treats an unbound legacy session as the
// expected account: it retries the configured login after the saved backoff,
// accepts and saves the configured account's session token, and keeps the old
// token until a replacement is saved.
func TestRunningFollowerReplacesUnboundLegacySession(t *testing.T) {
	const userAuth = "synthetic-user-b@example.invalid"
	const password = "synthetic-password-b"
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	writeLegacy := func(t *testing.T, e secretTestEnv, token string) {
		t.Helper()
		if err := os.MkdirAll(e.stateDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(passwordTokenPath(), []byte(token), 0600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("follows backoff and replaces the configured account", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		passwordSecretEnv(t, e, userAuth, password)
		legacy := syntheticSessionTokenID("network-a", "net-a", "user-a", now.Add(25*24*time.Hour))
		writeLegacy(t, e, legacy)
		fresh := syntheticSessionTokenID("network-b", "net-b", "user-b", now.Add(31*24*time.Hour))
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			if n == 1 {
				w.WriteHeader(http.StatusConflict)
				return
			}
			writeSignInJSON(w, fresh)
		})
		coordBaseURL = srv.srv.URL
		clock := now
		passwordNow = func() time.Time { return clock }
		var got string
		var err error
		out := captureStdout(t, func() {
			got, err = readJWT()
		})
		if err != nil || got != legacy {
			t.Fatalf("readJWT at session limit = %q, %v; want the legacy fallback", got, err)
		}
		if !strings.Contains(out, "unverified session saved by an earlier version") {
			t.Fatalf("fallback was silent: %q", out)
		}
		if srv.callCount() != 1 {
			t.Fatalf("sign-in calls = %d, want 1", srv.callCount())
		}
		if b, statErr := os.ReadFile(passwordTokenPath()); statErr != nil || string(b) != legacy {
			t.Fatalf("legacy token before replacement = %q, %v", b, statErr)
		}
		if _, statErr := os.Stat(passwordSessionAccountPath()); !os.IsNotExist(statErr) {
			t.Fatalf("legacy token got a binding before confirmation: %v", statErr)
		}
		liveToken.mu.Lock()
		if !liveToken.password || liveToken.current != legacy || !liveToken.legacyFallback {
			t.Fatalf("follower state after fallback = password=%v current=%q legacy=%v", liveToken.password, liveToken.current, liveToken.legacyFallback)
		}
		liveToken.mu.Unlock()

		/* inside the saved backoff the follower sends no request */
		clock = now.Add(30 * time.Second)
		if got := liveToken.get(legacy, clock); got != legacy {
			t.Fatalf("follower inside backoff = %q, want the legacy fallback", got)
		}
		if srv.callCount() != 1 {
			t.Fatalf("sign-in calls inside backoff = %d, want 1", srv.callCount())
		}
		if b, statErr := os.ReadFile(passwordTokenPath()); statErr != nil || string(b) != legacy {
			t.Fatalf("legacy token inside backoff = %q, %v", b, statErr)
		}

		/* a 401 for the legacy token does not make it the expected account */
		liveToken.markAuthRefused(legacy)
		clock = now.Add(24 * time.Hour)
		if got := liveToken.get(legacy, clock); got != fresh {
			t.Fatalf("follower after backoff = %q, want the configured account token %q (calls=%d)", got, fresh, srv.callCount())
		}
		if srv.callCount() != 2 {
			t.Fatalf("sign-in calls after backoff = %d, want 2", srv.callCount())
		}
		if tok, bound, readErr := readStoredPasswordSession(); readErr != nil || tok != fresh || bound != passwordCredentialBinding(userAuth, password) {
			t.Fatalf("saved session after replacement = %q/%q, %v", tok, bound, readErr)
		}
		liveToken.mu.Lock()
		if liveToken.current != fresh || liveToken.legacyFallback || liveToken.authRefused != "" {
			t.Fatalf("follower state after replacement = current=%q legacy=%v refused=%q", liveToken.current, liveToken.legacyFallback, liveToken.authRefused)
		}
		liveToken.mu.Unlock()
		/* the configured token is fresh: no further sign-in consumes slots */
		if got := liveToken.get(legacy, clock.Add(time.Hour)); got != fresh {
			t.Fatalf("follower after replacement = %q, want %q", got, fresh)
		}
		if srv.callCount() != 2 {
			t.Fatalf("sign-in calls after replacement = %d, want 2", srv.callCount())
		}
	})

	t.Run("follower started with the fallback retries after backoff", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		passwordSecretEnv(t, e, userAuth, password)
		legacy := syntheticSessionTokenID("network-a", "net-a", "user-a", now.Add(25*24*time.Hour))
		writeLegacy(t, e, legacy)
		fresh := syntheticSessionTokenID("network-b", "net-b", "user-b", now.Add(31*24*time.Hour))
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			if n == 1 {
				w.WriteHeader(http.StatusConflict)
				return
			}
			writeSignInJSON(w, fresh)
		})
		coordBaseURL = srv.srv.URL
		clock := now
		passwordNow = func() time.Time { return clock }
		cfg, _, err := passwordSecretConfigFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		/* an earlier failed confirmation left the saved backoff */
		var fallback string
		var credErr error
		captureStdout(t, func() {
			fallback, _, credErr = passwordCredential(cfg, now)
		})
		if credErr != nil || fallback != legacy {
			t.Fatalf("passwordCredential at 409 = %q, %v; want the legacy fallback", fallback, credErr)
		}
		if storedBackoff(t).Failures != 1 {
			t.Fatalf("backoff after 409 = %+v", storedBackoff(t))
		}
		var f tokenFollower
		f.startPassword(legacy, true, cfg)
		if f.get(legacy, now.Add(30*time.Second)) != legacy {
			t.Fatal("follower replaced the token inside the backoff")
		}
		if srv.callCount() != 1 {
			t.Fatalf("sign-in calls inside backoff = %d, want 1", srv.callCount())
		}
		if got := f.get(legacy, now.Add(2*time.Minute)); got != fresh {
			t.Fatalf("follower after backoff = %q, want %q", got, fresh)
		}
		if srv.callCount() != 2 {
			t.Fatalf("sign-in calls = %d, want 2", srv.callCount())
		}
		if tok, bound, readErr := readStoredPasswordSession(); readErr != nil || tok != fresh || bound != passwordCredentialBinding(userAuth, password) {
			t.Fatalf("saved session after retry = %q/%q, %v", tok, bound, readErr)
		}
	})

	t.Run("failed save keeps the old legacy token", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		passwordSecretEnv(t, e, userAuth, password)
		legacy := syntheticSessionTokenID("network-a", "net-a", "user-a", now.Add(25*24*time.Hour))
		writeLegacy(t, e, legacy)
		fresh := syntheticSessionTokenID("network-b", "net-b", "user-b", now.Add(31*24*time.Hour))
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			writeSignInJSON(w, fresh)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		oldWrite := writePasswordSession
		writePasswordSession = func(string, string) error { return errors.New("disk full") }
		defer func() { writePasswordSession = oldWrite }()
		cfg, _, err := passwordSecretConfigFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		var f tokenFollower
		f.startPassword(legacy, true, cfg)
		var got string
		captureStdout(t, func() { got = f.get(legacy, now) })
		if got != legacy {
			t.Fatalf("follower on failed save = %q, want the kept legacy token", got)
		}
		if b, statErr := os.ReadFile(passwordTokenPath()); statErr != nil || string(b) != legacy {
			t.Fatalf("legacy token after failed save = %q, %v", b, statErr)
		}
		if _, statErr := os.Stat(passwordSessionAccountPath()); !os.IsNotExist(statErr) {
			t.Fatalf("failed save wrote a binding sidecar: %v", statErr)
		}
		if srv.callCount() != 1 {
			t.Fatalf("sign-in calls = %d, want 1", srv.callCount())
		}
	})

	t.Run("sibling replacement bound to the configured files is accepted", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		passwordSecretEnv(t, e, userAuth, password)
		legacy := syntheticSessionTokenID("network-a", "net-a", "user-a", now.Add(25*24*time.Hour))
		writeLegacy(t, e, legacy)
		cfg, _, err := passwordSecretConfigFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		var f tokenFollower
		f.startPassword(legacy, true, cfg)
		fresh := syntheticSessionTokenID("network-b", "net-b", "user-b", now.Add(30*24*time.Hour))
		if err := writeStoredPasswordSession(fresh, passwordCredentialBinding(userAuth, password)); err != nil {
			t.Fatal(err)
		}
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			http.Error(w, "no sign-in wanted", http.StatusInternalServerError)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		if got := f.get(legacy, now); got != fresh {
			t.Fatalf("follower did not take the sibling's configured token: %q", got)
		}
		if srv.callCount() != 0 {
			t.Fatalf("follower signed in %d times despite the saved configured session", srv.callCount())
		}
	})
}
