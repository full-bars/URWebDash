package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The docker entrypoint must never write to the host jwt mount and must
// always prefer an existing /data/jwt. These checks pin the ordering rules
// in docker/entrypoint.sh so refactors cannot silently regress them.

const entrypointScript = "docker/entrypoint.sh"

func readEntrypoint(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(entrypointScript)
	if err != nil {
		t.Fatalf("read %s: %v", entrypointScript, err)
	}
	return string(b)
}

// TestEntrypoint_JWTPreferenceOrder guards the resolution order:
// URNETWORK_API_KEY env wins when set, then URNETWORK_API_KEY_FILE, then a
// saved API key file, which beats existing /data/jwt, which beats /host-jwt,
// which beats URNETWORK_AUTH_CODE.
func TestEntrypoint_JWTPreferenceOrder(t *testing.T) {
	s := readEntrypoint(t)

	// Search only executable lines (skip the doc comment which mentions all).
	lines := strings.Split(s, "\n")
	var iExisting, iHost, iAuthCode, iAPIKey, iAPIKeyFile, iPassword, iSavedKey = -1, -1, -1, -1, -1, -1, -1
	for idx, ln := range lines {
		if strings.HasPrefix(strings.TrimSpace(ln), "#") {
			continue
		}
		if iExisting == -1 && strings.Contains(ln, `elif [ -s "$JWT" ]`) {
			iExisting = idx
		}
		if iSavedKey == -1 && strings.Contains(ln, `elif [ -s "$API_KEY_FILE" ]`) {
			iSavedKey = idx
		}
		if iPassword == -1 && strings.Contains(ln, `elif [ -n "$USER_AUTH_FILE" ]`) {
			iPassword = idx
		}
		if iAPIKeyFile == -1 && strings.Contains(ln, `elif [ -n "$URNETWORK_API_KEY_FILE" ]`) {
			iAPIKeyFile = idx
		}
		if iHost == -1 && strings.Contains(ln, `elif [ -s /host-jwt ]`) {
			iHost = idx
		}
		if iAuthCode == -1 && strings.Contains(ln, `elif [ -n "${URNETWORK_AUTH_CODE:-}" ]`) {
			iAuthCode = idx
		}
		if iAPIKey == -1 && strings.Contains(ln, `if [ -n "$URNETWORK_API_KEY" ]`) {
			iAPIKey = idx
		}
	}

	if iExisting == -1 || iHost == -1 || iAuthCode == -1 || iAPIKey == -1 || iAPIKeyFile == -1 || iPassword == -1 || iSavedKey == -1 {
		t.Fatalf("entrypoint missing one of the credential source branches")
	}
	if !(iAPIKey < iAPIKeyFile && iAPIKeyFile < iPassword && iPassword < iSavedKey && iSavedKey < iExisting && iExisting < iHost && iHost < iAuthCode) {
		t.Errorf("credential branch order wrong: api-key-env(%d) must precede api-key-file(%d) must precede password-files(%d) must precede saved-key(%d) must precede existing(%d) must precede host-mount(%d) must precede auth-code(%d)",
			iAPIKey, iAPIKeyFile, iPassword, iSavedKey, iExisting, iHost, iAuthCode)
	}
}

// TestEntrypoint_NoHostJWTWrite ensures the script never redirects output
// to /host-jwt - it is a read-only mount by contract.
func TestEntrypoint_NoHostJWTWrite(t *testing.T) {
	s := readEntrypoint(t)
	for _, bad := range []string{"> /host-jwt", ">> /host-jwt", "cp /host-jwt /host-jwt"} {
		if strings.Contains(s, bad) {
			t.Errorf("entrypoint writes to /host-jwt via %q", bad)
		}
	}
	if !strings.Contains(s, `cp /host-jwt "$JWT"`) {
		t.Errorf("host jwt copy should target $JWT (the data volume), got no 'cp /host-jwt' line")
	}
}

// TestEntrypoint_WgetNoHSTS pins the --no-hsts flag so no .wget-hsts cache
// file leaks into the user's data volume.
func TestEntrypoint_WgetNoHSTS(t *testing.T) {
	s := readEntrypoint(t)
	wgetLines := []string{}
	for _, ln := range strings.Split(s, "\n") {
		if strings.Contains(ln, "wget ") {
			wgetLines = append(wgetLines, ln)
		}
	}
	if len(wgetLines) == 0 {
		t.Fatal("no wget invocation found in entrypoint")
	}
	for _, ln := range wgetLines {
		if !strings.Contains(ln, "--no-hsts") {
			t.Errorf("wget call missing --no-hsts: %s", ln)
		}
	}
}

// TestEntrypoint_RootDropPrivileges ensures root startup chowns /data and
// re-execs as PUID/PGID rather than staying root.
func TestEntrypoint_RootDropPrivileges(t *testing.T) {
	s := readEntrypoint(t)
	if !strings.Contains(s, `chown -R`) {
		t.Error("root path must chown /data so bind mounts created by docker are writable")
	}
	if !strings.Contains(s, "su-exec") {
		t.Error("root path must drop privileges via su-exec")
	}
	if !strings.Contains(s, "PUID:-1000") {
		t.Error("PUID/PGID defaults should be 1000")
	}
}

// TestParseSize_RegressionCoversDockerDocs keeps the size grammar aligned
// with what example.env documents.
func TestParseSize_RegressionCoversDockerDocs(t *testing.T) {
	docs := map[string]int64{
		"500MB": 500 * 1024 * 1024,
		"500m":  500 * 1024 * 1024,
		"0.5G":  512 * 1024 * 1024,
		"1.5GB": 1536 * 1024 * 1024,
	}
	for in, want := range docs {
		got, err := parseSize(in)
		if err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	// plain bytes with no unit
	if n, _ := parseSize("1048576"); n != 1048576 {
		t.Errorf("plain-bytes parse broken: %d", n)
	}
	// fractional under one unit rounds down to zero without error
	if n, err := parseSize("0.0001K"); err != nil || n != 0 {
		t.Errorf("tiny fraction: n=%d err=%v", n, err)
	}
}

// TestSpikeThresholdFileFallback covers reading SPIKE_THRESHOLD from the
// ~/.urwebdash/spike_threshold file when the env var is unset.
func TestSpikeThresholdFileFallback(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)        // linux
	t.Setenv("USERPROFILE", tmpHome) // windows
	t.Setenv("SPIKE_THRESHOLD", "")

	dir := filepath.Join(tmpHome, ".urwebdash")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "spike_threshold")
	if err := os.WriteFile(path, []byte("250M\n"), 0600); err != nil {
		t.Fatal(err)
	}

	if got := spikeThreshold(); got != 250*1024*1024 {
		t.Errorf("spikeThreshold() from file = %d, want %d", got, 250*1024*1024)
	}

	// bad content falls back to the default rather than erroring
	os.WriteFile(path, []byte("garbage"), 0600)
	if got := spikeThreshold(); got != 1_000_000_000 {
		t.Errorf("garbage file: spikeThreshold() = %d, want default", got)
	}
}

// TestSetupWebhookValidation pins the Discord webhook prefix check in setup.go.
func TestSetupWebhookValidation(t *testing.T) {
	b, err := os.ReadFile("setup.go")
	if err != nil {
		t.Skip("setup.go not present")
	}
	s := string(b)
	for _, need := range []string{
		"discord.com/api/webhooks/",
		"discordapp.com/api/webhooks/",
	} {
		if !strings.Contains(s, need) {
			t.Errorf("setup webhook validation missing %q", need)
		}
	}
}

func TestExtractByJWT(t *testing.T) {
	// valid response
	input := `{"by_jwt":"aa.bb.cc","error":null}`
	r, w, _ := os.Pipe()
	oldStdin := os.Stdin
	os.Stdin = r
	w.WriteString(input)
	w.Close()

	tmp := *os.Stdout
	devnull, _ := os.Open(os.DevNull)
	os.Stdout = devnull
	defer func() { os.Stdin = oldStdin; os.Stdout = &tmp; devnull.Close() }()

	extractByJWT() // exits 1 on failure; reaching here means success
}

func TestExtractByJWT_RejectsMissing(t *testing.T) {
	if os.Getenv("BE_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run=TestExtractByJWT_RejectsMissing")
		cmd.Env = append(os.Environ(), "BE_CHILD=1")
		err := cmd.Run()
		exitErr, ok := err.(*exec.ExitError)
		if !ok || exitErr.ExitCode() == 0 {
			t.Fatal("expected non-zero exit for missing by_jwt")
		}
		return
	}
	r, w, _ := os.Pipe()
	oldStdin := os.Stdin
	os.Stdin = r
	w.WriteString(`{"error":{"message":"bad code"}}`)
	w.Close()
	defer func() { os.Stdin = oldStdin }()
	extractByJWT() // should os.Exit(1)
	t.Fatal("extractByJWT should have exited")
}

func TestSyncEnvConfigToVolume(t *testing.T) {
	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)

	// webhook: env set, no file -> file written
	t.Setenv("DISCORD_WEBHOOK_URL", "https://discord.com/api/webhooks/a/b")
	syncEnvConfigToVolume()
	wh := filepath.Join(tmpHome, ".urwebdash", "discord_webhook")
	b, err := os.ReadFile(wh)
	if err != nil || strings.TrimSpace(string(b)) != "https://discord.com/api/webhooks/a/b" {
		t.Fatalf("webhook not persisted: %v %q", err, string(b))
	}

	// threshold: same behavior
	t.Setenv("SPIKE_THRESHOLD", "500M")
	syncEnvConfigToVolume()
	thb, err := os.ReadFile(filepath.Join(tmpHome, ".urwebdash", "spike_threshold"))
	if err != nil || strings.TrimSpace(string(thb)) != "500M" {
		t.Fatalf("threshold not persisted: %v %q", err, string(thb))
	}

	// env unset later: file remains (persistence is the whole point)
	os.Unsetenv("DISCORD_WEBHOOK_URL")
	os.Unsetenv("SPIKE_THRESHOLD")
	syncEnvConfigToVolume()
	if _, err := os.Stat(wh); err != nil {
		t.Fatal("webhook file should survive env removal")
	}
}

// TestEntrypointSavesAPIKey runs the entrypoint under sh with a stub id so it
// writes the key without root or a live API, and checks the key is stored
// owner-only in its own file and never printed.
func TestEntrypointSavesAPIKey(t *testing.T) {
	valid := "urn_" + strings.Repeat("A", 52)
	for _, c := range []struct {
		name        string
		key         string
		existingJWT string
		ok          bool
	}{
		{"new", valid, "", true},
		{"wins over existing JWT", valid, "old-token", true},
		{"short", "urn_short", "old-token", false},
		{"bad prefix", "abc_" + strings.Repeat("A", 52), "", false},
		{"bad char", "urn_" + strings.Repeat("A", 51) + "-", "", false},
		{"underscore in body", "urn_" + strings.Repeat("A", 51) + "_", "", false},
		{"long", "urn_" + strings.Repeat("A", 53), "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			stub := filepath.Join(root, "id")
			if err := os.WriteFile(stub, []byte("#!/bin/sh\necho 1000\n"), 0755); err != nil {
				t.Fatal(err)
			}
			jwt := filepath.Join(root, "jwt")
			keyFile := filepath.Join(root, "api_key")
			if c.existingJWT != "" {
				if err := os.WriteFile(jwt, []byte(c.existingJWT), 0644); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command("sh", entrypointScript, "true")
			cmd.Env = append(os.Environ(),
				"PATH="+root+":"+os.Getenv("PATH"),
				"JWT_PATH="+jwt,
				"API_KEY_PATH="+keyFile,
				"URNETWORK_API_KEY="+c.key,
				"URNETWORK_AUTH_CODE=")
			out, err := cmd.CombinedOutput()
			if c.ok && err != nil {
				t.Fatalf("entrypoint failed: %v\n%s", err, out)
			}
			if !c.ok && err == nil {
				t.Fatalf("entrypoint accepted an invalid key:\n%s", out)
			}
			if strings.Contains(string(out), c.key) {
				t.Fatalf("entrypoint printed the key: %s", out)
			}
			if !c.ok {
				if _, statErr := os.Stat(keyFile); !os.IsNotExist(statErr) {
					t.Fatalf("invalid key wrote a key file: %v", statErr)
				}
				if c.existingJWT != "" {
					if b, _ := os.ReadFile(jwt); string(b) != c.existingJWT {
						t.Fatalf("invalid key changed the existing JWT to %q", b)
					}
				}
				if !strings.Contains(string(out), "not a valid API key") {
					t.Fatalf("missing refusal message: %s", out)
				}
				return
			}
			b, err := os.ReadFile(keyFile)
			if err != nil || string(b) != c.key {
				t.Fatalf("stored key = %q, %v; want the key", b, err)
			}
			fi, err := os.Stat(keyFile)
			if err != nil || fi.Mode().Perm() != 0600 {
				t.Fatalf("key file mode = %v, %v; want 0600", fi.Mode().Perm(), err)
			}
			if c.existingJWT != "" {
				if b, _ := os.ReadFile(jwt); string(b) != c.existingJWT {
					t.Fatalf("API key changed the existing JWT to %q", b)
				}
			} else if _, statErr := os.Stat(jwt); !os.IsNotExist(statErr) {
				t.Fatalf("API key wrote a JWT file: %v", statErr)
			}
			if !strings.Contains(string(out), "API key saved to "+keyFile) {
				t.Fatalf("missing save message: %s", out)
			}
		})
	}
}

// Starting twice, first with URNETWORK_API_KEY and then with the variable
// removed, must keep using the saved key file without exiting.
func TestEntrypointRestartsWithSavedAPIKey(t *testing.T) {
	root := t.TempDir()
	stub := filepath.Join(root, "id")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\necho 1000\n"), 0755); err != nil {
		t.Fatal(err)
	}
	jwt := filepath.Join(root, "jwt")
	keyFile := filepath.Join(root, "state", "api_key")
	key := "urn_" + strings.Repeat("A", 52)
	run := func(name string, env []string) (string, error) {
		cmd := exec.Command("sh", entrypointScript, "true")
		cmd.Env = append([]string{
			"PATH=" + root + ":" + os.Getenv("PATH"),
			"JWT_PATH=" + jwt,
			"API_KEY_PATH=" + keyFile,
		}, env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	out, err := run("first", []string{"URNETWORK_API_KEY=" + key, "URNETWORK_AUTH_CODE="})
	if err != nil {
		t.Fatalf("first start failed: %v\n%s", err, out)
	}
	if strings.Contains(out, key) {
		t.Fatalf("first start printed the key: %s", out)
	}
	out, err = run("second", []string{"URNETWORK_AUTH_CODE="})
	if err != nil {
		t.Fatalf("second start without the variable failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "using saved API key at "+keyFile) {
		t.Fatalf("second start did not use the saved key: %s", out)
	}
	if strings.Contains(out, key) {
		t.Fatalf("second start printed the key: %s", out)
	}
	/* a saved key wins over a new auth code and warns without using it */
	out, err = run("auth code ignored", []string{"URNETWORK_AUTH_CODE=authcode123"})
	if err != nil {
		t.Fatalf("start with ignored auth code failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "saved API key wins over URNETWORK_AUTH_CODE") {
		t.Fatalf("start did not warn that the saved key wins: %s", out)
	}
	if b, _ := os.ReadFile(jwt); len(b) != 0 {
		t.Fatalf("saved key start exchanged the auth code into %q", b)
	}
}

// The API key is trimmed of surrounding whitespace, an old key file (here a
// symlink to a wider-mode target) is removed before writing, and the stored
// file ends owner-only without touching the symlink target.
func TestEntrypointTrimsAndReplacesAPIKeyFile(t *testing.T) {
	root := t.TempDir()
	stub := filepath.Join(root, "id")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\necho 1000\n"), 0755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "target")
	if err := os.WriteFile(target, []byte("old-target"), 0644); err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(root, "state", "api_key")
	if err := os.MkdirAll(filepath.Dir(keyFile), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, keyFile); err != nil {
		t.Fatal(err)
	}
	key := "urn_" + strings.Repeat("B", 52)
	cmd := exec.Command("sh", entrypointScript, "true")
	cmd.Env = append(os.Environ(),
		"PATH="+root+":"+os.Getenv("PATH"),
		"JWT_PATH="+filepath.Join(root, "jwt"),
		"API_KEY_PATH="+keyFile,
		"URNETWORK_API_KEY="+"\x20\x09"+key+"\x20\n",
		"URNETWORK_AUTH_CODE=")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("entrypoint failed: %v\n%s", err, out)
	}
	if strings.Contains(string(out), key) {
		t.Fatalf("entrypoint printed the key: %s", out)
	}
	fi, err := os.Lstat(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Fatal("key was written through the old symlink instead of replacing it")
	}
	if fi.Mode().Perm() != 0600 {
		t.Fatalf("key file mode = %v, want 0600", fi.Mode().Perm())
	}
	if b, _ := os.ReadFile(keyFile); string(b) != key {
		t.Fatalf("stored key length %d, want the trimmed key (%d)", len(b), len(key))
	}
	if b, _ := os.ReadFile(target); string(b) != "old-target" {
		t.Fatalf("old symlink target was overwritten: %q", b)
	}
}

// With no credential at all, the message names no credential rather than a JWT.
func TestEntrypointNoCredentialMessage(t *testing.T) {
	root := t.TempDir()
	stub := filepath.Join(root, "id")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\necho 1000\n"), 0755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", entrypointScript, "true")
	cmd.Env = append(os.Environ(),
		"PATH="+root+":"+os.Getenv("PATH"),
		"JWT_PATH="+filepath.Join(root, "jwt"),
		"API_KEY_PATH="+filepath.Join(root, "missing_key"),
		"URNETWORK_API_KEY=",
		"URNETWORK_AUTH_CODE=")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("entrypoint started without a credential: %s", out)
	}
	if !strings.Contains(string(out), "no credential found.") {
		t.Fatalf("missing no credential message: %s", out)
	}
	if strings.Contains(string(out), "no JWT found") {
		t.Fatalf("old no JWT message still present: %s", out)
	}
}

// runEntrypointSh runs the entrypoint under sh with the given extra env and
// trailing command. The id stub makes it take the unprivileged path without
// root.
func runEntrypointSh(t *testing.T, root string, env []string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("sh", append([]string{entrypointScript}, args...)...)
	base := []string{
		"PATH=" + root + ":" + os.Getenv("PATH"),
		"URNETWORK_API_KEY=",
		"URNETWORK_API_KEY_FILE=",
		"USER_AUTH_FILE=",
		"PASSWORD_FILE=",
		"URNETWORK_USER_AUTH_FILE=",
		"URNETWORK_PASSWORD_FILE=",
		"URNETWORK_AUTH_CODE=",
	}
	cmd.Env = append(base, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func writeIDStub(t *testing.T, root string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "id"), []byte("#!/bin/sh\necho 1000\n"), 0755); err != nil {
		t.Fatal(err)
	}
}

// URNETWORK_API_KEY_FILE is read in place: validated, never copied into the
// data volume, never exported to the started command and never printed. A
// missing, unreadable or malformed file stops the container with a clear error
// and no fallback to the saved key, the JWT or an auth code.
func TestEntrypointAPIKeyFile(t *testing.T) {
	key := "urn_" + strings.Repeat("F", 52)
	otherKey := "urn_" + strings.Repeat("G", 52)

	t.Run("valid file is used in place and never exported", func(t *testing.T) {
		root := t.TempDir()
		writeIDStub(t, root)
		secret := filepath.Join(root, "secrets", "urnet_key")
		if err := os.MkdirAll(filepath.Dir(secret), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(secret, []byte(" \t"+key+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		jwt := filepath.Join(root, "jwt")
		keyFile := filepath.Join(root, "state", "api_key")
		out, err := runEntrypointSh(t, root,
			[]string{
				"JWT_PATH=" + jwt,
				"API_KEY_PATH=" + keyFile,
				"URNETWORK_API_KEY_FILE=" + secret,
			},
			"sh", "-c", "env")
		if err != nil {
			t.Fatalf("entrypoint failed: %v\n%s", err, out)
		}
		if strings.Contains(out, key) {
			t.Fatalf("entrypoint or child environment exposed the key: %s", out)
		}
		if strings.Contains(out, "URNETWORK_API_KEY="+key) || strings.Contains(out, "FILE_API_KEY=") {
			t.Fatalf("key exported into the child environment: %s", out)
		}
		if !strings.Contains(out, "using API key from "+secret) {
			t.Fatalf("missing source message: %s", out)
		}
		if _, err := os.Stat(keyFile); !os.IsNotExist(err) {
			t.Fatalf("key file source copied the key into %s: %v", keyFile, err)
		}
		if _, err := os.Stat(jwt); !os.IsNotExist(err) {
			t.Fatalf("key file source wrote jwt %s: %v", jwt, err)
		}
	})

	t.Run("wins over saved key and jwt without touching them", func(t *testing.T) {
		root := t.TempDir()
		writeIDStub(t, root)
		secret := filepath.Join(root, "urnet_key")
		if err := os.WriteFile(secret, []byte(key+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		jwt := filepath.Join(root, "jwt")
		if err := os.WriteFile(jwt, []byte("existing-jwt"), 0600); err != nil {
			t.Fatal(err)
		}
		keyFile := filepath.Join(root, "state", "api_key")
		if err := os.MkdirAll(filepath.Dir(keyFile), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keyFile, []byte(otherKey), 0600); err != nil {
			t.Fatal(err)
		}
		out, err := runEntrypointSh(t, root,
			[]string{
				"JWT_PATH=" + jwt,
				"API_KEY_PATH=" + keyFile,
				"URNETWORK_API_KEY_FILE=" + secret,
				"URNETWORK_AUTH_CODE=authcode123",
			},
			"true")
		if err != nil {
			t.Fatalf("entrypoint failed: %v\n%s", err, out)
		}
		if !strings.Contains(out, "using API key from "+secret) {
			t.Fatalf("missing source message: %s", out)
		}
		if strings.Contains(out, key) || strings.Contains(out, otherKey) {
			t.Fatalf("entrypoint printed a key: %s", out)
		}
		if b, _ := os.ReadFile(keyFile); string(b) != otherKey {
			t.Fatalf("saved key file changed to %q", b)
		}
		if b, _ := os.ReadFile(jwt); string(b) != "existing-jwt" {
			t.Fatalf("jwt changed to %q", b)
		}
	})

	t.Run("bad files are clear errors with no fallback", func(t *testing.T) {
		for _, c := range []struct {
			name  string
			setup func(t *testing.T, root string) string
			want  string
		}{
			{
				name: "missing",
				setup: func(t *testing.T, root string) string {
					return filepath.Join(root, "missing_key")
				},
				want: "not a readable file",
			},
			{
				name: "directory",
				setup: func(t *testing.T, root string) string {
					dir := filepath.Join(root, "keydir")
					if err := os.Mkdir(dir, 0700); err != nil {
						t.Fatal(err)
					}
					return dir
				},
				want: "not a readable file",
			},
			{
				name: "wrong shape",
				setup: func(t *testing.T, root string) string {
					p := filepath.Join(root, "bad_key")
					if err := os.WriteFile(p, []byte("urn_short\n"), 0600); err != nil {
						t.Fatal(err)
					}
					return p
				},
				want: "not a valid API key",
			},
			{
				name: "empty file",
				setup: func(t *testing.T, root string) string {
					p := filepath.Join(root, "empty_key")
					if err := os.WriteFile(p, []byte("\n"), 0600); err != nil {
						t.Fatal(err)
					}
					return p
				},
				want: "not a valid API key",
			},
		} {
			t.Run(c.name, func(t *testing.T) {
				root := t.TempDir()
				writeIDStub(t, root)
				secret := c.setup(t, root)
				jwt := filepath.Join(root, "jwt")
				if err := os.WriteFile(jwt, []byte("existing-jwt"), 0600); err != nil {
					t.Fatal(err)
				}
				keyFile := filepath.Join(root, "state", "api_key")
				if err := os.MkdirAll(filepath.Dir(keyFile), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(keyFile, []byte(otherKey), 0600); err != nil {
					t.Fatal(err)
				}
				out, err := runEntrypointSh(t, root,
					[]string{
						"JWT_PATH=" + jwt,
						"API_KEY_PATH=" + keyFile,
						"URNETWORK_API_KEY_FILE=" + secret,
						"URNETWORK_AUTH_CODE=authcode123",
					},
					"true")
				if err == nil {
					t.Fatalf("entrypoint accepted %s: %s", c.name, out)
				}
				if !strings.Contains(out, c.want) || !strings.Contains(out, "URNETWORK_API_KEY_FILE") {
					t.Fatalf("missing clear error (%q) naming the variable: %s", c.want, out)
				}
				if strings.Contains(out, "exchanging") || strings.Contains(out, "using saved API key") || strings.Contains(out, "using existing JWT") {
					t.Fatalf("fell back to another credential: %s", out)
				}
				if strings.Contains(out, "urn_short") {
					t.Fatalf("error echoed the file content: %s", out)
				}
				if b, _ := os.ReadFile(keyFile); string(b) != otherKey {
					t.Fatalf("bad key file changed saved key to %q", b)
				}
				if b, _ := os.ReadFile(jwt); string(b) != "existing-jwt" {
					t.Fatalf("bad key file changed jwt to %q", b)
				}
			})
		}
	})

	t.Run("env key wins over the file and warns", func(t *testing.T) {
		root := t.TempDir()
		writeIDStub(t, root)
		secret := filepath.Join(root, "urnet_key")
		if err := os.WriteFile(secret, []byte(otherKey), 0600); err != nil {
			t.Fatal(err)
		}
		keyFile := filepath.Join(root, "state", "api_key")
		out, err := runEntrypointSh(t, root,
			[]string{
				"JWT_PATH=" + filepath.Join(root, "jwt"),
				"API_KEY_PATH=" + keyFile,
				"URNETWORK_API_KEY=" + key,
				"URNETWORK_API_KEY_FILE=" + secret,
			},
			"true")
		if err != nil {
			t.Fatalf("entrypoint failed: %v\n%s", err, out)
		}
		if !strings.Contains(out, "API key saved to "+keyFile) || !strings.Contains(out, "wins over URNETWORK_API_KEY_FILE") {
			t.Fatalf("missing env-key messages: %s", out)
		}
		if b, _ := os.ReadFile(keyFile); string(b) != key {
			t.Fatalf("saved key = %q, want the env key", b)
		}
	})

	// The child must inherit only the winning source's variables. A shadowed
	// file variable used to stay exported and beat the saved key in the binary.
	t.Run("winning branch clears shadowed credential variables", func(t *testing.T) {
		t.Run("env key clears file and password variables", func(t *testing.T) {
			root := t.TempDir()
			writeIDStub(t, root)
			missing := filepath.Join(root, "missing_key")
			u := filepath.Join(root, "urnet_user")
			p := filepath.Join(root, "urnet_password")
			if err := os.WriteFile(u, []byte("synthetic-user@example.invalid\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("synthetic-password-value\n"), 0600); err != nil {
				t.Fatal(err)
			}
			keyFile := filepath.Join(root, "state", "api_key")
			out, err := runEntrypointSh(t, root,
				[]string{
					"JWT_PATH=" + filepath.Join(root, "jwt"),
					"API_KEY_PATH=" + keyFile,
					"URNETWORK_API_KEY=" + key,
					"URNETWORK_API_KEY_FILE=" + missing,
					"USER_AUTH_FILE=" + u,
					"PASSWORD_FILE=" + p,
					"URNETWORK_AUTH_CODE=authcode123",
				},
				"sh", "-c", "env")
			if err != nil {
				t.Fatalf("entrypoint failed: %v\n%s", err, out)
			}
			if !strings.Contains(out, "wins over URNETWORK_API_KEY_FILE") {
				t.Fatalf("missing shadow warning: %s", out)
			}
			for _, name := range []string{"URNETWORK_API_KEY", "URNETWORK_API_KEY_FILE", "USER_AUTH_FILE", "PASSWORD_FILE", "URNETWORK_AUTH_CODE"} {
				if strings.Contains(out, name+"=") {
					t.Fatalf("child env still has shadowed %s:\n%s", name, out)
				}
			}
			if b, _ := os.ReadFile(keyFile); string(b) != key {
				t.Fatalf("saved key = %q, want env key", b)
			}
		})

		t.Run("env key clears legacy password aliases", func(t *testing.T) {
			root := t.TempDir()
			writeIDStub(t, root)
			keyFile := filepath.Join(root, "state", "api_key")
			out, err := runEntrypointSh(t, root,
				[]string{
					"JWT_PATH=" + filepath.Join(root, "jwt"),
					"API_KEY_PATH=" + keyFile,
					"URNETWORK_API_KEY=" + key,
					"URNETWORK_USER_AUTH_FILE=" + filepath.Join(root, "urnet_user"),
					"URNETWORK_PASSWORD_FILE=" + filepath.Join(root, "urnet_password"),
				},
				"sh", "-c", "env")
			if err != nil {
				t.Fatalf("entrypoint failed: %v\n%s", err, out)
			}
			if strings.Contains(out, "URNETWORK_USER_AUTH_FILE=") || strings.Contains(out, "URNETWORK_PASSWORD_FILE=") {
				t.Fatalf("child env still has shadowed legacy aliases:\n%s", out)
			}
			if strings.Contains(out, key) {
				t.Fatalf("child env exposed the key:\n%s", out)
			}
		})

		t.Run("api key file clears password and auth variables", func(t *testing.T) {
			root := t.TempDir()
			writeIDStub(t, root)
			secret := filepath.Join(root, "urnet_key")
			if err := os.WriteFile(secret, []byte(key+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			u := filepath.Join(root, "urnet_user")
			p := filepath.Join(root, "urnet_password")
			if err := os.WriteFile(u, []byte("synthetic-user@example.invalid\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("synthetic-password-value\n"), 0600); err != nil {
				t.Fatal(err)
			}
			keyFile := filepath.Join(root, "state", "api_key")
			jwt := filepath.Join(root, "jwt")
			out, err := runEntrypointSh(t, root,
				[]string{
					"JWT_PATH=" + jwt,
					"API_KEY_PATH=" + keyFile,
					"URNETWORK_API_KEY_FILE=" + secret,
					"USER_AUTH_FILE=" + u,
					"PASSWORD_FILE=" + p,
					"URNETWORK_AUTH_CODE=authcode123",
				},
				"sh", "-c", "env")
			if err != nil {
				t.Fatalf("entrypoint failed: %v\n%s", err, out)
			}
			if !strings.Contains(out, "URNETWORK_API_KEY_FILE="+secret) {
				t.Fatalf("winning file variable missing from child env: %s", out)
			}
			for _, name := range []string{"URNETWORK_API_KEY", "USER_AUTH_FILE", "PASSWORD_FILE", "URNETWORK_AUTH_CODE"} {
				if strings.Contains(out, name+"=") {
					t.Fatalf("child env still has shadowed %s:\n%s", name, out)
				}
			}
			if strings.Contains(out, key) {
				t.Fatalf("child env exposed the key:\n%s", out)
			}
			if _, statErr := os.Stat(keyFile); !os.IsNotExist(statErr) {
				t.Fatalf("key file source wrote %s: %v", keyFile, statErr)
			}
			if _, statErr := os.Stat(jwt); !os.IsNotExist(statErr) {
				t.Fatalf("key file source wrote %s: %v", jwt, statErr)
			}
		})

		t.Run("password files clear auth code", func(t *testing.T) {
			root := t.TempDir()
			writeIDStub(t, root)
			u := filepath.Join(root, "urnet_user")
			p := filepath.Join(root, "urnet_password")
			if err := os.WriteFile(u, []byte("synthetic-user@example.invalid\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("synthetic-password-value\n"), 0600); err != nil {
				t.Fatal(err)
			}
			out, err := runEntrypointSh(t, root,
				[]string{
					"JWT_PATH=" + filepath.Join(root, "jwt"),
					"API_KEY_PATH=" + filepath.Join(root, "state", "api_key"),
					"USER_AUTH_FILE=" + u,
					"PASSWORD_FILE=" + p,
					"URNETWORK_AUTH_CODE=authcode123",
				},
				"sh", "-c", "env")
			if err != nil {
				t.Fatalf("entrypoint failed: %v\n%s", err, out)
			}
			if !strings.Contains(out, "USER_AUTH_FILE="+u) || !strings.Contains(out, "PASSWORD_FILE="+p) {
				t.Fatalf("winning password variables missing from child env: %s", out)
			}
			if strings.Contains(out, "URNETWORK_AUTH_CODE=") {
				t.Fatalf("child env still has shadowed auth code:\n%s", out)
			}
		})
	})
}

// Password sign-in through the two secret files: both or neither, readable and
// non-empty; the entrypoint never reads, prints or exports the password and
// hands off to the binary, which signs in and stores only the token. A set but
// broken pair is a clear error with no fallback.
func TestEntrypointPasswordFiles(t *testing.T) {
	const userAuth = "synthetic-user@example.invalid"
	const password = "synthetic-password-value"

	makePair := func(t *testing.T, root string, userAuthVal, passwordVal string) (string, string) {
		t.Helper()
		u := filepath.Join(root, "secrets", "urnet_user")
		p := filepath.Join(root, "secrets", "urnet_password")
		if err := os.MkdirAll(filepath.Dir(u), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(u, []byte(userAuthVal), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(passwordVal), 0600); err != nil {
			t.Fatal(err)
		}
		return u, p
	}

	t.Run("valid pair proceeds without echoing or exporting secrets", func(t *testing.T) {
		root := t.TempDir()
		writeIDStub(t, root)
		u, p := makePair(t, root, userAuth+"\n", password+"\n")
		jwt := filepath.Join(root, "jwt")
		keyFile := filepath.Join(root, "state", "api_key")
		out, err := runEntrypointSh(t, root,
			[]string{
				"JWT_PATH=" + jwt,
				"API_KEY_PATH=" + keyFile,
				"USER_AUTH_FILE=" + u,
				"PASSWORD_FILE=" + p,
			},
			"sh", "-c", "env")
		if err != nil {
			t.Fatalf("entrypoint failed: %v\n%s", err, out)
		}
		if strings.Contains(out, password) || strings.Contains(out, userAuth) {
			t.Fatalf("entrypoint or child environment exposed a secret: %s", out)
		}
		if !strings.Contains(out, "using password sign-in") {
			t.Fatalf("missing source message: %s", out)
		}
		if _, err := os.Stat(jwt); !os.IsNotExist(err) {
			t.Fatalf("entrypoint wrote jwt %s: %v", jwt, err)
		}
		if _, err := os.Stat(keyFile); !os.IsNotExist(err) {
			t.Fatalf("entrypoint wrote key file %s: %v", keyFile, err)
		}
	})

	t.Run("legacy prefixed names work as aliases", func(t *testing.T) {
		root := t.TempDir()
		writeIDStub(t, root)
		u, p := makePair(t, root, userAuth+"\n", password+"\n")
		out, err := runEntrypointSh(t, root,
			[]string{
				"JWT_PATH=" + filepath.Join(root, "jwt"),
				"API_KEY_PATH=" + filepath.Join(root, "state", "api_key"),
				"URNETWORK_USER_AUTH_FILE=" + u,
				"URNETWORK_PASSWORD_FILE=" + p,
			},
			"sh", "-c", "env")
		if err != nil {
			t.Fatalf("entrypoint failed with legacy names: %v\n%s", err, out)
		}
		if !strings.Contains(out, "using password sign-in from USER_AUTH_FILE and PASSWORD_FILE") {
			t.Fatalf("missing password source message: %s", out)
		}
		if !strings.Contains(out, "USER_AUTH_FILE="+u) || !strings.Contains(out, "PASSWORD_FILE="+p) {
			t.Fatalf("legacy pair was not passed under documented names: %s", out)
		}
		if strings.Contains(out, "URNETWORK_USER_AUTH_FILE=") || strings.Contains(out, "URNETWORK_PASSWORD_FILE=") {
			t.Fatalf("legacy variable names reached the child: %s", out)
		}
		if strings.Contains(out, userAuth) || strings.Contains(out, password) {
			t.Fatalf("entrypoint or child environment exposed a secret: %s", out)
		}
	})

	t.Run("documented names win over legacy aliases", func(t *testing.T) {
		root := t.TempDir()
		writeIDStub(t, root)
		u, p := makePair(t, root, userAuth+"\n", password+"\n")
		out, err := runEntrypointSh(t, root,
			[]string{
				"JWT_PATH=" + filepath.Join(root, "jwt"),
				"API_KEY_PATH=" + filepath.Join(root, "state", "api_key"),
				"USER_AUTH_FILE=" + u,
				"PASSWORD_FILE=" + p,
				"URNETWORK_USER_AUTH_FILE=" + filepath.Join(root, "missing_user"),
				"URNETWORK_PASSWORD_FILE=" + filepath.Join(root, "missing_password"),
			},
			"true")
		if err != nil {
			t.Fatalf("entrypoint preferred legacy aliases over documented names: %v\n%s", err, out)
		}
		if !strings.Contains(out, "using password sign-in") {
			t.Fatalf("missing password source message: %s", out)
		}
	})

	t.Run("legacy half pair is a configuration error", func(t *testing.T) {
		root := t.TempDir()
		writeIDStub(t, root)
		u, p := makePair(t, root, userAuth+"\n", password+"\n")
		for _, extra := range [][]string{
			{"URNETWORK_USER_AUTH_FILE=" + u},
			{"URNETWORK_PASSWORD_FILE=" + p},
		} {
			env := []string{
				"JWT_PATH=" + filepath.Join(root, "jwt"),
				"API_KEY_PATH=" + filepath.Join(root, "api_key"),
			}
			env = append(env, extra...)
			out, err := runEntrypointSh(t, root, env, "true")
			if err == nil {
				t.Fatalf("entrypoint accepted a legacy half pair: %s", out)
			}
			if !strings.Contains(out, "USER_AUTH_FILE and PASSWORD_FILE must both be set, or neither") {
				t.Fatalf("missing pair error: %s", out)
			}
		}
	})

	t.Run("beats saved key and jwt, api key file beats password files", func(t *testing.T) {
		root := t.TempDir()
		writeIDStub(t, root)
		u, p := makePair(t, root, userAuth, password)
		jwt := filepath.Join(root, "jwt")
		if err := os.WriteFile(jwt, []byte("existing-jwt"), 0600); err != nil {
			t.Fatal(err)
		}
		keyFile := filepath.Join(root, "state", "api_key")
		if err := os.MkdirAll(filepath.Dir(keyFile), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keyFile, []byte("urn_"+strings.Repeat("G", 52)), 0600); err != nil {
			t.Fatal(err)
		}
		out, err := runEntrypointSh(t, root,
			[]string{
				"JWT_PATH=" + jwt,
				"API_KEY_PATH=" + keyFile,
				"USER_AUTH_FILE=" + u,
				"PASSWORD_FILE=" + p,
			},
			"true")
		if err != nil {
			t.Fatalf("password entrypoint failed: %v\n%s", err, out)
		}
		if !strings.Contains(out, "using password sign-in") || !strings.Contains(out, "another saved credential is ignored") {
			t.Fatalf("missing password source message: %s", out)
		}

		secretKey := filepath.Join(root, "urnet_key")
		if err := os.WriteFile(secretKey, []byte("urn_"+strings.Repeat("F", 52)+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		out, err = runEntrypointSh(t, root,
			[]string{
				"JWT_PATH=" + jwt,
				"API_KEY_PATH=" + keyFile,
				"URNETWORK_API_KEY_FILE=" + secretKey,
				"USER_AUTH_FILE=" + u,
				"PASSWORD_FILE=" + p,
			},
			"true")
		if err != nil {
			t.Fatalf("key-file entrypoint failed: %v\n%s", err, out)
		}
		if !strings.Contains(out, "using API key from "+secretKey) || strings.Contains(out, "using password sign-in") {
			t.Fatalf("api key file did not win over password files: %s", out)
		}
	})

	t.Run("one of the two is a configuration error", func(t *testing.T) {
		for _, onlyUser := range []bool{true, false} {
			t.Run(map[bool]string{true: "user only", false: "password only"}[onlyUser], func(t *testing.T) {
				root := t.TempDir()
				writeIDStub(t, root)
				u, p := makePair(t, root, userAuth, password)
				env := []string{
					"JWT_PATH=" + filepath.Join(root, "jwt"),
					"API_KEY_PATH=" + filepath.Join(root, "api_key"),
				}
				if onlyUser {
					env = append(env, "USER_AUTH_FILE="+u)
				} else {
					env = append(env, "PASSWORD_FILE="+p)
				}
				out, err := runEntrypointSh(t, root, env, "true")
				if err == nil {
					t.Fatalf("entrypoint accepted a half pair: %s", out)
				}
				if !strings.Contains(out, "USER_AUTH_FILE and PASSWORD_FILE must both be set, or neither") {
					t.Fatalf("missing pair error: %s", out)
				}
				if strings.Contains(out, userAuth) || strings.Contains(out, password) {
					t.Fatalf("error exposed a secret: %s", out)
				}
			})
		}
	})

	t.Run("broken files are clear errors with no fallback", func(t *testing.T) {
		for _, c := range []struct {
			name string
			mod  func(t *testing.T, u, p string) (string, string, string)
			want string
		}{
			{
				name: "missing user auth file",
				mod: func(t *testing.T, u, p string) (string, string, string) {
					bad := filepath.Join(filepath.Dir(u), "missing_user")
					return bad, p, "USER_AUTH_FILE"
				},
			},
			{
				name: "missing password file",
				mod: func(t *testing.T, u, p string) (string, string, string) {
					bad := filepath.Join(filepath.Dir(p), "missing_password")
					return u, bad, "PASSWORD_FILE"
				},
			},
			{
				name: "empty password file",
				mod: func(t *testing.T, u, p string) (string, string, string) {
					if err := os.WriteFile(p, nil, 0600); err != nil {
						t.Fatal(err)
					}
					return u, p, "PASSWORD_FILE"
				},
			},
			{
				name: "directory as user auth file",
				mod: func(t *testing.T, u, p string) (string, string, string) {
					bad := filepath.Join(filepath.Dir(u), "user_dir")
					if err := os.Mkdir(bad, 0700); err != nil {
						t.Fatal(err)
					}
					return bad, p, "USER_AUTH_FILE"
				},
			},
		} {
			t.Run(c.name, func(t *testing.T) {
				root := t.TempDir()
				writeIDStub(t, root)
				u, p := makePair(t, root, userAuth, password)
				u, p, wantVar := c.mod(t, u, p)
				jwt := filepath.Join(root, "jwt")
				if err := os.WriteFile(jwt, []byte("existing-jwt"), 0600); err != nil {
					t.Fatal(err)
				}
				keyFile := filepath.Join(root, "state", "api_key")
				if err := os.MkdirAll(filepath.Dir(keyFile), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(keyFile, []byte("urn_"+strings.Repeat("G", 52)), 0600); err != nil {
					t.Fatal(err)
				}
				out, err := runEntrypointSh(t, root,
					[]string{
						"JWT_PATH=" + jwt,
						"API_KEY_PATH=" + keyFile,
						"USER_AUTH_FILE=" + u,
						"PASSWORD_FILE=" + p,
						"URNETWORK_AUTH_CODE=authcode123",
					},
					"true")
				if err == nil {
					t.Fatalf("entrypoint accepted %s: %s", c.name, out)
				}
				if !strings.Contains(out, wantVar) || !strings.Contains(out, "not a readable non-empty file") {
					t.Fatalf("missing clear error naming %s: %s", wantVar, out)
				}
				if strings.Contains(out, "using saved API key") || strings.Contains(out, "using existing JWT") || strings.Contains(out, "exchanging") {
					t.Fatalf("fell back to another credential: %s", out)
				}
				if strings.Contains(out, password) || strings.Contains(out, userAuth) {
					t.Fatalf("error exposed a secret: %s", out)
				}
			})
		}
	})
}
