package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"
)

// setup implements `urwebdash setup`. Two modes:
//
//	urwebdash setup                     user-space: token + webhook config
//	sudo urwebdash setup --install-services   root: install systemd units
func runSetup(args []string) {
	installServices := false
	for _, a := range args {
		if a == "--install-services" {
			installServices = true
		}
	}

	if installServices {
		if os.Geteuid() != 0 {
			fatal("--install-services must run as root (use sudo)")
		}
		setupInstallServices()
		return
	}

	ensurePathEntry()
	ensurePathEntry()
	setupToken()
	if setupWebhook() {
		fmt.Println("\n[setup] complete - starting URWebDash in this terminal.")
	} else {
		fmt.Println("\n[setup] complete, but the Discord alert settings were NOT saved (see the error above) - starting URWebDash in this terminal.")
	}
	fmt.Println("Press Ctrl+C to stop; the dashboard URL will print below.")

	binPath, _ := os.Executable()
	if resolved, err := filepath.EvalSymlinks(binPath); err == nil {
		binPath = resolved
	}

	runBoth()

	// only reached if serve stopped
	fmt.Println("\nStopped. To run at boot instead of manually:")
	fmt.Printf("  sudo %s setup --install-services\n", binPath)
}

// ensurePathEntry makes sure ~/.local/bin is on PATH for future shells by
// appending an export line to the user's shell config. Idempotent: skips if
// the line is already present. Also fixes the CURRENT process env.
func ensurePathEntry() {
	binDir := os.Getenv("HOME") + "/.local/bin"
	if binDir == "/.local/bin" {
		return // no HOME
	}

	// current process
	pathEnv := os.Getenv("PATH")
	if !strings.Contains(pathEnv, binDir) {
		os.Setenv("PATH", pathEnv+":"+binDir)
	}

	home := os.Getenv("HOME")
	if home == "" {
		return
	}

	// candidate rc files by login shell; fall back to common set
	shell := os.Getenv("SHELL")
	var candidates []string
	switch {
	case strings.Contains(shell, "zsh"):
		candidates = []string{".zshrc", ".zprofile"}
	case strings.Contains(shell, "fish"):
		candidates = []string{".config/fish/config.fish"}
	default: // bash and unknown
		candidates = []string{".bashrc", ".profile"}
	}

	for _, rc := range candidates {
		path := filepath.Join(home, filepath.Base(rc))
		if rc == ".config/fish/config.fish" {
			path = filepath.Join(home, ".config/fish/config.fish")
		}
		if b, err := os.ReadFile(path); err == nil &&
			strings.Contains(string(b), ".local/bin") {
			continue // already configured in this rc
		}
		line := "export PATH=$HOME/.local/bin:$PATH\n"
		if strings.Contains(rc, "fish") {
			line = "set -gx PATH $HOME/.local/bin $PATH\n"
		}
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if err != nil {
			continue
		}
		f.WriteString("\n# added by urwebdash setup\n" + line)
		f.Close()
		fmt.Printf("[setup] added ~/.local/bin to PATH via %s\n", path)
		return // one rc is enough
	}
}

// runBoth starts the poller in the background and serves the dashboard in
// the foreground until interrupted. Used by `setup` so a fresh install just
// works with no extra commands.
func runBoth() {
	bin, err := os.Executable()
	if err != nil {
		fatal("resolve executable: %v", err)
	}

	poller := exec.Command(bin, "run")
	poller.Stdout = os.Stdout
	poller.Stderr = os.Stderr
	serve := exec.Command(bin, "serve")
	serve.Stdout = os.Stdout
	serve.Stderr = os.Stderr
	serve.Stdin = os.Stdin
	if err := superviseBoth(poller, serve); err != nil {
		fatal("%v", err)
	}
	fmt.Println("[setup] stopped.")
}

// superviseBoth runs the two processes and returns when either exits. It stops
// and reaps the other one, and reports the first exit if it was a failure.
func superviseBoth(poller, serve *exec.Cmd) error {
	if err := poller.Start(); err != nil {
		return fmt.Errorf("start poller: %w", err)
	}
	if err := serve.Start(); err != nil {
		poller.Process.Kill()
		poller.Wait()
		return fmt.Errorf("start dashboard: %w", err)
	}
	type exit struct {
		name string
		err  error
	}
	done := make(chan exit, 2)
	go func() { done <- exit{"poller", poller.Wait()} }()
	go func() { done <- exit{"dashboard", serve.Wait()} }()

	first := <-done
	other := serve.Process
	if first.name == "dashboard" {
		other = poller.Process
	}
	other.Signal(syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		other.Kill()
		<-done
	}
	if first.err != nil {
		return fmt.Errorf("%s exited: %w", first.name, first.err)
	}
	if first.name == "poller" {
		return errors.New("poller exited")
	}
	return nil
}

func fatal(format string, a ...interface{}) {
	fmt.Fprintf(os.Stderr, "error: "+format+"\n", a...)
	os.Exit(1)
}

// promptTerminal returns the terminal to ask on: stdin when it is a terminal,
// else /dev/tty (so `curl | bash` still prompts). nil when truly headless.
func promptTerminal() *os.File {
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		return os.Stdin
	}
	if tty, err := os.Open("/dev/tty"); err == nil {
		return tty
	}
	return nil
}

// promptReader returns a reader attached to the controlling terminal.
// Under `curl | bash`, stdin is the pipe - but /dev/tty still reaches the
// user's keyboard, so prompts keep working. Returns nil if truly headless.
func promptReader() *bufio.Reader {
	f := promptTerminal()
	if f == nil {
		return nil
	}
	return bufio.NewReader(f)
}

func prompt(label string) string {
	r := promptReader()
	if r == nil {
		fmt.Printf("%s(skipped: no terminal available)\n", label)
		return ""
	}
	fmt.Print(label)
	line, err := r.ReadString('\n')
	if err != nil && line == "" {
		return ""
	}
	return strings.TrimSpace(line)
}

// setupToken ensures the credential file exists, saving an API key or
// exchanging an auth code if needed.
func setupToken() {
	d := setupTokenDeps{
		path:       jwtPath(),
		apiKeyPath: apiKeyPath(),
		out:        os.Stdout,
		ask:        askSecret,
		getenv:     os.Getenv,
		exchange:   exchangeAuthCode,
		write:      writeTokenFile,
	}
	if err := setupTokenTo(d); err != nil {
		if !errors.Is(err, errSetupSkipped) {
			fatal("%v", err)
		}
		os.Exit(1)
	}
}

type setupTokenDeps struct {
	path       string
	apiKeyPath string
	out        io.Writer
	ask        func(string) string
	getenv     func(string) string
	exchange   func(string) (string, error)
	write      func(string, string) error
}

var errSetupSkipped = errors.New("token setup skipped")

// setupTokenTo is setupToken with its output, prompt, environment and
// exchange passed in. It never prints a credential or an API key.
func setupTokenTo(d setupTokenDeps) error {
	/* both password secret files or neither, checked before any credential */
	userAuthFile := d.getenv(userAuthFileEnv)
	passwordFile := d.getenv(passwordFileEnv)
	if (userAuthFile == "") != (passwordFile == "") {
		return fmt.Errorf("%s and %s must both be set, or neither", userAuthFileEnv, passwordFileEnv)
	}
	if key := strings.TrimSpace(d.getenv("URNETWORK_API_KEY")); key != "" {
		if !validAPIKey(key) {
			return errors.New("URNETWORK_API_KEY is not a valid API key (expected urn_ followed by 52 letters or digits)")
		}
		if err := d.write(d.apiKeyPath, key); err != nil {
			return fmt.Errorf("write %s: %w", d.apiKeyPath, err)
		}
		fmt.Fprintf(d.out, "[setup] API key saved to %s\n", d.apiKeyPath)
		return nil
	}
	/* a secret file is used in place: validated, never copied into the data
	   folder and never printed */
	if path := d.getenv(apiKeyFileEnv); path != "" {
		if _, err := readAPIKeyFileAt(path); err != nil {
			return err
		}
		fmt.Fprintf(d.out, "[setup] API key found in %s (%s)\n", path, apiKeyFileEnv)
		return nil
	}
	if userAuthFile != "" {
		if _, err := readSecretValue(userAuthFileEnv, userAuthFile); err != nil {
			return err
		}
		if _, err := readSecretValue(passwordFileEnv, passwordFile); err != nil {
			return err
		}
		fmt.Fprintf(d.out, "[setup] password sign-in configured from %s (%s) and %s (%s)\n",
			userAuthFile, userAuthFileEnv, passwordFile, passwordFileEnv)
		return nil
	}
	if b, err := os.ReadFile(d.apiKeyPath); err == nil {
		if key := strings.TrimSpace(string(b)); key != "" {
			if !validAPIKey(key) {
				return fmt.Errorf("API key in %s is not valid (expected urn_ followed by 52 letters or digits)", d.apiKeyPath)
			}
			fmt.Fprintf(d.out, "[setup] API key found at %s\n", d.apiKeyPath)
			return nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read API key %s: %w", d.apiKeyPath, err)
	}
	if b, err := os.ReadFile(d.path); err == nil && len(strings.TrimSpace(string(b))) > 0 {
		fmt.Fprintf(d.out, "[setup] token found at %s\n", d.path)
		return nil
	}

	code := strings.TrimSpace(d.getenv("URNETWORK_AUTH_CODE"))
	if code == "" {
		fmt.Fprintf(d.out, "No URnetwork token found at %s\n", d.path)
		fmt.Fprintln(d.out, "Paste an auth code or API key from https://ur.io (API keys: https://ur.io/app/account/api-keys)")
		code = d.ask("auth code or API key (blank to skip): ")
		if code == "" {
			fmt.Fprintln(d.out, "[setup] skipped token setup. Add one later either:")
			fmt.Fprintln(d.out, "  a) copy from your provider machine:")
			fmt.Fprintf(d.out, "       mkdir -p ~/.urnetwork && scp host:.urnetwork/jwt %s\n", d.path)
			fmt.Fprintln(d.out, "  b) run: urwebdash setup   # and paste an auth code or API key")
			return errSetupSkipped
		}
	}

	if isAPIKeyCredential(code) {
		if !validAPIKey(code) {
			return errors.New("that is not a valid API key (expected urn_ followed by 52 letters or digits)")
		}
		if err := d.write(d.apiKeyPath, code); err != nil {
			return fmt.Errorf("write %s: %w", d.apiKeyPath, err)
		}
		fmt.Fprintf(d.out, "[setup] API key saved to %s\n", d.apiKeyPath)
		return nil
	}

	tok, err := d.exchange(code)
	if err != nil {
		return err
	}
	if err := d.write(d.path, tok); err != nil {
		return fmt.Errorf("write %s: %w", d.path, err)
	}
	fmt.Fprintf(d.out, "[setup] session token saved to %s\n", d.path)
	return nil
}

// askSecret prompts for a secret without echoing it on the terminal and then
// prints a newline. It never falls back to echoed input, so the value stays
// out of the screen and the scrollback.
func askSecret(label string) string {
	f := promptTerminal()
	if f == nil {
		fmt.Printf("%s(skipped: no terminal available)\n", label)
		return ""
	}
	if f != os.Stdin {
		defer f.Close()
	}
	fmt.Print(label)
	b, err := term.ReadPassword(int(f.Fd()))
	fmt.Println()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func exchangeAuthCode(code string) (string, error) {
	body, _ := json.Marshal(map[string]string{"auth_code": code})
	resp, err := httpClient.Post("https://api.bringyour.com/auth/code-login",
		"application/json", strings.NewReader(string(body)))
	if err != nil {
		return "", fmt.Errorf("code-login request failed: %w", err)
	}
	defer resp.Body.Close()
	var out struct {
		ByJWT string `json:"by_jwt"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", fmt.Errorf("bad response from code-login: %w", err)
	}
	if out.ByJWT == "" {
		msg := "rejected"
		if out.Error != nil && out.Error.Message != "" {
			msg = out.Error.Message
		}
		return "", fmt.Errorf("auth code %s", msg)
	}
	return out.ByJWT, nil
}

func writeTokenFile(path, tok string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	if err := writeFileAtomic(path, []byte(strings.TrimSpace(tok)), 0600); err != nil {
		return err
	}
	/* writeFileAtomic keeps an existing file's mode; a credential is always
	   owner-only, whichever file held the previous token. */
	if err := os.Chmod(path, 0600); err != nil {
		return err
	}
	cachedJWT = "" // force re-read on next use
	return nil
}

// setupWebhook asks for the Discord webhook and spike threshold interactively.
// It returns false when a setting the user entered could not be saved.
func setupWebhook() bool {
	return setupWebhookTo(os.Stdout, prompt)
}

// setupWebhookTo is setupWebhook with its output and prompt passed in. It
// never prints the webhook URL, because the URL holds a secret token.
func setupWebhookTo(out io.Writer, ask func(string) string) bool {
	dir := stateDir()
	whPath := filepath.Join(dir, "discord_webhook")
	if b, err := os.ReadFile(whPath); err == nil && len(strings.TrimSpace(string(b))) > 0 {
		fmt.Fprintf(out, "[setup] webhook already configured (%s)\n", whPath)
		return true
	}

	fmt.Fprintln(out, "\nOptional: Discord alerts for payouts and traffic spikes.")
	fmt.Fprintln(out, "Server Settings -> Integrations -> Webhooks -> New Webhook, copy the URL.")
	url := ask("webhook URL (blank to skip): ")
	if url == "" || (!strings.HasPrefix(url, "https://discord.com/api/webhooks/") &&
		!strings.HasPrefix(url, "discordapp.com/api/webhooks/") &&
		!strings.HasPrefix(url, "https://discordapp.com/api/webhooks/")) {
		if url != "" {
			fmt.Fprintln(out, "[setup] URL does not look like a Discord webhook; skipped")
		}
		return true
	}
	saveFailed := func(what, path string, err error) {
		/* os errors name the path only, never the file contents */
		fmt.Fprintf(out, "[setup] ERROR: could not save the %s to %s: %v\n", what, path, err)
		fmt.Fprintf(out, "[setup] Fix the permissions on %s and run setup again.\n", dir)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		saveFailed("webhook", whPath, err)
		return false
	}
	if err := writeFileAtomic(whPath, []byte(url), 0600); err != nil {
		saveFailed("webhook", whPath, err)
		return false
	}
	fmt.Fprintf(out, "[setup] webhook saved to %s\n", whPath)

	th := ask("spike threshold (e.g. 500M, 0.5G, blank for default 1GB): ")
	if th != "" {
		if _, err := parseSize(th); err == nil {
			thPath := filepath.Join(dir, "spike_threshold")
			if err := writeFileAtomic(thPath, []byte(th), 0600); err != nil {
				saveFailed("spike threshold", thPath, err)
				return false
			}
			fmt.Fprintln(out, "[setup] threshold saved")
		} else {
			fmt.Fprintf(out, "[setup] could not parse %q; using default 1GB\n", th)
		}
	}
	return true
}

const unitRunTemplate = `[Unit]
Description=URWebDash polling daemon
Documentation=https://github.com/full-bars/URWebDash
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=%s
%sExecStart=%s run
Restart=on-failure
RestartSec=30

NoNewPrivileges=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
`

const unitServeTemplate = `[Unit]
Description=URWebDash web dashboard
Documentation=https://github.com/full-bars/URWebDash
After=network-online.target urwebdash-run.service
Wants=network-online.target urwebdash-run.service

[Service]
Type=simple
User=%s
Environment=HOST=127.0.0.1
%sExecStart=%s serve 3001
Restart=on-failure
RestartSec=30

NoNewPrivileges=true
PrivateTmp=true

[Install]
WantedBy=multi-user.target
`

// checkUnitPath refuses a binary path that a systemd unit cannot carry as is.
func checkUnitPath(path string) error {
	if !filepath.IsAbs(path) || strings.ContainsAny(path, " \t\n\"'\\%$;") {
		return fmt.Errorf("cannot write services for %q: move the binary to a path without spaces or special characters", path)
	}
	return nil
}

// checkUnitEnvValue refuses a secret-file path a systemd unit cannot carry.
func checkUnitEnvValue(name, value string) error {
	if value == "" || strings.ContainsAny(value, " 	\n\r\"'\\%$;&") {
		return fmt.Errorf("cannot write %s into the services: move the secret file to a path without spaces or special characters", name)
	}
	return nil
}

// secretCredentialServiceEnv returns Environment= lines for the secret-file
// variables set at install time, so the units find the mounted files. Only
// file paths are written, never a secret value.
func secretCredentialServiceEnv() ([]string, error) {
	var lines []string
	for _, name := range []string{apiKeyFileEnv, userAuthFileEnv, passwordFileEnv} {
		v := os.Getenv(name)
		if v == "" {
			continue
		}
		if err := checkUnitEnvValue(name, v); err != nil {
			return nil, err
		}
		lines = append(lines, "Environment="+name+"="+v+"\n")
	}
	return lines, nil
}

func serviceUnits(user, binPath string, envLines ...string) map[string]string {
	env := strings.Join(envLines, "")
	return map[string]string{
		"urwebdash-run.service":   fmt.Sprintf(unitRunTemplate, user, env, binPath),
		"urwebdash-serve.service": fmt.Sprintf(unitServeTemplate, user, env, binPath),
	}
}

// setupInstallServices writes units for the invoking user (SUDO_USER when run
// under sudo) and enables them. Root-only by caller contract.
func setupInstallServices() {
	user := os.Getenv("SUDO_USER")
	if user == "" || user == "root" {
		user = "root"
	}
	// the units run the binary that is installing them
	binPath, err := os.Executable()
	if err != nil {
		fatal("resolve executable: %v", err)
	}
	if resolved, err := filepath.EvalSymlinks(binPath); err == nil {
		binPath = resolved
	}
	if err := checkUnitPath(binPath); err != nil {
		fatal("%v", err)
	}

	home, err := homeOf(user)
	if err != nil || home == "" {
		fatal("cannot resolve home for user %q: %v", user, err)
	}

	/* a set but broken secret file is a clear error before any unit is written */
	if err := checkInstalledCredentialConfig(); err != nil {
		fatal("%v", err)
	}
	envLines, err := secretCredentialServiceEnv()
	if err != nil {
		fatal("%v", err)
	}
	if strings.TrimSpace(os.Getenv("URNETWORK_API_KEY")) != "" && len(envLines) == 0 {
		fmt.Println("[setup] note: URNETWORK_API_KEY is not written into the service units; save it first with `urwebdash setup`, or point URNETWORK_API_KEY_FILE at a file")
	}
	if len(envLines) > 0 {
		fmt.Printf("[setup] the services read the secret files as user %s; make sure %s can read them\n", user, user)
	}

	units := serviceUnits(user, binPath, envLines...)
	for name, body := range units {
		path := filepath.Join("/etc/systemd/system", name)
		if err := os.WriteFile(path, []byte(body), 0644); err != nil {
			fatal("write %s: %v", path, err)
		}
		fmt.Printf("[setup] wrote %s\n", path)
	}

	run := exec.Command("systemctl", "daemon-reload")
	run.Stdout, run.Stderr = os.Stdout, os.Stderr
	if err := run.Run(); err != nil {
		fatal("daemon-reload: %v", err)
	}

	hasToken := installedCredential(home)
	for _, args := range serviceCommands(hasToken) {
		run = exec.Command("systemctl", args...)
		run.Stdout, run.Stderr = os.Stdout, os.Stderr
		if err := run.Run(); err != nil {
			fatal("systemctl %s: %v", args[0], err)
		}
	}
	if !hasToken {
		fmt.Println("[setup] no token yet; units are enabled but not started")
		return
	}
	fmt.Println("[setup] done. dashboard: http://127.0.0.1:3001")
}

// checkInstalledCredentialConfig validates any credential configured through
// the environment before services are installed: a half password pair or a
// missing, unreadable or malformed secret file is a clear error.
func checkInstalledCredentialConfig() error {
	if _, _, err := passwordSecretConfigFromEnv(); err != nil {
		return err
	}
	if key := strings.TrimSpace(os.Getenv("URNETWORK_API_KEY")); key != "" {
		if !validAPIKey(key) {
			return errors.New("URNETWORK_API_KEY is not a valid API key (expected urn_ followed by 52 letters or digits)")
		}
		return nil
	}
	if _, set, err := readAPIKeyFileSecret(); err != nil {
		return err
	} else if set {
		return nil
	}
	if cfg, set, err := passwordSecretConfigFromEnv(); err != nil {
		return err
	} else if set {
		if _, err := readSecretValue(userAuthFileEnv, cfg.userAuthFile); err != nil {
			return err
		}
		if _, err := readSecretValue(passwordFileEnv, cfg.passwordFile); err != nil {
			return err
		}
	}
	return nil
}

// installedCredential reports whether home has a saved session token or a
// dashboard-owned API key file, or the environment names a credential source
// (API key or secret files), so a key-only install starts the units too.
func installedCredential(home string) bool {
	if strings.TrimSpace(os.Getenv("URNETWORK_API_KEY")) != "" {
		return true
	}
	if _, set, err := readAPIKeyFileSecret(); err == nil && set {
		return true
	}
	if cfg, set, err := passwordSecretConfigFromEnv(); err == nil && set {
		if _, err := readSecretValue(userAuthFileEnv, cfg.userAuthFile); err == nil {
			if _, err := readSecretValue(passwordFileEnv, cfg.passwordFile); err == nil {
				return true
			}
		}
	}
	for _, path := range []string{
		filepath.Join(home, ".urnetwork", "jwt"),
		filepath.Join(home, ".urwebdash", "api_key"),
	} {
		if b, err := os.ReadFile(path); err == nil && strings.TrimSpace(string(b)) != "" {
			return true
		}
	}
	return false
}

// serviceCommands enables the units at boot, and restarts them when a token
// exists so that a reinstall runs the new binary.
func serviceCommands(hasToken bool) [][]string {
	units := []string{"urwebdash-run.service", "urwebdash-serve.service"}
	cmds := [][]string{append([]string{"enable"}, units...)}
	if hasToken {
		cmds = append(cmds, append([]string{"restart"}, units...))
	}
	return cmds
}

func homeOf(user string) (string, error) {
	if user == "root" {
		return "/root", nil
	}
	out, err := exec.Command("getent", "passwd", user).Output()
	if err != nil {
		// fall back to cgo-free lookup
		return "", err
	}
	fields := strings.Split(strings.TrimSpace(string(out)), ":")
	if len(fields) < 6 {
		return "", fmt.Errorf("unexpected getent output")
	}
	return fields[5], nil
}
