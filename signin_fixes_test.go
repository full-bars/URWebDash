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
		if err := os.WriteFile(passwordFile, []byte("\t"), 0600); err != nil {
			t.Fatal(err)
		}
	})
}
