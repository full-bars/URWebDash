package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// syntheticSessionTokenID builds a JWT-shaped session token with a stable
// network id when one is given. The dashboard only reads claims; signature
// bytes are never verified client side.
func syntheticSessionTokenID(networkID, networkName, userID string, exp time.Time) string {
	claims := map[string]any{
		"network_name": networkName,
		"user_id":      userID,
		"exp":          exp.Unix(),
	}
	if networkID != "" {
		claims["network_id"] = networkID
	}
	payload, _ := json.Marshal(claims)
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	return header + "." + base64.RawURLEncoding.EncodeToString(payload) + ".synthetic-signature"
}

// A network rename keeps the same user and network ids, so it is the same
// account. Legacy tokens that only carry a name still match by name, and a
// legacy token with only a network id must not match one with only a name.
func TestSameAccountAcrossNetworkRename(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	exp := now.Add(24 * time.Hour)
	before := syntheticSessionTokenID("network-1", "before", "user-1", exp)
	after := syntheticSessionTokenID("network-1", "after", "user-1", exp)
	for _, c := range []struct {
		name string
		a, b string
		want bool
	}{
		{"same ids after rename", before, after, true},
		{"same legacy name", syntheticSessionToken("legacy", "user-1", exp), syntheticSessionToken("legacy", "user-1", exp), true},
		{"legacy rename unknown", syntheticSessionToken("before", "user-1", exp), syntheticSessionToken("after", "user-1", exp), false},
		{"different network ids same name", before, syntheticSessionTokenID("network-2", "before", "user-1", exp), false},
		{"different users same ids", before, syntheticSessionTokenID("network-1", "before", "user-2", exp), false},
		{"id only versus name only", syntheticSessionTokenID("network-1", "", "user-1", exp), syntheticSessionToken("network-1", "user-1", exp), false},
		{"names only without id match", syntheticSessionTokenID("", "same", "user-1", exp), syntheticSessionTokenID("", "same", "user-1", exp), true},
		{"no network field", syntheticSessionTokenID("", "", "user-1", exp), syntheticSessionTokenID("", "", "user-1", exp), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := sameAccount(c.a, c.b); got != c.want {
				t.Fatalf("sameAccount = %v, want %v", got, c.want)
			}
		})
	}
}

// Both followers accept a replacement token minted after a network rename.
func TestFollowersAcceptNetworkRename(t *testing.T) {
	const userAuth = "synthetic-user@example.invalid"
	const password = "synthetic-password-value"
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	t.Run("jwt follower", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "jwt")
		t.Setenv("JWT_PATH", path)
		start := time.Now()
		old := syntheticSessionTokenID("network-1", "before", "user-1", now.Add(30*24*time.Hour))
		renewed := syntheticSessionTokenID("network-1", "after", "user-1", now.Add(30*24*time.Hour))
		var f tokenFollower
		f.start(old)
		if err := os.WriteFile(path, []byte(renewed), 0600); err != nil {
			t.Fatal(err)
		}
		if got := f.get(old, start.Add(time.Minute)); got != renewed {
			t.Fatalf("jwt follower after rename = %q, want renewed token %q", got, renewed)
		}
	})

	t.Run("password follower", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		passwordSecretEnv(t, e, userAuth, password)
		cfg, _, err := passwordSecretConfigFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		old := syntheticSessionTokenID("network-1", "before", "user-1", now.Add(30*24*time.Hour))
		renewed := syntheticSessionTokenID("network-1", "after", "user-1", now.Add(30*24*time.Hour))
		binding := passwordCredentialBinding(userAuth, password)
		if err := writeStoredPasswordSession(old, binding); err != nil {
			t.Fatal(err)
		}
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			writeSignInJSON(w, renewed)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		var f tokenFollower
		f.startPassword(old, cfg)
		f.markAuthRefused(old)
		if got := f.get(old, now); got != renewed {
			t.Fatalf("password follower after rename = %q, want renewed token %q", got, renewed)
		}
		if srv.callCount() != 1 {
			t.Fatalf("sign-in calls = %d, want 1", srv.callCount())
		}
		if tok, bound, err := readStoredPasswordSession(); err != nil || tok != renewed || bound != binding {
			t.Fatalf("stored session after rename = %q/%q, %v", tok, bound, err)
		}
	})

	t.Run("restart accepts renamed token for an expired legacy session", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		userAuthFile, passwordFile := passwordSecretEnv(t, e, userAuth, password)
		old := syntheticSessionToken("before", "user-1", now.Add(-time.Hour))
		renewed := syntheticSessionToken("after", "user-1", now.Add(30*24*time.Hour))
		binding := passwordCredentialBinding(userAuth, password)
		if err := writeStoredPasswordSession(old, binding); err != nil {
			t.Fatal(err)
		}
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			writeSignInJSON(w, renewed)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		got, err := passwordCredential(passwordSecretConfig{userAuthFile, passwordFile}, now)
		if err != nil || got != renewed {
			t.Fatalf("passwordCredential after rename = %q, %v; want %q", got, err, renewed)
		}
		if srv.callCount() != 1 {
			t.Fatalf("sign-in calls = %d, want 1", srv.callCount())
		}
		if tok, _, err := readStoredPasswordSession(); err != nil || tok != renewed {
			t.Fatalf("stored session after rename = %q, %v", tok, err)
		}
	})
}

// A session saved by an earlier password build has no account digest. It is
// kept apart: sign-in tries to confirm and replace it, a failed confirmation
// keeps the file intact, and a successful one writes the binding sidecar.
func TestUnboundLegacySessionKeptUntilReplacement(t *testing.T) {
	const userAuth = "synthetic-user@example.invalid"
	const password = "synthetic-password-value"
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	old := syntheticSessionToken("synthetic-net", "user-1", now.Add(24*time.Hour))
	binding := passwordCredentialBinding(userAuth, password)

	t.Run("session limit keeps the legacy token and retries later", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		u, p := passwordSecretEnv(t, e, userAuth, password)
		if err := os.MkdirAll(e.stateDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(passwordTokenPath(), []byte(old), 0600); err != nil {
			t.Fatal(err)
		}
		fresh := syntheticSessionTokenID("network-1", "synthetic-net", "user-1", now.Add(30*24*time.Hour))
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			if n == 1 {
				w.WriteHeader(http.StatusConflict)
				return
			}
			writeSignInJSON(w, fresh)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		cfg := passwordSecretConfig{u, p}
		var got string
		var err error
		out := captureStdout(t, func() {
			got, err = passwordCredential(cfg, now)
		})
		if err != nil || got != old {
			t.Fatalf("passwordCredential at session limit = %q, %v; want the kept legacy token", got, err)
		}
		if !strings.Contains(out, "unverified session saved by an earlier version") {
			t.Fatalf("fallback was silent: %q", out)
		}
		if b, statErr := os.ReadFile(passwordTokenPath()); statErr != nil || string(b) != old {
			t.Fatalf("legacy token after failed confirmation = %q, %v", b, statErr)
		}
		if _, statErr := os.Stat(passwordSessionAccountPath()); !os.IsNotExist(statErr) {
			t.Fatalf("unconfirmed token got a binding sidecar: %v", statErr)
		}
		if srv.callCount() != 1 {
			t.Fatalf("sign-in calls = %d, want 1", srv.callCount())
		}

		later := now.Add(2 * time.Hour)
		passwordNow = func() time.Time { return later }
		got, err = passwordCredential(cfg, later)
		if err != nil || got != fresh {
			t.Fatalf("passwordCredential after confirmation = %q, %v; want %q", got, err, fresh)
		}
		if srv.callCount() != 2 {
			t.Fatalf("sign-in calls after retry = %d, want 2", srv.callCount())
		}
		if tok, bound, readErr := readStoredPasswordSession(); readErr != nil || tok != fresh || bound != binding {
			t.Fatalf("saved session after migration = %q/%q, %v", tok, bound, readErr)
		}
	})

	t.Run("timeout keeps the legacy token", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		u, p := passwordSecretEnv(t, e, userAuth, password)
		if err := os.MkdirAll(e.stateDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(passwordTokenPath(), []byte(old), 0600); err != nil {
			t.Fatal(err)
		}
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			http.Error(w, "down", http.StatusInternalServerError)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		got, err := passwordCredential(passwordSecretConfig{u, p}, now)
		if err != nil || got != old {
			t.Fatalf("passwordCredential on timeout = %q, %v; want the kept legacy token", got, err)
		}
		if b, statErr := os.ReadFile(passwordTokenPath()); statErr != nil || string(b) != old {
			t.Fatalf("legacy token after timeout = %q, %v", b, statErr)
		}
		if srv.callCount() != 1 {
			t.Fatalf("sign-in calls = %d, want 1", srv.callCount())
		}
	})

	t.Run("rejected credentials never fall back to the legacy token", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		u, p := passwordSecretEnv(t, e, userAuth, password)
		if err := os.MkdirAll(e.stateDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(passwordTokenPath(), []byte(old), 0600); err != nil {
			t.Fatal(err)
		}
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"error":{"message":"Invalid user or password."}}`))
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		got, err := passwordCredential(passwordSecretConfig{u, p}, now)
		if err == nil || got != "" || !strings.Contains(err.Error(), "invalid user or password") {
			t.Fatalf("passwordCredential with rejected credentials = %q, %v", got, err)
		}
		if b, statErr := os.ReadFile(passwordTokenPath()); statErr != nil || string(b) != old {
			t.Fatalf("legacy token after rejected confirmation = %q, %v", b, statErr)
		}
	})

	t.Run("a fresh unbound token is confirmed by sign-in first", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		u, p := passwordSecretEnv(t, e, userAuth, password)
		if err := os.MkdirAll(e.stateDir, 0700); err != nil {
			t.Fatal(err)
		}
		freshLegacy := syntheticSessionToken("synthetic-net", "user-0", now.Add(30*24*time.Hour))
		if err := os.WriteFile(passwordTokenPath(), []byte(freshLegacy), 0600); err != nil {
			t.Fatal(err)
		}
		fresh := syntheticSessionTokenID("network-1", "synthetic-net", "user-0", now.Add(30*24*time.Hour))
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			writeSignInJSON(w, fresh)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		got, err := passwordCredential(passwordSecretConfig{u, p}, now)
		if err != nil || got != fresh {
			t.Fatalf("passwordCredential = %q, %v; want confirmed token %q", got, err, fresh)
		}
		if srv.callCount() != 1 {
			t.Fatalf("sign-in calls = %d, want 1", srv.callCount())
		}
		if tok, bound, readErr := readStoredPasswordSession(); readErr != nil || tok != fresh || bound != binding {
			t.Fatalf("saved session after confirmation = %q/%q, %v", tok, bound, readErr)
		}
	})
}
