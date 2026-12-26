package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func storedBackoff(t *testing.T) passwordSignInBackoff {
	t.Helper()
	return readPasswordSignInBackoff()
}

// newSecretTestEnv clears inherited password-file settings along with the key
// file settings, so a developer environment cannot change a test's outcome.
func TestNewSecretTestEnvClearsInheritedPasswordFiles(t *testing.T) {
	for name, value := range map[string]string{
		userAuthFileEnv:       "/etc/inherited-urnet-user",
		passwordFileEnv:       "/etc/inherited-urnet-password",
		legacyUserAuthFileEnv: "/etc/inherited-legacy-user",
		legacyPasswordFileEnv: "/etc/inherited-legacy-password",
	} {
		t.Setenv(name, value)
	}
	newSecretTestEnv(t)
	for _, name := range []string{userAuthFileEnv, passwordFileEnv, legacyUserAuthFileEnv, legacyPasswordFileEnv} {
		if got := os.Getenv(name); got != "" {
			t.Errorf("%s = %q after newSecretTestEnv, want empty", name, got)
		}
	}
}

// TestPasswordSecretValidation covers the both-or-neither rule and a broken
// secret file: clear error, naming the variable and path, with no fallback to
// a saved key or JWT.
func TestPasswordSecretValidation(t *testing.T) {
	const userAuth = "synthetic-user@example.invalid"
	const password = "synthetic-password-value"
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	t.Run("both or neither", func(t *testing.T) {
		for _, c := range []struct {
			name string
			user bool
			pw   bool
			api  bool
		}{
			{"user only", true, false, false},
			{"password only", false, true, false},
			{"user only with env api key", true, false, true},
			{"password only with env api key", false, true, true},
		} {
			t.Run(c.name, func(t *testing.T) {
				resetCredentialGlobals(t)
				e := newSecretTestEnv(t)
				if c.user {
					t.Setenv(userAuthFileEnv, e.writeSecret(t, "urnet_user", userAuth))
				}
				if c.pw {
					t.Setenv(passwordFileEnv, e.writeSecret(t, "urnet_password", password))
				}
				if c.api {
					t.Setenv("URNETWORK_API_KEY", testAPIKey('A'))
				}
				_, err := readJWT()
				if err == nil || !strings.Contains(err.Error(), userAuthFileEnv) || !strings.Contains(err.Error(), passwordFileEnv) {
					t.Fatalf("readJWT error = %v, want one naming both variables", err)
				}
			})
		}
	})

	t.Run("broken file errors with no fallback", func(t *testing.T) {
		for _, c := range []struct {
			name   string
			break_ string
			want   string
		}{
			{"missing user auth file", "user missing", userAuthFileEnv},
			{"missing password file", "password missing", passwordFileEnv},
			{"empty password file", "password empty", passwordFileEnv},
			{"empty user auth file", "user empty", userAuthFileEnv},
			{"directory as password file", "password dir", passwordFileEnv},
		} {
			t.Run(c.name, func(t *testing.T) {
				resetCredentialGlobals(t)
				e := newSecretTestEnv(t)
				userAuthFile, passwordFile := passwordSecretEnv(t, e, userAuth, password)
				switch c.break_ {
				case "user missing":
					userAuthFile = filepath.Join(e.secretDir, "missing_user")
					t.Setenv(userAuthFileEnv, userAuthFile)
				case "password missing":
					passwordFile = filepath.Join(e.secretDir, "missing_password")
					t.Setenv(passwordFileEnv, passwordFile)
				case "password empty":
					if err := os.WriteFile(passwordFile, []byte("\n"), 0600); err != nil {
						t.Fatal(err)
					}
				case "user empty":
					if err := os.WriteFile(userAuthFile, []byte("\n"), 0600); err != nil {
						t.Fatal(err)
					}
				case "password dir":
					passwordFile = filepath.Join(e.secretDir, "pw_dir")
					if err := os.Mkdir(passwordFile, 0700); err != nil {
						t.Fatal(err)
					}
					t.Setenv(passwordFileEnv, passwordFile)
				}
				/* a saved key and a JWT must not be used as a fallback */
				if err := os.MkdirAll(filepath.Dir(e.keyFile), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(e.keyFile, []byte(testAPIKey('S')), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Dir(e.jwtFile), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(e.jwtFile, []byte("h.e30.s"), 0600); err != nil {
					t.Fatal(err)
				}
				srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
					http.Error(w, "no sign-in wanted", http.StatusInternalServerError)
				})
				coordBaseURL = srv.srv.URL
				passwordNow = func() time.Time { return now }
				_, err := readJWT()
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("readJWT error = %v, want one naming %s", err, c.want)
				}
				if srv.callCount() != 0 {
					t.Fatalf("sign-in called %d times for a broken file", srv.callCount())
				}
				if strings.Contains(err.Error(), password) || strings.Contains(err.Error(), userAuth) {
					t.Fatalf("error echoed a secret: %v", err)
				}
			})
		}
	})

	t.Run("no plain password environment variable is read", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		if err := os.MkdirAll(filepath.Dir(e.keyFile), 0700); err != nil {
			t.Fatal(err)
		}
		savedKey := testAPIKey('S')
		if err := os.WriteFile(e.keyFile, []byte(savedKey), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("URNETWORK_PASSWORD", password)
		t.Setenv("URNETWORK_USER_AUTH", userAuth)
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			http.Error(w, "no sign-in wanted", http.StatusInternalServerError)
		})
		coordBaseURL = srv.srv.URL
		got, err := readJWT()
		if err != nil || got != savedKey {
			t.Fatalf("readJWT = %q, %v; want the saved key", got, err)
		}
		if srv.callCount() != 0 {
			t.Fatalf("plain password env triggered a sign-in: %d calls", srv.callCount())
		}
	})
}

// TestPasswordSignInErrors covers the server's answers: each becomes a fixed,
// clear error without echoing input; failures back off instead of looping; no
// token is stored on failure; another credential is never used as a fallback.
func TestPasswordSignInErrors(t *testing.T) {
	const userAuth = "synthetic-user@example.invalid"
	const password = "synthetic-password-value"
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	for _, c := range []struct {
		name       string
		status     int
		header     http.Header
		body       string
		want       string
		wantWait   time.Duration
		forbidBody string
	}{
		{
			name: "wrong password", status: 200, body: `{"error":{"message":"Invalid user or password."}}`,
			want: "invalid user or password", wantWait: time.Minute,
		},
		{
			name: "invalid user auth", status: 200, body: `{"error":{"message":"Invalid user auth."}}`,
			want: "invalid user auth", wantWait: time.Minute,
		},
		{
			name: "arbitrary server text", status: 200, body: `{"error":{"message":"synthetic internal detail"}}`,
			want: "sign-in refused by the server", wantWait: time.Minute, forbidBody: "synthetic internal detail",
		},
		{
			name: "verification required", status: 200,
			body: `{"verification_required":{"user_auth":"synthetic-user@example.invalid"},"network":{"name":"synthetic-net"}}`,
			want: "verification code", wantWait: time.Minute,
		},
		{
			name: "session limit", status: 409,
			body: `{"code":"session_limit_reached","error":"Too many active sessions. Sign out of sessions you no longer use in Account → Sessions, then try again."}`,
			want: "session limit", wantWait: time.Minute,
		},
		{
			name: "rate limited with retry after", status: 429,
			header: http.Header{"Retry-After": []string{"300"}},
			body:   `{"error":"429 Too many recent sign-in attempts for this account from your network address."}`,
			want:   "rate limited", wantWait: 300 * time.Second,
		},
		{
			name: "server error", status: 500, body: "internal",
			want: "HTTP 500", wantWait: time.Minute,
		},
		{
			name: "invalid token shape", status: 200, body: `{"network":{"by_jwt":"not-a-jwt"}}`,
			want: "invalid session token", wantWait: time.Minute,
		},
		{
			name: "missing token", status: 200, body: `{"network":{"name":"synthetic-net"}}`,
			want: "no session token", wantWait: time.Minute,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			resetCredentialGlobals(t)
			e := newSecretTestEnv(t)
			passwordSecretEnv(t, e, userAuth, password)
			/* a saved key and JWT must not be used as a fallback */
			if err := os.MkdirAll(filepath.Dir(e.keyFile), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(e.keyFile, []byte(testAPIKey('S')), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Dir(e.jwtFile), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(e.jwtFile, []byte("h.e30.s"), 0600); err != nil {
				t.Fatal(err)
			}
			srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
				for k, vs := range c.header {
					for _, v := range vs {
						w.Header().Set(k, v)
					}
				}
				w.WriteHeader(c.status)
				_, _ = w.Write([]byte(c.body))
			})
			coordBaseURL = srv.srv.URL
			passwordNow = func() time.Time { return now }

			_, err := readJWT()
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("readJWT error = %v, want it to contain %q", err, c.want)
			}
			for _, secret := range []string{password, userAuth} {
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("error echoed a secret: %v", err)
				}
			}
			if c.forbidBody != "" && strings.Contains(err.Error(), c.forbidBody) {
				t.Fatalf("error relayed server text: %v", err)
			}
			if _, statErr := os.Stat(passwordTokenPath()); !os.IsNotExist(statErr) {
				t.Fatalf("failed sign-in stored a token: %v", statErr)
			}
			st := storedBackoff(t)
			if st.Failures != 1 || st.NextAttempt != now.Add(c.wantWait).Unix() {
				t.Fatalf("backoff state = %+v, want 1 failure and next attempt %v", st, now.Add(c.wantWait))
			}
			if b, _ := os.ReadFile(e.keyFile); string(b) != testAPIKey('S') {
				t.Fatalf("saved key file changed to %q", b)
			}
			if b, _ := os.ReadFile(e.jwtFile); string(b) != "h.e30.s" {
				t.Fatalf("jwt file changed to %q", b)
			}
		})
	}

	t.Run("backoff blocks another request", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		passwordSecretEnv(t, e, userAuth, password)
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			w.Header().Set("Retry-After", "300")
			w.WriteHeader(http.StatusTooManyRequests)
		})
		coordBaseURL = srv.srv.URL
		clock := now
		passwordNow = func() time.Time { return clock }

		if _, err := readJWT(); err == nil {
			t.Fatal("rate-limited sign-in succeeded")
		}
		if srv.callCount() != 1 {
			t.Fatalf("calls = %d, want 1", srv.callCount())
		}
		/* well inside the window: no HTTP request, clear waiting error */
		cachedJWT = ""
		clock = now.Add(2 * time.Minute)
		_, err := readJWT()
		if err == nil || !strings.Contains(err.Error(), "waiting") {
			t.Fatalf("readJWT inside backoff = %v, want a waiting error", err)
		}
		if srv.callCount() != 1 {
			t.Fatalf("backoff made another request: calls = %d", srv.callCount())
		}
		/* the token lives 30 days; next attempt allowed after Retry-After */
		clock = now.Add(300 * time.Second)
		srv.mu.Lock()
		srv.respond = func(w http.ResponseWriter, n int) {
			writeSignInJSON(w, syntheticSessionToken("synthetic-net", "user-1", clock.Add(30*24*time.Hour)))
		}
		srv.mu.Unlock()
		cachedJWT = ""
		if tok, err := readJWT(); err != nil || !validSessionToken(tok) {
			t.Fatalf("readJWT after backoff = %q, %v", tok, err)
		}
		if srv.callCount() != 2 {
			t.Fatalf("calls after backoff = %d, want 2", srv.callCount())
		}
	})

	t.Run("redirect is refused, not followed", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		passwordSecretEnv(t, e, userAuth, password)
		leaked := 0
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			leaked++
			writeSignInJSON(w, syntheticSessionToken("synthetic-net", "user-1", now.Add(time.Hour)))
		}))
		defer target.Close()
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			w.Header().Set("Location", target.URL)
			w.WriteHeader(http.StatusFound)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		_, err := readJWT()
		if err == nil {
			t.Fatal("redirected sign-in succeeded")
		}
		if leaked != 0 {
			t.Fatalf("redirect target received %d requests with the password", leaked)
		}
	})
}

// A saved token that is still unexpired is used when a proactive near-expiry
// refresh fails; an expired one is not.
func TestPasswordCredentialKeepsUnexpiredTokenOnRefreshFailure(t *testing.T) {
	const userAuth = "synthetic-user@example.invalid"
	const password = "synthetic-password-value"
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	old := syntheticSessionToken("synthetic-net", "user-1", now.Add(24*time.Hour))

	for _, c := range []struct {
		name    string
		writeOK bool
		wantErr bool
	}{
		{"unexpired saved token", true, false},
		{"expired saved token", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			resetCredentialGlobals(t)
			e := newSecretTestEnv(t)
			passwordSecretEnv(t, e, userAuth, password)
			if err := os.MkdirAll(e.stateDir, 0700); err != nil {
				t.Fatal(err)
			}
			tok := syntheticSessionToken("synthetic-net", "user-1", now.Add(-time.Hour))
			if c.writeOK {
				tok = old
			}
			if err := writeStoredPasswordSession(tok, passwordCredentialBinding(userAuth, password)); err != nil {
				t.Fatal(err)
			}
			srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
				http.Error(w, "down", http.StatusInternalServerError)
			})
			coordBaseURL = srv.srv.URL
			passwordNow = func() time.Time { return now }
			got, err := readJWT()
			if c.wantErr {
				if err == nil {
					t.Fatalf("readJWT = %q, want an error with an expired token", got)
				}
				return
			}
			if err != nil || got != old {
				t.Fatalf("readJWT = %q, %v; want the still-valid saved token", got, err)
			}
			if srv.callCount() != 1 {
				t.Fatalf("sign-in calls = %d, want 1 failed refresh", srv.callCount())
			}
		})
	}
}

func TestPasswordTokenNearExpiry(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name string
		tok  string
		want bool
	}{
		{"8 days left", syntheticSessionToken("n", "u", now.Add(8*24*time.Hour)), false},
		{"7 days left", syntheticSessionToken("n", "u", now.Add(7*24*time.Hour)), true},
		{"6 days left", syntheticSessionToken("n", "u", now.Add(6*24*time.Hour)), true},
		{"expired", syntheticSessionToken("n", "u", now.Add(-time.Minute)), true},
		{"no exp claim", "a.eyJuYW1lIjoieCJ9.s", false},
		{"garbage", "not-a-jwt", false},
		{"api key", testAPIKey('A'), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := passwordTokenNearExpiry(c.tok, now); got != c.want {
				t.Errorf("passwordTokenNearExpiry = %v, want %v", got, c.want)
			}
		})
	}
}

func TestRetryAfterFromHeader(t *testing.T) {
	if got := retryAfterFromHeader("300"); got != 300*time.Second {
		t.Errorf("seconds form = %v", got)
	}
	if got := retryAfterFromHeader(""); got != 0 {
		t.Errorf("empty = %v", got)
	}
	if got := retryAfterFromHeader("soon"); got != 0 {
		t.Errorf("garbage = %v", got)
	}
	future := time.Now().Add(2 * time.Minute).UTC().Format(http.TimeFormat)
	if got := retryAfterFromHeader(future); got <= 0 || got > 3*time.Minute {
		t.Errorf("date form = %v", got)
	}
}
