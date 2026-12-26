package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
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
