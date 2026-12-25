package main

// Helpers that let the process recover from a failure without a human.

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ---- background jobs ----

/* test hooks */
var (
	restartSleep = time.Sleep
	pollSleep    = sleepUntil
)

const (
	restartWaitMin = time.Minute
	restartWaitMax = 30 * time.Minute
)

// keepRunning runs a background job for the life of the process. A panic in one
// job, for example on an answer in an unexpected shape, is logged and the job
// starts again after a wait that doubles. Without this one bad answer would end
// the whole process and every page with it. It returns when the job returns.
func keepRunning(name string, job func()) {
	wait := restartWaitMin
	for {
		started := time.Now()
		if !panicked(name, job) {
			return
		}
		if time.Since(started) > time.Hour {
			wait = restartWaitMin
		}
		fmt.Printf("[selfheal] %s starts again in %s\n", name, wait)
		restartSleep(wait)
		wait = min(2*wait, restartWaitMax)
	}
}

func panicked(name string, job func()) (bad bool) {
	bad = true
	defer logPanic(name)
	job()
	return false
}

// logPanic is deferred by a one-shot background job.
func logPanic(name string) {
	if r := recover(); r != nil {
		fmt.Printf("[selfheal] %s failed: %v\n%s", name, r, debug.Stack())
	}
}

// pollForever polls, then waits for the next scheduled time. After a failure it
// tries again sooner, so a short outage does not cost a whole interval.
func pollForever(label string, poll func() error, next func(time.Time) time.Time) {
	fails := 0
	for {
		if err := poll(); err != nil {
			fails++
			fmt.Printf("%s: %v\n", label, err)
		} else {
			fails = 0
		}
		now := time.Now()
		pollSleep(nextPollAt(now, next(now), fails))
	}
}

// nextPollAt returns the scheduled time, or an earlier retry after a failure:
// 1, 2, 4, 8 and then every 15 minutes.
func nextPollAt(now, scheduled time.Time, fails int) time.Time {
	if fails == 0 {
		return scheduled
	}
	wait := 15 * time.Minute
	if fails <= 4 {
		wait = time.Minute << (fails - 1)
	}
	if retry := now.Add(wait); retry.Before(scheduled) {
		return retry
	}
	return scheduled
}

// sleepUntil waits for a wall-clock time in short steps. One long sleep does
// not see a clock that is corrected after boot, or a machine that was
// suspended, and would then miss a window. It never waits longer than the time
// that was left at the start, so a clock set back cannot stall a poller.
func sleepUntil(at time.Time) {
	at = at.Round(0) // compare wall clocks
	started := time.Now()
	limit := at.Sub(started.Round(0))
	for {
		left := min(at.Sub(time.Now().Round(0)), limit-time.Since(started))
		if left <= 0 {
			return
		}
		time.Sleep(min(left, 30*time.Second))
	}
}

// startupWarmWait bounds how long the dashboard waits for its first figures
// before it opens the page.
const startupWarmWait = 10 * time.Second

// warmWithin runs the jobs together and returns when all are done or the wait
// is over. A job that is not done goes on in the background.
func warmWithin(wait time.Duration, jobs ...func()) {
	var wg sync.WaitGroup
	for _, job := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer logPanic("startup fetch")
			job()
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		fmt.Printf("[serve] first figures not ready after %s, opening the page without them\n", wait)
	}
}

// newHTTPServer bounds how long a client may take to send a request and how
// long an idle connection stays open, so stuck clients cannot use up the
// process's file descriptors. Answers are not bounded: some take a while.
func newHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{Addr: addr, Handler: h,
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 2 * time.Minute}
}

// ---- session token ----

// tokenFollower keeps the session token current. The provider and `urnetwork
// auth` replace the token file, and a token lives 30 days, so a process that
// keeps its first copy stops working until someone restarts it.
type tokenFollower struct {
	mu      sync.Mutex
	first   string // the token the process started with
	current string
	refused string
	checked time.Time
}

const tokenCheckEvery = 10 * time.Second

var liveToken tokenFollower

func (f *tokenFollower) start(token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.first, f.current, f.refused, f.checked = token, token, "", time.Now()
}

// bearerToken returns the token to send for the one the caller was given at
// startup: the newest token in the file, when it is for the same account. The
// history in the database belongs to one account, so another account needs a
// restart.
func bearerToken(token string) string { return liveToken.get(token, time.Now()) }

func (f *tokenFollower) get(token string, now time.Time) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if token == "" || token != f.first {
		return token
	}
	/* a long-lived API key is not replaced under a running process: its file
	   is separate from the rotated JWT, so do not follow the JWT file for it */
	if isAPIKeyCredential(token) {
		return token
	}
	if now.Sub(f.checked) < tokenCheckEvery {
		return f.current
	}
	f.checked = now
	b, err := os.ReadFile(jwtPath())
	got := strings.TrimSpace(string(b))
	if err != nil || got == "" || got == f.current || got == f.refused {
		return f.current
	}
	// a file caught half written still decodes its claims
	if !sameAccount(f.first, got) || len(signature(got)) < len(signature(f.first)) {
		f.refused = got
		fmt.Println("[auth] the token file changed to another account, or cannot be read as a token. Restart URWebDash to use it.")
		return f.current
	}
	f.current, f.refused = got, ""
	fmt.Println("[auth] the token file changed, using the new token")
	return f.current
}

func signature(token string) string {
	return token[strings.LastIndex(token, ".")+1:]
}

// sameAccount tells whether two tokens name the same user and network. A token
// that names neither never matches.
func sameAccount(a, b string) bool {
	ua, na := tokenAccount(a)
	ub, nb := tokenAccount(b)
	return ua+na != "" && ua == ub && na == nb
}

func tokenAccount(token string) (user, network string) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", ""
	}
	var c struct {
		UserID    string `json:"user_id"`
		NetworkID string `json:"network_id"`
	}
	if json.Unmarshal(payload, &c) != nil {
		return "", ""
	}
	return c.UserID, c.NetworkID
}

// ---- files ----

// writeFileAtomic replaces path with data so that a full disk or a power loss
// leaves the old content, never an empty or half-written file. The mode and
// owner of an existing file are kept. A file that cannot be replaced by a
// rename, such as a single-file bind mount, is written in place.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	uid, gid := -1, -1
	if fi, err := os.Stat(path); err == nil {
		perm = fi.Mode().Perm()
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			uid, gid = int(st.Uid), int(st.Gid)
		}
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp*")
	if err != nil {
		if os.IsPermission(err) {
			return os.WriteFile(path, data, perm)
		}
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // gone already after a rename
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(perm)
	}
	if err == nil && uid >= 0 && (uid != os.Geteuid() || gid != os.Getegid()) {
		if cerr := f.Chown(uid, gid); cerr != nil {
			// a rename would change who can read the file
			f.Close()
			return os.WriteFile(path, data, perm)
		}
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		// only a mount point cannot be renamed over; anything else, such as
		// a full disk, must leave the old content alone
		if errors.Is(err, syscall.EBUSY) || errors.Is(err, syscall.EXDEV) {
			return os.WriteFile(path, data, perm)
		}
		return err
	}
	return nil
}
