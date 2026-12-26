package main

import (
	"net/http"
	"os"
	"testing"
	"time"
)

// The fallback classification is returned with the token under one lock, so a
// follower started with an unbound legacy token still accepts the configured
// account a sibling saved. A binding write failure keeps the previous token.
func TestLegacyFallbackAndBindingFailure(t *testing.T) {
	const userAuth = "test@example.invalid"
	const password = "synthetic"

	t.Run("bound saved session is not a fallback", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		passwordSecretEnv(t, e, userAuth, password)
		now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
		passwordNow = func() time.Time { return now }
		token := syntheticSessionTokenID("n", "net", "user-1", now.Add(30*24*time.Hour))
		if err := writeStoredPasswordSession(token, passwordCredentialBinding(userAuth, password)); err != nil {
			t.Fatal(err)
		}
		cfg, _, err := passwordSecretConfigFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			http.Error(w, "no sign-in wanted", http.StatusInternalServerError)
		})
		coordBaseURL = srv.srv.URL
		got, legacy, err := passwordCredential(cfg, now)
		if err != nil || got != token || legacy {
			t.Fatalf("bound saved session = %q legacy=%v, %v; want the saved token, no fallback", got, legacy, err)
		}
		if srv.callCount() != 0 {
			t.Fatalf("sign-in calls = %d, want 0", srv.callCount())
		}
	})

	t.Run("sibling confirms before follower starts", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		passwordSecretEnv(t, e, userAuth, password)
		now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
		clock := now
		passwordNow = func() time.Time { return clock }
		a := syntheticSessionTokenID("a", "na", "ua", now.Add(25*24*time.Hour))
		b := syntheticSessionTokenID("b", "nb", "ub", now.Add(30*24*time.Hour))
		if err := writeStoredPasswordToken(a); err != nil {
			t.Fatal(err)
		}
		cfg, _, err := passwordSecretConfigFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			if n == 1 {
				w.WriteHeader(http.StatusConflict)
				return
			}
			writeSignInJSON(w, b)
		})
		coordBaseURL = srv.srv.URL
		fallback, legacy, err := passwordCredential(cfg, clock)
		if err != nil || fallback != a || !legacy {
			t.Fatalf("fallback = %q legacy=%v, %v; want unbound legacy A", fallback, legacy, err)
		}
		clock = clock.Add(time.Minute - time.Nanosecond)
		second, secondLegacy, err := passwordCredential(cfg, clock)
		if err != nil || second != a || !secondLegacy {
			t.Fatalf("fallback before deadline = %q legacy=%v, %v; want unbound legacy A", second, secondLegacy, err)
		}
		if srv.callCount() != 1 {
			t.Fatalf("sign-in calls inside backoff = %d, want 1", srv.callCount())
		}
		clock = clock.Add(time.Nanosecond)
		fresh, freshLegacy, err := passwordCredential(cfg, clock)
		if err != nil || fresh != b || freshLegacy {
			t.Fatalf("sibling confirmation = %q legacy=%v, %v; want bound B", fresh, freshLegacy, err)
		}
		var f tokenFollower
		f.startPassword(fallback, legacy, cfg)
		f.markAuthRefused(a)
		if got := f.get(a, clock); got != b {
			t.Fatalf("follower after sibling confirmation = %q, want configured B", got)
		}
		if got := f.get(a, clock.Add(24*time.Hour)); got != b {
			t.Fatalf("follower 24h later = %q, want configured B", got)
		}
		if srv.callCount() != 2 {
			t.Fatalf("sign-in calls = %d, want 2", srv.callCount())
		}
		tok, bound, err := readStoredPasswordSession()
		if err != nil || tok != b || bound != passwordCredentialBinding(userAuth, password) {
			t.Fatalf("stored session = %q/%q, %v; want B with its binding", tok, bound, err)
		}
		f.mu.Lock()
		legacyLeft := f.legacyFallback
		f.mu.Unlock()
		if legacyLeft {
			t.Fatal("follower kept the legacy flag after taking the configured token")
		}
	})

	t.Run("failed second write keeps previous session", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		passwordSecretEnv(t, e, userAuth, password)
		now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
		clock := now
		passwordNow = func() time.Time { return clock }
		a := syntheticSessionTokenID("a", "na", "ua", now.Add(25*24*time.Hour))
		b := syntheticSessionTokenID("b", "nb", "ub", now.Add(30*24*time.Hour))
		if err := writeStoredPasswordToken(a); err != nil {
			t.Fatal(err)
		}
		cfg, _, err := passwordSecretConfigFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			if n == 1 {
				w.WriteHeader(http.StatusConflict)
				return
			}
			if n == 2 {
				if err := os.Mkdir(passwordSessionAccountPath(), 0700); err != nil {
					t.Error(err)
				}
			}
			writeSignInJSON(w, b)
		})
		coordBaseURL = srv.srv.URL
		fallback, legacy, err := passwordCredential(cfg, clock)
		if err != nil || fallback != a || !legacy {
			t.Fatalf("fallback = %q legacy=%v, %v; want unbound legacy A", fallback, legacy, err)
		}
		clock = clock.Add(time.Minute - time.Nanosecond)
		if second, againLegacy, err := passwordCredential(cfg, clock); err != nil || second != a || !againLegacy {
			t.Fatalf("fallback before deadline = %q legacy=%v, %v", second, againLegacy, err)
		}
		clock = clock.Add(time.Nanosecond)
		var f tokenFollower
		f.startPassword(fallback, legacy, cfg)
		f.markAuthRefused(a)
		if got := f.get(a, clock); got != a {
			t.Fatalf("follower after failed binding write = %q, want kept legacy A", got)
		}
		if srv.callCount() != 2 {
			t.Fatalf("sign-in calls = %d, want 2", srv.callCount())
		}
		if disk, err := readStoredPasswordToken(); err != nil || disk != a {
			t.Fatalf("saved token after failed binding write = %q, %v; want A", disk, err)
		}
		if fi, err := os.Stat(passwordSessionAccountPath()); err != nil || !fi.IsDir() {
			t.Fatalf("binding path after failed write = %v, %v; want the injected directory", fi, err)
		}
		if err := os.Remove(passwordSessionAccountPath()); err != nil {
			t.Fatal(err)
		}
		if got := f.get(a, clock.Add(5*time.Minute)); got != b {
			t.Fatalf("follower retry = %q, want configured B", got)
		}
		if srv.callCount() != 3 {
			t.Fatalf("sign-in calls after retry = %d, want 3", srv.callCount())
		}
		tok, bound, err := readStoredPasswordSession()
		if err != nil || tok != b || bound != passwordCredentialBinding(userAuth, password) {
			t.Fatalf("stored session after retry = %q/%q, %v; want B with its binding", tok, bound, err)
		}
	})
}
