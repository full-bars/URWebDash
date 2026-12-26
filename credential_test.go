package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testAPIKey(c byte) string {
	return apiKeyPrefix + strings.Repeat(string(c), apiKeyLength-len(apiKeyPrefix))
}

// resetCredentialGlobals isolates the credential caches and hooks between
// tests and restores the previous values afterwards.
func resetCredentialGlobals(t *testing.T) {
	t.Helper()
	liveToken.mu.Lock()
	oldFirst, oldCurrent, oldRefused, oldChecked := liveToken.first, liveToken.current, liveToken.refused, liveToken.checked
	oldPassword, oldCfg := liveToken.password, liveToken.passwordCfg
	oldAuthRefused, oldRefreshing, oldLastSignIn := liveToken.authRefused, liveToken.refreshing, liveToken.lastSignIn
	oldLegacyFallback, oldLegacyNext := liveToken.legacyFallback, liveToken.legacyNext
	liveToken.mu.Unlock()
	oldCached := cachedJWT
	oldFetch := apiKeyIdentityFetch
	oldClock := apiKeyNameClock
	oldAsync := apiKeyNameAsync
	oldBase := coordBaseURL
	oldPasswordNow := passwordNow
	t.Cleanup(func() {
		liveToken.mu.Lock()
		liveToken.first, liveToken.current, liveToken.refused, liveToken.checked = oldFirst, oldCurrent, oldRefused, oldChecked
		liveToken.password, liveToken.passwordCfg = oldPassword, oldCfg
		liveToken.authRefused, liveToken.refreshing, liveToken.lastSignIn = oldAuthRefused, oldRefreshing, oldLastSignIn
		liveToken.legacyFallback, liveToken.legacyNext = oldLegacyFallback, oldLegacyNext
		liveToken.mu.Unlock()
		cachedJWT = oldCached
		apiKeyIdentityFetch = oldFetch
		apiKeyNameClock = oldClock
		apiKeyNameAsync = oldAsync
		coordBaseURL = oldBase
		passwordNow = oldPasswordNow
		resetPasswordSignInMemory()
		apiKeyNames.mu.Lock()
		resetAPIKeyNameLocked("")
		apiKeyNames.mu.Unlock()
	})
	liveToken.mu.Lock()
	liveToken.first, liveToken.current, liveToken.refused, liveToken.checked = "", "", "", time.Time{}
	liveToken.password, liveToken.passwordCfg = false, passwordSecretConfig{}
	liveToken.authRefused, liveToken.refreshing, liveToken.lastSignIn = "", false, time.Time{}
	liveToken.legacyFallback, liveToken.legacyNext = false, time.Time{}
	liveToken.mu.Unlock()
	cachedJWT = ""
	passwordNow = time.Now
	resetPasswordSignInMemory()
	apiKeyNames.mu.Lock()
	resetAPIKeyNameLocked("")
	apiKeyNames.mu.Unlock()
}

func TestValidAPIKeyShape(t *testing.T) {
	for _, c := range []struct {
		name  string
		token string
		api   bool
		valid bool
	}{
		{"valid", testAPIKey('A'), true, true},
		{"valid digits", apiKeyPrefix + strings.Repeat("0123456789", 5) + "01", true, true},
		{"empty", "", false, false},
		{"jwt", "h.e30.s", false, false},
		{"short", apiKeyPrefix + strings.Repeat("A", 51), true, false},
		{"long", apiKeyPrefix + strings.Repeat("A", 53), true, false},
		{"bad prefix", "urnX" + strings.Repeat("A", 52), false, false},
		{"space", apiKeyPrefix + strings.Repeat("A", 51) + " ", true, false},
		{"newline", apiKeyPrefix + strings.Repeat("A", 51) + "\n", true, false},
		{"symbol", apiKeyPrefix + strings.Repeat("A", 51) + "-", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := isAPIKeyCredential(c.token); got != c.api {
				t.Errorf("isAPIKeyCredential = %v, want %v", got, c.api)
			}
			if got := validAPIKey(c.token); got != c.valid {
				t.Errorf("validAPIKey = %v, want %v", got, c.valid)
			}
		})
	}
}

func TestAPIKeyPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("URWEBDASH_HOME", "")
	t.Setenv("API_KEY_PATH", "")
	want := filepath.Join(home, ".urwebdash", "api_key")
	if got := apiKeyPath(); got != want {
		t.Fatalf("default apiKeyPath = %q, want %q", got, want)
	}
	state := filepath.Join(home, "state")
	t.Setenv("URWEBDASH_HOME", state)
	if got := apiKeyPath(); got != filepath.Join(state, "api_key") {
		t.Fatalf("URWEBDASH_HOME apiKeyPath = %q", got)
	}
	custom := filepath.Join(home, "custom_key")
	t.Setenv("API_KEY_PATH", custom)
	if got := apiKeyPath(); got != custom {
		t.Fatalf("API_KEY_PATH override = %q, want %q", got, custom)
	}
}

func TestFetchAPIKeyIdentity(t *testing.T) {
	resetCredentialGlobals(t)
	key := testAPIKey('A')
	for _, c := range []struct {
		name    string
		status  int
		body    string
		want    apiKeyIdentity
		wantErr bool
	}{
		{"ok", 200, `{"network_user":{"user_id":"user-1","network_name":"uranium-mainnet","user_auth":"private@example.com"}}`, apiKeyIdentity{UserID: "user-1", NetworkName: "uranium-mainnet"}, false},
		{"name without user id", 200, `{"network_user":{"network_name":"uranium-mainnet"}}`, apiKeyIdentity{NetworkName: "uranium-mainnet"}, false},
		{"api error", 400, `{"error":{"message":"Not authorized."}}`, apiKeyIdentity{}, true},
		{"empty error message", 200, `{"error":{}}`, apiKeyIdentity{}, true},
		{"missing user", 200, `{}`, apiKeyIdentity{}, true},
		{"empty name", 200, `{"network_user":{"user_id":"user-1","network_name":""}}`, apiKeyIdentity{}, true},
		{"server error", 500, `failed`, apiKeyIdentity{}, true},
		{"bad json", 200, `{`, apiKeyIdentity{}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var gotAuth, gotPath, gotQuery, gotAccept string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth = r.Header.Get("Authorization")
				gotPath = r.URL.Path
				gotQuery = r.URL.RawQuery
				gotAccept = r.Header.Get("Accept")
				w.WriteHeader(c.status)
				io.WriteString(w, c.body)
			}))
			defer srv.Close()
			coordBaseURL = srv.URL
			got, err := fetchAPIKeyIdentity(key)
			if got != c.want || (err != nil) != c.wantErr {
				t.Fatalf("fetchAPIKeyIdentity = %+v, %v; want %+v err=%v", got, err, c.want, c.wantErr)
			}
			if gotPath != "/network/user" || gotQuery != "" {
				t.Errorf("request path %q query %q, want /network/user with no query", gotPath, gotQuery)
			}
			if gotAuth != "Bearer "+key {
				t.Errorf("Authorization header does not carry the bearer key")
			}
			if gotAccept != "" {
				t.Errorf("unexpected Accept header %q", gotAccept)
			}
			if err != nil && strings.Contains(err.Error(), key) {
				t.Errorf("error leaked the key: %v", err)
			}
		})
	}
}

func TestAPIKeyNetworkNameCache(t *testing.T) {
	resetCredentialGlobals(t)
	keyA, keyB := testAPIKey('A'), testAPIKey('B')
	calls := 0
	apiKeyNameAsync = func(f func()) { f() }
	apiKeyIdentityFetch = func(token string) (apiKeyIdentity, error) {
		calls++
		return apiKeyIdentity{UserID: "user-" + token[len(token)-1:], NetworkName: fmt.Sprintf("net-%d", calls)}, nil
	}

	if got := networkName(keyA); got != "net-1" {
		t.Fatalf("first name = %q, want net-1", got)
	}
	if got := networkName(keyA); got != "net-1" || calls != 1 {
		t.Fatalf("cached name = %q calls %d, want net-1 and 1 call", got, calls)
	}
	if got := networkName(keyB); got != "net-2" {
		t.Fatalf("other key name = %q, want net-2", got)
	}
	if got := networkName(keyA); got != "net-3" {
		t.Fatalf("switching back = %q, want net-3 (cache is per key)", got)
	}
}

func TestAPIKeyNetworkNameFailureRetries(t *testing.T) {
	resetCredentialGlobals(t)
	key := testAPIKey('A')
	now := time.Unix(1000, 0)
	apiKeyNameClock = func() time.Time { return now }
	apiKeyNameAsync = func(f func()) { f() }
	calls := 0
	apiKeyIdentityFetch = func(string) (apiKeyIdentity, error) {
		calls++
		if calls == 1 {
			return apiKeyIdentity{}, errors.New("offline")
		}
		return apiKeyIdentity{UserID: "user-1", NetworkName: "uranium-mainnet"}, nil
	}
	if got := networkName(key); got != "" || calls != 1 {
		t.Fatalf("failure: name %q calls %d, want empty and one call", got, calls)
	}
	if got := networkName(key); got != "" || calls != 1 {
		t.Fatalf("within retry wait: name %q calls %d, want empty and one call", got, calls)
	}
	now = now.Add(apiKeyNameRetry - time.Second)
	if got := networkName(key); got != "" || calls != 1 {
		t.Fatalf("just before retry: name %q calls %d, want empty and one call", got, calls)
	}
	now = now.Add(time.Second)
	if got := networkName(key); got != "uranium-mainnet" || calls != 2 {
		t.Fatalf("at retry: name %q calls %d, want uranium-mainnet and two calls", got, calls)
	}
	if got := networkName(key); got != "uranium-mainnet" || calls != 2 {
		t.Fatalf("after success: name %q calls %d, want cached", got, calls)
	}
}

func TestAPIKeyNetworkNameDoesNotBlockOrDuplicate(t *testing.T) {
	resetCredentialGlobals(t)
	key := testAPIKey('A')
	var pending func()
	starts, calls := 0, 0
	apiKeyIdentityFetch = func(string) (apiKeyIdentity, error) {
		calls++
		return apiKeyIdentity{UserID: "user-1", NetworkName: "net"}, nil
	}
	apiKeyNameAsync = func(f func()) { starts++; pending = f }
	if got := networkName(key); got != "" {
		t.Fatalf("name before fetch = %q, want empty", got)
	}
	if starts != 1 || pending == nil {
		t.Fatalf("background starts = %d, pending nil = %v; want one pending fetch", starts, pending == nil)
	}
	if got := networkName(key); got != "" {
		t.Fatalf("name while loading = %q, want empty", got)
	}
	if starts != 1 || calls != 0 {
		t.Fatalf("starts %d fetch calls %d, want no duplicate or blocking fetch", starts, calls)
	}
	pending()
	if got := networkName(key); got != "net" || starts != 1 || calls != 1 {
		t.Fatalf("name after fetch = %q starts %d calls %d, want net, 1, 1", got, starts, calls)
	}
}

func TestAPIKeyNetworkNameDropsStaleLookup(t *testing.T) {
	resetCredentialGlobals(t)
	keyA, keyB := testAPIKey('A'), testAPIKey('B')
	var pending func()
	apiKeyNameAsync = func(f func()) { pending = f }
	apiKeyIdentityFetch = func(token string) (apiKeyIdentity, error) {
		if token == keyA {
			return apiKeyIdentity{UserID: "user-a", NetworkName: "net-a"}, nil
		}
		return apiKeyIdentity{UserID: "user-b", NetworkName: "net-b"}, nil
	}
	if got := networkName(keyA); got != "" || pending == nil {
		t.Fatalf("first lookup = %q pending %v", got, pending == nil)
	}
	pendingA := pending
	if got := networkName(keyB); got != "" || pending == nil {
		t.Fatalf("second key lookup = %q pending %v", got, pending == nil)
	}
	pendingB := pending
	pendingA() /* the key A lookup finishes after key B became current */
	if got := networkName(keyB); got != "" {
		t.Fatalf("stale lookup populated key B with %q", got)
	}
	pendingB()
	apiKeyNameAsync = func(f func()) { f() }
	if got := networkName(keyB); got != "net-b" {
		t.Fatalf("key B name = %q, want net-b", got)
	}
	if got := networkName(keyA); got != "net-a" {
		t.Fatalf("key A name = %q, want net-a", got)
	}
}

func TestPrefetchAPIKeyIdentity(t *testing.T) {
	resetCredentialGlobals(t)
	jwt := "h." + base64.RawURLEncoding.EncodeToString([]byte(`{"network_name":"JWT Net"}`)) + ".s"
	calls := 0
	apiKeyIdentityFetch = func(string) (apiKeyIdentity, error) {
		calls++
		return apiKeyIdentity{UserID: "user-key", NetworkName: "key-net"}, nil
	}
	prefetchAPIKeyIdentity(jwt)
	if calls != 0 {
		t.Fatalf("prefetch for a JWT made %d calls, want 0", calls)
	}
	key := testAPIKey('A')
	prefetchAPIKeyIdentity(key)
	if calls != 1 {
		t.Fatalf("prefetch calls = %d, want 1", calls)
	}
	if got := networkName(key); got != "key-net" {
		t.Fatalf("prefetched name = %q, want key-net", got)
	}
	if got := apiKeyIdentityCached(key).UserID; got != "user-key" {
		t.Fatalf("prefetched user id = %q, want user-key", got)
	}
	prefetchAPIKeyIdentity(key)
	if calls != 1 {
		t.Fatalf("second prefetch made %d calls, want still 1", calls)
	}

	/* a fetch already in flight is not started again */
	apiKeyNames.mu.Lock()
	apiKeyNames.key, apiKeyNames.userID, apiKeyNames.name, apiKeyNames.loading = apiKeyFingerprint(testAPIKey('B')), "", "", true
	apiKeyNames.mu.Unlock()
	prefetchAPIKeyIdentity(testAPIKey('B'))
	if calls != 1 {
		t.Fatalf("prefetch while loading made %d calls, want still 1", calls)
	}

	/* a failure records the attempt without caching a name */
	apiKeyIdentityFetch = func(string) (apiKeyIdentity, error) { calls++; return apiKeyIdentity{}, errors.New("down") }
	apiKeyNames.mu.Lock()
	apiKeyNames.key, apiKeyNames.userID, apiKeyNames.name, apiKeyNames.loading = "", "", "", false
	apiKeyNames.mu.Unlock()
	prefetchAPIKeyIdentity(key)
	if got := networkName(key); got != "" {
		t.Fatalf("failed prefetch name = %q, want empty", got)
	}
	if calls != 2 {
		t.Fatalf("failed prefetch calls = %d, want 2", calls)
	}
}

func TestNetworkNameDispatchesByCredential(t *testing.T) {
	resetCredentialGlobals(t)
	jwtPayload, _ := json.Marshal(map[string]string{"network_name": "jwt-net"})
	jwt := "h." + base64.RawURLEncoding.EncodeToString(jwtPayload) + ".s"
	calls := 0
	apiKeyIdentityFetch = func(string) (apiKeyIdentity, error) {
		calls++
		return apiKeyIdentity{UserID: "user-1", NetworkName: "key-net"}, nil
	}
	apiKeyNameAsync = func(f func()) { f() }
	if got := networkName(jwt); got != "jwt-net" || calls != 0 {
		t.Fatalf("JWT name = %q calls %d, want jwt-net and 0 calls", got, calls)
	}
	if got := networkName(testAPIKey('A')); got != "key-net" || calls != 1 {
		t.Fatalf("key name = %q calls %d, want key-net and 1 call", got, calls)
	}
	if got := networkName("not-a-token"); got != "" {
		t.Fatalf("garbage name = %q, want empty", got)
	}
}

func TestBuildDashDataAndNetworkHandlerUseCredentialName(t *testing.T) {
	resetCredentialGlobals(t)
	key := testAPIKey('A')
	apiKeyIdentityFetch = func(string) (apiKeyIdentity, error) {
		return apiKeyIdentity{UserID: "user-1", NetworkName: "key-net"}, nil
	}
	apiKeyNameAsync = func(f func()) { f() }
	d, _, _ := buildDashData(nil, key)
	if d.NetworkName != "key-net" {
		t.Fatalf("dash networkName = %q, want key-net", d.NetworkName)
	}
	w := httptest.NewRecorder()
	handleNetworkName(key)(w, httptest.NewRequest("GET", "/api/network", nil))
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body["network_name"] != "key-net" {
		t.Fatalf("/api/network = %v, %v", body, err)
	}
	jwt := "h." + base64.RawURLEncoding.EncodeToString([]byte(`{"network_name":"jwt-net"}`)) + ".s"
	d, _, _ = buildDashData(nil, jwt)
	if d.NetworkName != "jwt-net" {
		t.Fatalf("JWT dash networkName = %q, want jwt-net", d.NetworkName)
	}
}

func TestReadJWTAcceptsAPIKey(t *testing.T) {
	resetCredentialGlobals(t)
	dir := t.TempDir()
	jwtFile := filepath.Join(dir, "credential")
	keyFile := filepath.Join(dir, "api_key")
	t.Setenv("JWT_PATH", jwtFile)
	t.Setenv("API_KEY_PATH", keyFile)
	keyInJWTFile := testAPIKey('B')
	keyStored := testAPIKey('C')
	keyEnv := testAPIKey('A')
	jwtToken := "h.eyJuZXR3b3JrX25hbWUiOiJuZXQtMSJ9.s"

	/* a credential file holding an API key still works */
	if err := os.WriteFile(jwtFile, []byte(keyInJWTFile+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("URNETWORK_API_KEY", "")
	got, err := readJWT()
	if err != nil || got != keyInJWTFile {
		t.Fatalf("API key in JWT_PATH file = %q, %v; want %q", got, err, keyInJWTFile)
	}

	/* the dashboard-owned API key file wins over the JWT file */
	cachedJWT = ""
	if err := os.WriteFile(jwtFile, []byte(jwtToken), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, []byte(keyStored+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err = readJWT()
	if err != nil || got != keyStored {
		t.Fatalf("API key file = %q, %v; want %q", got, err, keyStored)
	}

	/* the JWT file is still used when there is no key file */
	cachedJWT = ""
	if err := os.Remove(keyFile); err != nil {
		t.Fatal(err)
	}
	got, err = readJWT()
	if err != nil || got != jwtToken {
		t.Fatalf("JWT file = %q, %v; want %q", got, err, jwtToken)
	}

	/* URNETWORK_API_KEY wins over both files */
	cachedJWT = ""
	if err := os.WriteFile(keyFile, []byte(keyStored), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("URNETWORK_API_KEY", " "+keyEnv+"\n")
	got, err = readJWT()
	if err != nil || got != keyEnv {
		t.Fatalf("env API key = %q, %v; want %q", got, err, keyEnv)
	}

	cachedJWT = ""
	t.Setenv("URNETWORK_API_KEY", "urn_short")
	_, err = readJWT()
	if err == nil || !strings.Contains(err.Error(), "URNETWORK_API_KEY") || strings.Contains(err.Error(), "urn_short") {
		t.Fatalf("invalid env key error = %v, want refusal naming the variable only", err)
	}

	/* an invalid key file is refused without echoing its content */
	cachedJWT = ""
	t.Setenv("URNETWORK_API_KEY", "")
	if err := os.WriteFile(keyFile, []byte("urn_short"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = readJWT()
	if err == nil || !strings.Contains(err.Error(), keyFile) || strings.Contains(err.Error(), "urn_short") {
		t.Fatalf("invalid key file error = %v, want refusal naming the path only", err)
	}

	/* an invalid key inside the JWT file is refused the same way */
	cachedJWT = ""
	if err := os.Remove(keyFile); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(jwtFile, []byte("urn_short"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = readJWT()
	if err == nil || !strings.Contains(err.Error(), jwtFile) || strings.Contains(err.Error(), "urn_short") {
		t.Fatalf("invalid JWT_PATH key error = %v, want refusal naming the path only", err)
	}
}

func TestTokenFollowerRefusesChangedAPIKeyFile(t *testing.T) {
	resetCredentialGlobals(t)
	path := filepath.Join(t.TempDir(), "credential")
	t.Setenv("JWT_PATH", path)
	first, second := testAPIKey('A'), testAPIKey('B')
	if err := os.WriteFile(path, []byte(first), 0600); err != nil {
		t.Fatal(err)
	}
	var f tokenFollower
	f.start(first)
	now := time.Now()
	if got := f.get(first, now); got != first {
		t.Fatalf("startup key = %q, want first", got)
	}
	if err := os.WriteFile(path, []byte(second), 0600); err != nil {
		t.Fatal(err)
	}
	if got := f.get(first, now.Add(2*time.Minute)); got != first {
		t.Fatalf("changed API key file returned %q, want startup key kept", got)
	}
	if f.refused != "" {
		t.Fatalf("API key follower read the JWT file: refused=%q", f.refused)
	}
}

func TestReliabilityUserKeyAPIKey(t *testing.T) {
	resetCredentialGlobals(t)
	keyA, keyB := testAPIKey('A'), testAPIKey('B')
	a := reliabilityUserKey(keyA)
	if a != reliabilityUserKey(keyA) {
		t.Fatal("API key reliability key is not stable")
	}
	if a != "api_key:"+apiKeyFingerprint(keyA)[:16] {
		t.Fatalf("API key reliability key = %q", a)
	}
	if a == reliabilityUserKey(keyB) {
		t.Fatal("different API keys share a reliability key")
	}
	if strings.Contains(a, keyA) || strings.Contains(a, apiKeyPrefix) {
		t.Fatalf("reliability key exposes the API key: %q", a)
	}

	/* once /network/user names the user id, rows use the same key as a JWT */
	apiKeyIdentityFetch = func(string) (apiKeyIdentity, error) {
		return apiKeyIdentity{UserID: "user-1", NetworkName: "net"}, nil
	}
	apiKeyNameAsync = func(f func()) { f() }
	if got := apiKeyIdentityFor(keyA).UserID; got != "user-1" {
		t.Fatalf("identity user id = %q, want user-1", got)
	}
	jwt := "h." + base64.RawURLEncoding.EncodeToString([]byte(`{"user_id":"user-1"}`)) + ".s"
	if got := reliabilityUserKey(keyA); got != "user-1" || got != reliabilityUserKey(jwt) {
		t.Fatalf("keyed reliability id for API key = %q, want user-1 (same as JWT %q)", got, reliabilityUserKey(jwt))
	}
}

func TestSetupTokenTo(t *testing.T) {
	resetCredentialGlobals(t)
	validKey := testAPIKey('A')
	badKey := apiKeyPrefix + "short"

	type result struct {
		err       error
		out       string
		jwtFile   string
		keyFile   string
		asks      []string
		exchanges []string
		jwtPath   string
		keyPath   string
	}
	run := func(t *testing.T, existingJWT, existingKey string, env map[string]string, answer string) result {
		t.Helper()
		dir := t.TempDir()
		r := result{
			jwtPath: filepath.Join(dir, "credential"),
			keyPath: filepath.Join(dir, "api_key"),
		}
		if existingJWT != "" {
			if err := os.WriteFile(r.jwtPath, []byte(existingJWT), 0644); err != nil {
				t.Fatal(err)
			}
		}
		if existingKey != "" {
			if err := os.WriteFile(r.keyPath, []byte(existingKey), 0644); err != nil {
				t.Fatal(err)
			}
		}
		var out bytes.Buffer
		d := setupTokenDeps{
			path:       r.jwtPath,
			apiKeyPath: r.keyPath,
			out:        &out,
			ask: func(label string) string {
				r.asks = append(r.asks, label)
				return answer
			},
			getenv: func(name string) string { return env[name] },
			exchange: func(code string) (string, error) {
				r.exchanges = append(r.exchanges, code)
				if code == "badcode" {
					return "", errors.New("auth code rejected")
				}
				return "h.eyJuZXR3b3JrX25hbWUiOiJzZXR1cCJ9.s", nil
			},
			write: writeTokenFile,
		}
		r.err = setupTokenTo(d)
		r.out = out.String()
		b, _ := os.ReadFile(r.jwtPath)
		r.jwtFile = string(b)
		b, _ = os.ReadFile(r.keyPath)
		r.keyFile = string(b)
		return r
	}

	t.Run("env API key saved to its own file", func(t *testing.T) {
		r := run(t, "provider-jwt", "", map[string]string{"URNETWORK_API_KEY": " " + validKey + "\n"}, "")
		if r.err != nil {
			t.Fatalf("setupTokenTo: %v", r.err)
		}
		if r.keyFile != validKey {
			t.Fatalf("key file content mismatch (len %d)", len(r.keyFile))
		}
		if r.jwtFile != "provider-jwt" {
			t.Fatalf("provider JWT file changed to %q", r.jwtFile)
		}
		fi, err := os.Stat(r.keyPath)
		if err != nil || fi.Mode().Perm() != 0600 {
			t.Fatalf("key mode = %v, %v; want 0600", fi.Mode().Perm(), err)
		}
		if len(r.asks) != 0 || len(r.exchanges) != 0 {
			t.Fatalf("prompted=%v exchanged=%v, want neither", r.asks, r.exchanges)
		}
		if !strings.Contains(r.out, "API key saved to "+r.keyPath) || strings.Contains(r.out, validKey) {
			t.Fatalf("output = %q", r.out)
		}
	})

	t.Run("invalid env API key refused without touching files", func(t *testing.T) {
		r := run(t, "provider-jwt", "", map[string]string{"URNETWORK_API_KEY": badKey}, "")
		if r.err == nil || !strings.Contains(r.err.Error(), "URNETWORK_API_KEY") || strings.Contains(r.err.Error(), badKey) {
			t.Fatalf("error = %v, want refusal naming the variable only", r.err)
		}
		if r.jwtFile != "provider-jwt" || r.keyFile != "" || len(r.asks) != 0 || len(r.exchanges) != 0 {
			t.Fatalf("jwt %q key %q asks %v exchanges %v, want untouched", r.jwtFile, r.keyFile, r.asks, r.exchanges)
		}
	})

	t.Run("existing JWT credential kept", func(t *testing.T) {
		r := run(t, "existing-token", "", nil, "")
		if r.err != nil {
			t.Fatalf("setupTokenTo: %v", r.err)
		}
		if r.jwtFile != "existing-token" || r.keyFile != "" || len(r.asks) != 0 || len(r.exchanges) != 0 {
			t.Fatalf("jwt %q key %q asks %v exchanges %v", r.jwtFile, r.keyFile, r.asks, r.exchanges)
		}
		if !strings.Contains(r.out, "token found") || strings.Contains(r.out, "existing-token") {
			t.Fatalf("output = %q", r.out)
		}
	})

	t.Run("existing API key file kept and reported", func(t *testing.T) {
		r := run(t, "existing-token", validKey, nil, "")
		if r.err != nil {
			t.Fatalf("setupTokenTo: %v", r.err)
		}
		if r.keyFile != validKey || r.jwtFile != "existing-token" || len(r.asks) != 0 || len(r.exchanges) != 0 {
			t.Fatalf("jwt %q key len %d asks %v exchanges %v", r.jwtFile, len(r.keyFile), r.asks, r.exchanges)
		}
		if !strings.Contains(r.out, "API key found at "+r.keyPath) || strings.Contains(r.out, validKey) {
			t.Fatalf("output = %q", r.out)
		}
	})

	t.Run("prompt API key saved directly", func(t *testing.T) {
		r := run(t, "", "", nil, validKey)
		if r.err != nil {
			t.Fatalf("setupTokenTo: %v", r.err)
		}
		if r.keyFile != validKey || r.jwtFile != "" || len(r.exchanges) != 0 || len(r.asks) != 1 {
			t.Fatalf("key len %d jwt %q exchanges %v asks %v", len(r.keyFile), r.jwtFile, r.exchanges, r.asks)
		}
		if !strings.Contains(r.asks[0], "API key") || !strings.Contains(r.out, "API key saved") || strings.Contains(r.out, validKey) {
			t.Fatalf("asks %q out %q", r.asks, r.out)
		}
		if fi, err := os.Stat(r.keyPath); err != nil || fi.Mode().Perm() != 0600 {
			t.Fatalf("mode = %v, %v; want 0600", fi.Mode().Perm(), err)
		}
	})

	t.Run("prompt invalid API key refused", func(t *testing.T) {
		r := run(t, "", "", nil, badKey)
		if r.err == nil || !strings.Contains(r.err.Error(), "valid API key") || strings.Contains(r.err.Error(), badKey) {
			t.Fatalf("error = %v, want refusal without the key", r.err)
		}
		if r.keyFile != "" || r.jwtFile != "" || len(r.exchanges) != 0 {
			t.Fatalf("key %q jwt %q exchanges %v, want nothing saved or exchanged", r.keyFile, r.jwtFile, r.exchanges)
		}
	})

	t.Run("prompt auth code still exchanges into JWT file", func(t *testing.T) {
		r := run(t, "", "", nil, "code123")
		if r.err != nil {
			t.Fatalf("setupTokenTo: %v", r.err)
		}
		if len(r.exchanges) != 1 || r.exchanges[0] != "code123" || !strings.HasPrefix(r.jwtFile, "h.") || r.keyFile != "" {
			t.Fatalf("exchanges %v jwt %q key %q", r.exchanges, r.jwtFile, r.keyFile)
		}
		if fi, err := os.Stat(r.jwtPath); err != nil || fi.Mode().Perm() != 0600 {
			t.Fatalf("JWT mode = %v, %v; want 0600", fi.Mode().Perm(), err)
		}
		if !strings.Contains(r.out, "session token saved") || strings.Contains(r.out, "code123") || strings.Contains(r.out, r.jwtFile) {
			t.Fatalf("output leaked or wrong: %q", r.out)
		}
	})

	t.Run("env auth code still exchanges", func(t *testing.T) {
		r := run(t, "", "", map[string]string{"URNETWORK_AUTH_CODE": "code456"}, "")
		if r.err != nil || len(r.exchanges) != 1 || r.exchanges[0] != "code456" || r.jwtFile == "" {
			t.Fatalf("err %v exchanges %v jwt %q", r.err, r.exchanges, r.jwtFile)
		}
	})

	t.Run("env auth code with an API key saves the key", func(t *testing.T) {
		r := run(t, "", "", map[string]string{"URNETWORK_AUTH_CODE": validKey}, "")
		if r.err != nil || len(r.exchanges) != 0 || r.keyFile != validKey || r.jwtFile != "" {
			t.Fatalf("err %v exchanges %v key len %d jwt %q", r.err, r.exchanges, len(r.keyFile), r.jwtFile)
		}
	})

	t.Run("blank prompt skips with instructions", func(t *testing.T) {
		r := run(t, "", "", nil, "")
		if !errors.Is(r.err, errSetupSkipped) {
			t.Fatalf("err = %v, want errSetupSkipped", r.err)
		}
		if r.keyFile != "" || r.jwtFile != "" || len(r.exchanges) != 0 {
			t.Fatalf("key %q jwt %q exchanges %v", r.keyFile, r.jwtFile, r.exchanges)
		}
		if !strings.Contains(r.out, "skipped token setup") || !strings.Contains(r.out, "API key") {
			t.Fatalf("output = %q", r.out)
		}
	})

	t.Run("exchange error is returned", func(t *testing.T) {
		r := run(t, "", "", nil, "badcode")
		if r.err == nil || !strings.Contains(r.err.Error(), "auth code rejected") || r.jwtFile != "" || r.keyFile != "" {
			t.Fatalf("err = %v jwt %q key %q", r.err, r.jwtFile, r.keyFile)
		}
	})

	t.Run("write error names the path and not the key", func(t *testing.T) {
		var out bytes.Buffer
		d := setupTokenDeps{
			path:       filepath.Join(t.TempDir(), "credential"),
			apiKeyPath: filepath.Join(t.TempDir(), "api_key"),
			out:        &out,
			ask:        func(string) string { return "" },
			getenv: func(name string) string {
				if name == "URNETWORK_API_KEY" {
					return validKey
				}
				return ""
			},
			exchange: func(string) (string, error) { t.Fatal("exchange called"); return "", nil },
			write:    func(string, string) error { return errors.New("disk full") },
		}
		err := setupTokenTo(d)
		if err == nil || !strings.Contains(err.Error(), d.apiKeyPath) || strings.Contains(err.Error(), validKey) {
			t.Fatalf("write error = %v, want path only", err)
		}
		if strings.Contains(out.String(), validKey) {
			t.Fatalf("output leaked key: %q", out.String())
		}
	})

	t.Run("invalid stored API key is refused by setup", func(t *testing.T) {
		r := run(t, "", "urn_short", nil, "")
		if r.err == nil || !strings.Contains(r.err.Error(), r.keyPath) || strings.Contains(r.err.Error(), "urn_short") {
			t.Fatalf("stored key error = %v, want refusal naming the path only", r.err)
		}
		if len(r.exchanges) != 0 {
			t.Fatalf("exchanges = %v, want none", r.exchanges)
		}
	})
}
