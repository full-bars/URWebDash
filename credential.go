package main

// Long-lived URnetwork account API keys.
//
// The server accepts a key from https://ur.io/app/account/api-keys wherever a
// network JWT is accepted: Authorization: Bearer <key>. The key is a network
// credential and never expires. Removing it stops future requests at once; it
// is not a session and does not revoke sessions or clients already created
// with it (only agent keys, which this dashboard refuses, revoke the clients
// they opened). It is a secret on the same level as the session token, so it
// stays in the credential file (0600) or the environment and never appears in
// a URL, a log or the browser.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// The server authenticates an API key by this shape
// (server/session/client_session.go: apiKeyTokenPrefix, apiKeyTokenLength).
const (
	apiKeyPrefix = "urn_"
	apiKeyLength = 56 // urn_ + 52 characters
)

// isAPIKeyCredential reports whether token is shaped like an API key rather
// than a JWT.
func isAPIKeyCredential(token string) bool {
	return strings.HasPrefix(token, apiKeyPrefix)
}

// validAPIKey reports whether token has the form the server accepts: urn_
// followed by 52 letters or digits. A malformed key is refused before a
// request is sent; the error never repeats the value.
func validAPIKey(token string) bool {
	if len(token) != apiKeyLength || !strings.HasPrefix(token, apiKeyPrefix) {
		return false
	}
	for i := len(apiKeyPrefix); i < len(token); i++ {
		c := token[i]
		if !('0' <= c && c <= '9' || 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z') {
			return false
		}
	}
	return true
}

// apiKeyPath is the dashboard-owned file holding a long-lived API key. It is
// separate from the provider's JWT file so saving a key never overwrites the
// provider's session. Override with API_KEY_PATH; otherwise it lives under
// URWEBDASH_HOME (default ~/.urwebdash) with mode 0600.
func apiKeyPath() string {
	if p := os.Getenv("API_KEY_PATH"); p != "" {
		return p
	}
	return filepath.Join(stateDir(), "api_key")
}

// apiKeyFingerprint identifies a key without keeping or showing the key. A
// hash prefix names its rows in the local database and its cached name.
func apiKeyFingerprint(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// apiKeyIdentity is what GET /network/user tells about the key's account: the
// stable user id that names local history, and the display name.
type apiKeyIdentity struct {
	UserID      string
	NetworkName string
}

// networkName returns the name of the signed-in network for display. A JWT
// carries it; an API key is opaque, so its name is read from /network/user.
func networkName(token string) string {
	if !isAPIKeyCredential(token) {
		return networkNameFromJWT(token)
	}
	return apiKeyIdentityFor(token).NetworkName
}

type apiKeyNameCache struct {
	mu       sync.Mutex
	key      string // fingerprint of the key the cache belongs to
	userID   string
	name     string
	loading  bool
	failedAt time.Time
}

var apiKeyNames apiKeyNameCache

// resetAPIKeyNameLocked clears the cache for key fp; caller holds the mutex.
func resetAPIKeyNameLocked(fp string) {
	apiKeyNames.key = fp
	apiKeyNames.userID = ""
	apiKeyNames.name = ""
	apiKeyNames.loading = false
	apiKeyNames.failedAt = time.Time{}
}

/* test hooks */
var (
	apiKeyIdentityFetch = fetchAPIKeyIdentity
	apiKeyNameClock     = time.Now
	apiKeyNameAsync     = func(f func()) { go f() }
)

// apiKeyNameRetry is the wait after a failed name lookup before another one
// is started.
const apiKeyNameRetry = time.Minute

// apiKeyIdentityFor returns the cached identity for an API key and starts one
// background lookup when it has none. It never waits on the network: a page
// render must not stall because the coordinator is slow.
func apiKeyIdentityFor(token string) apiKeyIdentity {
	fp := apiKeyFingerprint(token)
	apiKeyNames.mu.Lock()
	if apiKeyNames.key != fp {
		resetAPIKeyNameLocked(fp)
	}
	if apiKeyNames.name != "" {
		id := apiKeyIdentity{UserID: apiKeyNames.userID, NetworkName: apiKeyNames.name}
		apiKeyNames.mu.Unlock()
		return id
	}
	now := apiKeyNameClock()
	shouldFetch := !apiKeyNames.loading &&
		(apiKeyNames.failedAt.IsZero() || !now.Before(apiKeyNames.failedAt.Add(apiKeyNameRetry)))
	if shouldFetch {
		apiKeyNames.loading = true
	}
	apiKeyNames.mu.Unlock()
	if shouldFetch {
		apiKeyNameAsync(func() { _ = loadAPIKeyIdentity(token, fp) })
	}
	apiKeyNames.mu.Lock()
	defer apiKeyNames.mu.Unlock()
	return apiKeyIdentity{UserID: apiKeyNames.userID, NetworkName: apiKeyNames.name}
}

// apiKeyIdentityCached returns the identity only when the cache already holds
// it, without starting a lookup.
func apiKeyIdentityCached(token string) apiKeyIdentity {
	fp := apiKeyFingerprint(token)
	apiKeyNames.mu.Lock()
	defer apiKeyNames.mu.Unlock()
	if apiKeyNames.key != fp {
		return apiKeyIdentity{}
	}
	return apiKeyIdentity{UserID: apiKeyNames.userID, NetworkName: apiKeyNames.name}
}

// loadAPIKeyIdentity fetches the identity and stores it in the cache. It is
// called by the background lookup and by the bounded startup warm.
func loadAPIKeyIdentity(token, fp string) error {
	id, err := apiKeyIdentityFetch(token)
	apiKeyNames.mu.Lock()
	defer apiKeyNames.mu.Unlock()
	if apiKeyNames.key != fp {
		return err
	}
	apiKeyNames.loading = false
	if err == nil && id.NetworkName != "" {
		apiKeyNames.userID, apiKeyNames.name = id.UserID, id.NetworkName
		apiKeyNames.failedAt = time.Time{}
		return nil
	}
	apiKeyNames.failedAt = apiKeyNameClock()
	if err == nil {
		err = errors.New("network name: empty name")
	}
	return err
}

// apiKeyIdentityResolve returns the key's identity, fetching once when the
// cache has none. The poller uses it before saving history so rows are keyed
// by user id when the coordinator answers.
func apiKeyIdentityResolve(token string) (apiKeyIdentity, error) {
	fp := apiKeyFingerprint(token)
	apiKeyNames.mu.Lock()
	if apiKeyNames.key != fp {
		resetAPIKeyNameLocked(fp)
	}
	if apiKeyNames.name != "" {
		id := apiKeyIdentity{UserID: apiKeyNames.userID, NetworkName: apiKeyNames.name}
		apiKeyNames.mu.Unlock()
		return id, nil
	}
	apiKeyNames.loading = true
	apiKeyNames.mu.Unlock()
	id, err := apiKeyIdentityFetch(token)
	apiKeyNames.mu.Lock()
	defer apiKeyNames.mu.Unlock()
	if apiKeyNames.key != fp {
		return id, err
	}
	apiKeyNames.loading = false
	if err == nil && id.NetworkName != "" {
		apiKeyNames.userID, apiKeyNames.name = id.UserID, id.NetworkName
		apiKeyNames.failedAt = time.Time{}
		return id, nil
	}
	apiKeyNames.failedAt = apiKeyNameClock()
	if err == nil {
		err = errors.New("network name: empty name")
	}
	return apiKeyIdentity{}, err
}

// prefetchAPIKeyIdentity resolves and caches the identity at startup so the
// first page render has it. It does nothing for a JWT, which carries its name.
func prefetchAPIKeyIdentity(token string) {
	if !isAPIKeyCredential(token) {
		return
	}
	fp := apiKeyFingerprint(token)
	apiKeyNames.mu.Lock()
	if apiKeyNames.key != fp {
		resetAPIKeyNameLocked(fp)
	}
	if apiKeyNames.name != "" || apiKeyNames.loading {
		apiKeyNames.mu.Unlock()
		return
	}
	apiKeyNames.loading = true
	apiKeyNames.mu.Unlock()
	if err := loadAPIKeyIdentity(token, fp); err != nil {
		fmt.Printf("[network] API key name lookup failed: %v\n", err)
	}
}

// fetchAPIKeyIdentity reads the account identity from GET /network/user. It
// sends the caller's bearer and keeps only network_user.user_id and
// network_user.network_name; the other account fields are discarded.
func fetchAPIKeyIdentity(token string) (apiKeyIdentity, error) {
	var out struct {
		NetworkUser *struct {
			UserID      string `json:"user_id"`
			NetworkName string `json:"network_name"`
		} `json:"network_user"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := fetchJSON(coordBaseURL+"/network/user", token, &out); err != nil {
		return apiKeyIdentity{}, err
	}
	if out.Error != nil {
		/* do not relay an arbitrary server message: only the lookup failed */
		return apiKeyIdentity{}, errors.New("network name: API refused the request")
	}
	if out.NetworkUser == nil || out.NetworkUser.NetworkName == "" {
		return apiKeyIdentity{}, errors.New("network name: response has no network_name")
	}
	return apiKeyIdentity{UserID: out.NetworkUser.UserID, NetworkName: out.NetworkUser.NetworkName}, nil
}
