package main

// Secret-file credentials read from mounted files instead of environment
// values: a long-lived API key (URNETWORK_API_KEY_FILE) and a user
// auth/password pair (USER_AUTH_FILE, PASSWORD_FILE).
//
// Only file paths come from the environment. Secret values stay in memory,
// are sent only to the coordinator, and never reach the data folder, a log
// line, a URL, a process argument or a child environment. The API key is read
// straight from its file and never copied anywhere. Password sign-in stores
// only the session token the server returns, owner-only in the dashboard's
// own directory.

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	apiKeyFileEnv         = "URNETWORK_API_KEY_FILE"
	userAuthFileEnv       = "USER_AUTH_FILE"
	passwordFileEnv       = "PASSWORD_FILE"
	legacyUserAuthFileEnv = "URNETWORK_USER_AUTH_FILE"
	legacyPasswordFileEnv = "URNETWORK_PASSWORD_FILE"
)

// envWithAlias returns getenv(name), or getenv(alias) when name is unset.
// The documented name wins when both are set.
func envWithAlias(getenv func(string) string, name, alias string) string {
	if v := getenv(name); v != "" {
		return v
	}
	return getenv(alias)
}

// A network session token lives 30 days. Sign in again when a week or less
// remains, so a working token is not replaced on every start.
const passwordTokenRefreshWindow = 7 * 24 * time.Hour

// Sign-in backoff after a failed attempt: 1m, 2m, 4m ... capped at an hour. A
// server rate limit (Retry-After) can ask for longer and is honored.
const (
	passwordSignInBaseBackoff = time.Minute
	passwordSignInMaxBackoff  = time.Hour
)

// After a successful sign-in, a token refused at once is not replaced again
// until this much time has passed; a refused refresh waits with the backoff.
const passwordRefreshCooldown = time.Minute

/* test hooks */
var passwordNow = time.Now

// writePasswordSession is replaceable in tests to simulate a token save
// failure after a successful sign-in.
var writePasswordSession = writeStoredPasswordSession

// readAPIKeyFileAt reads and validates the API key in path: surrounding
// whitespace is trimmed and the server's shape (urn_ followed by 52 letters or
// digits) is checked. The error names the variable and path, never the file
// contents.
func readAPIKeyFileAt(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s: read %s: %w", apiKeyFileEnv, path, err)
	}
	key := strings.TrimSpace(string(b))
	if !validAPIKey(key) {
		return "", fmt.Errorf("%s: %s does not hold a valid API key (expected urn_ followed by 52 letters or digits)", apiKeyFileEnv, path)
	}
	return key, nil
}

// readAPIKeyFileSecret reads the URNETWORK_API_KEY_FILE credential. set is
// true when the variable is non-empty. A set variable is never ignored: a
// missing, unreadable or malformed file is an error, and the caller must not
// fall back to another credential.
func readAPIKeyFileSecret() (key string, set bool, err error) {
	path := os.Getenv(apiKeyFileEnv)
	if path == "" {
		return "", false, nil
	}
	key, err = readAPIKeyFileAt(path)
	if err != nil {
		return "", true, err
	}
	return key, true, nil
}

// passwordSecretConfig holds the two password sign-in file paths.
type passwordSecretConfig struct {
	userAuthFile string
	passwordFile string
}

// passwordSecretConfigFromEnv returns the configured password sign-in files.
// Both variables or neither: one alone is a configuration error. The older
// prefixed names stay accepted as aliases when the new name is unset.
func passwordSecretConfigFromEnv() (cfg passwordSecretConfig, set bool, err error) {
	u := envWithAlias(os.Getenv, userAuthFileEnv, legacyUserAuthFileEnv)
	p := envWithAlias(os.Getenv, passwordFileEnv, legacyPasswordFileEnv)
	if u == "" && p == "" {
		return passwordSecretConfig{}, false, nil
	}
	if u == "" || p == "" {
		return passwordSecretConfig{}, false, fmt.Errorf("%s and %s must both be set, or neither", userAuthFileEnv, passwordFileEnv)
	}
	return passwordSecretConfig{userAuthFile: u, passwordFile: p}, true, nil
}

// readSecretValue reads one secret file, trimming surrounding whitespace and
// refusing an empty value. The error names the variable and path only, never
// the value. It is for user auth values such as an email or phone.
func readSecretValue(envName, path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s: read %s: %w", envName, path, err)
	}
	v := strings.TrimSpace(string(b))
	if v == "" {
		return "", fmt.Errorf("%s: %s is empty", envName, path)
	}
	return v, nil
}

// readPasswordSecretValue reads the password file. One trailing line ending
// ("\n" or "\r\n") is treated as the file's final newline and removed; every
// other byte is kept, so leading and trailing spaces or tabs are part of the
// password. The server hashes the exact supplied bytes.
func readPasswordSecretValue(envName, path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("%s: read %s: %w", envName, path, err)
	}
	v := string(b)
	if strings.HasSuffix(v, "\r\n") {
		v = strings.TrimSuffix(v, "\r\n")
	} else if strings.HasSuffix(v, "\n") {
		v = strings.TrimSuffix(v, "\n")
	}
	if v == "" {
		return "", fmt.Errorf("%s: %s is empty", envName, path)
	}
	return v, nil
}

// passwordSessionAccountPath holds a digest binding the saved session token
// to the configured user auth and password files. It never holds either
// value, so changing the configured account invalidates the token.
func passwordSessionAccountPath() string {
	return filepath.Join(stateDir(), "password_session_account")
}

// passwordCredentialBinding identifies the current password sign-in account
// without storing the user auth or password. A changed file produces a new
// digest, invalidating a cached token from the previous account.
func passwordCredentialBinding(userAuth, password string) string {
	h := sha256.New()
	h.Write([]byte("urwebdash-password-session-v1\x00"))
	h.Write([]byte(userAuth))
	h.Write([]byte{0})
	h.Write([]byte(password))
	return hex.EncodeToString(h.Sum(nil))
}

// writeStoredPasswordSession saves the token and the account digest binding it
// to the configured secret files, owner-only. The previous token is put back
// when the binding cannot be written, so the saved session changes only after
// both writes succeed.
func writeStoredPasswordSession(token, binding string) error {
	tokenPath := passwordTokenPath()
	prevToken, prevErr := os.ReadFile(tokenPath)
	hadPrev := prevErr == nil
	if prevErr != nil && !errors.Is(prevErr, fs.ErrNotExist) {
		return fmt.Errorf("read saved password session token %s: %w", tokenPath, prevErr)
	}
	restoreToken := func(cause error) error {
		var rerr error
		if hadPrev {
			rerr = writeFileAtomic(tokenPath, prevToken, 0600)
		} else {
			rerr = os.Remove(tokenPath)
			if errors.Is(rerr, fs.ErrNotExist) {
				rerr = nil
			}
		}
		if rerr != nil {
			return fmt.Errorf("%w (also could not restore the previous password session token: %v)", cause, rerr)
		}
		return cause
	}
	if err := writeStoredPasswordToken(token); err != nil {
		return restoreToken(err)
	}
	path := passwordSessionAccountPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return restoreToken(err)
	}
	if err := writeFileAtomic(path, []byte(binding), 0600); err != nil {
		return restoreToken(err)
	}
	return nil
}

// readStoredPasswordSession returns the saved token and its account digest.
func readStoredPasswordSession() (token, binding string, err error) {
	token, err = readStoredPasswordToken()
	if err != nil || token == "" {
		return token, "", err
	}
	b, berr := os.ReadFile(passwordSessionAccountPath())
	if errors.Is(berr, fs.ErrNotExist) {
		return token, "", nil
	}
	if berr != nil {
		return "", "", fmt.Errorf("read saved password session account %s: %w", passwordSessionAccountPath(), berr)
	}
	return token, strings.TrimSpace(string(b)), nil
}

// removeStoredPasswordSession deletes the saved token and account digest.
func removeStoredPasswordSession() {
	_ = os.Remove(passwordTokenPath())
	_ = os.Remove(passwordSessionAccountPath())
}

// passwordTokenPath is the dashboard-owned file holding only the session
// token returned by password sign-in. It is separate from API_KEY_PATH and
// from the provider's JWT in JWT_PATH.
func passwordTokenPath() string {
	return filepath.Join(stateDir(), "password_session_token")
}

// passwordBackoffPath holds the sign-in failure count and next allowed
// attempt, shared by the poller and the dashboard so a failed sign-in is not
// retried in a loop across restarts or processes.
func passwordBackoffPath() string {
	return filepath.Join(stateDir(), "password_signin.json")
}

// validSessionToken reports whether token looks like a session JWT: three
// non-empty dot-separated parts, and not an API key.
func validSessionToken(token string) bool {
	if token == "" || isAPIKeyCredential(token) {
		return false
	}
	parts := strings.Split(token, ".")
	return len(parts) == 3 && parts[0] != "" && parts[1] != "" && parts[2] != ""
}

// readStoredPasswordToken returns the saved session token, or "" when there
// is none or the saved file is unusable (it is replaced by the next sign-in).
// A read error other than a missing file is returned.
func readStoredPasswordToken() (string, error) {
	path := passwordTokenPath()
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read saved password session token %s: %w", path, err)
	}
	tok := strings.TrimSpace(string(b))
	if !validSessionToken(tok) {
		return "", nil
	}
	return tok, nil
}

// writeStoredPasswordToken saves only the session token, owner-only.
func writeStoredPasswordToken(token string) error {
	path := passwordTokenPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if err := writeFileAtomic(path, []byte(token), 0600); err != nil {
		return err
	}
	return os.Chmod(path, 0600)
}

// jwtExpiry reads the exp claim from a session JWT.
func jwtExpiry(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp *float64 `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Exp == nil || *claims.Exp <= 0 {
		return time.Time{}, false
	}
	return time.Unix(int64(*claims.Exp), 0), true
}

// passwordTokenNearExpiry reports whether token should be replaced before
// use: its exp is within passwordTokenRefreshWindow, or already past. A token
// whose exp cannot be read is only replaced when a request is refused.
func passwordTokenNearExpiry(token string, now time.Time) bool {
	exp, ok := jwtExpiry(token)
	if !ok {
		return false
	}
	return !now.Add(passwordTokenRefreshWindow).Before(exp)
}

type passwordSignInBackoff struct {
	Failures    int    `json:"failures"`
	NextAttempt int64  `json:"next_attempt"`
	Credential  string `json:"credential,omitempty"`
	Rejected    bool   `json:"rejected,omitempty"`
	Message     string `json:"message,omitempty"`
}

// passwordSignInRejectedError marks an answer that rejects the configured
// credentials (wrong password, wrong user auth, or needed verification).
type passwordSignInRejectedError struct{ msg string }

func (e *passwordSignInRejectedError) Error() string { return e.msg }

func passwordSignInWasRejected(err error) bool {
	var r *passwordSignInRejectedError
	return errors.As(err, &r)
}

// passwordSignInMemory keeps a per-state-dir backoff guard in the process, so
// an unreadable or unwritable state file cannot let an attempt through.
type passwordSignInMemoryGuard struct {
	mu     sync.Mutex
	states map[string]passwordSignInBackoff
}

var passwordSignInMemory = passwordSignInMemoryGuard{states: map[string]passwordSignInBackoff{}}

func resetPasswordSignInMemory() {
	passwordSignInMemory.mu.Lock()
	passwordSignInMemory.states = map[string]passwordSignInBackoff{}
	passwordSignInMemory.mu.Unlock()
}

func passwordSignInMemoryGet() (passwordSignInBackoff, bool) {
	passwordSignInMemory.mu.Lock()
	defer passwordSignInMemory.mu.Unlock()
	st, ok := passwordSignInMemory.states[passwordBackoffPath()]
	return st, ok
}

func passwordSignInMemoryStore(st passwordSignInBackoff) {
	passwordSignInMemory.mu.Lock()
	defer passwordSignInMemory.mu.Unlock()
	if st.Failures == 0 && st.NextAttempt == 0 && !st.Rejected && st.Message == "" && st.Credential == "" {
		delete(passwordSignInMemory.states, passwordBackoffPath())
		return
	}
	passwordSignInMemory.states[passwordBackoffPath()] = st
}

// loadPasswordSignInBackoff reads and validates the durable retry state. A
// missing file is an empty state; any read or parse failure is an error so a
// broken state path stops sign-in instead of silently discarding the limit.
func loadPasswordSignInBackoff() (passwordSignInBackoff, error) {
	var st passwordSignInBackoff
	path := passwordBackoffPath()
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, fmt.Errorf("read password sign-in state %s: %w", path, err)
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return st, fmt.Errorf("read password sign-in state %s: %w", path, err)
	}
	if st.Failures < 0 || st.NextAttempt < 0 {
		return st, fmt.Errorf("password sign-in state %s is invalid", path)
	}
	return st, nil
}

func savePasswordSignInBackoff(st passwordSignInBackoff) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(stateDir(), 0700); err != nil {
		return fmt.Errorf("write password sign-in state %s: %w", passwordBackoffPath(), err)
	}
	if err := writeFileAtomic(passwordBackoffPath(), b, 0600); err != nil {
		return fmt.Errorf("write password sign-in state %s: %w", passwordBackoffPath(), err)
	}
	return nil
}

// readPasswordSignInBackoff is the tolerant reader used by tests and status
// checks; retry decisions use loadPasswordSignInBackoff.
func readPasswordSignInBackoff() passwordSignInBackoff {
	st, err := loadPasswordSignInBackoff()
	if err != nil {
		return passwordSignInBackoff{}
	}
	if st.Failures < 0 {
		st.Failures = 0
	}
	return st
}

func writePasswordSignInBackoff(st passwordSignInBackoff) {
	passwordSignInMemoryStore(st)
	_ = savePasswordSignInBackoff(st)
}

// unixCeil rounds a deadline up to a whole Unix second, so storing it never
// shortens the wait.
func unixCeil(t time.Time) int64 {
	sec := t.Unix()
	if t.Nanosecond() > 0 {
		sec++
	}
	return sec
}

func passwordBackoffWait(failures int, retryAfter time.Duration) time.Duration {
	if failures < 1 {
		failures = 1
	}
	wait := passwordSignInBaseBackoff
	for i := 1; i < failures && wait < passwordSignInMaxBackoff; i++ {
		wait *= 2
	}
	if wait > passwordSignInMaxBackoff {
		wait = passwordSignInMaxBackoff
	}
	if retryAfter > wait {
		wait = retryAfter
	}
	return wait
}

func passwordBackoffBlocked(st passwordSignInBackoff, now time.Time) (time.Duration, bool) {
	if st.NextAttempt <= 0 {
		return 0, false
	}
	next := time.Unix(st.NextAttempt, 0)
	if now.Before(next) {
		return next.Sub(now), true
	}
	return 0, false
}

func passwordSignInBlockedErr(now time.Time) (time.Duration, bool, error) {
	var maxWait time.Duration
	var blocked bool
	if mem, ok := passwordSignInMemoryGet(); ok {
		if wait, b := passwordBackoffBlocked(mem, now); b && wait > maxWait {
			maxWait, blocked = wait, true
		}
		if now.Before(time.Unix(mem.NextAttempt, 0)) {
			blocked = true
			if d := time.Unix(mem.NextAttempt, 0).Sub(now); d > maxWait {
				maxWait = d
			}
		}
	}
	st, err := loadPasswordSignInBackoff()
	if err != nil {
		if blocked {
			return maxWait, true, nil
		}
		return 0, false, err
	}
	if wait, b := passwordBackoffBlocked(st, now); b {
		blocked = true
		if wait > maxWait {
			maxWait = wait
		}
	}
	return maxWait, blocked, nil
}

// passwordSignInBlocked reports whether a failed sign-in's backoff window is
// still open, and for how long.
func passwordSignInBlocked(now time.Time) (time.Duration, bool) {
	wait, blocked, _ := passwordSignInBlockedErr(now)
	return wait, blocked
}

// recordPasswordSignInFailure records a failed sign-in and opens the next
// window: the waits double from passwordSignInBaseBackoff up to
// passwordSignInMaxBackoff, and are never shorter than a server Retry-After.
// The stored deadline is rounded up from now.
func recordPasswordSignInFailure(now time.Time, retryAfter time.Duration) {
	st, err := loadPasswordSignInBackoff()
	if err != nil {
		st = passwordSignInBackoff{}
	}
	st.Failures++
	st.NextAttempt = unixCeil(now.Add(passwordBackoffWait(st.Failures, retryAfter)))
	st.Rejected, st.Credential, st.Message = false, "", ""
	writePasswordSignInBackoff(st)
}

// recordPasswordSignInFailureStrict is recordPasswordSignInFailure returning
// storage errors, for callers that must stop on them.
func recordPasswordSignInFailureStrict(now time.Time, retryAfter time.Duration) error {
	st, err := loadPasswordSignInBackoff()
	if err != nil {
		return err
	}
	st.Failures++
	st.NextAttempt = unixCeil(now.Add(passwordBackoffWait(st.Failures, retryAfter)))
	st.Rejected, st.Credential, st.Message = false, "", ""
	if err := savePasswordSignInBackoff(st); err != nil {
		return err
	}
	passwordSignInMemoryStore(st)
	return nil
}

func clearPasswordSignInBackoff() {
	passwordSignInMemoryStore(passwordSignInBackoff{})
	_ = savePasswordSignInBackoff(passwordSignInBackoff{})
}

// passwordSignInRejectedMessage explains why a rejected credential is not
// retried while the secret files stay unchanged. It is marked rejected so a
// saved unbound session is never used as a fallback for rejected credentials.
func passwordSignInRejectedMessage(st passwordSignInBackoff) error {
	msg := st.Message
	if msg == "" {
		msg = "sign-in credentials were rejected"
	}
	return &passwordSignInRejectedError{msg: fmt.Sprintf("%s; not retried while the secret files are unchanged. Update the secret files, or remove %s after fixing the account", msg, passwordBackoffPath())}
}

// passwordSignInHTTPClient refuses redirects so the password body is never
// forwarded to another host or scheme.
var passwordSignInHTTPClient = &http.Client{Timeout: statsFetchTimeout, CheckRedirect: noRedirect}

type passwordSignInResponse struct {
	VerificationRequired *struct {
		UserAuth string `json:"user_auth"`
	} `json:"verification_required"`
	Network *struct {
		ByJWT *string `json:"by_jwt"`
		Name  *string `json:"name"`
	} `json:"network"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// retryAfterFromHeader reads a Retry-After header in seconds or HTTP-date form.
func retryAfterFromHeader(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

// signInWithPassword posts user_auth and password to
// POST /auth/login-with-password and returns the minted session token. The
// request body is the only place the password goes: never a URL, a log, an
// error or a stored file. Errors use fixed wording and never echo input or
// arbitrary server text.
func signInWithPassword(userAuth, password string) (token string, retryAfter time.Duration, err error) {
	body, err := json.Marshal(struct {
		UserAuth string `json:"user_auth"`
		Password string `json:"password"`
	}{UserAuth: userAuth, Password: password})
	if err != nil {
		return "", 0, errors.New("sign-in request could not be encoded")
	}
	req, err := http.NewRequest(http.MethodPost, coordBaseURL+"/auth/login-with-password", bytes.NewReader(body))
	if err != nil {
		return "", 0, fmt.Errorf("sign-in request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "*/*")
	resp, err := passwordSignInHTTPClient.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("sign-in request failed: %w", err)
	}
	defer resp.Body.Close()
	/* Status and Retry-After are checked before the body so a broken or slow
	   429 body cannot discard the server's wait. */
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusTooManyRequests:
		retryAfter = retryAfterFromHeader(resp.Header.Get("Retry-After"))
		if retryAfter <= 0 {
			/* the server's attempt lookback when no hint is sent */
			retryAfter = 5 * time.Minute
		}
		return "", retryAfter, fmt.Errorf("sign-in rate limited; retry in %d minutes", int((retryAfter+time.Minute-1)/time.Minute))
	case http.StatusConflict:
		return "", 0, errors.New("sign-in refused: the account is at its session limit (Account → Sessions); sign out old sessions, or use an API key")
	default:
		return "", 0, fmt.Errorf("sign-in failed: HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", 0, fmt.Errorf("sign-in response: %w", err)
	}
	var out passwordSignInResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", 0, errors.New("sign-in response could not be read")
	}
	if out.Error != nil {
		switch out.Error.Message {
		case "Invalid user or password.":
			return "", 0, &passwordSignInRejectedError{msg: "sign-in refused: invalid user or password"}
		case "Invalid user auth.":
			return "", 0, &passwordSignInRejectedError{msg: "sign-in refused: invalid user auth"}
		default:
			return "", 0, errors.New("sign-in refused by the server")
		}
	}
	if out.VerificationRequired != nil {
		return "", 0, &passwordSignInRejectedError{msg: "sign-in requires a verification code for this account; verify the address, then retry, or use an API key instead"}
	}
	if out.Network == nil || out.Network.ByJWT == nil || strings.TrimSpace(*out.Network.ByJWT) == "" {
		return "", 0, errors.New("sign-in response has no session token")
	}
	token = strings.TrimSpace(*out.Network.ByJWT)
	if !validSessionToken(token) {
		return "", 0, errors.New("sign-in response has an invalid session token")
	}
	return token, 0, nil
}

// attemptPasswordSignIn validates the secret files, signs in once (subject to
// the backoff window) and saves only the returned token.
func attemptPasswordSignIn(cfg passwordSecretConfig, now time.Time) (string, error) {
	return attemptPasswordSignInFor(cfg, "", now)
}

// savePasswordSignInFailure reserves or records the window from receipt, with
// the deadline rounded up, and keeps the in-memory guard equal to it.
func savePasswordSignInFailure(st passwordSignInBackoff, receipt time.Time, retryAfter time.Duration, rejected bool, binding, msg string) error {
	st.NextAttempt = unixCeil(receipt.Add(passwordBackoffWait(st.Failures, retryAfter)))
	st.Rejected, st.Credential, st.Message = rejected, binding, ""
	if rejected {
		st.Message = msg
	}
	passwordSignInMemoryStore(st)
	return savePasswordSignInBackoff(st)
}

// attemptPasswordSignInFor signs in and saves the token only when the returned
// session names the same account as expected (when expected is non-empty).
// The read, decision, sign-in and save run under the shared lock; a retry
// window is written durably before the POST, so a crash, a restart or an
// unwritable state path cannot remove the backoff.
func attemptPasswordSignInFor(cfg passwordSecretConfig, expected string, now time.Time) (string, error) {
	unlock, err := lockPasswordSignInState()
	if err != nil {
		return "", err
	}
	defer unlock()
	userAuth, err := readSecretValue(userAuthFileEnv, cfg.userAuthFile)
	if err != nil {
		return "", err
	}
	password, err := readPasswordSecretValue(passwordFileEnv, cfg.passwordFile)
	if err != nil {
		return "", err
	}
	binding := passwordCredentialBinding(userAuth, password)
	return attemptPasswordSignInLocked(expected, userAuth, password, binding, now)
}

// attemptPasswordSignInLocked performs the sign-in with the shared lock held.
func attemptPasswordSignInLocked(expected, userAuth, password, binding string, now time.Time) (string, error) {
	st, loadErr := loadPasswordSignInBackoff()
	mem, memOK := passwordSignInMemoryGet()
	if loadErr != nil {
		if memOK && mem.Rejected && mem.Credential == binding {
			return "", passwordSignInRejectedMessage(mem)
		}
		if memOK {
			if wait, blocked := passwordBackoffBlocked(mem, now); blocked {
				return "", fmt.Errorf("password sign-in is waiting %s before the next attempt after a failed sign-in", wait.Round(time.Second))
			}
		}
		return "", fmt.Errorf("password sign-in state: %w", loadErr)
	}
	if st.Rejected && st.Credential != "" && st.Credential != binding {
		/* the operator changed the rejected credentials: allow a fresh try */
		st = passwordSignInBackoff{}
		passwordSignInMemoryStore(st)
	}
	if st.Rejected && st.Credential == binding {
		return "", passwordSignInRejectedMessage(st)
	}
	if memOK && mem.Rejected && mem.Credential == binding {
		/* The operator removes password_signin.json to allow another try.
		   Honor that explicit reset once the wait from the rejection has
		   ended; before then memory still blocks, and a broken state path
		   keeps blocking. */
		if _, waiting := passwordBackoffBlocked(mem, now); waiting {
			return "", passwordSignInRejectedMessage(mem)
		}
		passwordSignInMemoryStore(passwordSignInBackoff{})
		memOK = false
	}
	var wait time.Duration
	var blocked bool
	if w, b := passwordBackoffBlocked(st, now); b {
		wait, blocked = w, true
	}
	if memOK {
		if w, b := passwordBackoffBlocked(mem, now); b && (!blocked || w > wait) {
			wait, blocked = w, true
		}
	}
	if blocked {
		return "", fmt.Errorf("password sign-in is waiting %s before the next attempt after a failed sign-in", wait.Round(time.Second))
	}

	/* reserve the window before the request: if this process dies mid-POST
	   or the state path is unusable, no sibling can retry at once */
	st.Failures++
	st.NextAttempt = unixCeil(now.Add(passwordBackoffWait(st.Failures, 0)))
	st.Credential = binding
	st.Rejected, st.Message = false, ""
	if err := savePasswordSignInBackoff(st); err != nil {
		return "", fmt.Errorf("password sign-in state: %w", err)
	}
	passwordSignInMemoryStore(st)

	token, retryAfter, err := signInWithPassword(userAuth, password)
	receipt := passwordNow()
	if receipt.IsZero() || receipt.Before(now) {
		receipt = now
	}
	if err != nil {
		rejected := passwordSignInWasRejected(err)
		if saveErr := savePasswordSignInFailure(st, receipt, retryAfter, rejected, binding, err.Error()); saveErr != nil {
			return "", fmt.Errorf("%w (also could not record the sign-in wait: %v)", err, saveErr)
		}
		return "", err
	}
	if expected != "" && !sameAccount(expected, token) {
		e := errors.New("sign-in returned a session token for another account")
		if saveErr := savePasswordSignInFailure(st, receipt, 0, false, binding, ""); saveErr != nil {
			return "", fmt.Errorf("%w (also could not record the sign-in wait: %v)", e, saveErr)
		}
		return "", e
	}
	if err := writePasswordSession(token, binding); err != nil {
		if saveErr := savePasswordSignInFailure(st, receipt, 0, false, binding, ""); saveErr != nil {
			return "", fmt.Errorf("save password session token: %w (also could not record the sign-in wait: %v)", err, saveErr)
		}
		return "", fmt.Errorf("save password session token: %w", err)
	}
	clearPasswordSignInBackoff()
	return token, nil
}

// passwordCredential resolves the credential for the password secret files:
// the saved session token while it is not near expiry, else one new sign-in.
// Both secret files are validated first, so a set but broken file is a clear
// error with no fallback to another credential. When a proactive sign-in fails
// but the saved token is still unexpired, that token is used until it expires.
// legacy reports that the returned token is an unbound session saved by an
// earlier build, classified with the token under the same lock.
func passwordCredential(cfg passwordSecretConfig, now time.Time) (token string, legacy bool, err error) {
	unlock, err := lockPasswordSignInState()
	if err != nil {
		return "", false, err
	}
	defer unlock()
	userAuth, err := readSecretValue(userAuthFileEnv, cfg.userAuthFile)
	if err != nil {
		return "", false, err
	}
	password, err := readPasswordSecretValue(passwordFileEnv, cfg.passwordFile)
	if err != nil {
		return "", false, err
	}
	binding := passwordCredentialBinding(userAuth, password)
	token, bound, err := readStoredPasswordSession()
	if err != nil {
		return "", false, err
	}
	if token != "" && bound != "" && bound != binding {
		/* the configured account changed: never reuse the previous account's
		   token and never fall back to it */
		removeStoredPasswordSession()
		token = ""
	}
	if token != "" && bound == "" {
		/* Earlier password builds saved only the token, with no account
		   digest. Keep that unbound session apart: try to confirm the
		   configured login and replace it, never return it as bound, and
		   never delete it before a replacement is saved. It may still serve
		   as a fallback until it expires when sign-in is only postponed. */
		fresh, err := attemptPasswordSignInLocked("", userAuth, password, binding, now)
		if err == nil {
			return fresh, false, nil
		}
		if exp, ok := jwtExpiry(token); ok && now.Before(exp) && !passwordSignInWasRejected(err) {
			fmt.Printf("[auth] password sign-in could not confirm the saved session (%v); keeping the unverified session saved by an earlier version until it expires\n", err)
			return token, true, nil
		}
		return "", false, err
	}
	if token != "" && !passwordTokenNearExpiry(token, now) {
		return token, false, nil
	}
	/* An expired token cannot be used, so never make a fresh sign-in match
	   it: a renamed or legacy account would discard every new session. */
	expected := ""
	if token != "" {
		if exp, ok := jwtExpiry(token); ok && now.Before(exp) {
			expected = token
		}
	}
	fresh, err := attemptPasswordSignInLocked(expected, userAuth, password, binding, now)
	if err == nil {
		return fresh, false, nil
	}
	if token != "" {
		if exp, ok := jwtExpiry(token); ok && now.Before(exp) {
			fmt.Printf("[auth] password sign-in refresh failed (%v); using the saved session token until it expires\n", err)
			return token, false, nil
		}
	}
	return "", false, err
}

// passwordRefreshToken is the runtime refresh for a password sign-in token:
// called when the token is refused or near expiry. It returns ("", nil) to
// wait when the backoff window is open or a token minted moments ago was
// refused again (which backs off instead of looping).
func passwordRefreshToken(cfg passwordSecretConfig, now, lastSignIn time.Time) (string, error) {
	return passwordRefreshTokenForSession("", false, cfg, now, lastSignIn)
}

// passwordRefreshTokenFor is passwordRefreshToken keeping the running
// session's account: a refresh never replaces it with another account's token.
// Under the shared lock it first uses a fresh session another process saved.
func passwordRefreshTokenFor(current string, cfg passwordSecretConfig, now, lastSignIn time.Time) (string, error) {
	return passwordRefreshTokenForSession(current, false, cfg, now, lastSignIn)
}

// passwordRefreshTokenForSession is passwordRefreshTokenFor with legacyFallback
// telling that current served as the unbound session saved by an earlier
// password build. Such a token is never the expected account: the configured
// login is attempted and the session token it returns is accepted and saved.
// Any other running account stays the expected account.
func passwordRefreshTokenForSession(current string, legacyFallback bool, cfg passwordSecretConfig, now, lastSignIn time.Time) (string, error) {
	unlock, err := lockPasswordSignInState()
	if err != nil {
		return "", err
	}
	defer unlock()
	userAuth, err := readSecretValue(userAuthFileEnv, cfg.userAuthFile)
	if err != nil {
		return "", err
	}
	password, err := readPasswordSecretValue(passwordFileEnv, cfg.passwordFile)
	if err != nil {
		return "", err
	}
	binding := passwordCredentialBinding(userAuth, password)
	saved, bound, err := readStoredPasswordSession()
	if err != nil {
		return "", err
	}
	removedOtherAccount := false
	if saved != "" && bound != "" && bound != binding {
		/* the configured account changed: never reuse the previous account's
		   token and never fall back to it */
		removeStoredPasswordSession()
		saved = ""
		removedOtherAccount = true
	}
	legacyUnbound := legacyFallback || (saved != "" && bound == "" && saved == current)
	if saved != "" && bound != "" && saved != current && !passwordTokenNearExpiry(saved, now) {
		/* the sibling process already signed in and saved this token. It is
		   bound to the configured secret files, so it is the configured
		   account even when current was an unbound fallback or an older
		   account. */
		return saved, nil
	}
	if _, blocked := passwordSignInBlocked(now); blocked {
		return "", nil
	}
	if !lastSignIn.IsZero() && now.Sub(lastSignIn) < passwordRefreshCooldown {
		if err := recordPasswordSignInFailureStrict(now, 0); err != nil {
			return "", err
		}
		return "", nil
	}
	expected := current
	if legacyUnbound || removedOtherAccount {
		expected = ""
	} else if saved != "" && bound != "" && saved != current {
		expected = saved
	}
	return attemptPasswordSignInLocked(expected, userAuth, password, binding, now)
}

// credentialLockFile is shared by the poller and dashboard processes so only
// one decides and signs in at a time.
func credentialLockFile() string {
	return filepath.Join(stateDir(), "password_signin.lock")
}

// lockPasswordSignInState takes an exclusive cross-process lock around the
// password session read, decision, sign-in and save. Two processes starting
// at once must not each mint a session for the same state.
func lockPasswordSignInState() (func(), error) {
	if err := os.MkdirAll(stateDir(), 0700); err != nil {
		return nil, fmt.Errorf("create password state dir: %w", err)
	}
	path := credentialLockFile()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open password state lock %s: %w", path, err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			break
		}
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("lock password state %s: %w", path, err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, nil
}
