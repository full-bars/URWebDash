package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// syntheticSessionToken builds a JWT-shaped session token with the claims the
// dashboard reads (network_name, user_id, exp). No real signature is needed by
// the dashboard's client code.
func syntheticSessionToken(networkName, userID string, exp time.Time) string {
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	payload := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(
		`{"network_name":%q,"user_id":%q,"exp":%d}`, networkName, userID, exp.Unix())))
	return header + "." + payload + ".synthetic-signature"
}

type signInTestServer struct {
	srv *httptest.Server

	mu       sync.Mutex
	calls    int
	userAuth string
	password string
	method   string
	path     string
	rawQuery string
	respond  func(w http.ResponseWriter, n int)
}

func newSignInTestServer(t *testing.T, respond func(w http.ResponseWriter, n int)) *signInTestServer {
	t.Helper()
	s := &signInTestServer{respond: respond}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var in struct {
			UserAuth string `json:"user_auth"`
			Password string `json:"password"`
		}
		_ = json.Unmarshal(body, &in)
		s.mu.Lock()
		s.calls++
		n := s.calls
		s.userAuth, s.password = in.UserAuth, in.Password
		s.method, s.path, s.rawQuery = r.Method, r.URL.Path, r.URL.RawQuery
		respond := s.respond
		s.mu.Unlock()
		if respond == nil {
			http.Error(w, "no handler", http.StatusInternalServerError)
			return
		}
		respond(w, n)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *signInTestServer) callCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func (s *signInTestServer) lastInput() (userAuth, password string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.userAuth, s.password
}

func writeSignInJSON(w http.ResponseWriter, token string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"network": map[string]any{"by_jwt": token},
	})
}

// passwordSecretEnv writes the user auth and password files and points the
// two path variables at them.
func passwordSecretEnv(t *testing.T, e secretTestEnv, userAuth, password string) (userAuthFile, passwordFile string) {
	t.Helper()
	userAuthFile = e.writeSecret(t, "urnet_user", userAuth+"\n")
	passwordFile = e.writeSecret(t, "urnet_password", password+"\n")
	t.Setenv(userAuthFileEnv, userAuthFile)
	t.Setenv(passwordFileEnv, passwordFile)
	return
}

// TestReadJWTPasswordSignIn covers the startup path: only the returned token
// is stored, in the dashboard's own directory with mode 0600, and a saved
// token that is not near expiry is reused without a sign-in.
func TestReadJWTPasswordSignIn(t *testing.T) {
	const userAuth = "synthetic-user@example.invalid"
	const password = "synthetic-password-value"
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	token := syntheticSessionToken("synthetic-net", "user-1", now.Add(30*24*time.Hour))

	t.Run("signs in and stores only the token", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		userAuthFile, passwordFile := passwordSecretEnv(t, e, userAuth, password)
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			if n == 1 {
				writeSignInJSON(w, token)
				return
			}
			http.Error(w, "unexpected second sign-in", http.StatusInternalServerError)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }

		got, err := readJWT()
		if err != nil || got != token {
			t.Fatalf("readJWT = %q, %v; want the signed-in token", got, err)
		}
		if srv.method != http.MethodPost || srv.path != "/auth/login-with-password" || srv.rawQuery != "" {
			t.Fatalf("sign-in request = %s %s?%s, want POST /auth/login-with-password with no query", srv.method, srv.path, srv.rawQuery)
		}
		if ua, pw := srv.lastInput(); ua != userAuth || pw != password {
			t.Fatalf("sign-in body did not carry the secret file values (user=%q)", ua)
		}
		/* only the token is stored, owner-only, in the dashboard's own dir */
		tokPath := passwordTokenPath()
		if tokPath != filepath.Join(e.stateDir, "password_session_token") {
			t.Fatalf("token path = %q, want under the dashboard state dir", tokPath)
		}
		b, err := os.ReadFile(tokPath)
		if err != nil || string(b) != token {
			t.Fatalf("stored token file = %q, %v", b, err)
		}
		if fi, err := os.Stat(tokPath); err != nil || fi.Mode().Perm() != 0600 {
			t.Fatalf("stored token mode = %v, %v; want 0600", fi.Mode().Perm(), err)
		}
		entries, _ := os.ReadDir(e.stateDir)
		for _, ent := range entries {
			b, _ := os.ReadFile(filepath.Join(e.stateDir, ent.Name()))
			for _, secret := range []string{password, userAuth} {
				if strings.Contains(string(b), secret) {
					t.Fatalf("%s stores %q", ent.Name(), secret)
				}
			}
		}
		if _, err := os.Stat(e.keyFile); !os.IsNotExist(err) {
			t.Fatalf("password sign-in wrote the API key file %s: %v", e.keyFile, err)
		}
		if _, err := os.Stat(e.jwtFile); !os.IsNotExist(err) {
			t.Fatalf("password sign-in wrote the provider JWT file %s: %v", e.jwtFile, err)
		}
		/* the password and user auth never reach the process environment */
		for _, kv := range os.Environ() {
			if strings.Contains(kv, password) || strings.Contains(kv, userAuth) {
				t.Fatalf("environment holds a secret value: %q", kv)
			}
		}
		/* a child process inherits no password or user auth */
		out, err := exec.Command("sh", "-c", "env").CombinedOutput()
		if err != nil {
			t.Fatalf("env child: %v", err)
		}
		if strings.Contains(string(out), password) || strings.Contains(string(out), userAuth) {
			t.Fatalf("child environment holds a secret value")
		}
		_ = userAuthFile
		_ = passwordFile
	})

	t.Run("reuses a saved token that is not near expiry", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		passwordSecretEnv(t, e, userAuth, password)
		if err := os.MkdirAll(e.stateDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := writeStoredPasswordSession(token, passwordCredentialBinding(userAuth, password)); err != nil {
			t.Fatal(err)
		}
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			http.Error(w, "no sign-in wanted", http.StatusInternalServerError)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }

		got, err := readJWT()
		if err != nil || got != token {
			t.Fatalf("readJWT = %q, %v; want the saved token", got, err)
		}
		if srv.callCount() != 0 {
			t.Fatalf("sign-in called %d times with a fresh saved token, want 0", srv.callCount())
		}
		if !liveToken.password {
			t.Fatal("password credential did not start the password token follower")
		}
	})

	t.Run("signs in again when the saved token is near expiry", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		passwordSecretEnv(t, e, userAuth, password)
		if err := os.MkdirAll(e.stateDir, 0700); err != nil {
			t.Fatal(err)
		}
		old := syntheticSessionToken("synthetic-net", "user-1", now.Add(6*24*time.Hour))
		if err := writeStoredPasswordSession(old, passwordCredentialBinding(userAuth, password)); err != nil {
			t.Fatal(err)
		}
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			writeSignInJSON(w, token)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }

		got, err := readJWT()
		if err != nil || got != token {
			t.Fatalf("readJWT = %q, %v; want a fresh token", got, err)
		}
		if srv.callCount() != 1 {
			t.Fatalf("sign-in calls = %d, want 1", srv.callCount())
		}
		if b, _ := os.ReadFile(passwordTokenPath()); string(b) != token {
			t.Fatalf("stored token was not replaced: %q", b)
		}
	})

	t.Run("token without exp is not refreshed proactively", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		passwordSecretEnv(t, e, userAuth, password)
		if err := os.MkdirAll(e.stateDir, 0700); err != nil {
			t.Fatal(err)
		}
		header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
		payload := base64.RawURLEncoding.EncodeToString([]byte(`{"network_name":"synthetic-net"}`))
		noExp := header + "." + payload + ".s"
		if err := writeStoredPasswordSession(noExp, passwordCredentialBinding(userAuth, password)); err != nil {
			t.Fatal(err)
		}
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			http.Error(w, "no sign-in wanted", http.StatusInternalServerError)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		got, err := readJWT()
		if err != nil || got != noExp {
			t.Fatalf("readJWT = %q, %v; want the saved token", got, err)
		}
		if srv.callCount() != 0 {
			t.Fatalf("sign-in calls = %d, want 0", srv.callCount())
		}
	})
}
