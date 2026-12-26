package main

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed index.html
var indexHTML string

type walletStats struct {
	PaidBytes   uint64 `json:"paid_bytes_provided"`
	UnpaidBytes uint64 `json:"unpaid_bytes_provided"`
	Error       *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type exportRecord struct {
	ID                string `json:"id"`
	UserID            string `json:"user_id"`
	NetworkName       string `json:"network_name"`
	PaidBytesProvided uint64 `json:"paid_bytes_provided"`
	UnpaidBytes       uint64 `json:"unpaid_bytes"`
	CreatedAt         string `json:"created_at"`
	UpdatedAt         string `json:"updated_at"`
}

type payoutRecord struct {
	PaymentID       string   `json:"payment_id"`
	TokenAmount     float64  `json:"token_amount"`
	PayoutByteCount int64    `json:"payout_byte_count"`
	PayoutNanoCents float64  `json:"payout_nano_cents"`
	PointsEarned    float64  `json:"points_earned"`
	ReliabilityPts  float64  `json:"reliability_points"`
	Completed       bool     `json:"completed"`
	Canceled        bool     `json:"canceled"`
	CreateTime      string   `json:"create_time"`
	CompleteTime    string   `json:"complete_time"`
	PaymentTime     string   `json:"payment_time"`
	TxHash          string   `json:"tx_hash"`
	WalletAddress   string   `json:"wallet_address"`
	Blockchain      string   `json:"blockchain"`
	TokenType       string   `json:"token_type"`
	EstimatedAmount *float64 `json:"estimated_amount,omitempty"`
	// AmountUnknown is set when the coordinator sent no token amount. It keeps
	// an unknown amount apart from a real zero.
	AmountUnknown bool `json:"-"`
}

// UnmarshalJSON records whether token_amount was present and not null.
func (p *payoutRecord) UnmarshalJSON(b []byte) error {
	type plain payoutRecord
	in := struct {
		*plain
		TokenAmount *float64 `json:"token_amount"`
	}{plain: (*plain)(p)}
	if err := json.Unmarshal(b, &in); err != nil {
		return err
	}
	p.TokenAmount, p.AmountUnknown = 0, in.TokenAmount == nil
	if in.TokenAmount != nil {
		p.TokenAmount = *in.TokenAmount
	}
	return nil
}

// MarshalJSON writes an unknown token amount as null.
func (p payoutRecord) MarshalJSON() ([]byte, error) {
	type plain payoutRecord
	out := struct {
		plain
		TokenAmount *float64 `json:"token_amount"`
	}{plain: plain(p), TokenAmount: p.knownAmount()}
	return json.Marshal(out)
}

func (p payoutRecord) knownAmount() *float64 {
	if p.AmountUnknown {
		return nil
	}
	v := p.TokenAmount
	return &v
}

// amountText formats the token amount for an alert.
func (p payoutRecord) amountText() string {
	if p.AmountUnknown {
		return "unknown"
	}
	return fmt.Sprintf("$%.2f", p.TokenAmount)
}

type accountResponse struct {
	AccountPayments []payoutRecord `json:"account_payments"`
	AccountPoints   []interface{}  `json:"account_points"`
	Error           *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type pointEntry struct {
	PointValue       int64  `json:"point_value"`
	AccountPaymentID string `json:"account_payment_id"`
	Event            string `json:"event"`
}

type pointsResponse struct {
	AccountPoints []pointEntry `json:"account_points"`
	Error         *struct {
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// statsFetchTimeout bounds a single stats fetch (it is httpClient's timeout).
// It doubles as the margin the poller keeps when retrying inside a window: a
// fetch started later than windowEnd - statsFetchTimeout could overrun the
// window it is sampling.
const statsFetchTimeout = 15 * time.Second

var (
	Version   = "dev"
	startTime = time.Now()

	payoutCache     []payoutRecord
	payoutCacheMu   sync.RWMutex
	payoutCacheTime time.Time
	/* when the fetch that produced payoutCache began: an older fetch that
	   lands later must not replace it */
	payoutCacheFetchAt time.Time
	payoutLastError    string
	payoutLastUpdate   string
	payoutLastPoints   float64

	httpClient = &http.Client{Timeout: statsFetchTimeout, CheckRedirect: noRedirect}
	cachedJWT  string

	// Payout notification dedup state, persisted to disk so a process
	// restart does not re-announce every historical payout as new.
	notifyStore       map[string]notifyRecord
	notifyStoreMu     sync.Mutex
	notifyStorePath   string
	notifyStoreSeeded bool
	notifyStoreDirty  bool
	notifySend        = sendDiscordNotification // test hook
	payoutSend        = deliverPayoutAlert      // test hook
)

type notifyRecord struct {
	TxHash    string `json:"tx_hash"`
	Completed bool   `json:"completed"`
}

func main() {
	flag.Parse()
	cmd := flag.Arg(0)

	// These commands must not migrate or open dashboard state.
	if cmd == "version" {
		fmt.Println(Version)
		return
	}
	if cmd == "update" {
		os.Exit(runSelfUpdate(flag.Args()[1:]))
	}

	migrateLegacyState()

	switch cmd {
	case "run":
		runPolling()
	case "serve":
		serveHTTP(flag.Arg(1))
	case "import":
		importJSON(flag.Arg(1))
	case "history":
		printHistory()
	case "extract-by-jwt":
		extractByJWT()
	case "setup":
		runSetup(flag.Args()[1:])
		return
	case "cleanup":
		cleanupDB()
	case "testwebhook":
		if code := runTestWebhook(discordWebhookURL(), os.Stdout, os.Stderr); code != 0 {
			os.Exit(code)
		}
	default:
		fmt.Println(`Usage:
  urwebdash run                    — start polling daemon
  urwebdash serve [port]          — start HTTP server (default :3001)
  urwebdash import <file.json>     — import wallet stats history from a JSON export
  urwebdash history                — print stored history
  urwebdash cleanup                — delete off-schedule wallet_stats entries for today
  urwebdash setup [--install-services] — configure token/webhook; --install-services installs systemd units (root)
  urwebdash update [--check]       — update the installed binary or check for a release
  urwebdash version                — print the installed version
  urwebdash extract-by-jwt         — read JSON on stdin, print its by_jwt value (installer helper)
  urwebdash testwebhook           — send a test Discord notification`)
	}
}

// stateDir returns the dedicated directory for URWebDash's own writable
// state (webhook, threshold, payout store, sqlite db). Defaults to
// $HOME/.urwebdash; override with URWEBDASH_HOME. Kept separate from the
// provider's ~/.urnetwork so the dashboard never writes into provider state.
func stateDir() string {
	if d := os.Getenv("URWEBDASH_HOME"); d != "" {
		return d
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".urwebdash")
}

// migrateLegacyState moves dashboard-owned files found in the legacy
// locations (the old ~/.urnetwork default, an intermediate
// stateDir()/.urnetwork layout, and the pre-v0.0.14 Docker root — the parent
// of stateDir, e.g. /data when stateDir is /data/.urwebdash) into the
// dedicated state dir. Only known dashboard files are moved; provider files
// (jwt, .client_jwts*, proxy*, provider_state*, ...) are never touched.
// Idempotent — only moves when the target is absent, so upgrades and re-runs
// are safe.
//
// The stats DB is not moved here. It is MERGED by salvageLegacyStatsDB, which
// works even when STATS_DB is set explicitly (always true in Docker) and
// preserves any rows the upgraded poller has already written into the new DB.
func migrateLegacyState() {
	st := stateDir()
	if err := os.MkdirAll(st, 0700); err != nil {
		return
	}
	home, _ := os.UserHomeDir()
	candidates := []string{
		filepath.Join(home, ".urnetwork"),
		filepath.Join(st, ".urnetwork"),
		filepath.Dir(st), // Docker pre-v0.0.14 root (e.g. /data)
	}
	files := []string{"discord_webhook", "spike_threshold", "webhook_style", "payout_notified.json"}
	for _, src := range candidates {
		for _, f := range files {
			sp := filepath.Join(src, f)
			tp := filepath.Join(st, f)
			if fi, err := os.Lstat(sp); err != nil || fi.IsDir() {
				continue
			}
			if _, err := os.Lstat(tp); err == nil {
				continue // target already present — keep it
			}
			if err := os.Rename(sp, tp); err == nil {
				fmt.Printf("[config] migrated %s -> %s\n", sp, tp)
			}
		}
	}
	salvageLegacyStatsDB(home, st)
}

// salvageLegacyStatsDB merges wallet_stats history from any legacy DB into the
// live stats DB. It is the safety net for the v0.0.14 "dedicated state dir"
// change, which relocated STATS_DB (e.g. /data/wallet_stats.db ->
// /data/.urwebdash/wallet_stats.db in Docker) but never migrated the actual
// file — so an upgraded install that had polled for a while still held its
// history in the old location, apparently "wiped".
//
// A merge is used instead of a move because the new DB may already contain
// rows written by the upgraded poller; INSERT OR IGNORE on the UNIQUE
// created_at column unions both sets and keeps the newer data. It is
// idempotent (re-runs insert nothing new) and never touches provider files.
func salvageLegacyStatsDB(home, st string) {
	// Sentinel: once a legacy DB has been folded in, don't rescan it on every
	// boot — the old file stays as a backup, but re-merging it each startup is
	// wasted work (thousands of rows × both run+serve processes).
	sentinel := filepath.Join(st, ".wallet_stats_salvaged")
	if _, err := os.Stat(sentinel); err == nil {
		return
	}
	target := filepath.Clean(dbPath())
	legacy := []string{
		filepath.Join(home, ".urnetwork", "wallet_stats.db"),
		filepath.Join(st, ".urnetwork", "wallet_stats.db"),
		filepath.Join(filepath.Dir(st), "wallet_stats.db"), // Docker pre-v0.0.14
	}
	// Skip target setup entirely when there is no legacy candidate to read.
	var targetFI os.FileInfo
	targetFI, _ = os.Stat(target)
	hasCandidate := false
	for _, p := range legacy {
		if filepath.Clean(p) == target {
			continue
		}
		fi, err := os.Stat(p)
		if err != nil {
			// Only a missing file (or directory) means "not a candidate."
			// A permission/I-O error means there MAY be legacy history we
			// cannot read — surface it so the merge loop logs and retries.
			if !errors.Is(err, fs.ErrNotExist) {
				fmt.Printf("[config] salvage candidate %s stat error: %v\n", p, err)
				hasCandidate = true
			}
			continue
		}
		if fi.IsDir() {
			continue
		}
		if targetFI != nil && os.SameFile(fi, targetFI) {
			continue // legacy path aliases the target via symlink — self-merge guard
		}
		hasCandidate = true
		break
	}
	if !hasCandidate {
		return
	}

	dst, err := openDB()
	if err != nil {
		fmt.Printf("[config] salvage skipped: open target db: %v\n", err)
		return
	}
	defer dst.Close()
	recovered, failed := 0, 0
	for _, p := range legacy {
		if filepath.Clean(p) == target {
			continue
		}
		fi, err := os.Stat(p)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				fmt.Printf("[config] salvage %s stat error: %v\n", p, err)
				failed++ // unknown state — do not write the sentinel
			}
			continue
		}
		if fi.IsDir() {
			continue
		}
		if targetFI != nil && os.SameFile(fi, targetFI) {
			continue
		}
		n, err := mergeLegacyStats(p, dst)
		if err != nil {
			fmt.Printf("[config] salvage %s skipped: %v\n", p, err)
			if !errors.Is(err, errLegacyStatsNotMergeable) {
				failed++ // retryable — do not write the sentinel yet
			}
			continue
		}
		if n > 0 {
			recovered += n
			fmt.Printf("[config] recovered %d stats rows from legacy db %s\n", n, p)
		}
	}
	// Write the sentinel only when nothing retryable is left: a permanently
	// unmergeable candidate (no wallet_stats table) or an empty legacy DB is
	// not going to change, but a transient failure must be retried next boot.
	if failed == 0 {
		if err := os.WriteFile(sentinel, []byte(time.Now().UTC().Format(time.RFC3339)), 0600); err != nil {
			fmt.Printf("[config] salvage done but could not write sentinel %v: %v\n", sentinel, err)
		}
	}
}

var errLegacyStatsNotMergeable = errors.New("legacy stats database is not mergeable (no wallet_stats table)")

// mergeLegacyStats reads wallet_stats rows from the legacy read-only DB and
// inserts them into dst, ignoring any whose created_at already exists there.
// Returns the number of rows actually inserted. Rows are read in created_at
// order so that AUTOINCREMENT ids stay roughly chronological, and the source
// is opened with an absolute path (a relative one would break the file: URI,
// which parses the first path segment as an authority). The source is never
// modified (mode=ro); only the target is written, transactionally.
func mergeLegacyStats(path string, dst *sql.DB) (int, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return 0, err
	}
	dsn := (&url.URL{Scheme: "file", Path: abs, RawQuery: "mode=ro"}).String()
	src, err := sql.Open("sqlite", dsn)
	if err != nil {
		return 0, err
	}
	defer src.Close()

	var hasTable int
	if err := src.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='wallet_stats'`).Scan(&hasTable); err != nil {
		return 0, err
	}
	if hasTable == 0 {
		return 0, errLegacyStatsNotMergeable
	}
	var total int
	if err := src.QueryRow(`SELECT COUNT(*) FROM wallet_stats`).Scan(&total); err != nil {
		return 0, err
	}
	if total == 0 {
		return 0, nil
	}

	tx, err := dst.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() // no-op after a successful Commit

	stmt, err := tx.Prepare(`INSERT INTO wallet_stats(user_id, network_name, paid_bytes, unpaid_bytes, created_at, updated_at)
		SELECT ?,?,?,?,?,?
		WHERE NOT EXISTS (SELECT 1 FROM wallet_stats WHERE created_at = ?)`)
	if err != nil {
		return 0, err
	}
	defer stmt.Close()

	rows, err := src.Query(`SELECT user_id, network_name, paid_bytes, unpaid_bytes, created_at, updated_at FROM wallet_stats ORDER BY created_at ASC`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	merged := 0
	for rows.Next() {
		var uid, name, ca, ua string
		var pb, ub int64
		if err := rows.Scan(&uid, &name, &pb, &ub, &ca, &ua); err != nil {
			return 0, err
		}
		res, err := stmt.Exec(uid, name, pb, ub, ca, ua, ca)
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			merged++
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return merged, nil
}

func dbPath() string {
	if p := os.Getenv("STATS_DB"); p != "" {
		return p
	}
	return filepath.Join(stateDir(), "wallet_stats.db")
}

func dbDSN() string {
	// Apply busy_timeout on EVERY pooled connection. A db.Exec("PRAGMA
	// busy_timeout") only configures whichever connection happened to run
	// it; the pool can open others that still return SQLITE_BUSY. The
	// _pragma DSN parameter is applied to each newly opened connection.
	// journal_mode=WAL is NOT put here: it is a persistent file property
	// stored in the database header, so the init loop sets it once.
	//
	// Build the path as a percent-encoded file: URI so a literal '?' or '#'
	// in STATS_DB cannot split the DSN and silently drop the _pragma.
	u := url.URL{Scheme: "file", Path: dbPath()}
	q := url.Values{}
	q.Set("_pragma", "busy_timeout(5000)")
	u.RawQuery = q.Encode()
	return u.String()
}

func jwtPath() string {
	if p := os.Getenv("JWT_PATH"); p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".urnetwork", "jwt")
}

func openDB() (*sql.DB, error) {
	db, err := sql.Open("sqlite", dbDSN())
	if err != nil {
		return nil, fmt.Errorf("open db: %w", err)
	}
	for _, stmt := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA synchronous=NORMAL",
		`CREATE TABLE IF NOT EXISTS wallet_stats (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id TEXT NOT NULL DEFAULT '',
			network_name TEXT NOT NULL DEFAULT '',
			paid_bytes INTEGER NOT NULL DEFAULT 0,
			unpaid_bytes INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL UNIQUE,
			updated_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_stats_time ON wallet_stats(created_at)`,
		`CREATE TABLE IF NOT EXISTS payout_stats (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			token_amount REAL NOT NULL DEFAULT 0,
			payout_byte_count INTEGER NOT NULL DEFAULT 0,
			completed INTEGER NOT NULL DEFAULT 0,
			canceled INTEGER NOT NULL DEFAULT 0,
			created_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_payout_time ON payout_stats(created_at)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			return nil, fmt.Errorf("init: %w", err)
		}
	}
	if err := ensureEpochSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	if err := ensurePriceArchiveSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	if err := ensureTradeFlowSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	if err := ensureTaoPriceSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	if err := ensureReliabilitySchema(db); err != nil {
		db.Close()
		return nil, err
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(5 * time.Minute)
	return db, nil
}

// noRedirect stops a coordinator API client from following a redirect, so the
// bearer token is never sent to a URL or scheme the API host points at.
func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// readJWT returns the credential to send to the URnetwork API: a session JWT,
// a long-lived account API key, or a session token obtained by password
// sign-in. URNETWORK_API_KEY wins when set, then URNETWORK_API_KEY_FILE, then
// the password secret files, then the dashboard-owned API key file, then the
// credential file (JWT_PATH or ~/.urnetwork/jwt), which may also hold an API
// key. A set secret-file variable is never ignored: a broken file is an error
// with no fallback to another credential.
func readJWT() (string, error) {
	if cachedJWT != "" {
		return cachedJWT, nil
	}
	passwordCfg, passwordSet, err := passwordSecretConfigFromEnv()
	if err != nil {
		return "", err
	}
	if key := strings.TrimSpace(os.Getenv("URNETWORK_API_KEY")); key != "" {
		if !validAPIKey(key) {
			return "", fmt.Errorf("URNETWORK_API_KEY is not a valid API key (expected urn_ followed by 52 letters or digits)")
		}
		cachedJWT = key
		liveToken.start(cachedJWT)
		return cachedJWT, nil
	}
	if key, set, err := readAPIKeyFileSecret(); err != nil {
		return "", err
	} else if set {
		cachedJWT = key
		liveToken.start(cachedJWT)
		return cachedJWT, nil
	}
	if passwordSet {
		token, legacy, err := passwordCredential(passwordCfg, passwordNow())
		if err != nil {
			return "", err
		}
		cachedJWT = token
		liveToken.startPassword(cachedJWT, legacy, passwordCfg)
		return cachedJWT, nil
	}
	if b, err := os.ReadFile(apiKeyPath()); err == nil {
		if key := strings.TrimSpace(string(b)); key != "" {
			if !validAPIKey(key) {
				return "", fmt.Errorf("API key in %s is not valid (expected urn_ followed by 52 letters or digits)", apiKeyPath())
			}
			cachedJWT = key
			liveToken.start(cachedJWT)
			return cachedJWT, nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("read API key %s: %w", apiKeyPath(), err)
	}
	b, err := os.ReadFile(jwtPath())
	if err != nil {
		return "", fmt.Errorf("read jwt: %w", err)
	}
	credential := strings.TrimSpace(string(b))
	if isAPIKeyCredential(credential) && !validAPIKey(credential) {
		return "", fmt.Errorf("API key in %s is not valid (expected urn_ followed by 52 letters or digits)", jwtPath())
	}
	cachedJWT = credential
	liveToken.start(cachedJWT)
	return cachedJWT, nil
}

func networkNameFromJWT(token string) string {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		NetworkName string `json:"network_name"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return ""
	}
	return claims.NetworkName
}

func fetchStats(token string) (*walletStats, error) {
	rawURL := "https://api.bringyour.com/transfer/stats"
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return nil, err
	}
	bearer := bearerToken(token)
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "*/*")

	start := time.Now()
	resp, err := httpClient.Do(req)
	dur := time.Since(start)
	if err != nil {
		sourceTelemetry.record("rest:urnetwork", sanitizeHost(rawURL), "api", dur, err, time.Now())
		return nil, fmt.Errorf("http: %w", err)
	}
	defer resp.Body.Close()
	noteAuthRefused(bearer, resp.StatusCode)
	if resp.StatusCode != 200 {
		/* never relay an arbitrary response body: it can echo request data */
		herr := fmt.Errorf("API %d", resp.StatusCode)
		sourceTelemetry.record("rest:urnetwork", sanitizeHost(rawURL), "api", dur, herr, time.Now())
		return nil, herr
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		sourceTelemetry.record("rest:urnetwork", sanitizeHost(rawURL), "api", dur, err, time.Now())
		return nil, fmt.Errorf("read body: %w", err)
	}

	var s walletStats
	if err := json.Unmarshal(body, &s); err != nil {
		sourceTelemetry.record("rest:urnetwork", sanitizeHost(rawURL), "api", dur, err, time.Now())
		return nil, fmt.Errorf("parse: %w", err)
	}
	sourceTelemetry.record("rest:urnetwork", sanitizeHost(rawURL), "api", dur, nil, time.Now())
	return &s, nil
}

// fetchStatsForWindow fetches the current sample, retrying until it succeeds
// or until no further attempt fits inside the window. The window deadline,
// not a fixed attempt count, is the retry budget: the stats API flaps for
// seconds to minutes during backend incidents, and the old three-attempt
// burst (~20s) lost the whole window whenever the API was still down when it
// gave up. Each attempt can take up to statsFetchTimeout, so retries stop
// with enough of the window left for one last full attempt. now and sleep
// are injectable for tests.
func fetchStatsForWindow(token string, windowEnd time.Time, interval time.Duration, fetch func(string) (*walletStats, error), now func() time.Time, sleep func(time.Duration)) (*walletStats, int, error) {
	giveUpAt := windowEnd.Add(-statsFetchTimeout)
	backoff := 5 * time.Second
	maxBackoff := maxFetchBackoff(interval)
	for attempts := 1; ; attempts++ {
		stats, err := fetch(token)
		if err == nil {
			return stats, attempts, nil
		}
		fmt.Printf("[stats] fetch error (attempt %d): %v\n", attempts, err)
		t := now()
		if !t.Before(giveUpAt) {
			return nil, attempts, err
		}
		nap := backoff
		if rem := giveUpAt.Sub(t); nap > rem {
			nap = rem
		}
		sleep(nap)
		if !now().Before(windowEnd) {
			// A pathological wake overshot the whole window; an attempt now
			// would start after the window it would be stamped with has
			// ended. A mild overshoot past the give-up instant still gets its
			// attempt: the counters are cumulative and that late retry is
			// exactly what salvages a flap clearing in the last minute.
			return nil, attempts, err
		}
		backoff *= 3
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

// maxFetchBackoff caps the pause between retries at a quarter of the poll
// interval, bounded to 60s, so the retry ladder stays proportionate whether
// the interval is 15m or a short custom value.
func maxFetchBackoff(interval time.Duration) time.Duration {
	max := interval / 4
	if max > 60*time.Second {
		max = 60 * time.Second
	}
	if max < 5*time.Second {
		max = 5 * time.Second
	}
	return max
}

// pollGapNotice tracks consecutive skipped windows and emits one "gap
// started" message and one "recovered" message per gap, so a stats-API
// outage is visible in Discord without one message per lost window. State
// is in-memory: a poller restart mid-gap begins a fresh cycle.
type pollGapNotice struct {
	active  bool
	first   time.Time // window of the first skipped sample
	last    time.Time // most recent window counted into the gap
	skipped int
}

// skippedWindow records a skipped sample. It returns the alert only for the
// window that starts a gap; later skips just update the count. A repeat of
// the same window (the startup poll and the first loop iteration can both
// target one window) counts once.
func (g *pollGapNotice) skippedWindow(windowStart time.Time, attempts int, lastErr error) string {
	if g.active {
		if windowStart.Equal(g.last) {
			return ""
		}
		g.last = windowStart
		g.skipped++
		return ""
	}
	g.active = true
	g.first = windowStart
	g.last = windowStart
	g.skipped = 1
	return fmt.Sprintf("🕳️ **Poll gap started**\nwindow %sZ skipped after %d attempts: %s",
		windowStart.Format("15:04"), attempts, shortErr(lastErr))
}

// storedWindow records a successful sample. It returns the recovery alert
// when this success ends a gap, naming the lost span.
func (g *pollGapNotice) storedWindow(windowStart time.Time, interval time.Duration) string {
	if !g.active {
		return ""
	}
	first, skipped := g.first, g.skipped
	g.active, g.skipped = false, 0
	where := first.Format("15:04") + "Z"
	if skipped > 1 {
		where = fmt.Sprintf("%sZ to %sZ", first.Format("15:04"), windowStart.Add(-interval).Format("15:04"))
	}
	noun := "windows"
	if skipped == 1 {
		noun = "window"
	}
	return fmt.Sprintf("✅ **Polling recovered**\n%d %s skipped (%s, gap %s); polling resumed at %sZ",
		skipped, noun, where, spanLabel(windowStart.Sub(first)), windowStart.Format("15:04"))
}

// shortErr trims an error string for a one-line notification.
func shortErr(err error) string {
	if err == nil {
		return "unknown error"
	}
	s := err.Error()
	if len(s) > 120 {
		s = s[:120] + "..."
	}
	return s
}

func fetchPayouts(token string) (*accountResponse, error) {
	rawURL := "https://api.bringyour.com/account/payments"
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return nil, err
	}
	bearer := bearerToken(token)
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "*/*")

	start := time.Now()
	resp, err := httpClient.Do(req)
	dur := time.Since(start)
	if err != nil {
		sourceTelemetry.record("rest:urnetwork", sanitizeHost(rawURL), "api", dur, err, time.Now())
		return nil, fmt.Errorf("http: %w", err)
	}
	defer resp.Body.Close()
	noteAuthRefused(bearer, resp.StatusCode)
	if resp.StatusCode != 200 {
		/* never relay an arbitrary response body: it can echo request data */
		herr := fmt.Errorf("API %d", resp.StatusCode)
		sourceTelemetry.record("rest:urnetwork", sanitizeHost(rawURL), "api", dur, herr, time.Now())
		return nil, herr
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		sourceTelemetry.record("rest:urnetwork", sanitizeHost(rawURL), "api", dur, err, time.Now())
		return nil, fmt.Errorf("read body: %w", err)
	}

	var r accountResponse
	if err := json.Unmarshal(body, &r); err != nil {
		sourceTelemetry.record("rest:urnetwork", sanitizeHost(rawURL), "api", dur, err, time.Now())
		return nil, fmt.Errorf("parse: %w", err)
	}
	sourceTelemetry.record("rest:urnetwork", sanitizeHost(rawURL), "api", dur, nil, time.Now())
	return &r, nil
}

func fetchPoints(token string) ([]pointEntry, error) {
	rawURL := "https://api.bringyour.com/account/points"
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return nil, err
	}
	bearer := bearerToken(token)
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "*/*")

	start := time.Now()
	resp, err := httpClient.Do(req)
	dur := time.Since(start)
	if err != nil {
		sourceTelemetry.record("rest:urnetwork", sanitizeHost(rawURL), "api", dur, err, time.Now())
		return nil, fmt.Errorf("http: %w", err)
	}
	defer resp.Body.Close()
	noteAuthRefused(bearer, resp.StatusCode)
	if resp.StatusCode != 200 {
		/* never relay an arbitrary response body: it can echo request data */
		herr := fmt.Errorf("API %d", resp.StatusCode)
		sourceTelemetry.record("rest:urnetwork", sanitizeHost(rawURL), "api", dur, herr, time.Now())
		return nil, herr
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		sourceTelemetry.record("rest:urnetwork", sanitizeHost(rawURL), "api", dur, err, time.Now())
		return nil, fmt.Errorf("read body: %w", err)
	}

	var r pointsResponse
	if err := json.Unmarshal(body, &r); err != nil {
		sourceTelemetry.record("rest:urnetwork", sanitizeHost(rawURL), "api", dur, err, time.Now())
		return nil, fmt.Errorf("parse: %w", err)
	}

	sourceTelemetry.record("rest:urnetwork", sanitizeHost(rawURL), "api", dur, nil, time.Now())
	return r.AccountPoints, nil
}

// settlementFee estimates the typical wallet/transfer fee applied when a
// payment settles: the median gap between the gross amount the network booked
// (payout_nano_cents) and the tokens that actually landed (token_amount),
// sampled over the most recent settled payments. Only recent payments are
// sampled because the fee has changed over time; the median keeps a one-off
// outlier from skewing the estimate.
func settlementFee(payments []payoutRecord) float64 {
	const feeSampleSize = 10

	type sample struct {
		t   time.Time
		fee float64
	}
	var samples []sample
	for _, p := range payments {
		if !p.Completed || p.Canceled || p.TokenAmount <= 0 || p.PayoutNanoCents <= 0 || p.PaymentTime == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, p.PaymentTime)
		if err != nil {
			continue
		}
		samples = append(samples, sample{t: t, fee: p.PayoutNanoCents/1e9 - p.TokenAmount})
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i].t.After(samples[j].t) })
	if len(samples) > feeSampleSize {
		samples = samples[:feeSampleSize]
	}

	var fees []float64
	for _, s := range samples {
		if s.fee >= 0 {
			fees = append(fees, s.fee)
		}
	}
	if len(fees) == 0 {
		return 0
	}
	sort.Float64s(fees)
	return fees[len(fees)/2]
}

// estimateFor returns the estimated settlement amount for a payment that has
// not been paid yet: the gross booked amount minus the typical fee. Returns
// nil when the payment already has a token amount or no booked amount exists.
func estimateFor(p payoutRecord, fee float64) *float64 {
	if p.Completed || p.Canceled || p.TokenAmount > 0 || p.PayoutNanoCents <= 0 {
		return nil
	}
	est := p.PayoutNanoCents/1e9 - fee
	if est < 0 {
		est = 0
	}
	return &est
}

// enrichPayoutEstimates stamps each unpaid payment with its estimated amount
// and returns the total estimated value of all pending payments.
func enrichPayoutEstimates(payments []payoutRecord) float64 {
	fee := settlementFee(payments)
	var total float64
	for i := range payments {
		if est := estimateFor(payments[i], fee); est != nil {
			payments[i].EstimatedAmount = est
			total += *est
		}
	}
	return total
}

func runPolling() {
	syncEnvConfigToVolume()

	token, err := readJWT()
	if err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: %v\n", err)
		os.Exit(1)
	}

	/* the page is rendered on the server and makes no client fetch, so the
	   payout cache has to be kept warm by the process itself. This runs in the
	   background: a slow upstream prime must never delay the first stats poll
	   past its window boundary, because that window is then lost for good. */
	startPayoutPrimer(token, true)

	/* the page reads the price cache without ever starting a fetch, so it has to
	   be warm before the first visitor or the market strip renders as dashes */
	go func() {
		defer logPanic("price warm-up")
		if doc, _, perr := cachedPrice(); perr != nil {
			fmt.Printf("[price] initial fetch failed: %v\n", perr)
		} else {
			fmt.Printf("[price] warm: alpha $%.4f\n", doc.AlphaUSD)
		}
	}()
	go keepRunning("price refresh", func() {
		t := time.NewTicker(10 * time.Minute)
		defer t.Stop()
		for range t.C {
			if _, _, err := cachedPrice(); err != nil {
				fmt.Printf("[price] refresh failed: %v\n", err)
			}
		}
	})

	db, err := openDB()
	if err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	interval := statsInterval()

	fmt.Printf("[stats] polling every %s | db=%s\n", interval, dbPath())

	var gap pollGapNotice

	// reconcileGap ends an active poll gap once a window is recorded by any
	// writer, so a manual refresh winning the race still reports the recovery
	// the poller would have reported itself.
	reconcileGap := func(windowStart time.Time) {
		if msg := gap.storedWindow(windowStart, interval); msg != "" {
			notifySend(msg)
		}
	}

	update := func() time.Time {
		now := time.Now().UTC()

		// Record at most one sample per interval window. Do NOT gate on the
		// wall-clock minute: a fixed tick phase can land a moment before the
		// boundary, and a silent skip there then repeats on every later tick
		// with the same phase — a poller that stays up but never polls again
		// until it is restarted. Return the window this call targeted so the
		// loop can tell whether a boundary slid past during the fetch.
		windowStart, windowEnd := pollWindow(now, interval)
		var existingID int64
		db.QueryRow("SELECT id FROM wallet_stats WHERE created_at >= ? AND created_at < ? LIMIT 1",
			windowStart.Format(time.RFC3339),
			windowEnd.Format(time.RFC3339),
		).Scan(&existingID)
		if existingID != 0 {
			reconcileGap(windowStart)
			return windowStart
		}

		// Retry inside the window: a transient API flap (seconds to minutes)
		// must not cost the whole sample the way the old ~20s burst did.
		stats, attempts, err := fetchStatsForWindow(token, windowEnd, interval, fetchStats, time.Now, time.Sleep)
		if err != nil {
			fmt.Printf("[stats] window %s skipped after %d attempts: %v\n", windowStart.Format("15:04"), attempts, err)
			if msg := gap.skippedWindow(windowStart, attempts, err); msg != "" {
				notifySend(msg)
			}
			return windowStart
		}
		if attempts > 1 {
			fmt.Printf("[stats] window %s fetched on attempt %d\n", windowStart.Format("15:04"), attempts)
		}
		// The fetch can retry for minutes; record and spike-check the
		// completion time, not the pre-retry time. created_at stays at the
		// window boundary.
		completedAt := time.Now().UTC()

		// Stamp the row at the WINDOW boundary, not the poll instant. That
		// keeps every valid sample on the interval grid (cleanupDB and manual
		// refresh rely on it) and makes two boxes polling the same account write
		// identical timestamps, so a backup -> primary merge dedupes on
		// created_at cleanly.
		windowStr := windowStart.Format(time.RFC3339)
		res, err := db.Exec(
			"INSERT OR IGNORE INTO wallet_stats(paid_bytes, unpaid_bytes, created_at, updated_at) VALUES(?, ?, ?, ?)",
			int64(stats.PaidBytes), int64(stats.UnpaidBytes), windowStr, completedAt.Format(time.RFC3339),
		)
		if err != nil {
			fmt.Printf("[stats] insert error: %v\n", err)
			if msg := gap.skippedWindow(windowStart, attempts, err); msg != "" {
				notifySend(msg)
			}
			return windowStart
		}
		if n, _ := res.RowsAffected(); n == 0 {
			// A concurrent writer (manual refresh) recorded this window first;
			// its sample already went through the spike check.
			fmt.Printf("[stats] window %s already recorded\n", windowStart.Format("15:04"))
			reconcileGap(windowStart)
			return windowStart
		}
		fmt.Printf("[stats] stored: paid=%d unpaid=%d window=%s\n", stats.PaidBytes, stats.UnpaidBytes, windowStr)

		reconcileGap(windowStart)
		return windowStart
	}

	// The served-byte figures are fetched on their own schedule, one poll per
	// window, so a slow request there can never push the stats poll past the
	// boundary of its window.
	go keepRunning("served poll", func() {
		pollForever("[served] poll", func() error { return pollServed(db, token) }, func(now time.Time) time.Time {
			_, next := pollWindow(now, interval)
			return next
		})
	})

	// The network reliability window is saved on its own timer. It lives in the
	// poller so a poller-only install keeps the history too; `serve` only reads.
	go keepRunning("reliability poll", func() { runReliabilityPoller(db, token) })

	// Immediate first poll so the dashboard has data right away.
	update()

	// Poll loop. Record the current window, then sleep until the next one
	// starts and record that, repeating. The boundary is recomputed every
	// iteration so a clock adjustment (e.g. the NTP sync right after boot) is
	// absorbed on the next pass instead of leaving the phase permanently
	// off-grid. If a fetch overlaps a boundary — the window it was recording
	// ended mid-call — the now-current window is recorded immediately so a
	// window is never skipped.
	for {
		recorded := update()
		if curStart, _ := pollWindow(time.Now().UTC(), interval); curStart.After(recorded) {
			update() // a boundary passed while fetching; catch the new window
		}
		_, next := pollWindow(time.Now().UTC(), interval)
		sleepDur := time.Until(next)
		if sleepDur < 0 {
			sleepDur = 0
		}
		fmt.Printf("[stats] next poll at %s (in %v)\n", next.Format("15:04:05"), sleepDur.Round(time.Second))
		sleepUntil(next)
	}
}

func importJSON(path string) {
	if path == "" {
		fmt.Fprintln(os.Stderr, "usage: urwebdash import <file.json>")
		os.Exit(1)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read: %v\n", err)
		os.Exit(1)
	}

	var records []exportRecord
	if err := json.Unmarshal(data, &records); err != nil {
		var wrapper struct {
			Content string `json:"content"`
		}
		if err2 := json.Unmarshal(data, &wrapper); err2 != nil || wrapper.Content == "" {
			fmt.Fprintf(os.Stderr, "parse: %v\n", err)
			os.Exit(1)
		}
		if err := json.Unmarshal([]byte(wrapper.Content), &records); err != nil {
			fmt.Fprintf(os.Stderr, "parse wrapped: %v\n", err)
			os.Exit(1)
		}
	}

	db, err := openDB()
	if err != nil {
		fmt.Fprintf(os.Stderr, "db: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	sort.Slice(records, func(i, j int) bool {
		return records[i].CreatedAt < records[j].CreatedAt
	})

	imported := 0
	for _, r := range records {
		res, err := db.Exec(
			"INSERT OR IGNORE INTO wallet_stats(user_id, network_name, paid_bytes, unpaid_bytes, created_at, updated_at) VALUES(?, ?, ?, ?, ?, ?)",
			r.UserID, r.NetworkName, int64(r.PaidBytesProvided), int64(r.UnpaidBytes), r.CreatedAt, r.UpdatedAt,
		)
		if err != nil {
			fmt.Fprintf(os.Stderr, "insert %s: %v\n", r.CreatedAt, err)
			continue
		}
		n, _ := res.RowsAffected()
		if n > 0 {
			imported++
		}
	}
	fmt.Printf("imported %d records\n", imported)
}

func printHistory() {
	db, err := openDB()
	if err != nil {
		fmt.Fprintf(os.Stderr, "db: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	rows, err := db.Query("SELECT id, user_id, network_name, paid_bytes, unpaid_bytes, created_at FROM wallet_stats ORDER BY created_at ASC")
	if err != nil {
		fmt.Fprintf(os.Stderr, "query: %v\n", err)
		os.Exit(1)
	}
	defer rows.Close()

	fmt.Printf("%-6s %-24s %12s %12s  %s\n", "ID", "Time (UTC)", "Paid", "Unpaid", "Delta")
	var prevPaid, prevUnpaid int64
	count := 0
	for rows.Next() {
		var id int64
		var uid, net, ts string
		var paid, unpaid int64
		if err := rows.Scan(&id, &uid, &net, &paid, &unpaid, &ts); err != nil {
			continue
		}
		if count > 0 {
			dpaid := paid - prevPaid
			dunpaid := unpaid - prevUnpaid
			fmt.Printf("%-6d %-24s %12d %12d  paid=%+d unpaid=%+d\n", id, ts, paid, unpaid, dpaid, dunpaid)
		} else {
			fmt.Printf("%-6d %-24s %12d %12d  (baseline)\n", id, ts, paid, unpaid)
		}
		prevPaid, prevUnpaid = paid, unpaid
		count++
	}
	fmt.Printf("\n%d entries\n", count)
}

func cleanupDB() {
	db, err := openDB()
	if err != nil {
		fmt.Fprintf(os.Stderr, "db: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	// Rows are now stamped AT a window boundary of statsInterval() (see
	// runPolling/handleRefresh), so every valid sample lives on the interval
	// grid. Delete today's rows that are NOT on that grid (strays from imports/
	// edits) while preserving every valid window sample. The grid test is
	// epoch-aligned (epoch seconds % interval seconds == 0), which matches
	// pollWindow's Truncate exactly for any interval.
	ivSec := int64(statsInterval().Seconds())
	if ivSec < 1 {
		ivSec = 1
	}

	// The grid the poller used before the default became one hour is still a
	// valid grid: those rows are history, not strays. A row is kept when it
	// sits on the configured grid or on the 15-minute grid.
	const legacyGridSec = 15 * 60

	today := time.Now().UTC().Format("2006-01-02")
	res, err := db.Exec(
		"DELETE FROM wallet_stats WHERE created_at >= ? AND created_at < ? AND (CAST(strftime('%s', created_at) AS INTEGER) % ? != 0) AND (CAST(strftime('%s', created_at) AS INTEGER) % ? != 0)",
		today+"T00:00:00Z",
		today+"T24:00:00Z",
		ivSec,
		legacyGridSec,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cleanup: %v\n", err)
		os.Exit(1)
	}
	n, _ := res.RowsAffected()
	fmt.Printf("cleaned %d off-schedule entries from %s\n", n, today)
}

// --- HTTP Server ---

func serveHTTP(port string) {
	updates := newUpdateChecker(Version, updateEnabled(), updateURL())
	updates.start()
	if port == "" {
		port = "3001"
	}

	syncEnvConfigToVolume()

	token, err := readJWT()
	if err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: %v\n", err)
		os.Exit(1)
	}

	db, err := openDB()
	if err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: %v\n", err)
		os.Exit(1)
	}
	defer db.Close()

	/* the page renders on the server from caches and never starts a fetch for
	   payouts or price, so both are warmed before the listener opens; without
	   this the payout table and the market strip paint empty on a cold start.
	   The wait is bounded: with the upstreams down, the page still opens and
	   shows the stored figures while the fetches go on in the background */
	chainDB = db
	warmWithin(startupWarmWait, func() {
		if _, perr := primePayoutCache(token); perr != nil {
			fmt.Printf("[payout] startup prime failed: %v\n", perr)
			return
		}
		payoutCacheMu.RLock()
		fmt.Printf("[payout] startup prime: %d payments\n", len(payoutCache))
		payoutCacheMu.RUnlock()
	}, func() {
		/* every quote is also a point on the price chart, so it is stored as it is
		   fetched rather than sampled on a second timer that could drift apart */
		if doc, _, perr := cachedPrice(); perr != nil {
			fmt.Printf("[price] startup fetch failed: %v\n", perr)
		} else {
			fmt.Printf("[price] startup warm: alpha $%.4f\n", doc.AlphaUSD)
		}
	}, func() {
		/* an API key is opaque and does not carry the network name; resolve it
		   once here so the first page render has it. Bounded by startupWarmWait
		   like the other startup work. */
		prefetchAPIKeyIdentity(token)
	})
	startPayoutPrimer(token, false)
	/* keep live quotes moving on the warm pooled sockets, faster while the
	   visible Markets page sends heartbeats */
	go keepRunning("live price", runLivePricePoll)
	if marketCapEnabled() {
		/* the pool document is the only source of the supply figures */
		go keepRunning("market cap", runMarketCapRefresh)
	}
	if chainSamplingEnabled(chainDB) {
		/* the sampler only runs while this process does: fill what a restart
		   and an upgrade left out, from the chain's own past state */
		go keepRunning("chain backfill", func() {
			runChainBackfillLoop(chainDB, time.Now, func(f string, a ...any) { fmt.Printf(f, a...) })
		})
	}

	mux := http.NewServeMux()
	mirror := newMirrorServer()
	mux.HandleFunc("/api/update", updates.handle)
	mux.HandleFunc("/api/wallet-stats", handleWalletStats(db))
	mux.HandleFunc("/api/wallet-summary", handleWalletSummary(db))
	mux.HandleFunc("/api/payout-stats", handlePayoutStats(token))
	mux.HandleFunc("/api/refresh", handleRefresh(token, db))
	mux.HandleFunc("/api/refresh-payout", handleRefreshPayout(token))
	mux.HandleFunc("/api/status", handleStatus)
	mux.HandleFunc("/api/network", handleNetworkName(token))
	mux.HandleFunc("/api/webhook", handleWebhook)
	mux.HandleFunc("/api/webhook-test", handleWebhookTest)
	mux.HandleFunc("/api/spike-threshold", handleSpikeThreshold)
	mux.HandleFunc("/api/webhook-style", handleWebhookStyle)
	mux.HandleFunc("/api/epochs", handleEpochs(db, token))
	mux.HandleFunc("/api/pending-payout", handlePendingPayout(token))
	leaderboard := newLeaderboardClient(coordBaseURL, token)
	mux.HandleFunc("/api/leaderboard/protocol", leaderboard.handler("protocol"))
	mux.HandleFunc("/api/leaderboard/protocol/me", leaderboard.handler("me"))
	mux.HandleFunc("/api/leaderboard/head", leaderboard.handler("head"))
	mux.HandleFunc("/api/leaderboard/points", leaderboard.handler("points"))
	mux.HandleFunc("/api/leaderboard/data", leaderboard.handler("data"))
	mux.HandleFunc("/api/timezone", handleTimezone)
	mux.HandleFunc("/api/served", handleServed(db))
	mux.HandleFunc("/api/reliability", handleReliability(db, token, time.Now))
	mux.HandleFunc("/api/alert-sample", handleAlertSample(db))
	alertSampleSource = func() (alertSample, error) { return buildAlertSample(db) }
	mux.HandleFunc("/api/price", handlePrice)
	mux.HandleFunc("/api/price-history", handlePriceHistory)
	mux.HandleFunc("/api/price-live", handlePriceLive)
	mux.HandleFunc("/api/dash-data", handleDashData(db, token))
	/* every range is fetched in the background and served from memory, so a page
	   load never waits on the price API and never shows an empty chart */
	go keepRunning("price history", func() { priceHistoryWarmer(db) })
	/* stored gaps are filled on demand: a start and a page load read local
	   coverage first, and a source is asked only for a missing window */
	priceFiller := newGapFiller(db, os.Getenv)
	priceFiller.kick(time.Now(), true)
	mux.HandleFunc("/api/price-archive", handlePriceArchiveFill(db, os.Getenv, priceFiller, time.Now))
	/* buys and sells per rolling window, on a one-minute timer of its own */
	startTradeFlowPoller(db)
	mux.HandleFunc("/api/trade-flow", handleTradeFlow(db, time.Now))
	/* TAO/USD first-class tracked archive and live tail */
	taoFiller := newTaoGapFiller(db, os.Getenv)
	startTaoPriceWarmer(db)
	mux.HandleFunc("/api/tao-archive", handleTaoArchiveFill(db, os.Getenv, taoFiller, time.Now))
	mux.HandleFunc("/api/tao-live", handleTaoLive)
	/* stored endpoint/provider health and measured latency (zero live probes) */
	mux.HandleFunc("/api/sources-status", handleSourcesStatus(db, os.Getenv, time.Now))
	mux.HandleFunc("/api/refresh-epochs", handleRefreshEpochs(db, token))
	rootwatch := newRootWatcher(loadRootwatchConfigFromEnv(), nil, time.Now)
	rootwatch.onUpdate = newRootwatchAlerter("", nil).handleSnapshot
	rootwatch.start(context.Background())
	mux.HandleFunc("/api/rootwatch", rootwatch.handleAPI)
	mux.HandleFunc("/", handleIndex(db, token))

	/* Epochs move on a seven-day clock, so they are refreshed once an hour
	   rather than on the 15-minute traffic cadence. The first fetch runs in the
	   background so a slow coordinator cannot delay startup. */
	go keepRunning("epoch refresh", func() {
		pollForever("[epochs] refresh", func() error { return pollEpochs(db, token, firstV2Epoch()) },
			func(now time.Time) time.Time { return now.Add(time.Hour) })
	})

	host := os.Getenv("HOST")
	if host == "" {
		// Bind loopback by default. The dashboard is exposed only through the
		// Cloudflare tunnel / local reverse proxy; binding all interfaces would
		// serve wallet/payout data to anyone scanning the box's public IP.
		host = "127.0.0.1"
	}

	addr := net.JoinHostPort(host, port)
	fmt.Printf("[serve] listening on %s\n", addr)
	if host == "127.0.0.1" || host == "localhost" {
		fmt.Printf("\n>>> Dashboard: http://%s  (press Ctrl+C to stop)\n", addr)
	} else {
		fmt.Printf("\n>>> Dashboard: http://%s:%s  (press Ctrl+C to stop)\n\n", host, port)
	}
	handler := dashboardBoundary(mux, mirror)
	if err := newHTTPServer(addr, handler).ListenAndServe(); err != nil {
		fmt.Fprintf(os.Stderr, "serve error: %v\n", err)
		os.Exit(1)
	}
}

// dashboardBoundary keeps opaque sandbox documents away from dashboard APIs,
// including GET handlers that can schedule background work.
func dashboardBoundary(dashboard, mirror http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/mirror/") {
			mirror.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("Origin") == "null" {
			http.Error(w, "opaque origin rejected", http.StatusForbidden)
			return
		}
		dashboard.ServeHTTP(w, r)
	})
}

func handleWalletStats(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			http.Error(w, "method not allowed", 405)
			return
		}

		// the archive ends at the transition, so pages of zeros do not bury it
		cut := archiveEnd(db)
		rows, err := db.Query("SELECT paid_bytes, unpaid_bytes, created_at, updated_at FROM wallet_stats WHERE (? = '' OR created_at <= ?) ORDER BY created_at ASC", cut, cut)
		if err != nil {
			jsonError(w, err.Error())
			return
		}
		defer rows.Close()

		type entry struct {
			PaidBytes   int64  `json:"paid_bytes"`
			UnpaidBytes int64  `json:"unpaid_bytes"`
			CreatedAt   string `json:"created_at"`
			UpdatedAt   string `json:"updated_at"`
			ChangeBytes int64  `json:"change_bytes"`
		}
		var entries []entry
		var prevTotal int64
		for rows.Next() {
			var e entry
			if err := rows.Scan(&e.PaidBytes, &e.UnpaidBytes, &e.CreatedAt, &e.UpdatedAt); err != nil {
				continue
			}
			total := e.PaidBytes + e.UnpaidBytes
			if len(entries) > 0 {
				e.ChangeBytes = total - prevTotal
			}
			prevTotal = total
			entries = append(entries, e)
		}

		for i, j := 0, len(entries)-1; i < j; i, j = i+1, j-1 {
			entries[i], entries[j] = entries[j], entries[i]
		}

		var totalCount int
		db.QueryRow("SELECT COUNT(*) FROM wallet_stats WHERE (? = '' OR created_at <= ?)", cut, cut).Scan(&totalCount)

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"entries": entries,
			"count":   len(entries),
			"total":   totalCount,
		})
	}
}

func handleWalletSummary(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			http.Error(w, "method not allowed", 405)
			return
		}

		row := db.QueryRow("SELECT paid_bytes, unpaid_bytes, created_at FROM wallet_stats ORDER BY created_at DESC LIMIT 1")
		var paid, unpaid int64
		var ts string
		err := row.Scan(&paid, &unpaid, &ts)
		if err != nil {
			if err != sql.ErrNoRows {
				fmt.Printf("[wallet-summary] scan error: %v\n", err)
			}
			jsonError(w, "no data yet")
			return
		}

		var count int
		db.QueryRow("SELECT COUNT(*) FROM wallet_stats").Scan(&count)

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"paid_bytes":   paid,
			"unpaid_bytes": unpaid,
			"total_bytes":  paid + unpaid,
			"updated_at":   ts,
			"count":        count,
		})
	}
}

func handlePayoutStats(token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		payoutCacheMu.RLock()
		needsRefresh := len(payoutCache) == 0 || payoutCacheTime.IsZero() || time.Since(payoutCacheTime) > 5*time.Minute
		payoutCacheMu.RUnlock()

		if needsRefresh {
			/* the same gate the startup primer uses: one fetch at a time and a
			   30-second floor, so a burst of page loads or a failing upstream
			   cannot run a fetch per request. A failure is recorded in
			   payoutLastError and reported below, and the section keeps the
			   figures it already had. */
			_, _ = primePayoutCache(token)
		}

		payoutCacheMu.RLock()
		cached := payoutCache
		lastTime := payoutCacheTime
		lastErr := payoutLastError
		lastUpd := payoutLastUpdate
		pts := payoutLastPoints
		isFresh := !lastTime.IsZero() && time.Since(lastTime) < 5*time.Minute
		payoutCacheMu.RUnlock()

		respPayments := make([]payoutRecord, len(cached))
		copy(respPayments, cached)
		estimatedPending := enrichPayoutEstimates(respPayments)

		cachedAt := "" // nothing was read yet
		if !lastTime.IsZero() {
			cachedAt = lastTime.Format(time.RFC3339)
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"payments":          respPayments,
			"count":             len(cached),
			"cached_at":         cachedAt,
			"last_update":       lastUpd,
			"fresh":             isFresh,
			"error":             lastErr,
			"points":            pts,
			"estimated_pending": estimatedPending,
		})
	}
}

func handleRefresh(token string, db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, "method not allowed", 405)
			return
		}
		if !refreshCSRFCheck(w, r) {
			return
		}

		stats, err := fetchStats(token)
		if err != nil {
			jsonError(w, err.Error())
			return
		}

		now := time.Now().UTC()

		// Record the CURRENT window regardless of the wall-clock minute, and
		// dedupe against the FULL window (not a one-minute slice). A manual
		// refresh between boundaries must not drop the sample or double it.
		windowStart, windowEnd := pollWindow(now, statsInterval())
		var existingID int64
		db.QueryRow("SELECT id FROM wallet_stats WHERE created_at >= ? AND created_at < ? ORDER BY created_at ASC LIMIT 1",
			windowStart.Format(time.RFC3339),
			windowEnd.Format(time.RFC3339),
		).Scan(&existingID)

		if existingID == 0 {
			res, err := db.Exec(
				"INSERT OR IGNORE INTO wallet_stats(paid_bytes, unpaid_bytes, created_at, updated_at) VALUES(?, ?, ?, ?)",
				int64(stats.PaidBytes), int64(stats.UnpaidBytes), windowStart.Format(time.RFC3339), now.Format(time.RFC3339),
			)
			if err != nil {
				jsonError(w, err.Error())
				return
			}
			// An ignored insert means the poller stored this window between
			// the check and the insert: an ordinary dedupe, and its sample
			// already went through the spike check.
			if n, _ := res.RowsAffected(); n > 0 {
			}
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success":      true,
			"paid_bytes":   stats.PaidBytes,
			"unpaid_bytes": stats.UnpaidBytes,
		})
	}
}

func handleRefreshPayout(token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			http.Error(w, "method not allowed", 405)
			return
		}
		if !refreshCSRFCheck(w, r) {
			return
		}

		started := time.Now()
		resp, err := payoutSource(token)
		if err != nil {
			payoutCacheMu.Lock()
			payoutLastError = err.Error()
			payoutCacheMu.Unlock()
			jsonError(w, err.Error())
			return
		}

		if resp.Error != nil {
			payoutCacheMu.Lock()
			payoutLastError = resp.Error.Message
			payoutCacheMu.Unlock()
			jsonError(w, resp.Error.Message)
			return
		}

		entries, perr := fetchPoints(token)
		points := applyPoints(resp.AccountPayments, entries)
		payments := resp.AccountPayments
		if storePayoutCache(payments, points, perr == nil, started) {
		} else {
			/* a fetch that began earlier landed after a newer one: answer with
			   the newer list rather than replacing it with older payments */
			payoutCacheMu.RLock()
			payments = append([]payoutRecord(nil), payoutCache...)
			points = payoutLastPoints
			payoutCacheMu.RUnlock()
		}

		respPayments := make([]payoutRecord, len(payments))
		copy(respPayments, payments)
		estimatedPending := enrichPayoutEstimates(respPayments)

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"success":           true,
			"count":             len(payments),
			"payments":          respPayments,
			"points":            points,
			"estimated_pending": estimatedPending,
		})
	}
}

// notifyStoreFile returns the persisted notification-dedup store path
// (env-overridable for tests and unusual installs).
func notifyStoreFile() string {
	if notifyStorePath != "" {
		return notifyStorePath
	}
	if p := os.Getenv("PAYOUT_NOTIFY_STORE"); p != "" {
		notifyStorePath = p
		return p
	}
	notifyStorePath = filepath.Join(stateDir(), "payout_notified.json")
	return notifyStorePath
}

func saveNotifyStore() error {
	b, err := json.Marshal(notifyStore)
	if err != nil {
		return err
	}
	path := notifyStoreFile()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	err = writeFileAtomic(path, b, 0o600)
	notifyStoreDirty = err != nil
	return err
}

// syncPayoutNotifyStore diffs the fresh /account/payments list against the
// persisted notification-dedup store and announces only genuine changes.
//
// The store (keyed by payment_id) is the notification source of truth, not
// the in-memory payoutCache, so a process restart cannot re-announce every
// historical payout as new. On a cold start (no store file yet) the first
// successful fetch seeds a baseline WITHOUT sending anything; notifications
// fire only for changes after that baseline.
//
// Only the poller process calls this. It is the sole writer of the store, so
// the copy in memory stays right even when a save fails.
func syncPayoutNotifyStore(fresh []payoutRecord) {
	// one announcer at a time, so two passes cannot send the same alert
	payoutAnnounceMu.Lock()
	defer payoutAnnounceMu.Unlock()
	due := collectPayoutAlerts(fresh)
	// delivery happens outside the store lock
	for _, a := range due {
		err := payoutSend(a.text)
		settlePayoutAlert(a, err)
	}
}

// payoutSinceKey marks a store that was started on a confirmed empty history.
// Its TxHash field holds that time.
const payoutSinceKey = "_since"

// payoutPollerKey marks a store the poller keeps up to date. Before v0.0.38 the
// store was written once and never moved on, so a store without the mark is as
// old as the install: announcing from it would replay every payout since.
const payoutPollerKey = "_poller"

type payoutAlert struct {
	id    string
	text  string
	state notifyRecord
}

const maxPayoutAlertAttempts = 5

var (
	payoutAnnounceMu    sync.Mutex
	payoutAlertAttempts = map[string]int{}
)

// deliverPayoutAlert posts one payout alert and reports a failure. With no
// webhook configured the alert is dropped, so that configuring one later does
// not replay old payouts.
func deliverPayoutAlert(content string) error {
	url := discordWebhookURL()
	if url == "" {
		return nil
	}
	b, _ := json.Marshal(map[string]string{"content": content})
	if status, err := sendDiscordWebhookJSON(url, string(b)); err != nil {
		return errors.New(webhookFailureText(status, err))
	}
	return nil
}

// settlePayoutAlert records an alert as sent. A failed one stays unrecorded
// and is tried again on a later pass, a bounded number of times.
func settlePayoutAlert(a payoutAlert, err error) {
	notifyStoreMu.Lock()
	defer notifyStoreMu.Unlock()
	// each transition of a payment has its own budget
	key := fmt.Sprintf("%s|%s|%t", a.id, a.state.TxHash, a.state.Completed)
	if err != nil {
		payoutAlertAttempts[key]++
		fmt.Printf("[webhook] payout alert failed (try %d of %d): %v\n", payoutAlertAttempts[key], maxPayoutAlertAttempts, err)
		if payoutAlertAttempts[key] < maxPayoutAlertAttempts {
			return
		}
		fmt.Println("[webhook] giving up on this payout alert")
	}
	delete(payoutAlertAttempts, key)
	if notifyStore == nil {
		return
	}
	notifyStore[a.id] = a.state
	if err := saveNotifyStore(); err != nil {
		fmt.Printf("[webhook] notify store save error: %v\n", err)
	}
}

// collectPayoutAlerts loads or seeds the store and returns the alerts due.
func collectPayoutAlerts(fresh []payoutRecord) (due []payoutAlert) {
	notifyStoreMu.Lock()
	defer notifyStoreMu.Unlock()

	if notifyStore == nil {
		b, err := os.ReadFile(notifyStoreFile())
		switch {
		case err == nil:
			var store map[string]notifyRecord
			if uerr := json.Unmarshal(b, &store); uerr != nil || store == nil {
				fmt.Printf("[webhook] notify store is damaged (%v), keeping it as .bad and starting over\n", uerr)
				if err := os.Rename(notifyStoreFile(), notifyStoreFile()+".bad"); err != nil {
					fmt.Printf("[webhook] notify store: cannot set it aside: %v\n", err)
					return nil
				}
				notifyStore = map[string]notifyRecord{}
				notifyStoreSeeded = false
			} else if len(store) == 0 {
				// Valid but empty: treat as unseeded so a truncated store
				// cannot cause every payout to be re-announced as new.
				notifyStore = store
				notifyStoreSeeded = false
			} else {
				notifyStore = store
				_, notifyStoreSeeded = store[payoutPollerKey]
				if !notifyStoreSeeded {
					fmt.Println("[webhook] notify store: written before v0.0.38, taking the current payouts as known")
				}
			}
		case os.IsNotExist(err):
			notifyStore = map[string]notifyRecord{}
			notifyStoreSeeded = false
		default:
			// the history may be intact: a new baseline now would overwrite it
			fmt.Printf("[webhook] notify store read error: %v (will retry)\n", err)
			return nil
		}
	}

	if !notifyStoreSeeded {
		// Cold start: baseline every known payout, announce nothing. An
		// empty/short first response (transient upstream glitch) must NOT
		// become the permanent baseline — that would re-announce every
		// payout as new on the next good fetch. Stay unseeded and retry.
		// Every listed payment is known, sent or not: an unsent one is
		// announced when its transaction appears. The time covers what this
		// response lacks, so a short or empty answer cannot replay history
		// later. The hour allows for a server clock behind this one.
		for _, p := range fresh {
			notifyStore[p.PaymentID] = notifyRecord{TxHash: p.TxHash, Completed: p.Completed}
		}
		notifyStore[payoutSinceKey] = notifyRecord{TxHash: time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)}
		notifyStore[payoutPollerKey] = notifyRecord{}
		if err := saveNotifyStore(); err != nil {
			fmt.Printf("[webhook] notify store save error: %v (will retry seed)\n", err)
			return nil
		}
		notifyStoreSeeded = true
		return nil
	}

	// a save that failed, or records added silently last pass
	defer func() {
		if notifyStoreDirty {
			if err := saveNotifyStore(); err != nil {
				fmt.Printf("[webhook] notify store save error: %v\n", err)
			}
		}
	}()
	since, _ := time.Parse(time.RFC3339, notifyStore[payoutSinceKey].TxHash)
	seen := map[string]bool{}
	for _, p := range fresh {
		if p.Canceled || seen[p.PaymentID] {
			continue
		}
		seen[p.PaymentID] = true
		rec, ok := notifyStore[p.PaymentID]
		if p.TxHash == "" {
			if !ok {
				notifyStore[p.PaymentID] = notifyRecord{}
				notifyStoreDirty = true
			}
			continue
		}
		// a payment older than the store that it never listed is history
		if !ok {
			if created, err := time.Parse(time.RFC3339, p.CreateTime); err == nil && created.Before(since) {
				notifyStore[p.PaymentID] = notifyRecord{TxHash: p.TxHash, Completed: p.Completed}
				notifyStoreDirty = true
				continue
			}
		}
		if !ok || rec.TxHash != p.TxHash {
			bytes := fmt.Sprintf("%.1f GB", float64(p.PayoutByteCount)/1e9)
			status := "⏳ Pending"
			if p.Completed {
				status = "✅ Completed"
			}
			due = append(due, payoutAlert{p.PaymentID, fmt.Sprintf("💰 **New Payout** %s\nAmount: %s · Data: %s\nChain: %s",
				status, p.amountText(), bytes, p.Blockchain), notifyRecord{TxHash: p.TxHash, Completed: p.Completed}})
			continue
		}
		// Completed is terminal: a later pending report changes nothing.
		if !rec.Completed && p.Completed {
			tx := p.TxHash
			if len(tx) > 12 {
				tx = tx[:12]
			}
			rec.Completed = true
			due = append(due, payoutAlert{p.PaymentID, fmt.Sprintf("✅ **Payout Completed**\nAmount: %s\nTx: %s",
				p.amountText(), tx+"…"), rec})
		}
	}
	return due
}

func jsonError(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(500)
	json.NewEncoder(w).Encode(map[string]string{
		"error": msg,
	})
}

// pollWindow returns the [start, end) sampling window that t falls in. A sample
// is keyed on the window rather than on the wall-clock minute at the instant a
// tick fires, so a tick that lands a moment before the boundary — or is shifted
// by a clock step — still maps to exactly one window instead of being dropped.
func pollWindow(t time.Time, interval time.Duration) (start, end time.Time) {
	start = t.UTC().Truncate(interval)
	return start, start.Add(interval)
}

// statsInterval returns the polling cadence from STATS_INTERVAL (default 1h,
// minimum 1m), matching the ALWAYS-used start of the poller loop. The default
// is an hour because the server now reports served bytes on an hourly rollup,
// two to three hours behind live traffic. Fifteen-minute windows no longer
// carry data. An explicit STATS_INTERVAL still wins.
func statsInterval() time.Duration {
	const def = time.Hour
	if s := os.Getenv("STATS_INTERVAL"); s != "" {
		if d, err := time.ParseDuration(s); err == nil && d >= time.Minute {
			return d
		}
	}
	return def
}

// syncEnvConfigToVolume persists env-var configuration (DISCORD_WEBHOOK_URL,
// SPIKE_THRESHOLD) to the dedicated state directory so it survives container
// recreation without repeating the env vars. Env wins on conflict; the file
// is only written when the value differs.
func syncEnvConfigToVolume() {
	dir := stateDir()
	if dir == "" {
		return
	}
	os.MkdirAll(dir, 0700)

	if url := os.Getenv("DISCORD_WEBHOOK_URL"); url != "" {
		path := filepath.Join(dir, "discord_webhook")
		old, err := os.ReadFile(path)
		if err != nil || strings.TrimSpace(string(old)) != strings.TrimSpace(url) {
			if err := writeFileAtomic(path, []byte(strings.TrimSpace(url)), 0600); err == nil {
				fmt.Printf("[config] saved DISCORD_WEBHOOK_URL to %s\n", path)
			}
		}
	}

	if th := os.Getenv("SPIKE_THRESHOLD"); th != "" {
		path := filepath.Join(dir, "spike_threshold")
		old, err := os.ReadFile(path)
		if err != nil || strings.TrimSpace(string(old)) != strings.TrimSpace(th) {
			if err := writeFileAtomic(path, []byte(strings.TrimSpace(th)), 0600); err == nil {
				fmt.Printf("[config] saved SPIKE_THRESHOLD to %s\n", path)
			}
		}
	}
}

// extractByJWT reads JSON on stdin and prints the by_jwt string field.
// Used by install.sh / docker-entrypoint to parse the code-login API
// response with a real JSON parser instead of sed guesswork.
func extractByJWT() {
	var resp struct {
		ByJWT string `json:"by_jwt"`
	}
	if err := json.NewDecoder(os.Stdin).Decode(&resp); err != nil || resp.ByJWT == "" {
		os.Exit(1)
	}
	fmt.Println(resp.ByJWT)
}

// spikeThreshold returns the per-window unpaid-bytes delta that counts as a
// traffic spike. SPIKE_THRESHOLD accepts human sizes ("500MB", "0.5G",
// "1.5gb", "250m", plain bytes); default 1GB.
func spikeThreshold() int64 {
	s := os.Getenv("SPIKE_THRESHOLD")
	if s == "" {
		b, err := os.ReadFile(filepath.Join(stateDir(), "spike_threshold"))
		if err != nil {
			return 1_000_000_000
		}
		s = strings.TrimSpace(string(b))
	}
	if s != "" {
		if n, err := parseSize(s); err == nil && n > 0 {
			return n
		}
		fmt.Printf("[webhook] could not parse SPIKE_THRESHOLD %q, using default 1GB\n", s)
	}
	return 1_000_000_000
}

// parseSize parses a human byte size: [number][unit], case-insensitive,
// unit one of B/K/KB/KiB/M/MB/MiB/G/GB/GiB/T/TB/TiB (optional space).
func parseSize(s string) (int64, error) {
	t := strings.TrimSpace(strings.ToLower(s))
	if t == "" {
		return 0, fmt.Errorf("empty size")
	}
	i := 0
	for i < len(t) && (t[i] >= '0' && t[i] <= '9' || t[i] == '.') {
		i++
	}
	numStr := t[:i]
	unit := strings.TrimSpace(t[i:])
	num, err := strconv.ParseFloat(numStr, 64)
	if err != nil || num < 0 {
		return 0, fmt.Errorf("bad number in %q", s)
	}

	var mult float64
	switch {
	case unit == "" || unit == "b":
		mult = 1
	case unit == "k" || unit == "kb" || unit == "kib":
		mult = 1024
	case unit == "m" || unit == "mb" || unit == "mib":
		mult = 1024 * 1024
	case unit == "g" || unit == "gb" || unit == "gib":
		mult = 1024 * 1024 * 1024
	case unit == "t" || unit == "tb" || unit == "tib":
		mult = 1024 * 1024 * 1024 * 1024
	default:
		return 0, fmt.Errorf("unknown size unit %q", unit)
	}
	return int64(num * mult), nil
}

func formatSpikeAlert(style string, span time.Duration, deltaGB, totalGB float64, now time.Time) string {
	switch style {
	case "embed":
		body := map[string]any{
			"embeds": []map[string]any{{
				"title": "🛫 Traffic Spike",
				"color": 5793266,
				"fields": []map[string]any{
					{"name": spanLabel(span) + " Delta", "value": fmt.Sprintf("+%.2f GB", deltaGB), "inline": true},
					{"name": "Week so far", "value": fmt.Sprintf("%.2f GB", totalGB), "inline": true},
					{"name": "Counted through", "value": alertClock(now), "inline": true},
				},
				"footer": map[string]any{"text": fmt.Sprintf("URWebDash · spike threshold %.2f GB", float64(spikeThreshold())/1e9)},
			}},
		}
		b, _ := json.Marshal(body)
		return string(b)
	case "hero-card":
		body := map[string]any{
			"embeds": []map[string]any{{
				"title":       fmt.Sprintf("🛫 +%.2f GB in %s", deltaGB, spanLabel(span)),
				"description": fmt.Sprintf("**%.2f GB** so far this week", totalGB),
				"color":       6523900,
				"footer":      map[string]any{"text": fmt.Sprintf("%s interval · counted through %s", spanLabel(span), alertClock(now))},
				"timestamp":   now.UTC().Format(time.RFC3339),
			}},
		}
		b, _ := json.Marshal(body)
		return string(b)
	case "story":
		body := map[string]any{
			"embeds": []map[string]any{{
				"title":       "🛫 Traffic spike",
				"description": fmt.Sprintf("**+%.2f GB** in the last %s. The week so far is **%.2f GB**. Counted through %s.", deltaGB, spanLabel(span), totalGB, alertClock(now)),
				"color":       12810666,
			}},
		}
		b, _ := json.Marshal(body)
		return string(b)
	case "ascii-table":
		leftCell := fmt.Sprintf("%s Delta", spanLabel(span))
		content := fmt.Sprintf(
			"🛫 **Traffic Spike**\n"+
				"```\n"+
				"+------------------+------------+\n"+
				"| %-16s | %10s |\n"+
				"| %-16s | %10s |\n"+
				"| %-16s | %10s |\n"+
				"+------------------+------------+\n"+
				"```",
			leftCell, fmt.Sprintf("+%.2f GB", deltaGB),
			"Week so far", fmt.Sprintf("%.2f GB", totalGB),
			"Counted through", alertClock(now),
		)
		b, _ := json.Marshal(map[string]string{"content": content})
		return string(b)
	case "plain-lines":
		content := fmt.Sprintf(
			"🛫 **Traffic Spike**\n"+
				"**%s Delta** · +%.2f GB\n"+
				"**Week so far** · %.2f GB\n"+
				"**Counted through** · %s",
			spanLabel(span), deltaGB,
			totalGB,
			alertClock(now),
		)
		b, _ := json.Marshal(map[string]string{"content": content})
		return string(b)
	case "quote":
		content := fmt.Sprintf(
			"🛫 **Traffic spike**\n"+
				"> **+%.2f GB** in %s\n"+
				"> Week so far: %.2f GB\n"+
				"> Counted through: %s",
			deltaGB, spanLabel(span),
			totalGB,
			alertClock(now),
		)
		b, _ := json.Marshal(map[string]string{"content": content})
		return string(b)
	case "bullets":
		content := fmt.Sprintf(
			"**🛫 Traffic spike · +%.2f GB**\n"+
				"- Period: %s\n"+
				"- Week so far: %.2f GB\n"+
				"- Counted through: %s",
			deltaGB,
			spanLabel(span),
			totalGB,
			alertClock(now),
		)
		b, _ := json.Marshal(map[string]string{"content": content})
		return string(b)
	case "local-clock":
		unix := now.UTC().Unix()
		content := fmt.Sprintf(
			"🛫 **+%.2f GB** of traffic in the last %s. The week so far is **%.2f GB**.\n"+
				"-# Counted through <t:%d:T> (<t:%d:R>)",
			deltaGB, spanLabel(span), totalGB,
			unix, unix,
		)
		b, _ := json.Marshal(map[string]string{"content": content})
		return string(b)
	case "ansi":
		e := "\x1b["
		r0Label := (spanLabel(span) + " delta          ")[:10]
		r0Val := fmt.Sprintf("%9s", fmt.Sprintf("+%.2f GB", deltaGB))
		r1Label := ("This week       ")[:10]
		r1Val := fmt.Sprintf("%9s", fmt.Sprintf("%.2f GB", totalGB))
		r2Label := ("Through         ")[:10]
		r2Val := fmt.Sprintf("%9s", alertClock(now))

		ansiBody := fmt.Sprintf(
			"%s0;37m%s%s1;32m%s%s0m\n"+
				"%s0;37m%s%s1;37m%s%s0m\n"+
				"%s0;37m%s%s0;36m%s%s0m",
			e, r0Label, e, r0Val, e,
			e, r1Label, e, r1Val, e,
			e, r2Label, e, r2Val, e,
		)
		content := fmt.Sprintf("🛫 **Traffic Spike**\n```ansi\n%s\n```", ansiBody)
		b, _ := json.Marshal(map[string]string{"content": content})
		return string(b)
	default: // "box-table"
		leftCell := fmt.Sprintf("%s Delta", spanLabel(span))
		content := fmt.Sprintf(
			"🛫 **Traffic Spike**\n"+
				"```\n"+
				"┌──────────────────────┬────────────┐\n"+
				"├──────────────────────┼────────────┤\n"+
				"│ %-20s │ %10s │\n"+
				"│ %-20s │ %10s │\n"+
				"│ %-20s │ %10s │\n"+
				"└──────────────────────┴────────────┘\n"+
				"```",
			leftCell, fmt.Sprintf("+%.2f GB", deltaGB),
			"Week so far", fmt.Sprintf("%.2f GB", totalGB),
			"Counted through", alertClock(now),
		)
		b, _ := json.Marshal(map[string]string{"content": content})
		return string(b)
	}
}

// spanLabel formats the gap between poll rows for the alert: "15m" for a
// single window, "45m" for a few dropped windows, "1h30m" past an hour.
func spanLabel(gap time.Duration) string {
	m := int(gap.Round(time.Minute) / time.Minute)
	if m < 1 {
		return "15m"
	}
	if m < 60 {
		return fmt.Sprintf("%dm", m)
	}
	return fmt.Sprintf("%dh%02dm", m/60, m%60)
}

// backfillSkipSpan is how old the previous row must be before a delta is
// treated as a historical backfill lump rather than a live burst. Generous
// (6h) so ordinary missed windows still alert with their real span.
func backfillSkipSpan() time.Duration {
	return 6 * time.Hour
}

// discordWebhookPath is the file where a URL saved from the dashboard is
// stored (0600). It is the same path discordWebhookURL() reads, so a URL
// saved from the UI takes effect on the next notification without a restart.
func discordWebhookPath() string {
	return filepath.Join(stateDir(), "discord_webhook")
}

// discordWebhookFileURL returns the URL saved from the dashboard (empty
// string when none is stored).
func discordWebhookFileURL() string {
	b, err := os.ReadFile(discordWebhookPath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// discordWebhookURL resolves the effective webhook URL: the
// DISCORD_WEBHOOK_URL env var wins when set, otherwise the URL saved from
// the dashboard is used.
func discordWebhookURL() string {
	if url := os.Getenv("DISCORD_WEBHOOK_URL"); url != "" {
		return url
	}
	return discordWebhookFileURL()
}

// isDiscordWebhookURL accepts the official webhook hosts. Only used for the
// API/UI input validation; the poller and testwebhook command never validate
// (tests point the env var at httptest servers).
func isDiscordWebhookURL(u string) bool {
	for _, prefix := range []string{
		"https://discord.com/api/webhooks/",
		"https://discordapp.com/api/webhooks/",
		"https://ptb.discord.com/api/webhooks/",
		"https://canary.discord.com/api/webhooks/",
	} {
		if strings.HasPrefix(u, prefix) {
			return true
		}
	}
	return false
}

// maskWebhookURL hides the secret token (the segment after the webhook id).
func maskWebhookURL(u string) string {
	i := strings.LastIndex(u, "/")
	if i == -1 {
		return u
	}
	tail := u[i+1:]
	if len(tail) > 4 {
		tail = tail[:4] + "…"
	}
	return u[:i+1] + tail
}

// sendDiscordWebhook posts a message and reports the HTTP status / error
// synchronously so callers can surface the result. It uses the shared
// 15s-timeout httpClient: a stalled upstream must not hang the caller
// (handleWebhookTest calls this synchronously inside a request handler).
// On transport failure the returned error may embed the full webhook URL
// (with its secret token), so API handlers must not echo it to clients.
/* a variable so a test can capture the message instead of posting it */
var sendDiscordWebhook = func(url, content string) (int, error) {
	body, _ := json.Marshal(map[string]string{"content": content})
	return sendDiscordWebhookJSON(url, string(body))
}

/*
the same post, for a caller that has already built the request body. An embed

	is a JSON object; sending it as content prints the JSON into the channel.
*/
var sendDiscordWebhookJSON = func(url, body string) (int, error) {
	resp, err := httpClient.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode > 299 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return resp.StatusCode, fmt.Errorf("discord returned %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return resp.StatusCode, nil
}

// sendDiscordNotification posts content to the resolved webhook URL
// asynchronously so a slow Discord round-trip never blocks the poller. It
// logs and gives up when no URL is configured.
func sendDiscordNotification(content string) {
	b, _ := json.Marshal(map[string]string{"content": content})
	sendDiscordNotificationJSON(string(b))
}

// sendDiscordNotificationJSON posts JSON body to the resolved webhook URL
// asynchronously so a slow Discord round-trip never blocks the poller.
func sendDiscordNotificationJSON(body string) {
	url := discordWebhookURL()
	if url == "" {
		fmt.Println("[webhook] DISCORD_WEBHOOK_URL not set and no webhook file in state dir")
		return
	}
	go postDiscordNotification(url, body, os.Stdout)
}

// postDiscordNotification sends body and logs a failure to out without the
// webhook URL.
func postDiscordNotification(url, body string, out io.Writer) {
	if status, err := sendDiscordWebhookJSON(url, body); err != nil {
		fmt.Fprintf(out, "[webhook] %s\n", webhookFailureText(status, err))
	}
}

// webhookFailureText describes a failed webhook post for logs and terminal
// output. A transport error can embed the webhook URL and its secret token,
// so it is replaced by a generic message. An HTTP error response keeps its
// status and Discord's reply, which do not contain the URL.
func webhookFailureText(status int, err error) string {
	if status == 0 {
		return "webhook request failed: no response from Discord (network or DNS error, or timeout)"
	}
	return err.Error()
}

// runTestWebhook backs the testwebhook command. It posts a sample alert to
// url and returns the process exit code.
func runTestWebhook(url string, stdout, stderr io.Writer) int {
	if url == "" {
		fmt.Fprintln(stderr, "no webhook URL configured")
		return 1
	}
	if status, err := sendDiscordWebhookJSON(url, sampleAlertBody("")); err != nil {
		fmt.Fprintln(stderr, webhookFailureText(status, err))
		return 1
	}
	fmt.Fprintln(stdout, "Test notification sent successfully")
	return 0
}

// webhookCSRFCheck rejects cross-site write requests before any webhook
// state is touched or any message is sent. The dashboard client always
// posts with Content-Type application/json, so other media types (and a
// missing Content-Type) are refused; browsers attach an Origin header to
// POSTs, and a foreign Origin is refused. Requests without an Origin
// header (curl, scripts, tests) pass — the check only exists to stop
// browser-driven CSRF. refreshCSRFCheck shares the Origin rule with the
// bodyless refresh POSTs.
func webhookCSRFCheck(w http.ResponseWriter, r *http.Request) bool {
	return writeCSRFCheck(w, r, true)
}

// refreshCSRFCheck guards the bodyless refresh POSTs. The dashboard posts
// them without a body, so the browser sends no Content-Type; requiring JSON
// would break the page's own Refresh button. The Origin/Host comparison is
// what stops a browser-driven cross-site request, and a request that does
// carry a media type must still be JSON.
func refreshCSRFCheck(w http.ResponseWriter, r *http.Request) bool {
	return writeCSRFCheck(w, r, false)
}

func writeCSRFCheck(w http.ResponseWriter, r *http.Request, requireJSON bool) bool {
	reject := func(msg string) {
		w.WriteHeader(http.StatusForbidden)
		json.NewEncoder(w).Encode(map[string]string{"error": msg})
	}
	ct := r.Header.Get("Content-Type")
	if requireJSON || ct != "" {
		if mt, _, err := mime.ParseMediaType(ct); ct == "" || err != nil || mt != "application/json" {
			reject("Content-Type must be application/json")
			return false
		}
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host != r.Host {
			reject("cross-origin request rejected")
			return false
		}
	}
	return true
}

// handleWebhook powers the dashboard webhook section: GET returns the
// configured state (URL masked), POST saves a new URL or clears it with an
// empty string. DISCORD_WEBHOOK_URL env var wins if set. POSTs go through
// webhookCSRFCheck first so a cross-site request cannot replace or clear
// the saved URL.
func handleWebhook(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case "GET":
		envURL := strings.TrimSpace(os.Getenv("DISCORD_WEBHOOK_URL"))
		fileURL := discordWebhookFileURL()
		effective := envURL
		if effective == "" {
			effective = fileURL
		}
		source := ""
		switch {
		case envURL != "":
			source = "env"
		case fileURL != "":
			source = "file"
		}
		resp := map[string]interface{}{
			"configured": effective != "",
			"source":     source,
		}
		if effective != "" {
			resp["url_masked"] = maskWebhookURL(effective)
		}
		json.NewEncoder(w).Encode(resp)
	case "POST":
		if !webhookCSRFCheck(w, r) {
			return
		}
		var req struct {
			URL string `json:"url"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&req); err != nil {
			jsonError(w, "invalid request body")
			return
		}
		url := strings.TrimSpace(req.URL)
		if url == "" {
			// Blank clears the stored URL (a DISCORD_WEBHOOK_URL env var, if
			// set, still applies until removed from the environment).
			if err := os.Remove(discordWebhookPath()); err != nil && !os.IsNotExist(err) {
				jsonError(w, err.Error())
				return
			}
			fmt.Println("[webhook] stored URL cleared")
			resp := map[string]interface{}{"ok": true, "configured": false}
			if envURL := strings.TrimSpace(os.Getenv("DISCORD_WEBHOOK_URL")); envURL != "" {
				// Only the saved file was removed; a DISCORD_WEBHOOK_URL env
				// var still applies, so report the effective live state.
				resp["configured"] = true
				resp["source"] = "env"
			}
			json.NewEncoder(w).Encode(resp)
			return
		}
		if !isDiscordWebhookURL(url) {
			jsonError(w, "URL must start with https://discord.com/api/webhooks/")
			return
		}
		path := discordWebhookPath()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			jsonError(w, err.Error())
			return
		}
		if err := writeFileAtomic(path, []byte(url), 0600); err != nil {
			jsonError(w, err.Error())
			return
		}
		fmt.Printf("[webhook] URL saved to %s\n", path)
		json.NewEncoder(w).Encode(map[string]interface{}{"ok": true, "configured": true})
	default:
		http.Error(w, "method not allowed", 405)
	}
}

// handleWebhookTest sends a sample notification. Optional body {"url": "..."}
// tests the given URL (e.g. what is in the input box before saving);
// without a body it tests the configured URL. The request goes through
// webhookCSRFCheck first, and transport errors are returned as a generic
// message so the webhook's secret token (which can appear inside a
// transport error) is never echoed to the client.
// sampleAlertBody builds the sample traffic-spike alert in the specified format,
// using the same fields and sample figures the real alert uses.
func sampleAlertBody(style string) string {
	if style == "" {
		style = webhookStyle()
	}
	// With served-byte samples, the test message carries the latest real interval.
	// Without any, it carries labelled example figures.
	if alertSampleSource != nil {
		if a, err := alertSampleSource(); err == nil {
			return formatSpikeAlert(style, parseSpanLabel(a.Span), a.DeltaGB, a.TotalGB, time.Unix(a.Unix, 0))
		}
	}
	return formatSpikeAlert(style, statsInterval(), 1.45, 742.29, time.Now().UTC())
}

// alertSampleSource is set once the database is open. It stays nil in tools
// that only format alerts.
var alertSampleSource func() (alertSample, error)

// parseSpanLabel reverses spanLabel for the sample, which carries the label.
func parseSpanLabel(l string) time.Duration {
	if d, err := time.ParseDuration(l); err == nil {
		return d
	}
	return 15 * time.Minute
}

// sanitizePreview drops ANSI escape sequences from a preview payload. Discord
// does not interpret them, so a format carrying terminal colour codes would post
// raw garbage into the channel; everything else is passed through untouched.
func sanitizePreview(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != 0x1b {
			b.WriteByte(s[i])
			continue
		}
		j := i + 1
		if j < len(s) && s[j] == '[' {
			j++
			for j < len(s) && !(s[j] >= 0x40 && s[j] <= 0x7e) {
				j++
			}
		}
		i = j
	}
	return strings.TrimSpace(b.String())
}

func handleWebhookTest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.Method != "POST" {
		http.Error(w, "method not allowed", 405)
		return
	}
	if !webhookCSRFCheck(w, r) {
		return
	}
	url := discordWebhookURL()
	var req struct {
		URL     string `json:"url"`
		Content string `json:"content"`
		Style   string `json:"style"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 16384)).Decode(&req); err == nil && strings.TrimSpace(req.URL) != "" {
		url = strings.TrimSpace(req.URL)
	}
	if url == "" {
		jsonError(w, "no webhook URL configured")
		return
	}
	if !isDiscordWebhookURL(url) {
		jsonError(w, "URL must start with https://discord.com/api/webhooks/")
		return
	}
	body := sampleAlertBody(req.Style)
	if req.Style == "" {
		if c := sanitizePreview(req.Content); c != "" {
			if strings.HasPrefix(c, "{") && json.Valid([]byte(c)) {
				body = c
			} else if b, err := json.Marshal(map[string]string{"content": c}); err == nil {
				body = string(b)
			}
		}
	}
	status, err := sendDiscordWebhookJSON(url, body)
	if err != nil {
		if status == 0 {
			// Transport-level failure: the error can embed the full webhook
			// URL (with its secret token), so return a generic message.
			jsonError(w, "webhook request failed")
			return
		}
		// Non-success HTTP response: surface Discord's actual response body.
		jsonError(w, err.Error())
		return
	}
	json.NewEncoder(w).Encode(map[string]interface{}{"ok": true, "status": status})
}

// spikeThresholdPath is the file where a threshold saved from the dashboard
// is stored (0600). It is the same path spikeThreshold() reads.
func spikeThresholdPath() string {
	return filepath.Join(stateDir(), "spike_threshold")
}

// handleSpikeThreshold powers the dashboard's traffic-spike threshold field:
// GET returns the effective threshold in GB and its source, POST saves a new
// GB value as a plain-byte count (so it round-trips exactly). A
// SPIKE_THRESHOLD env var wins until removed, mirroring the webhook config.
func handleSpikeThreshold(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case "GET":
		env := os.Getenv("SPIKE_THRESHOLD")
		fileURL, ferr := os.ReadFile(spikeThresholdPath())
		source := ""
		switch {
		case env != "":
			source = "env"
		case ferr == nil && strings.TrimSpace(string(fileURL)) != "":
			source = "file"
		}
		bytes := spikeThreshold() // respects env, file, default 1GB
		json.NewEncoder(w).Encode(map[string]interface{}{
			"threshold_gb": float64(bytes) / 1e9,
			"window":       windowWords(statsInterval()),
			"source":       source,
			"configured":   source != "",
		})
	case "POST":
		if !webhookCSRFCheck(w, r) {
			return
		}
		var req struct {
			ThresholdGB float64 `json:"threshold_gb"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&req); err != nil {
			jsonError(w, "invalid request body")
			return
		}
		// Reject <=0, non-finite (NaN/Inf from JSON 1e999), and absurd values.
		if req.ThresholdGB <= 0 || req.ThresholdGB != req.ThresholdGB || req.ThresholdGB > 1e6 {
			jsonError(w, "threshold must be a positive GB value")
			return
		}
		bytes := int64(req.ThresholdGB*1e9 + 0.5)
		path := spikeThresholdPath()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			jsonError(w, err.Error())
			return
		}
		if err := writeFileAtomic(path, []byte(strconv.FormatInt(bytes, 10)), 0600); err != nil {
			jsonError(w, err.Error())
			return
		}
		fmt.Printf("[webhook] spike threshold saved to %s (%.2f GB)\n", path, req.ThresholdGB)
		json.NewEncoder(w).Encode(map[string]interface{}{"ok": true, "configured": true, "threshold_gb": req.ThresholdGB, "window": windowWords(statsInterval())})
	default:
		http.Error(w, "method not allowed", 405)
	}
}

// webhookStylePath is the file where the user-selected webhook layout/format
// is saved (0600).
func webhookStylePath() string {
	return filepath.Join(stateDir(), "webhook_style")
}

// webhookStyle returns the active webhook style: "embed" by default, or
// the saved/configured value.
func webhookStyle() string {
	if s := os.Getenv("WEBHOOK_STYLE"); s != "" {
		return strings.TrimSpace(strings.ToLower(s))
	}
	b, err := os.ReadFile(webhookStylePath())
	if err != nil {
		return "embed"
	}
	s := strings.TrimSpace(strings.ToLower(string(b)))
	if s == "" {
		return "embed"
	}
	return s
}

// handleWebhookStyle gets or sets the webhook message format style.
func handleWebhookStyle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case "GET":
		cur := webhookStyle()
		json.NewEncoder(w).Encode(map[string]any{
			"ok":    true,
			"style": cur,
		})
	case "POST":
		if !webhookCSRFCheck(w, r) {
			return
		}
		var req struct {
			Style string `json:"style"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&req); err != nil {
			jsonError(w, "invalid request body")
			return
		}
		req.Style = strings.TrimSpace(strings.ToLower(req.Style))
		if req.Style == "" {
			jsonError(w, "style cannot be empty")
			return
		}
		validStyles := map[string]bool{
			"box-table": true, "ascii-table": true, "plain-lines": true,
			"embed": true, "quote": true, "story": true, "bullets": true,
			"local-clock": true, "hero-card": true, "ansi": true,
		}
		if !validStyles[req.Style] {
			jsonError(w, "unknown webhook style: "+req.Style)
			return
		}
		path := webhookStylePath()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			jsonError(w, err.Error())
			return
		}
		if err := writeFileAtomic(path, []byte(req.Style+"\n"), 0600); err != nil {
			jsonError(w, err.Error())
			return
		}
		fmt.Printf("[webhook] style saved to %s (%s)\n", path, req.Style)
		json.NewEncoder(w).Encode(map[string]any{"ok": true, "style": req.Style, "active": webhookStyle()})
	default:
		http.Error(w, "method not allowed", 405)
	}
}

func handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"version": Version,
		"uptime":  time.Since(startTime).String(),
	})
}

func handleNetworkName(token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{
			"network_name": networkName(token),
		})
	}
}

func handleDashData(db *sql.DB, token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			http.Error(w, "method not allowed", 405)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		d, _, _ := buildDashData(db, token)
		json.NewEncoder(w).Encode(d)
	}
}

func handleIndex(db *sql.DB, token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		/* the page carries live data, so a cached copy would go stale silently */
		w.Header().Set("Cache-Control", "no-store")
		w.Write(renderIndex(db, token))
	}
}
