package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, errors.New("broken body") }
func (failingBody) Close() error             { return nil }

type passwordSigInRoundTrip func(*http.Request) (*http.Response, error)

func (f passwordSigInRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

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

	t.Run("missing binding is not used and signs in again", func(t *testing.T) {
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
			t.Fatalf("token without a matching binding = %q, %v; want a fresh sign-in", got, err)
		}
		if srv.callCount() != 1 {
			t.Fatalf("sign-in calls = %d, want 1", srv.callCount())
		}
		if tok, bound, readErr := readStoredPasswordSession(); readErr != nil || tok != tokenB || bound != passwordCredentialBinding(userA, password) {
			t.Fatalf("stored session after missing binding = %q/%q, %v; want the new bound token", tok, bound, readErr)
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

// Retry limits stay enforced when the state path is unusable, a failed save
// still records a cooldown, the deadline is rounded up from receipt, and a
// rejected credential is not retried while the secret files are unchanged.
func TestPasswordSignInRetryState(t *testing.T) {
	const userAuth = "synthetic-user@example.invalid"
	const password = "synthetic-password-value"
	now := time.Now()

	t.Run("unusable state path stops before POST and memory keeps blocking", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		u, p := passwordSecretEnv(t, e, userAuth, password)
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			w.Header().Set("Retry-After", "300")
			w.WriteHeader(http.StatusTooManyRequests)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		cfg := passwordSecretConfig{u, p}
		if err := os.MkdirAll(passwordBackoffPath(), 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := passwordCredential(cfg, now); err == nil {
			t.Fatal("sign-in succeeded with an unusable state path")
		}
		if _, err := passwordCredential(cfg, now); err == nil {
			t.Fatal("second sign-in succeeded with an unusable state path")
		}
		if srv.callCount() != 0 {
			t.Fatalf("sign-in POSTs with unusable state = %d, want 0", srv.callCount())
		}
		if err := os.Remove(passwordBackoffPath()); err != nil {
			t.Fatal(err)
		}
		if _, err := passwordCredential(cfg, now); err == nil {
			t.Fatal("expected the 429 error")
		}
		if srv.callCount() != 1 {
			t.Fatalf("sign-in POSTs = %d, want 1", srv.callCount())
		}
		st := storedBackoff(t)
		if st.Failures != 1 || st.NextAttempt < unixCeil(now.Add(300*time.Second)) {
			t.Fatalf("stored backoff = %+v, want failures 1 and deadline at least 300s from receipt", st)
		}
		/* state broken again: the in-memory guard still blocks the retry */
		if err := os.Remove(passwordBackoffPath()); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(passwordBackoffPath(), 0700); err != nil {
			t.Fatal(err)
		}
		if _, err := passwordCredential(cfg, now.Add(time.Second)); err == nil {
			t.Fatal("sign-in succeeded while memory guard should block")
		}
		if srv.callCount() != 1 {
			t.Fatalf("memory guard let a POST through: calls = %d", srv.callCount())
		}
	})

	t.Run("deadline from receipt rounded up", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		u, p := passwordSecretEnv(t, e, userAuth, password)
		receipt := time.Date(2026, 12, 25, 12, 0, 0, 250_000_000, time.UTC)
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			http.Error(w, "down", http.StatusInternalServerError)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return receipt }
		cfg := passwordSecretConfig{u, p}
		if _, err := passwordCredential(cfg, receipt); err == nil {
			t.Fatal("expected a failed sign-in")
		}
		want := unixCeil(receipt.Add(time.Minute))
		if want != receipt.Add(time.Minute).Truncate(time.Second).Add(time.Second).Unix() {
			t.Fatalf("test arithmetic: want %d", want)
		}
		st := storedBackoff(t)
		if st.NextAttempt != want {
			t.Fatalf("NextAttempt = %d, want %d (rounded up from receipt)", st.NextAttempt, want)
		}
		if _, blocked := passwordSignInBlocked(receipt.Add(time.Minute)); !blocked {
			t.Fatal("deadline was truncated: retry at receipt+1m was not blocked")
		}
		if _, blocked := passwordSignInBlocked(time.Unix(want, 0)); blocked {
			t.Fatal("retry at the rounded deadline is still blocked")
		}
	})

	t.Run("429 header is honored before the body", func(t *testing.T) {
		resetCredentialGlobals(t)
		oldClient := passwordSignInHTTPClient
		defer func() { passwordSignInHTTPClient = oldClient }()
		passwordSignInHTTPClient = &http.Client{Transport: passwordSigInRoundTrip(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Retry-After": []string{"300"}},
				Body:       failingBody{},
			}, nil
		})}
		_, retryAfter, err := signInWithPassword(userAuth, password)
		if err == nil || !strings.Contains(err.Error(), "rate limited") {
			t.Fatalf("error = %v, want rate limited", err)
		}
		if retryAfter != 300*time.Second {
			t.Fatalf("retryAfter = %v, want 300s even with a broken body", retryAfter)
		}
	})

	t.Run("token save failure records a cooldown", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		u, p := passwordSecretEnv(t, e, userAuth, password)
		token := syntheticSessionToken("synthetic-net", "user-1", now.Add(30*24*time.Hour))
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			writeSignInJSON(w, token)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		oldWrite := writePasswordSession
		defer func() { writePasswordSession = oldWrite }()
		writePasswordSession = func(string, string) error { return errors.New("disk full") }
		cfg := passwordSecretConfig{u, p}
		if _, err := passwordCredential(cfg, now); err == nil || !strings.Contains(err.Error(), "save password session token") {
			t.Fatalf("error = %v, want token save error", err)
		}
		st := storedBackoff(t)
		if st.Failures != 1 || st.NextAttempt < unixCeil(now.Add(time.Minute)) {
			t.Fatalf("stored backoff after save failure = %+v, want cooldown", st)
		}
		if _, err := passwordCredential(cfg, now.Add(10*time.Second)); err == nil {
			t.Fatal("retry inside the save-failure cooldown succeeded")
		}
		if srv.callCount() != 1 {
			t.Fatalf("sign-in calls = %d, want 1", srv.callCount())
		}
	})

	t.Run("rejected credential is not retried unchanged", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		u, p := passwordSecretEnv(t, e, userAuth, password)
		token := syntheticSessionToken("synthetic-net", "user-1", now.Add(30*24*time.Hour))
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			if n == 1 {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"error":{"message":"Invalid user or password."}}`))
				return
			}
			writeSignInJSON(w, token)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		cfg := passwordSecretConfig{u, p}
		if _, err := passwordCredential(cfg, now); err == nil || !strings.Contains(err.Error(), "invalid user or password") {
			t.Fatalf("first error = %v", err)
		}
		st := storedBackoff(t)
		if !st.Rejected || st.NextAttempt < now.Add(time.Minute).Unix() {
			t.Fatalf("rejected state = %+v", st)
		}
		/* a process restart drops only memory, not the durable rejection */
		resetPasswordSignInMemory()
		later := now.Add(2 * time.Minute)
		if _, err := passwordCredential(cfg, later); err == nil || !strings.Contains(err.Error(), "not retried while the secret files are unchanged") {
			t.Fatalf("restart error = %v, want rejected-credential stop", err)
		}
		if srv.callCount() != 1 {
			t.Fatalf("unchanged rejected credential was retried: calls = %d", srv.callCount())
		}
		if err := os.WriteFile(p, []byte("a-new-password\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if got, err := passwordCredential(passwordSecretConfig{u, p}, later); err != nil || got != token {
			t.Fatalf("after changing the password = %q, %v; want a successful sign-in", got, err)
		}
		if srv.callCount() != 2 {
			t.Fatalf("sign-in calls after password change = %d, want 2", srv.callCount())
		}
	})
}

// The poller and dashboard share state: concurrent calls and a second process
// whose sibling already refreshed must not sign in twice.
func TestPasswordSignInSerializedAcrossProcesses(t *testing.T) {
	const userAuth = "synthetic-user@example.invalid"
	const password = "synthetic-password-value"
	now := time.Now()

	t.Run("concurrent calls mint one session", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		u, p := passwordSecretEnv(t, e, userAuth, password)
		token := syntheticSessionToken("synthetic-net", "user-1", now.Add(30*24*time.Hour))
		started := make(chan struct{})
		release := make(chan struct{})
		once := false
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			if !once {
				once = true
				close(started)
				<-release
			}
			writeSignInJSON(w, token)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		cfg := passwordSecretConfig{u, p}
		type res struct {
			tok string
			err error
		}
		done := make(chan res, 2)
		go func() {
			tok, err := passwordCredential(cfg, now)
			done <- res{tok, err}
		}()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("first sign-in never started")
		}
		secondStarted := make(chan struct{})
		go func() {
			close(secondStarted)
			tok, err := passwordCredential(cfg, now)
			done <- res{tok, err}
		}()
		<-secondStarted
		close(release)
		for range 2 {
			select {
			case r := <-done:
				if r.err != nil || r.tok != token {
					t.Fatalf("passwordCredential = %q, %v; want %q", r.tok, r.err, token)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("concurrent passwordCredential did not finish")
			}
		}
		if srv.callCount() != 1 {
			t.Fatalf("concurrent sign-in calls = %d, want 1", srv.callCount())
		}
	})

	t.Run("sibling uses the token the other process refreshed", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		passwordSecretEnv(t, e, userAuth, password)
		cfg, _, err := passwordSecretConfigFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		old := syntheticSessionToken("synthetic-net", "user-1", now.Add(6*24*time.Hour))
		newTok := syntheticSessionToken("synthetic-net", "user-1", now.Add(30*24*time.Hour))
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			writeSignInJSON(w, newTok)
		})
		coordBaseURL = srv.srv.URL
		passwordNow = func() time.Time { return now }
		var f1, f2 tokenFollower
		f1.startPassword(old, cfg)
		f2.startPassword(old, cfg)
		if got := f1.get(old, now); got != newTok {
			t.Fatalf("first follower = %q, want refreshed token", got)
		}
		if srv.callCount() != 1 {
			t.Fatalf("first refresh calls = %d, want 1", srv.callCount())
		}
		if got := f2.get(old, now); got != newTok {
			t.Fatalf("second follower = %q, want the sibling's refreshed token", got)
		}
		if srv.callCount() != 1 {
			t.Fatalf("second process signed in again: calls = %d, want 1", srv.callCount())
		}
	})
}

// Coordinator error responses never echo their body, which could carry a
// bearer token, into errors that are logged or returned to the browser.
func TestCoordinatorErrorDoesNotEchoBody(t *testing.T) {
	resetCredentialGlobals(t)
	key := testAPIKey('A')
	oldClient := httpClient
	defer func() { httpClient = oldClient }()
	httpClient = &http.Client{Transport: passwordSigInRoundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader("authorization bearer " + key)),
		}, nil
	})}
	calls := []struct {
		name string
		run  func() error
	}{
		{"fetchStats", func() error { _, err := fetchStats(key); return err }},
		{"fetchPayouts", func() error { _, err := fetchPayouts(key); return err }},
		{"fetchPoints", func() error { _, err := fetchPoints(key); return err }},
	}
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			err := c.run()
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), "API 401") {
				t.Fatalf("error = %v, want fixed status error", err)
			}
			if strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "authorization") {
				t.Fatalf("error echoed the response body: %v", err)
			}
		})
	}
}

// A late 401 for a token that was already replaced must not mark the newer
// token refused and trigger another sign-in.
func TestPasswordStale401IgnoredAfterRefresh(t *testing.T) {
	resetCredentialGlobals(t)
	e := newSecretTestEnv(t)
	passwordSecretEnv(t, e, "synthetic-user@example.invalid", "synthetic-password-value")
	cfg, _, err := passwordSecretConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	a := syntheticSessionToken("synthetic-net", "user-1", now.Add(29*24*time.Hour))
	b := syntheticSessionToken("synthetic-net", "user-1", now.Add(30*24*time.Hour))
	c := syntheticSessionToken("synthetic-net", "user-1", now.Add(28*24*time.Hour))
	calls := 0
	srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
		calls = n
		if n == 1 {
			writeSignInJSON(w, b)
			return
		}
		writeSignInJSON(w, c)
	})
	coordBaseURL = srv.srv.URL
	passwordNow = func() time.Time { return now }
	var f tokenFollower
	f.startPassword(a, cfg)
	f.markAuthRefused(a)
	if got := f.get(a, now); got != b {
		t.Fatalf("first refresh = %q, want token B", got)
	}
	if calls != 1 {
		t.Fatalf("sign-in calls = %d, want 1", calls)
	}
	f.markAuthRefused(a)
	if got := f.get(a, now.Add(2*time.Minute)); got != b {
		t.Fatalf("late 401 replaced B with %q", got)
	}
	if calls != 1 {
		t.Fatalf("late 401 triggered another sign-in: calls = %d, want 1", calls)
	}
	/* a real 401 for the current token B still refreshes */
	f.markAuthRefused(b)
	if got := f.get(a, now.Add(3*time.Minute)); got != c {
		t.Fatalf("refresh after 401 for B = %q, want token C", got)
	}
	if calls != 2 {
		t.Fatalf("sign-in calls = %d, want 2", calls)
	}
}

// Public leaderboard requests carry no Authorization header and their 401
// must not mark the signed-in password token refused.
func TestPublicLeaderboard401DoesNotMarkSessionRefused(t *testing.T) {
	resetCredentialGlobals(t)
	e := newSecretTestEnv(t)
	passwordSecretEnv(t, e, "synthetic-user@example.invalid", "synthetic-password-value")
	cfg, _, _ := passwordSecretConfigFromEnv()
	tok := syntheticSessionToken("synthetic-net", "user-1", time.Now().Add(30*24*time.Hour))
	liveToken.startPassword(tok, cfg)
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	c := newLeaderboardClient(srv.URL, tok)
	_, status := c.request("protocol", http.MethodGet, "/sn/top?limit=50&filter=all", nil, false)
	if status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", status)
	}
	if gotAuth != "" {
		t.Fatalf("public request sent Authorization %q", gotAuth)
	}
	if liveToken.authRefused != "" {
		t.Fatalf("public 401 marked the session refused: %q", liveToken.authRefused)
	}
}

// Service units carry every selected path setting, resolve relative paths to
// absolute ones, keep settings from an existing unit on reinstall, and only
// restart when the service user has a usable saved credential.
func TestServiceInstallSettings(t *testing.T) {
	clearServiceEnv := func(t *testing.T) {
		for _, name := range []string{"URNETWORK_API_KEY", apiKeyFileEnv, userAuthFileEnv, passwordFileEnv, "API_KEY_PATH", "URWEBDASH_HOME"} {
			t.Setenv(name, "")
		}
	}
	key := testAPIKey('K')

	t.Run("paths included and relative values resolved absolute", func(t *testing.T) {
		clearServiceEnv(t)
		dir := t.TempDir()
		t.Chdir(dir)
		if err := os.WriteFile("urnet_key", []byte(key+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(apiKeyFileEnv, "urnet_key")
		t.Setenv("API_KEY_PATH", "state/api_key")
		t.Setenv("URWEBDASH_HOME", "state")
		lines, err := secretCredentialServiceEnv()
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]bool{
			"Environment=" + apiKeyFileEnv + "=" + filepath.Join(dir, "urnet_key") + "\n": true,
			"Environment=API_KEY_PATH=" + filepath.Join(dir, "state", "api_key") + "\n":   true,
			"Environment=URWEBDASH_HOME=" + filepath.Join(dir, "state") + "\n":            true,
		}
		if len(lines) != len(want) {
			t.Fatalf("lines = %q, want %d lines", lines, len(want))
		}
		for _, line := range lines {
			if !want[line] {
				t.Fatalf("unexpected unit env line %q", line)
			}
		}
		units := serviceUnits("op", "/opt/urw/urwebdash", lines...)
		for name, body := range units {
			if !strings.Contains(body, "Environment=URWEBDASH_HOME="+filepath.Join(dir, "state")) {
				t.Errorf("%s missing URWEBDASH_HOME:\n%s", name, body)
			}
		}
	})

	t.Run("existing unit settings preserved and parsed", func(t *testing.T) {
		clearServiceEnv(t)
		body := serviceUnits("op", "/opt/urw/urwebdash",
			"Environment="+apiKeyFileEnv+"=/run/secrets/urnet_key\n",
			"Environment=API_KEY_PATH=/srv/urwebdash/api_key\n",
			"Environment=URWEBDASH_HOME=/srv/urwebdash\n",
			"Environment=URNETWORK_API_KEY=not-written\n")["urwebdash-run.service"]
		parsed := parseServiceEnv(body)
		if parsed[apiKeyFileEnv] != "/run/secrets/urnet_key" || parsed["API_KEY_PATH"] != "/srv/urwebdash/api_key" || parsed["URWEBDASH_HOME"] != "/srv/urwebdash" {
			t.Fatalf("parseServiceEnv = %#v", parsed)
		}
		if _, ok := parsed["URNETWORK_API_KEY"]; ok {
			t.Fatalf("parseServiceEnv kept a secret value: %#v", parsed)
		}
		lines, err := serviceEnvLines(parsed)
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(lines, "")
		for _, want := range []string{
			"Environment=" + apiKeyFileEnv + "=/run/secrets/urnet_key\n",
			"Environment=API_KEY_PATH=/srv/urwebdash/api_key\n",
			"Environment=URWEBDASH_HOME=/srv/urwebdash\n",
		} {
			if !strings.Contains(joined, want) {
				t.Fatalf("preserved env %q missing from %q", want, joined)
			}
		}
		/* an explicit new variable wins over the preserved one */
		t.Setenv(apiKeyFileEnv, "/run/secrets/new_key")
		lines, err = serviceEnvLines(parsed)
		if err != nil {
			t.Fatal(err)
		}
		joined = strings.Join(lines, "")
		if !strings.Contains(joined, "Environment="+apiKeyFileEnv+"=/run/secrets/new_key\n") ||
			strings.Contains(joined, "/run/secrets/urnet_key") {
			t.Fatalf("explicit env did not override preserved value: %q", joined)
		}
		if !strings.Contains(joined, "Environment=API_KEY_PATH=/srv/urwebdash/api_key\n") {
			t.Fatalf("other preserved settings lost: %q", joined)
		}
	})

	t.Run("usable saved source required", func(t *testing.T) {
		clearServiceEnv(t)
		home := t.TempDir()
		t.Setenv("URNETWORK_API_KEY", key)
		if installedCredential(home) {
			t.Fatal("plain URNETWORK_API_KEY alone counted as a service credential")
		}
		state := filepath.Join(home, ".urwebdash")
		if err := os.MkdirAll(state, 0700); err != nil {
			t.Fatal(err)
		}
		keyFile := filepath.Join(state, "api_key")
		if err := os.WriteFile(keyFile, []byte("urn_short\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if installedCredential(home) {
			t.Fatal("invalid saved API key counted as usable")
		}
		if err := os.WriteFile(keyFile, []byte(key+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if !installedCredential(home) {
			t.Fatal("valid saved API key was not usable")
		}
		/* preserved secret file settings are usable with env cleared */
		clearServiceEnv(t)
		secret := filepath.Join(t.TempDir(), "urnet_key")
		if err := os.WriteFile(secret, []byte(key+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		preserved := map[string]string{apiKeyFileEnv: secret}
		if err := checkInstalledCredentialConfigWith(preserved); err != nil {
			t.Fatalf("checkInstalledCredentialConfigWith valid preserved = %v", err)
		}
		if !installedCredentialWith(home, preserved) {
			t.Fatal("preserved valid secret file was not usable")
		}
		broken := map[string]string{apiKeyFileEnv: filepath.Join(t.TempDir(), "missing")}
		if err := checkInstalledCredentialConfigWith(broken); err == nil {
			t.Fatal("checkInstalledCredentialConfigWith accepted a broken preserved file")
		}
		if installedCredentialWith(home, broken) {
			t.Fatal("broken preserved secret file counted as usable")
		}
	})

	t.Run("relative secret path validated from installer directory", func(t *testing.T) {
		clearServiceEnv(t)
		dir := t.TempDir()
		t.Chdir(dir)
		if err := os.WriteFile("urnet_key", []byte(key+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(apiKeyFileEnv, "urnet_key")
		if err := checkInstalledCredentialConfig(); err != nil {
			t.Fatalf("checkInstalledCredentialConfig relative = %v", err)
		}
		if err := os.WriteFile("urnet_key", []byte("bad\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := checkInstalledCredentialConfig(); err == nil {
			t.Fatal("checkInstalledCredentialConfig accepted a broken relative file")
		}
	})
}
