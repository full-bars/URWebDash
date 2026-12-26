package main

// Secret-file credentials read from mounted files instead of environment
// values: a long-lived API key (URNETWORK_API_KEY_FILE) and a user
// auth/password pair (URNETWORK_USER_AUTH_FILE, URNETWORK_PASSWORD_FILE).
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
	"time"
)

const (
	apiKeyFileEnv   = "URNETWORK_API_KEY_FILE"
	userAuthFileEnv = "URNETWORK_USER_AUTH_FILE"
	passwordFileEnv = "URNETWORK_PASSWORD_FILE"
)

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
// Both variables or neither: one alone is a configuration error.
func passwordSecretConfigFromEnv() (cfg passwordSecretConfig, set bool, err error) {
	u := os.Getenv(userAuthFileEnv)
	p := os.Getenv(passwordFileEnv)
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
// to the configured secret files, owner-only.
func writeStoredPasswordSession(token, binding string) error {
	if err := writeStoredPasswordToken(token); err != nil {
		return err
	}
	path := passwordSessionAccountPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if err := writeFileAtomic(path, []byte(binding), 0600); err != nil {
		return err
	}
	if err := os.Chmod(path, 0600); err != nil {
		return err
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
	Failures    int   `json:"failures"`
	NextAttempt int64 `json:"next_attempt"`
}

func readPasswordSignInBackoff() passwordSignInBackoff {
	var st passwordSignInBackoff
	if b, err := os.ReadFile(passwordBackoffPath()); err == nil {
		_ = json.Unmarshal(b, &st)
	}
	if st.Failures < 0 {
		st.Failures = 0
	}
	return st
}

func writePasswordSignInBackoff(st passwordSignInBackoff) {
	b, err := json.Marshal(st)
	if err != nil {
		return
	}
	_ = os.MkdirAll(stateDir(), 0700)
	_ = writeFileAtomic(passwordBackoffPath(), b, 0600)
}

// passwordSignInBlocked reports whether a failed sign-in's backoff window is
// still open, and for how long.
func passwordSignInBlocked(now time.Time) (time.Duration, bool) {
	st := readPasswordSignInBackoff()
	if st.NextAttempt <= 0 {
		return 0, false
	}
	next := time.Unix(st.NextAttempt, 0)
	if now.Before(next) {
		return next.Sub(now), true
	}
	return 0, false
}

// recordPasswordSignInFailure records a failed sign-in and opens the next
// window: the waits double from passwordSignInBaseBackoff up to
// passwordSignInMaxBackoff, and are never shorter than a server Retry-After.
func recordPasswordSignInFailure(now time.Time, retryAfter time.Duration) {
	st := readPasswordSignInBackoff()
	st.Failures++
	wait := passwordSignInBaseBackoff
	for i := 1; i < st.Failures && wait < passwordSignInMaxBackoff; i++ {
		wait *= 2
	}
	if wait > passwordSignInMaxBackoff {
		wait = passwordSignInMaxBackoff
	}
	if retryAfter > wait {
		wait = retryAfter
	}
	st.NextAttempt = now.Add(wait).Unix()
	writePasswordSignInBackoff(st)
}

func clearPasswordSignInBackoff() {
	writePasswordSignInBackoff(passwordSignInBackoff{})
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
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", 0, fmt.Errorf("sign-in response: %w", err)
	}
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
	var out passwordSignInResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", 0, errors.New("sign-in response could not be read")
	}
	if out.Error != nil {
		switch out.Error.Message {
		case "Invalid user or password.":
			return "", 0, errors.New("sign-in refused: invalid user or password")
		case "Invalid user auth.":
			return "", 0, errors.New("sign-in refused: invalid user auth")
		default:
			return "", 0, errors.New("sign-in refused by the server")
		}
	}
	if out.VerificationRequired != nil {
		return "", 0, errors.New("sign-in requires a verification code for this account; verify the address, then retry, or use an API key instead")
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

// attemptPasswordSignInFor signs in and saves the token only when the returned
// session names the same account as expected (when expected is non-empty).
func attemptPasswordSignInFor(cfg passwordSecretConfig, expected string, now time.Time) (string, error) {
	if wait, blocked := passwordSignInBlocked(now); blocked {
		return "", fmt.Errorf("password sign-in is waiting %s before the next attempt after a failed sign-in", wait.Round(time.Second))
	}
	userAuth, err := readSecretValue(userAuthFileEnv, cfg.userAuthFile)
	if err != nil {
		return "", err
	}
	password, err := readPasswordSecretValue(passwordFileEnv, cfg.passwordFile)
	if err != nil {
		return "", err
	}
	binding := passwordCredentialBinding(userAuth, password)
	token, retryAfter, err := signInWithPassword(userAuth, password)
	if err != nil {
		recordPasswordSignInFailure(now, retryAfter)
		return "", err
	}
	if expected != "" && !sameAccount(expected, token) {
		return "", errors.New("sign-in returned a session token for another account")
	}
	if err := writeStoredPasswordSession(token, binding); err != nil {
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
func passwordCredential(cfg passwordSecretConfig, now time.Time) (string, error) {
	userAuth, err := readSecretValue(userAuthFileEnv, cfg.userAuthFile)
	if err != nil {
		return "", err
	}
	password, err := readPasswordSecretValue(passwordFileEnv, cfg.passwordFile)
	if err != nil {
		return "", err
	}
	binding := passwordCredentialBinding(userAuth, password)
	token, bound, err := readStoredPasswordSession()
	if err != nil {
		return "", err
	}
	if token != "" && bound != binding {
		/* the configured account changed: never reuse the previous account's
		   token and never fall back to it */
		removeStoredPasswordSession()
		token = ""
	}
	if token != "" && !passwordTokenNearExpiry(token, now) {
		return token, nil
	}
	fresh, err := attemptPasswordSignInFor(cfg, token, now)
	if err == nil {
		return fresh, nil
	}
	if token != "" {
		if exp, ok := jwtExpiry(token); ok && now.Before(exp) {
			fmt.Printf("[auth] password sign-in refresh failed (%v); using the saved session token until it expires\n", err)
			return token, nil
		}
	}
	return "", err
}

// passwordRefreshToken is the runtime refresh for a password sign-in token:
// called when the token is refused or near expiry. It returns ("", nil) to
// wait when the backoff window is open or a token minted moments ago was
// refused again (which backs off instead of looping).
func passwordRefreshToken(cfg passwordSecretConfig, now, lastSignIn time.Time) (string, error) {
	return passwordRefreshTokenFor("", cfg, now, lastSignIn)
}

// passwordRefreshTokenFor is passwordRefreshToken keeping the running
// session's account: a refresh never replaces it with another account's token.
func passwordRefreshTokenFor(current string, cfg passwordSecretConfig, now, lastSignIn time.Time) (string, error) {
	if _, blocked := passwordSignInBlocked(now); blocked {
		return "", nil
	}
	if !lastSignIn.IsZero() && now.Sub(lastSignIn) < passwordRefreshCooldown {
		recordPasswordSignInFailure(now, 0)
		return "", nil
	}
	return attemptPasswordSignInFor(cfg, current, now)
}
