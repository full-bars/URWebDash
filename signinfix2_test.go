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
		f.startPassword(old, false, cfg)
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
		got, _, err := passwordCredential(passwordSecretConfig{userAuthFile, passwordFile}, now)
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
			got, _, err = passwordCredential(cfg, now)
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
		got, _, err = passwordCredential(cfg, later)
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
		got, _, err := passwordCredential(passwordSecretConfig{u, p}, now)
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
		got, _, err := passwordCredential(passwordSecretConfig{u, p}, now)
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
		got, _, err := passwordCredential(passwordSecretConfig{u, p}, now)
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

func clearInstalledServiceEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"URNETWORK_API_KEY", apiKeyFileEnv, userAuthFileEnv, passwordFileEnv, "API_KEY_PATH", "URWEBDASH_HOME"} {
		t.Setenv(name, "")
	}
}

// The reinstall credential check follows the runtime selection: an explicit
// API_KEY_PATH is the only saved key path tried, a malformed selected key
// stops before the JWT, and a missing selected key falls through to the JWT.
func TestInstalledCredentialFollowsRuntimeSelection(t *testing.T) {
	key := testAPIKey('R')
	jwt := "h.eyJ1c2VyX2lkIjoidSJ9.synthetic"
	stateKey := func(home string) string {
		dir := filepath.Join(home, ".urwebdash")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "api_key")
		if err := os.WriteFile(path, []byte(key+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	writeJWT := func(home, content string) {
		dir := filepath.Join(home, ".urnetwork")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "jwt"), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("explicit missing key path ignores the default key and uses JWT", func(t *testing.T) {
		resetCredentialGlobals(t)
		clearInstalledServiceEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("JWT_PATH", "")
		stateKey(home)
		missing := filepath.Join(home, "missing")
		t.Setenv("API_KEY_PATH", missing)
		if installedCredentialWith(home, nil) {
			t.Fatal("installedCredential counted the shadowed default key")
		}
		if got, err := readJWT(); err == nil {
			t.Fatalf("readJWT = %q, want an error with the selected path missing and no JWT", got)
		}
		writeJWT(home, jwt)
		cachedJWT = ""
		if !installedCredentialWith(home, nil) {
			t.Fatal("installedCredential missed the usable JWT")
		}
		if got, err := readJWT(); err != nil || got != jwt {
			t.Fatalf("readJWT = %q, %v; want the JWT", got, err)
		}
	})

	t.Run("malformed selected key stops before the JWT", func(t *testing.T) {
		resetCredentialGlobals(t)
		clearInstalledServiceEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("JWT_PATH", "")
		writeJWT(home, jwt)
		malformed := filepath.Join(home, "bad_key")
		if err := os.WriteFile(malformed, []byte("urn_short\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("API_KEY_PATH", malformed)
		if installedCredentialWith(home, nil) {
			t.Fatal("installedCredential counted a malformed selected key")
		}
		if got, err := readJWT(); err == nil {
			t.Fatalf("readJWT = %q, want a malformed-key error before the JWT", got)
		}
	})

	t.Run("selected key path and URWEBDASH_HOME default", func(t *testing.T) {
		resetCredentialGlobals(t)
		clearInstalledServiceEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("JWT_PATH", "")
		custom := filepath.Join(home, "chosen_key")
		if err := os.WriteFile(custom, []byte(key), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("API_KEY_PATH", custom)
		if !installedCredentialWith(home, nil) {
			t.Fatal("installedCredential missed a valid selected key path")
		}
		if got, err := readJWT(); err != nil || got != key {
			t.Fatalf("readJWT = %q, %v; want the selected key", got, err)
		}
		/* without API_KEY_PATH, URWEBDASH_HOME/api_key is the saved key */
		resetCredentialGlobals(t)
		clearInstalledServiceEnv(t)
		state := filepath.Join(home, "state")
		if err := os.MkdirAll(state, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(state, "api_key"), []byte(key), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("URWEBDASH_HOME", state)
		if !installedCredentialWith(home, nil) {
			t.Fatal("installedCredential missed URWEBDASH_HOME/api_key")
		}
		if got, err := readJWT(); err != nil || got != key {
			t.Fatalf("readJWT under URWEBDASH_HOME = %q, %v; want the key", got, err)
		}
	})
}

// An explicit credential source in the environment switches away from the
// source preserved in old units, and the rendered units select the same
// credential at runtime.
func TestServiceEnvSourceSwitchMatchesRuntime(t *testing.T) {
	const userAuth = "synthetic-user@example.invalid"
	const password = "synthetic-password-value"
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	key := testAPIKey('W')
	applyUnitEnv := func(t *testing.T, body string) {
		t.Helper()
		clearInstalledServiceEnv(t)
		for name, value := range parseServiceEnv(body) {
			t.Setenv(name, value)
		}
	}

	t.Run("password pair replaces preserved key file", func(t *testing.T) {
		resetCredentialGlobals(t)
		clearInstalledServiceEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("JWT_PATH", "")
		oldKeyFile := filepath.Join(home, "old_key")
		if err := os.WriteFile(oldKeyFile, []byte(key+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		u, p := passwordSecretEnv(t, newSecretTestEnv(t), userAuth, password)
		preserved := map[string]string{apiKeyFileEnv: oldKeyFile}
		lines, err := serviceEnvLines(preserved)
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(lines, "")
		if strings.Contains(joined, apiKeyFileEnv) {
			t.Fatalf("units kept the old key file source: %q", joined)
		}
		if !strings.Contains(joined, "Environment="+userAuthFileEnv+"="+u+"\n") ||
			!strings.Contains(joined, "Environment="+passwordFileEnv+"="+p+"\n") {
			t.Fatalf("units missing the password source: %q", joined)
		}
		if err := checkInstalledCredentialConfigWith(preserved); err != nil {
			t.Fatalf("source switch rejected: %v", err)
		}
		if !installedCredentialWith(home, preserved) {
			t.Fatal("installedCredential did not see the new password source")
		}
		units := serviceUnits("op", "/opt/urw/urwebdash", lines...)
		applyUnitEnv(t, units["urwebdash-run.service"])
		token := syntheticSessionToken("synthetic-net", "user-1", now.Add(30*24*time.Hour))
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			writeSignInJSON(w, token)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		got, err := readJWT()
		if err != nil || got != token {
			t.Fatalf("runtime readJWT = %q, %v; want the password session", got, err)
		}
		if srv.callCount() != 1 {
			t.Fatalf("runtime sign-in calls = %d, want 1", srv.callCount())
		}
	})

	t.Run("key file replaces preserved password pair", func(t *testing.T) {
		resetCredentialGlobals(t)
		clearInstalledServiceEnv(t)
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("JWT_PATH", "")
		e := newSecretTestEnv(t)
		u, p := passwordSecretEnv(t, e, userAuth, password)
		clearInstalledServiceEnv(t)
		t.Setenv("HOME", home)
		t.Setenv("JWT_PATH", "")
		newKeyFile := filepath.Join(home, "new_key")
		if err := os.WriteFile(newKeyFile, []byte(key+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(apiKeyFileEnv, newKeyFile)
		preserved := map[string]string{userAuthFileEnv: u, passwordFileEnv: p}
		lines, err := serviceEnvLines(preserved)
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(lines, "")
		if strings.Contains(joined, userAuthFileEnv) || strings.Contains(joined, passwordFileEnv) {
			t.Fatalf("units kept the old password source: %q", joined)
		}
		if err := checkInstalledCredentialConfigWith(preserved); err != nil {
			t.Fatalf("source switch rejected: %v", err)
		}
		if !installedCredentialWith(home, preserved) {
			t.Fatal("installedCredential did not see the new key file")
		}
		units := serviceUnits("op", "/opt/urw/urwebdash", lines...)
		applyUnitEnv(t, units["urwebdash-run.service"])
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			http.Error(w, "no sign-in wanted", http.StatusInternalServerError)
		})
		coordBaseURL = srv.srv.URL
		got, err := readJWT()
		if err != nil || got != key {
			t.Fatalf("runtime readJWT = %q, %v; want the key file", got, err)
		}
		if srv.callCount() != 0 {
			t.Fatalf("runtime signed in %d times despite the key file", srv.callCount())
		}
	})
}

// Removing password_signin.json after fixing a rejected or verification-blocked
// account must let a running process try again once the wait has ended; before
// the wait ends the in-memory guard still blocks.
func TestVerificationRecoveryHonorsStateReset(t *testing.T) {
	const userAuth = "synthetic-user@example.invalid"
	const password = "synthetic-password-value"
	base := time.Now()
	resetCredentialGlobals(t)
	e := newSecretTestEnv(t)
	u, p := passwordSecretEnv(t, e, userAuth, password)
	tok := syntheticSessionToken("net", "u", base.Add(24*time.Hour))
	srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
		if n == 1 {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"verification_required":{"user_auth":"synthetic"}}`))
			return
		}
		writeSignInJSON(w, tok)
	})
	coordBaseURL = srv.srv.URL
	passwordNow = func() time.Time { return base }
	cfg := passwordSecretConfig{u, p}
	if _, err := passwordRefreshTokenFor(tok, cfg, base, time.Time{}); err == nil {
		t.Fatal("expected a verification-required error")
	}
	if err := os.Remove(passwordBackoffPath()); err != nil {
		t.Fatal(err)
	}
	/* removing the state before the wait ends does not bypass the guard */
	if _, err := passwordRefreshTokenFor(tok, cfg, base.Add(30*time.Second), time.Time{}); err != nil {
		t.Fatalf("early retry error = %v, want wait", err)
	}
	if srv.callCount() != 1 {
		t.Fatalf("calls inside the wait after removal = %d, want 1", srv.callCount())
	}
	got, err := passwordRefreshTokenFor(tok, cfg, base.Add(time.Hour), time.Time{})
	if err != nil || got != tok {
		t.Fatalf("after removing the state and waiting = %q, %v; want the new session", got, err)
	}
	if srv.callCount() != 2 {
		t.Fatalf("sign-in calls after the reset = %d, want 2", srv.callCount())
	}
}
