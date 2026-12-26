package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// TestPasswordTokenFollowerRefresh covers when a password sign-in token is
// renewed: on refusal or near expiry, with backoff, never in a loop.
func TestPasswordTokenFollowerRefresh(t *testing.T) {
	const userAuth = "synthetic-user@example.invalid"
	const password = "synthetic-password-value"
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	t.Run("near expiry renews once and saves the new token", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		passwordSecretEnv(t, e, userAuth, password)
		cfg, set, err := passwordSecretConfigFromEnv()
		if err != nil || !set {
			t.Fatalf("config: %v %v", cfg, err)
		}
		oldToken := syntheticSessionToken("synthetic-net", "user-1", now.Add(6*24*time.Hour))
		newToken := syntheticSessionToken("synthetic-net", "user-1", now.Add(30*24*time.Hour))
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			writeSignInJSON(w, newToken)
		})
		coordBaseURL = srv.srv.URL
		var f tokenFollower
		f.startPassword(oldToken, false, cfg)

		if got := f.get(oldToken, now); got != newToken {
			t.Fatalf("get near expiry = %q, want the refreshed token", got)
		}
		if srv.callCount() != 1 {
			t.Fatalf("sign-in calls = %d, want 1", srv.callCount())
		}
		if b, _ := os.ReadFile(passwordTokenPath()); string(b) != newToken {
			t.Fatalf("stored token = %q, want the refreshed token", b)
		}
		/* the refreshed token is fresh: no further sign-in */
		if got := f.get(oldToken, now.Add(time.Hour)); got != newToken {
			t.Fatalf("get after refresh = %q", got)
		}
		if srv.callCount() != 1 {
			t.Fatalf("sign-in calls after refresh = %d, want 1", srv.callCount())
		}
	})

	t.Run("refused token renews on next use", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		passwordSecretEnv(t, e, userAuth, password)
		cfg, _, _ := passwordSecretConfigFromEnv()
		oldToken := syntheticSessionToken("synthetic-net", "user-1", now.Add(30*24*time.Hour))
		newToken := syntheticSessionToken("synthetic-net", "user-1", now.Add(30*24*time.Hour))
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			writeSignInJSON(w, newToken)
		})
		coordBaseURL = srv.srv.URL
		var f tokenFollower
		f.startPassword(oldToken, false, cfg)

		if got := f.get(oldToken, now); got != oldToken {
			t.Fatalf("get with a valid token = %q, want the original", got)
		}
		if srv.callCount() != 0 {
			t.Fatalf("sign-in calls before refusal = %d, want 0", srv.callCount())
		}
		f.markAuthRefused(oldToken)
		if got := f.get(oldToken, now); got != newToken {
			t.Fatalf("get after refusal = %q, want the refreshed token", got)
		}
		if srv.callCount() != 1 {
			t.Fatalf("sign-in calls after refusal = %d, want 1", srv.callCount())
		}
	})

	t.Run("failed refresh backs off and doubles", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		passwordSecretEnv(t, e, userAuth, password)
		cfg, _, _ := passwordSecretConfigFromEnv()
		oldToken := syntheticSessionToken("synthetic-net", "user-1", now.Add(6*24*time.Hour))
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			http.Error(w, "down", http.StatusInternalServerError)
		})
		coordBaseURL = srv.srv.URL
		clock := now
		passwordNow = func() time.Time { return clock }
		var f tokenFollower
		f.startPassword(oldToken, false, cfg)

		f.get(oldToken, now)
		if srv.callCount() != 1 {
			t.Fatalf("first attempt calls = %d, want 1", srv.callCount())
		}
		if st := storedBackoff(t); st.Failures != 1 || st.NextAttempt != now.Add(time.Minute).Unix() {
			t.Fatalf("backoff after first failure = %+v", st)
		}
		/* inside the 1m window: no request */
		f.get(oldToken, now.Add(30*time.Second))
		if srv.callCount() != 1 {
			t.Fatalf("calls inside backoff = %d, want 1", srv.callCount())
		}
		/* window passed: second attempt, then a 2m window */
		clock = now.Add(time.Minute)
		f.get(oldToken, clock)
		if srv.callCount() != 2 {
			t.Fatalf("calls at 1m = %d, want 2", srv.callCount())
		}
		if st := storedBackoff(t); st.Failures != 2 || st.NextAttempt != now.Add(3*time.Minute).Unix() {
			t.Fatalf("backoff after second failure = %+v", st)
		}
		f.get(oldToken, now.Add(2*time.Minute+50*time.Second))
		if srv.callCount() != 2 {
			t.Fatalf("calls inside 2m window = %d, want 2", srv.callCount())
		}
		clock = now.Add(3 * time.Minute)
		f.get(oldToken, clock)
		if srv.callCount() != 3 {
			t.Fatalf("calls at 3m = %d, want 3", srv.callCount())
		}
	})

	t.Run("a freshly minted token refused at once backs off", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		passwordSecretEnv(t, e, userAuth, password)
		cfg, _, _ := passwordSecretConfigFromEnv()
		oldToken := syntheticSessionToken("synthetic-net", "user-1", now.Add(6*24*time.Hour))
		newToken := syntheticSessionToken("synthetic-net", "user-1", now.Add(30*24*time.Hour))
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			writeSignInJSON(w, newToken)
		})
		coordBaseURL = srv.srv.URL
		var f tokenFollower
		f.startPassword(oldToken, false, cfg)

		if got := f.get(oldToken, now); got != newToken {
			t.Fatalf("refresh = %q, want new token", got)
		}
		if srv.callCount() != 1 {
			t.Fatalf("calls after refresh = %d, want 1", srv.callCount())
		}
		/* the server refuses the token it just minted: no immediate sign-in loop */
		f.markAuthRefused(newToken)
		if got := f.get(oldToken, now.Add(10*time.Second)); got != newToken {
			t.Fatalf("get within cooldown = %q", got)
		}
		if srv.callCount() != 1 {
			t.Fatalf("calls within cooldown = %d, want 1", srv.callCount())
		}
		if st := storedBackoff(t); st.Failures < 1 || st.NextAttempt <= now.Add(10*time.Second).Unix() {
			t.Fatalf("cooldown refusal did not back off: %+v", st)
		}
		f.get(oldToken, now.Add(30*time.Second))
		if srv.callCount() != 1 {
			t.Fatalf("calls inside backoff = %d, want 1", srv.callCount())
		}
		f.get(oldToken, now.Add(2*time.Minute))
		if srv.callCount() != 2 {
			t.Fatalf("calls after backoff = %d, want 2", srv.callCount())
		}
	})

	t.Run("non-password tokens never sign in", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		passwordSecretEnv(t, e, userAuth, password)
		srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
			http.Error(w, "no sign-in wanted", http.StatusInternalServerError)
		})
		coordBaseURL = srv.srv.URL
		jwtToken := syntheticSessionToken("synthetic-net", "user-1", now.Add(time.Hour))
		key := testAPIKey('K')
		for _, tok := range []string{jwtToken, key} {
			var f tokenFollower
			f.start(tok)
			f.markAuthRefused(tok)
			if f.authRefused != "" {
				t.Fatalf("non-password token marked refused: %q", f.authRefused)
			}
			if got := f.get(tok, now.Add(2*time.Hour)); got != tok {
				t.Fatalf("get = %q, want %q", got, tok)
			}
		}
		if srv.callCount() != 0 {
			t.Fatalf("non-password tokens signed in %d times", srv.callCount())
		}
	})
}

// noteAuthRefused marks the live token only in password mode, and only for 401.
func TestNoteAuthRefused(t *testing.T) {
	resetCredentialGlobals(t)
	e := newSecretTestEnv(t)
	passwordSecretEnv(t, e, "synthetic-user@example.invalid", "synthetic-password-value")
	cfg, _, _ := passwordSecretConfigFromEnv()
	tok := syntheticSessionToken("synthetic-net", "user-1", time.Now().Add(30*24*time.Hour))

	liveToken.startPassword(tok, false, cfg)
	noteAuthRefused(tok, http.StatusBadRequest)
	if liveToken.authRefused != "" {
		t.Fatal("a 400 marked the token refused")
	}
	noteAuthRefused(tok, http.StatusUnauthorized)
	if liveToken.authRefused != tok {
		t.Fatal("a 401 did not mark the password token refused")
	}
	/* the next bearerToken read triggers one sign-in */
	newTok := syntheticSessionToken("synthetic-net", "user-1", time.Now().Add(30*24*time.Hour))
	srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
		writeSignInJSON(w, newTok)
	})
	coordBaseURL = srv.srv.URL
	if got := bearerToken(tok); got != newTok {
		t.Fatalf("bearerToken after refusal = %q, want the refreshed token", got)
	}
	if srv.callCount() != 1 {
		t.Fatalf("sign-in calls = %d, want 1", srv.callCount())
	}
	/* a JWT follow token ignores refusals */
	liveToken.start(tok)
	noteAuthRefused(tok, http.StatusUnauthorized)
	if liveToken.authRefused != "" {
		t.Fatal("non-password token was marked refused")
	}
}

// The sign-in error never logs the password or the user auth: the refresh path
// prints only the fixed error wording.
func TestPasswordRefreshLogNeverPrintsSecrets(t *testing.T) {
	resetCredentialGlobals(t)
	e := newSecretTestEnv(t)
	const userAuth = "synthetic-user@example.invalid"
	const password = "synthetic-password-value"
	passwordSecretEnv(t, e, userAuth, password)
	cfg, _, _ := passwordSecretConfigFromEnv()
	oldToken := syntheticSessionToken("synthetic-net", "user-1", time.Now().Add(6*24*time.Hour))
	srv := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
		http.Error(w, "down", http.StatusInternalServerError)
	})
	coordBaseURL = srv.srv.URL

	out := captureStdout(t, func() {
		var f tokenFollower
		f.startPassword(oldToken, false, cfg)
		f.get(oldToken, time.Now())
	})
	if strings.Contains(out, password) || strings.Contains(out, userAuth) {
		t.Fatalf("refresh log printed a secret: %s", out)
	}
}

// A real coordinator client call answering 401 marks the password token
// refused, so the next bearerToken read signs in again once, and the next
// request uses the refreshed token.
func TestCoordinator401MarksPasswordTokenRefused(t *testing.T) {
	resetCredentialGlobals(t)
	e := newSecretTestEnv(t)
	passwordSecretEnv(t, e, "synthetic-user@example.invalid", "synthetic-password-value")
	cfg, _, _ := passwordSecretConfigFromEnv()
	now := time.Now()
	tok := syntheticSessionToken("synthetic-net", "user-1", now.Add(29*24*time.Hour))
	newTok := syntheticSessionToken("synthetic-net", "user-1", now.Add(30*24*time.Hour))
	if tok == newTok {
		t.Fatal("test tokens must be distinct")
	}

	var calls int
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer "+tok {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"Not authorized."}}`))
			return
		}
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"network_user":{"user_id":"user-1","network_name":"synthetic-net"}}`))
	}))
	defer srv.Close()
	coordBaseURL = srv.URL
	liveToken.startPassword(tok, false, cfg)

	var out struct{}
	err := fetchJSON(coordBaseURL+"/network/user", tok, &out)
	if err == nil {
		t.Fatal("fetchJSON with a 401 response returned no error")
	}
	if liveToken.authRefused != tok {
		t.Fatalf("401 from fetchJSON did not mark the password token refused: %q", liveToken.authRefused)
	}
	signIn := newSignInTestServer(t, func(w http.ResponseWriter, n int) {
		calls = n
		writeSignInJSON(w, newTok)
	})
	coordBaseURL = signIn.srv.URL
	if got := bearerToken(tok); got != newTok {
		t.Fatalf("bearerToken after 401 = %q, want refreshed token", got)
	}
	if calls != 1 {
		t.Fatalf("sign-in calls = %d, want 1", calls)
	}
	/* the next coordinator request uses the refreshed token */
	coordBaseURL = srv.URL
	gotAuth = ""
	if err := fetchJSON(coordBaseURL+"/network/user", tok, &out); err != nil {
		t.Fatalf("fetchJSON with refreshed token: %v", err)
	}
	if gotAuth != "Bearer "+newTok {
		t.Fatalf("next request Authorization = %q, want Bearer with the refreshed token", gotAuth)
	}
}
