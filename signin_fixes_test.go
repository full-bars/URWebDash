package main

import (
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// Password secret files keep spaces and tabs; only one final line ending is
// removed, because the server hashes the exact bytes supplied.
func TestPasswordWhitespacePreserved(t *testing.T) {
	const userAuth = "synthetic-user@example.invalid"
	now := time.Now()
	token := syntheticSessionToken("synthetic-net", "user-1", now.Add(30*24*time.Hour))

	for _, c := range []struct {
		name    string
		content string
		want    string
	}{
		{"spaces both ends", "  synthetic  \n", "  synthetic  "},
		{"tabs both ends", "\tsynthetic\t\n", "\tsynthetic\t"},
		{"crlf final newline", " synthetic \r\n", " synthetic "},
		{"no final newline", " synthetic ", " synthetic "},
		{"internal newline kept", "a\nb\n", "a\nb"},
	} {
		t.Run(c.name, func(t *testing.T) {
			resetCredentialGlobals(t)
			e := newSecretTestEnv(t)
			userAuthFile := e.writeSecret(t, "urnet_user", userAuth+"\n")
			passwordFile := e.writeSecret(t, "urnet_password", c.content)
			t.Setenv(userAuthFileEnv, userAuthFile)
			t.Setenv(passwordFileEnv, passwordFile)
			cfg, _, err := passwordSecretConfigFromEnv()
			if err != nil {
				t.Fatal(err)
			}
			srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
				writeSignInJSON(w, token)
			})
			coordBaseURL = srv.srv.URL
			passwordNow = func() time.Time { return now }

			got, err := passwordCredential(cfg, now)
			if err != nil || got != token {
				t.Fatalf("passwordCredential = %q, %v", got, err)
			}
			if ua, pw := srv.lastInput(); ua != userAuth || pw != c.want {
				t.Fatalf("sign-in body = user %q password %q, want user %q password %q", ua, pw, userAuth, c.want)
			}
			if srv.callCount() != 1 {
				t.Fatalf("sign-in calls = %d, want 1", srv.callCount())
			}
			if got, err := passwordCredential(cfg, now); err != nil || got != token {
				t.Fatalf("second passwordCredential = %q, %v", got, err)
			}
			if srv.callCount() != 1 {
				t.Fatalf("saved session token was not reused: calls = %d", srv.callCount())
			}
		})
	}

	t.Run("newline only is empty", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		userAuthFile := e.writeSecret(t, "urnet_user", userAuth+"\n")
		passwordFile := e.writeSecret(t, "urnet_password", "\n")
		t.Setenv(userAuthFileEnv, userAuthFile)
		t.Setenv(passwordFileEnv, passwordFile)
		cfg, _, _ := passwordSecretConfigFromEnv()
		_, err := passwordCredential(cfg, now)
		if err == nil || !strings.Contains(err.Error(), passwordFileEnv) || !strings.Contains(err.Error(), "empty") {
			t.Fatalf("error = %v, want empty password file error", err)
		}
		if err := os.WriteFile(passwordFile, []byte("	"), 0600); err != nil {
			t.Fatal(err)
		}
	})
}

// A saved password session belongs to the configured account: changing the
// user or password file invalidates it, and a failed refresh never falls back
// to a token from the previous account.
func TestPasswordSessionBoundToAccount(t *testing.T) {
	const userA = "synthetic-a@example.invalid"
	const userB = "synthetic-b@example.invalid"
	const password = "synthetic-password-value"
	now := time.Now()

	t.Run("changed user auth signs in again", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		u, p := passwordSecretEnv(t, e, userA, password)
		tokenA := syntheticSessionToken("synthetic-net", "user-a", now.Add(30*24*time.Hour))
		tokenB := syntheticSessionToken("synthetic-net", "user-b", now.Add(30*24*time.Hour))
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			if n == 1 {
				writeSignInJSON(w, tokenA)
				return
			}
			writeSignInJSON(w, tokenB)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		cfg := passwordSecretConfig{u, p}
		if got, err := passwordCredential(cfg, now); err != nil || got != tokenA {
			t.Fatalf("first passwordCredential = %q, %v; want token A", got, err)
		}
		if err := os.WriteFile(u, []byte(userB+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := passwordCredential(cfg, now)
		if err != nil || got != tokenB {
			t.Fatalf("after account switch = %q, %v; want token B from a second sign-in", got, err)
		}
		if srv.callCount() != 2 {
			t.Fatalf("sign-in calls = %d, want 2", srv.callCount())
		}
		if ua, _ := srv.lastInput(); ua != userB {
			t.Fatalf("second sign-in user = %q, want %q", ua, userB)
		}
	})

	t.Run("changed password signs in again", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		u, p := passwordSecretEnv(t, e, userA, password)
		tokenA := syntheticSessionToken("synthetic-net", "user-a", now.Add(30*24*time.Hour))
		tokenB := syntheticSessionToken("synthetic-net", "user-a", now.Add(29*24*time.Hour))
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			if n == 1 {
				writeSignInJSON(w, tokenA)
				return
			}
			writeSignInJSON(w, tokenB)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		cfg := passwordSecretConfig{u, p}
		if _, err := passwordCredential(cfg, now); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("  "+password+"  \n"), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := passwordCredential(cfg, now)
		if err != nil || got != tokenB {
			t.Fatalf("after password change = %q, %v; want token B", got, err)
		}
		if srv.callCount() != 2 {
			t.Fatalf("sign-in calls = %d, want 2", srv.callCount())
		}
	})

	t.Run("failed refresh never falls back across accounts", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		u, p := passwordSecretEnv(t, e, userA, password)
		tokenA := syntheticSessionToken("synthetic-net", "user-a", now.Add(30*24*time.Hour))
		fail := false
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			if fail {
				http.Error(w, "down", http.StatusInternalServerError)
				return
			}
			writeSignInJSON(w, tokenA)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		cfg := passwordSecretConfig{u, p}
		if got, err := passwordCredential(cfg, now); err != nil || got != tokenA {
			t.Fatalf("first passwordCredential = %q, %v", got, err)
		}
		if err := os.WriteFile(u, []byte(userB+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		fail = true
		got, err := passwordCredential(cfg, now)
		if err == nil || got != "" {
			t.Fatalf("after switch with failed refresh = %q, %v; want error and no token A", got, err)
		}
		if srv.callCount() != 2 {
			t.Fatalf("sign-in calls = %d, want 2", srv.callCount())
		}
		if _, statErr := os.Stat(passwordTokenPath()); !os.IsNotExist(statErr) {
			t.Fatalf("old account token file still exists after switch: %v", statErr)
		}
	})

	t.Run("missing binding invalidates a legacy token", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		u, p := passwordSecretEnv(t, e, userA, password)
		tokenA := syntheticSessionToken("synthetic-net", "user-a", now.Add(30*24*time.Hour))
		if err := os.MkdirAll(e.stateDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(passwordTokenPath(), []byte(tokenA), 0600); err != nil {
			t.Fatal(err)
		}
		tokenB := syntheticSessionToken("synthetic-net", "user-a", now.Add(29*24*time.Hour))
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			writeSignInJSON(w, tokenB)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		cfg := passwordSecretConfig{u, p}
		got, err := passwordCredential(cfg, now)
		if err != nil || got != tokenB {
			t.Fatalf("legacy unbound token = %q, %v; want a fresh sign-in", got, err)
		}
		if srv.callCount() != 1 {
			t.Fatalf("sign-in calls = %d, want 1", srv.callCount())
		}
	})

	t.Run("followed refresh never replaces with another account", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		passwordSecretEnv(t, e, userA, password)
		cfg, _, err := passwordSecretConfigFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		old := syntheticSessionToken("synthetic-net", "user-a", now.Add(6*24*time.Hour))
		other := syntheticSessionToken("other-net", "user-b", now.Add(30*24*time.Hour))
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			writeSignInJSON(w, other)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		var f tokenFollower
		f.startPassword(old, cfg)
		if got := f.get(old, now); got != old {
			t.Fatalf("follower replaced the session with %q, want the original account's token", got)
		}
		if srv.callCount() != 1 {
			t.Fatalf("sign-in calls = %d, want 1", srv.callCount())
		}
		if _, statErr := os.Stat(passwordTokenPath()); !os.IsNotExist(statErr) {
			t.Fatalf("another account's token was saved: %v", statErr)
		}
	})
}
