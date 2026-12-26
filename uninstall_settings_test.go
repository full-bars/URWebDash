package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runUninstallExtra(t *testing.T, home string, extraEnv []string, input string, tty bool) string {
	t.Helper()
	var cmd *exec.Cmd
	if tty {
		scriptBin, err := exec.LookPath("script")
		if err != nil {
			t.Skipf("script(1) not available: %v", err)
		}
		wd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		scriptPath := filepath.Join(wd, "uninstall.sh")
		cmd = exec.Command(scriptBin, "-q", "-e", "-c", "bash '"+strings.ReplaceAll(scriptPath, "'", `'\''`)+"'", "/dev/null")
	} else {
		cmd = exec.Command("bash", "uninstall.sh")
	}
	cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+uninstallSafePath(t))
	cmd.Env = append(cmd.Env, extraEnv...)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("uninstall.sh: %v\n%s", err, out)
	}
	return string(out)
}

// The current state directory (default or URWEBDASH_HOME), its settings, and
// a custom saved key path are on the explicit removal list and are shown
// before the prompt.
func TestUninstallRemovesCurrentStateAndCustomPaths(t *testing.T) {
	home := t.TempDir()
	state := filepath.Join(home, "custom-state")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	stateNames := []string{
		"password_signin.json", "discord_webhook", "spike_threshold", "webhook_style",
		"timezone", "rootwatch_notified.json", "password_session_account",
		"password_signin.lock", "wallet_stats.db",
	}
	for _, name := range stateNames {
		if err := os.WriteFile(filepath.Join(state, name), []byte("synthetic-setting-value"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	customKey := filepath.Join(home, "custom-key", "api_key")
	if err := os.MkdirAll(filepath.Dir(customKey), 0700); err != nil {
		t.Fatal(err)
	}
	key := testAPIKey('C')
	if err := os.WriteFile(customKey, []byte(key), 0600); err != nil {
		t.Fatal(err)
	}
	out := runUninstallExtra(t, home, []string{"URWEBDASH_HOME=" + state, "API_KEY_PATH=" + customKey}, "y\n", true)
	promptAt := strings.Index(out, "Delete these URWebDash files?")
	if promptAt < 0 {
		t.Fatalf("missing prompt:\n%s", out)
	}
	for _, name := range stateNames {
		path := filepath.Join(state, name)
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s still exists: %v", path, err)
		}
		idx := strings.Index(out, path)
		if idx < 0 || idx > promptAt {
			t.Fatalf("path %s was not listed before the prompt:\n%s", path, out)
		}
	}
	if _, err := os.Stat(customKey); !os.IsNotExist(err) {
		t.Fatalf("custom key file %s still exists: %v", customKey, err)
	}
	if !strings.Contains(out, "Deleted saved API key file "+customKey) {
		t.Fatalf("missing custom key delete message:\n%s", out)
	}
	if strings.Contains(out, "synthetic-setting-value") || strings.Contains(out, key) {
		t.Fatalf("uninstall output printed file contents:\n%s", out)
	}
}

// A supplied secret file that happens to sit at the default saved key path is
// protected: it is not in the removal list and is never deleted.
func TestUninstallProtectsSuppliedSecretAtKeyPath(t *testing.T) {
	home := t.TempDir()
	state := filepath.Join(home, ".urwebdash")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(state, "api_key")
	key := testAPIKey('U')
	if err := os.WriteFile(keyPath, []byte(key), 0600); err != nil {
		t.Fatal(err)
	}
	webhook := filepath.Join(state, "discord_webhook")
	if err := os.WriteFile(webhook, []byte("https://discord.com/api/webhooks/synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	out := runUninstallExtra(t, home, []string{apiKeyFileEnv + "=" + keyPath}, "y\n", true)
	if b, err := os.ReadFile(keyPath); err != nil || string(b) != key {
		t.Fatalf("supplied secret file was touched: %q, %v", b, err)
	}
	if _, err := os.Stat(webhook); !os.IsNotExist(err) {
		t.Fatalf("state webhook still exists: %v", err)
	}
	if !strings.Contains(out, "were not touched") {
		t.Fatalf("missing supplied-secret message:\n%s", out)
	}
	if strings.Contains(out, "Deleted saved API key file "+keyPath) {
		t.Fatalf("claimed to delete the supplied secret:\n%s", out)
	}
	if strings.Contains(out, key) {
		t.Fatalf("output printed the key:\n%s", out)
	}
	if promptAt := strings.Index(out, "Delete these URWebDash files?"); promptAt < 0 {
		t.Fatalf("missing prompt for the other state file:\n%s", out)
	} else if idx := strings.Index(out, keyPath+"\n"); idx >= 0 && idx < promptAt {
		t.Fatalf("supplied secret path was listed for removal:\n%s", out)
	}
}

// A symlink at the state key path that points at a custom API_KEY_PATH must
// not hide the target from deletion.
func TestUninstallRemovesSymlinkedStateKeyTarget(t *testing.T) {
	home := t.TempDir()
	state := filepath.Join(home, ".urwebdash")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	targetDir := filepath.Join(home, "keys")
	if err := os.MkdirAll(targetDir, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(targetDir, "dashboard-key")
	if err := os.WriteFile(target, []byte(testAPIKey('T')), 0600); err != nil {
		t.Fatal(err)
	}
	stateKey := filepath.Join(state, "api_key")
	if err := os.Symlink(target, stateKey); err != nil {
		t.Fatal(err)
	}
	out := runUninstallExtra(t, home, []string{
		"URWEBDASH_HOME=",
		"API_KEY_PATH=" + target,
		"URWEBDASH_UNIT_DIR=" + filepath.Join(home, "no-units"),
	}, "y\n", true)
	if _, err := os.Lstat(stateKey); !os.IsNotExist(err) {
		t.Fatalf("state key symlink still exists: %v", err)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("configured API key target was left behind: %v", err)
	}
	if !strings.Contains(out, "Deleted saved API key file "+target) {
		t.Fatalf("missing delete message for the configured key target:\n%s", out)
	}
}

// Provider JWTs and JWT_PATH are protected even when a custom API_KEY_PATH
// variable points at the same file.
func TestUninstallProtectsProviderJWT(t *testing.T) {
	home := t.TempDir()
	legacy := filepath.Join(home, ".urnetwork")
	if err := os.MkdirAll(legacy, 0700); err != nil {
		t.Fatal(err)
	}
	jwtFile := filepath.Join(legacy, "jwt")
	if err := os.WriteFile(jwtFile, []byte("h.e30.synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(home, ".urwebdash")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "password_signin.json"), []byte(`{"failures":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	out := runUninstallExtra(t, home, []string{"API_KEY_PATH=" + jwtFile}, "y\n", true)
	if b, err := os.ReadFile(jwtFile); err != nil || string(b) != "h.e30.synthetic" {
		t.Fatalf("provider JWT was touched: %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(state, "password_signin.json")); !os.IsNotExist(err) {
		t.Fatalf("current state file still exists: %v", err)
	}
	if strings.Contains(out, "Deleted saved API key file "+jwtFile) {
		t.Fatalf("claimed to delete the provider JWT:\n%s", out)
	}
}

// A supplied secret path that aliases the state file through a dot segment or
// symlink is protected by file identity, not only path strings.
func TestUninstallProtectsAliasedSecretPaths(t *testing.T) {
	home := t.TempDir()
	state := filepath.Join(home, ".urwebdash")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(state, "api_key")
	key := testAPIKey('V')
	if err := os.WriteFile(keyPath, []byte(key), 0600); err != nil {
		t.Fatal(err)
	}
	webhook := filepath.Join(state, "discord_webhook")
	if err := os.WriteFile(webhook, []byte("https://discord.com/api/webhooks/synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	alias := state + "/./api_key"
	if alias == keyPath {
		t.Fatalf("alias %q equals the plain path; the dot segment was removed", alias)
	}
	out := runUninstallExtra(t, home, []string{
		apiKeyFileEnv + "=" + alias,
		"URWEBDASH_HOME=",
		"API_KEY_PATH=",
		"URWEBDASH_UNIT_DIR=" + filepath.Join(home, "no-units"),
	}, "yes\n", true)
	if b, err := os.ReadFile(keyPath); err != nil || string(b) != key {
		t.Fatalf("supplied secret via aliased path was touched: %q, %v", b, err)
	}
	if _, err := os.Stat(webhook); !os.IsNotExist(err) {
		t.Fatalf("state webhook still exists: %v", err)
	}
	if !strings.Contains(out, "were not touched") {
		t.Fatalf("missing supplied-secret message:\n%s", out)
	}
	if strings.Contains(out, "Deleted saved API key file") || strings.Contains(out, key) {
		t.Fatalf("aliased secret was listed or deleted:\n%s", out)
	}
}

// A supplied secret path that is a symlink to the state key file protects the
// key file and leaves the symlink alone.
func TestUninstallProtectsSymlinkedSecretPaths(t *testing.T) {
	home := t.TempDir()
	state := filepath.Join(home, ".urwebdash")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(state, "api_key")
	key := testAPIKey('V')
	if err := os.WriteFile(keyPath, []byte(key), 0600); err != nil {
		t.Fatal(err)
	}
	webhook := filepath.Join(state, "discord_webhook")
	if err := os.WriteFile(webhook, []byte("https://discord.com/api/webhooks/synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(home, "key-link")
	if err := os.Symlink(keyPath, symlink); err != nil {
		t.Fatal(err)
	}
	out := runUninstallExtra(t, home, []string{
		apiKeyFileEnv + "=" + symlink,
		"URWEBDASH_HOME=",
		"API_KEY_PATH=",
		"URWEBDASH_UNIT_DIR=" + filepath.Join(home, "no-units"),
	}, "yes\n", true)
	if b, err := os.ReadFile(keyPath); err != nil || string(b) != key {
		t.Fatalf("supplied secret via symlink was touched: %q, %v", b, err)
	}
	if _, err := os.Lstat(symlink); err != nil {
		t.Fatalf("supplied secret symlink was removed: %v", err)
	}
	if _, err := os.Stat(webhook); !os.IsNotExist(err) {
		t.Fatalf("state webhook still exists: %v", err)
	}
	if strings.Contains(out, "Deleted saved API key file") || strings.Contains(out, key) {
		t.Fatalf("symlinked secret was listed or deleted:\n%s", out)
	}
}

// API_KEY_PATH pointing at an aliased provider JWT must not delete the JWT.
func TestUninstallProtectsAliasedProviderJWT(t *testing.T) {
	home := t.TempDir()
	legacy := filepath.Join(home, ".urnetwork")
	if err := os.MkdirAll(legacy, 0700); err != nil {
		t.Fatal(err)
	}
	jwtFile := filepath.Join(legacy, "jwt")
	if err := os.WriteFile(jwtFile, []byte("h.e30.synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(home, ".urwebdash")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	signInState := filepath.Join(state, "password_signin.json")
	if err := os.WriteFile(signInState, []byte(`{"failures":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	alias := legacy + "/./jwt"
	if alias == jwtFile {
		t.Fatalf("alias %q equals the plain path; the dot segment was removed", alias)
	}
	out := runUninstallExtra(t, home, []string{
		"API_KEY_PATH=" + alias,
		"URWEBDASH_HOME=",
		apiKeyFileEnv + "=",
		"URWEBDASH_UNIT_DIR=" + filepath.Join(home, "no-units"),
	}, "yes\n", true)
	if b, err := os.ReadFile(jwtFile); err != nil || string(b) != "h.e30.synthetic" {
		t.Fatalf("provider JWT via aliased API_KEY_PATH was touched: %q, %v", b, err)
	}
	if _, err := os.Stat(signInState); !os.IsNotExist(err) {
		t.Fatalf("current state file still exists: %v", err)
	}
	if strings.Contains(out, "Deleted saved API key file") {
		t.Fatalf("claimed to delete the aliased provider JWT:\n%s", out)
	}
}

// API_KEY_PATH pointing at a symlink to the provider JWT must not delete the
// JWT or the symlink.
func TestUninstallProtectsSymlinkedProviderJWT(t *testing.T) {
	home := t.TempDir()
	legacy := filepath.Join(home, ".urnetwork")
	if err := os.MkdirAll(legacy, 0700); err != nil {
		t.Fatal(err)
	}
	jwtFile := filepath.Join(legacy, "jwt")
	if err := os.WriteFile(jwtFile, []byte("h.e30.synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(home, ".urwebdash")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	signInState := filepath.Join(state, "password_signin.json")
	if err := os.WriteFile(signInState, []byte(`{"failures":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	symlink := filepath.Join(home, "jwt-link")
	if err := os.Symlink(jwtFile, symlink); err != nil {
		t.Fatal(err)
	}
	out := runUninstallExtra(t, home, []string{
		"API_KEY_PATH=" + symlink,
		"URWEBDASH_HOME=",
		apiKeyFileEnv + "=",
		"URWEBDASH_UNIT_DIR=" + filepath.Join(home, "no-units"),
	}, "yes\n", true)
	if b, err := os.ReadFile(jwtFile); err != nil || string(b) != "h.e30.synthetic" {
		t.Fatalf("provider JWT via symlinked API_KEY_PATH was touched: %q, %v", b, err)
	}
	if _, err := os.Lstat(symlink); err != nil {
		t.Fatalf("symlinked API_KEY_PATH was removed: %v", err)
	}
	if _, err := os.Stat(signInState); !os.IsNotExist(err) {
		t.Fatalf("current state file still exists: %v", err)
	}
	if strings.Contains(out, "Deleted saved API key file") {
		t.Fatalf("claimed to delete the symlinked provider JWT:\n%s", out)
	}
}

// Paths recorded in installed units are read before those units are removed:
// a supplied secret at the state key path stays protected and the unit's
// URWEBDASH_HOME locates the state files.
func TestUninstallProtectsInstalledUnitPaths(t *testing.T) {
	home := t.TempDir()
	state := filepath.Join(home, "unit-state")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	supplied := filepath.Join(state, "api_key")
	key := testAPIKey('U')
	if err := os.WriteFile(supplied, []byte(key), 0600); err != nil {
		t.Fatal(err)
	}
	webhook := filepath.Join(state, "discord_webhook")
	if err := os.WriteFile(webhook, []byte("https://discord.com/api/webhooks/synthetic"), 0600); err != nil {
		t.Fatal(err)
	}
	unitDir := t.TempDir()
	unit := "Environment=" + apiKeyFileEnv + "=" + supplied + "\n" +
		"Environment=URWEBDASH_HOME=" + state + "\n" +
		"Environment=API_KEY_PATH=" + supplied + "\n"
	if err := os.WriteFile(filepath.Join(unitDir, "urwebdash-run.service"), []byte(unit), 0600); err != nil {
		t.Fatal(err)
	}
	out := runUninstallExtra(t, home, []string{
		"URWEBDASH_UNIT_DIR=" + unitDir,
		"URWEBDASH_HOME=",
		apiKeyFileEnv + "=",
		"API_KEY_PATH=",
	}, "y\n", true)
	if b, err := os.ReadFile(supplied); err != nil || string(b) != key {
		t.Fatalf("supplied secret recorded in the unit was touched: %q, %v", b, err)
	}
	if _, err := os.Stat(webhook); !os.IsNotExist(err) {
		t.Fatalf("state webhook from the unit state dir still exists: %v", err)
	}
	if strings.Contains(out, "Deleted saved API key file "+supplied) {
		t.Fatalf("unit-supplied secret was listed for deletion:\n%s", out)
	}
}

// The older prefixed password file names stay protected and still locate the
// unit-supplied files, whether they come from the environment or a unit.
func TestUninstallProtectsLegacyPasswordAliasPaths(t *testing.T) {
	t.Run("environment alias", func(t *testing.T) {
		home := t.TempDir()
		state := filepath.Join(home, ".urwebdash")
		if err := os.MkdirAll(state, 0700); err != nil {
			t.Fatal(err)
		}
		supplied := filepath.Join(state, "api_key")
		key := testAPIKey('L')
		if err := os.WriteFile(supplied, []byte(key), 0600); err != nil {
			t.Fatal(err)
		}
		out := runUninstallExtra(t, home, []string{
			"URNETWORK_USER_AUTH_FILE=" + supplied,
			"URWEBDASH_HOME=",
			"API_KEY_PATH=",
			"URWEBDASH_UNIT_DIR=" + filepath.Join(home, "no-units"),
		}, "y\n", true)
		if b, err := os.ReadFile(supplied); err != nil || string(b) != key {
			t.Fatalf("supplied legacy secret file was touched: %q, %v", b, err)
		}
		if !strings.Contains(out, "were not touched") {
			t.Fatalf("missing supplied-secret message:\n%s", out)
		}
		if strings.Contains(out, "Deleted saved API key file "+supplied) || strings.Contains(out, key) {
			t.Fatalf("legacy-supplied secret was listed or deleted:\n%s", out)
		}
	})

	t.Run("installed unit alias", func(t *testing.T) {
		home := t.TempDir()
		state := filepath.Join(home, ".urwebdash")
		if err := os.MkdirAll(state, 0700); err != nil {
			t.Fatal(err)
		}
		supplied := filepath.Join(state, "api_key")
		key := testAPIKey('M')
		if err := os.WriteFile(supplied, []byte(key), 0600); err != nil {
			t.Fatal(err)
		}
		unitDir := t.TempDir()
		unit := "Environment=URNETWORK_PASSWORD_FILE=" + supplied + "\n"
		if err := os.WriteFile(filepath.Join(unitDir, "urwebdash-run.service"), []byte(unit), 0600); err != nil {
			t.Fatal(err)
		}
		out := runUninstallExtra(t, home, []string{
			"URNETWORK_PASSWORD_FILE=",
			"URWEBDASH_HOME=",
			"API_KEY_PATH=",
			"URWEBDASH_UNIT_DIR=" + unitDir,
		}, "y\n", true)
		if b, err := os.ReadFile(supplied); err != nil || string(b) != key {
			t.Fatalf("unit-supplied legacy secret file was touched: %q, %v", b, err)
		}
		if strings.Contains(out, "Deleted saved API key file "+supplied) || strings.Contains(out, key) {
			t.Fatalf("unit legacy secret was listed or deleted:\n%s", out)
		}
	})
}

// uninstall.sh must stay Bash 3.2 compatible (macOS) and handle an empty
// removal list under set -u.
func TestUninstallPortableBash(t *testing.T) {
	raw, err := os.ReadFile("uninstall.sh")
	if err != nil {
		t.Fatal(err)
	}
	script := string(raw)
	for _, bad := range []string{"declare -A", "mapfile", "readarray", "coproc"} {
		if strings.Contains(script, bad) {
			t.Errorf("uninstall.sh uses Bash 4+ construct %q", bad)
		}
	}
	if out, err := exec.Command("bash", "-n", "uninstall.sh").CombinedOutput(); err != nil {
		t.Fatalf("bash -n uninstall.sh: %v\n%s", err, out)
	}
	home := t.TempDir()
	unitDir := t.TempDir()
	out := runUninstallExtra(t, home, []string{
		"URWEBDASH_UNIT_DIR=" + unitDir,
		"URWEBDASH_HOME=",
		"API_KEY_PATH=",
		apiKeyFileEnv + "=",
		userAuthFileEnv + "=",
		passwordFileEnv + "=",
	}, "n\n", false)
	if !strings.Contains(out, "Uninstall complete.") {
		t.Fatalf("uninstall with no files failed:\n%s", out)
	}
}
