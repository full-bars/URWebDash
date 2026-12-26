package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// setupTokenTo honors the secret-file variables: it validates them without
// copying or prompting, respects the same order as readJWT, and never falls
// back to another credential on a broken file.
func TestSetupTokenToSecretFiles(t *testing.T) {
	key := testAPIKey('K')

	type result struct {
		err       error
		out       string
		jwtFile   string
		keyFile   string
		asks      int
		exchanges int
	}
	run := func(t *testing.T, existingJWT, existingKey string, env map[string]string) result {
		t.Helper()
		dir := t.TempDir()
		r := result{
			jwtFile: filepath.Join(dir, "credential"),
			keyFile: filepath.Join(dir, "api_key"),
		}
		if existingJWT != "" {
			if err := os.WriteFile(r.jwtFile, []byte(existingJWT), 0644); err != nil {
				t.Fatal(err)
			}
		}
		if existingKey != "" {
			if err := os.WriteFile(r.keyFile, []byte(existingKey), 0644); err != nil {
				t.Fatal(err)
			}
		}
		var out bytes.Buffer
		d := setupTokenDeps{
			path:       r.jwtFile,
			apiKeyPath: r.keyFile,
			out:        &out,
			ask: func(string) string {
				r.asks++
				return ""
			},
			getenv: func(name string) string { return env[name] },
			exchange: func(string) (string, error) {
				r.exchanges++
				return "", nil
			},
			write: writeTokenFile,
		}
		r.err = setupTokenTo(d)
		r.out = out.String()
		return r
	}
	writePair := func(t *testing.T, dir, userAuth, password string) (string, string) {
		t.Helper()
		u := filepath.Join(dir, "urnet_user")
		p := filepath.Join(dir, "urnet_password")
		if err := os.WriteFile(u, []byte(userAuth+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(password+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		return u, p
	}

	t.Run("API key file validated in place", func(t *testing.T) {
		dir := t.TempDir()
		secret := filepath.Join(dir, "urnet_key")
		if err := os.WriteFile(secret, []byte(" "+key+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		r := run(t, "provider-jwt", "", map[string]string{apiKeyFileEnv: secret})
		if r.err != nil {
			t.Fatalf("setupTokenTo: %v", r.err)
		}
		if r.asks != 0 || r.exchanges != 0 {
			t.Fatalf("prompted %d exchanged %d, want none", r.asks, r.exchanges)
		}
		if !strings.Contains(r.out, "API key found in "+secret+" ("+apiKeyFileEnv+")") || strings.Contains(r.out, key) {
			t.Fatalf("output = %q", r.out)
		}
		if _, err := os.Stat(r.keyFile); !os.IsNotExist(err) {
			t.Fatalf("setupTokenTo copied the secret into %s: %v", r.keyFile, err)
		}
		if b, _ := os.ReadFile(r.jwtFile); string(b) != "provider-jwt" {
			t.Fatalf("provider JWT changed to %q", b)
		}
	})

	t.Run("broken API key file errors with no fallback", func(t *testing.T) {
		for _, c := range []struct {
			name string
			make func(t *testing.T, dir string) string
		}{
			{"missing", func(t *testing.T, dir string) string { return filepath.Join(dir, "missing_key") }},
			{"wrong shape", func(t *testing.T, dir string) string {
				p := filepath.Join(dir, "bad_key")
				if err := os.WriteFile(p, []byte("urn_short\n"), 0600); err != nil {
					t.Fatal(err)
				}
				return p
			}},
		} {
			t.Run(c.name, func(t *testing.T) {
				dir := t.TempDir()
				secret := c.make(t, dir)
				r := run(t, "provider-jwt", key, map[string]string{apiKeyFileEnv: secret})
				if r.err == nil || !strings.Contains(r.err.Error(), apiKeyFileEnv) || !strings.Contains(r.err.Error(), secret) {
					t.Fatalf("error = %v, want one naming %s and %s", r.err, apiKeyFileEnv, secret)
				}
				if strings.Contains(r.err.Error(), "urn_short") {
					t.Fatalf("error echoed the file: %v", r.err)
				}
				if r.asks != 0 || r.exchanges != 0 {
					t.Fatalf("fell back to a prompt or exchange")
				}
				if b, _ := os.ReadFile(r.jwtFile); string(b) != "provider-jwt" {
					t.Fatalf("provider JWT changed to %q", b)
				}
				if b, _ := os.ReadFile(r.keyFile); string(b) != key {
					t.Fatalf("saved key changed to %q", b)
				}
			})
		}
	})

	t.Run("password files configured without prompting", func(t *testing.T) {
		dir := t.TempDir()
		u, p := writePair(t, dir, "synthetic-user@example.invalid", "synthetic-password-value")
		r := run(t, "provider-jwt", "", map[string]string{
			userAuthFileEnv: u,
			passwordFileEnv: p,
		})
		if r.err != nil {
			t.Fatalf("setupTokenTo: %v", r.err)
		}
		if r.asks != 0 || r.exchanges != 0 {
			t.Fatalf("prompted %d exchanged %d, want none", r.asks, r.exchanges)
		}
		if !strings.Contains(r.out, "password sign-in configured from "+u) {
			t.Fatalf("output = %q", r.out)
		}
		for _, secret := range []string{"synthetic-user@example.invalid", "synthetic-password-value"} {
			if strings.Contains(r.out, secret) {
				t.Fatalf("output leaked %q: %q", secret, r.out)
			}
		}
		if _, err := os.Stat(r.keyFile); !os.IsNotExist(err) {
			t.Fatalf("setupTokenTo wrote a key file: %v", err)
		}
		if b, _ := os.ReadFile(r.jwtFile); string(b) != "provider-jwt" {
			t.Fatalf("provider JWT changed to %q", b)
		}
	})

	t.Run("legacy password names are accepted", func(t *testing.T) {
		dir := t.TempDir()
		u, p := writePair(t, dir, "synthetic-user@example.invalid", "synthetic-password-value")
		r := run(t, "provider-jwt", "", map[string]string{
			legacyUserAuthFileEnv: u,
			legacyPasswordFileEnv: p,
		})
		if r.err != nil {
			t.Fatalf("setupTokenTo: %v", r.err)
		}
		if r.asks != 0 || r.exchanges != 0 {
			t.Fatalf("prompted %d exchanged %d, want none", r.asks, r.exchanges)
		}
		if !strings.Contains(r.out, "password sign-in configured from "+u) {
			t.Fatalf("output = %q", r.out)
		}
		if strings.Contains(r.out, "synthetic-user@example.invalid") || strings.Contains(r.out, "synthetic-password-value") {
			t.Fatalf("output leaked a secret: %q", r.out)
		}
		if _, err := os.Stat(r.keyFile); !os.IsNotExist(err) {
			t.Fatalf("setupTokenTo wrote a key file: %v", err)
		}
	})

	t.Run("half password pair is an error", func(t *testing.T) {
		dir := t.TempDir()
		u, p := writePair(t, dir, "synthetic-user@example.invalid", "synthetic-password-value")
		for _, env := range []map[string]string{
			{userAuthFileEnv: u, "URNETWORK_API_KEY": key},
			{passwordFileEnv: p, "URNETWORK_API_KEY": key},
		} {
			r := run(t, "provider-jwt", "", env)
			if r.err == nil || !strings.Contains(r.err.Error(), userAuthFileEnv) || !strings.Contains(r.err.Error(), passwordFileEnv) {
				t.Fatalf("error = %v, want one naming both variables", r.err)
			}
			if r.asks != 0 || r.exchanges != 0 {
				t.Fatalf("prompted or exchanged after a half pair")
			}
		}
	})

	t.Run("broken password file errors with no fallback", func(t *testing.T) {
		dir := t.TempDir()
		u, p := writePair(t, dir, "synthetic-user@example.invalid", "synthetic-password-value")
		if err := os.WriteFile(p, []byte(" \n"), 0600); err != nil {
			t.Fatal(err)
		}
		r := run(t, "provider-jwt", key, map[string]string{userAuthFileEnv: u, passwordFileEnv: p})
		if r.err == nil || !strings.Contains(r.err.Error(), passwordFileEnv) || !strings.Contains(r.err.Error(), p) {
			t.Fatalf("error = %v, want one naming %s and %s", r.err, passwordFileEnv, p)
		}
		if r.asks != 0 || r.exchanges != 0 {
			t.Fatalf("fell back to a prompt or exchange")
		}
	})

	t.Run("precedence api key file then password then saved", func(t *testing.T) {
		dir := t.TempDir()
		secret := filepath.Join(dir, "urnet_key")
		if err := os.WriteFile(secret, []byte(key+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		u, p := writePair(t, dir, "synthetic-user@example.invalid", "synthetic-password-value")
		r := run(t, "provider-jwt", testAPIKey('S'), map[string]string{
			apiKeyFileEnv:   secret,
			userAuthFileEnv: u,
			passwordFileEnv: p,
		})
		if r.err != nil || !strings.Contains(r.out, "API key found in "+secret) {
			t.Fatalf("api key file did not win: %v %q", r.err, r.out)
		}
		r = run(t, "provider-jwt", testAPIKey('S'), map[string]string{
			userAuthFileEnv: u,
			passwordFileEnv: p,
		})
		if r.err != nil || !strings.Contains(r.out, "password sign-in configured from "+u) {
			t.Fatalf("password files did not win over saved key: %v %q", r.err, r.out)
		}
	})
}

// installedCredential and checkInstalledCredentialConfig treat the secret-file
// variables as a credential source and report a broken configuration.
func TestInstalledCredentialSecretFiles(t *testing.T) {
	clear := func(t *testing.T) {
		t.Setenv("URNETWORK_API_KEY", "")
		t.Setenv(apiKeyFileEnv, "")
		t.Setenv(userAuthFileEnv, "")
		t.Setenv(passwordFileEnv, "")
		t.Setenv("API_KEY_PATH", "")
		t.Setenv("URWEBDASH_HOME", "")
	}

	t.Run("installedCredential", func(t *testing.T) {
		home := t.TempDir()
		secretDir := t.TempDir()
		keyPath := filepath.Join(secretDir, "urnet_key")
		if err := os.WriteFile(keyPath, []byte(testAPIKey('K')+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		uPath := filepath.Join(secretDir, "urnet_user")
		pPath := filepath.Join(secretDir, "urnet_password")
		if err := os.WriteFile(uPath, []byte("synthetic-user@example.invalid\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pPath, []byte("synthetic-password-value\n"), 0600); err != nil {
			t.Fatal(err)
		}
		badPath := filepath.Join(secretDir, "bad_key")
		if err := os.WriteFile(badPath, []byte("urn_short\n"), 0600); err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			name string
			env  map[string]string
			want bool
		}{
			{"none", nil, false},
			{"env api key only", map[string]string{"URNETWORK_API_KEY": testAPIKey('A')}, false},
			{"api key file", map[string]string{apiKeyFileEnv: keyPath}, true},
			{"api key file missing", map[string]string{apiKeyFileEnv: filepath.Join(secretDir, "missing")}, false},
			{"api key file wrong", map[string]string{apiKeyFileEnv: badPath}, false},
			{"password pair", map[string]string{userAuthFileEnv: uPath, passwordFileEnv: pPath}, true},
			{"half pair", map[string]string{userAuthFileEnv: uPath}, false},
			{"password file missing", map[string]string{userAuthFileEnv: uPath, passwordFileEnv: filepath.Join(secretDir, "missing")}, false},
		} {
			t.Run(c.name, func(t *testing.T) {
				clear(t)
				for k, v := range c.env {
					t.Setenv(k, v)
				}
				if got := installedCredential(home); got != c.want {
					t.Fatalf("installedCredential = %v, want %v", got, c.want)
				}
			})
		}
	})

	t.Run("checkInstalledCredentialConfig", func(t *testing.T) {
		secretDir := t.TempDir()
		keyPath := filepath.Join(secretDir, "urnet_key")
		if err := os.WriteFile(keyPath, []byte(testAPIKey('K')+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		uPath := filepath.Join(secretDir, "urnet_user")
		pPath := filepath.Join(secretDir, "urnet_password")
		if err := os.WriteFile(uPath, []byte("synthetic-user@example.invalid\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(pPath, []byte("synthetic-password-value\n"), 0600); err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			name    string
			env     map[string]string
			wantErr string
		}{
			{"none", nil, ""},
			{"api key file", map[string]string{apiKeyFileEnv: keyPath}, ""},
			{"password pair", map[string]string{userAuthFileEnv: uPath, passwordFileEnv: pPath}, ""},
			{"invalid env key", map[string]string{"URNETWORK_API_KEY": "urn_short"}, "URNETWORK_API_KEY"},
			{"missing api key file", map[string]string{apiKeyFileEnv: filepath.Join(secretDir, "missing")}, apiKeyFileEnv},
			{"half pair", map[string]string{passwordFileEnv: pPath}, passwordFileEnv},
			{"missing password file", map[string]string{userAuthFileEnv: uPath, passwordFileEnv: filepath.Join(secretDir, "missing")}, passwordFileEnv},
		} {
			t.Run(c.name, func(t *testing.T) {
				clear(t)
				for k, v := range c.env {
					t.Setenv(k, v)
				}
				err := checkInstalledCredentialConfig()
				if c.wantErr == "" {
					if err != nil {
						t.Fatalf("checkInstalledCredentialConfig = %v, want nil", err)
					}
					return
				}
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("checkInstalledCredentialConfig = %v, want an error naming %s", err, c.wantErr)
				}
			})
		}
	})
}

// The systemd units carry the secret-file path variables set at install time
// (paths only) and refuse paths a unit cannot hold.
func TestServiceUnitsSecretFileEnv(t *testing.T) {
	t.Setenv(apiKeyFileEnv, "/run/secrets/urnet_key")
	t.Setenv(userAuthFileEnv, "")
	t.Setenv(passwordFileEnv, "")
	t.Setenv("API_KEY_PATH", "")
	t.Setenv("URWEBDASH_HOME", "")
	lines, err := secretCredentialServiceEnv()
	if err != nil || len(lines) != 1 || lines[0] != "Environment="+apiKeyFileEnv+"=/run/secrets/urnet_key\n" {
		t.Fatalf("secretCredentialServiceEnv = %q, %v", lines, err)
	}
	units := serviceUnits("op", "/opt/urw/urwebdash", lines...)
	for name, body := range units {
		if !strings.Contains(body, "Environment="+apiKeyFileEnv+"=/run/secrets/urnet_key\n") {
			t.Errorf("%s does not carry the secret-file path:\n%s", name, body)
		}
		if !strings.Contains(body, "ExecStart=/opt/urw/urwebdash ") {
			t.Errorf("%s lost its ExecStart:\n%s", name, body)
		}
	}
	for _, bad := range []string{"", "/run/a b/key", "/run/key\nX=1", "/run/%h/key", "/run/key;rm"} {
		if checkUnitEnvValue(apiKeyFileEnv, bad) == nil {
			t.Errorf("checkUnitEnvValue accepted %q", bad)
		}
	}
	t.Setenv(apiKeyFileEnv, "/run/a b/key")
	if _, err := secretCredentialServiceEnv(); err == nil {
		t.Error("secretCredentialServiceEnv accepted a path with a space")
	}
}

// Paths under /tmp and /var/tmp are refused: PrivateTmp gives each unit its
// own private temporary directories, so a host file there is invisible.
// refusePrivateTmp turns on the /tmp refusal that TestMain switches off.
func refusePrivateTmp(t *testing.T) {
	t.Helper()
	prev := privateTmpDirs
	privateTmpDirs = []string{"/tmp", "/var/tmp"}
	t.Cleanup(func() { privateTmpDirs = prev })
}

func TestServiceUnitsRejectPrivateTmpPaths(t *testing.T) {
	refusePrivateTmp(t)
	clear := func(t *testing.T) {
		for _, name := range []string{
			"URNETWORK_API_KEY", apiKeyFileEnv, userAuthFileEnv, passwordFileEnv,
			legacyUserAuthFileEnv, legacyPasswordFileEnv, "API_KEY_PATH", "URWEBDASH_HOME",
		} {
			t.Setenv(name, "")
		}
	}
	for _, c := range []struct {
		name  string
		env   string
		value string
		want  string
	}{
		{apiKeyFileEnv, apiKeyFileEnv, "/tmp/urnet_key", apiKeyFileEnv},
		{userAuthFileEnv, userAuthFileEnv, "/tmp/urnet_user", userAuthFileEnv},
		{passwordFileEnv, passwordFileEnv, "/var/tmp/urnet_password", passwordFileEnv},
		{"API_KEY_PATH", "API_KEY_PATH", "/tmp/state/api_key", "API_KEY_PATH"},
		{"URWEBDASH_HOME", "URWEBDASH_HOME", "/var/tmp/state", "URWEBDASH_HOME"},
	} {
		t.Run(c.name, func(t *testing.T) {
			clear(t)
			t.Setenv(c.env, c.value)
			lines, err := secretCredentialServiceEnv()
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "/tmp") {
				t.Fatalf("secretCredentialServiceEnv = %q, %v; want an error naming %s and /tmp", lines, err, c.want)
			}
		})
	}
	t.Run("paths outside tmp still accepted", func(t *testing.T) {
		clear(t)
		t.Setenv(apiKeyFileEnv, "/run/secrets/urnet_key")
		t.Setenv("URWEBDASH_HOME", "/srv/urwebdash")
		lines, err := secretCredentialServiceEnv()
		if err != nil || len(lines) != 2 {
			t.Fatalf("secretCredentialServiceEnv = %q, %v; want both paths", lines, err)
		}
		if checkUnitEnvValue(apiKeyFileEnv, "/tmpfoo/urnet_key") != nil {
			t.Error("checkUnitEnvValue rejected a directory that only starts with /tmp")
		}
	})
}

// Uninstall never deletes the secret files named by the environment, and it
// treats the saved password sign-in token as a dashboard-owned credential it
// offers to delete beside the API key file.
func TestUninstallSecretFilesAndPasswordToken(t *testing.T) {
	home := t.TempDir()
	state := filepath.Join(home, ".urwebdash")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(state, "api_key")
	tokenFile := filepath.Join(state, "password_session_token")
	key := testAPIKey('U')
	token := syntheticSessionToken("synthetic-net", "user-1", time.Now().Add(30*24*time.Hour))
	if err := os.WriteFile(keyFile, []byte(key), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenFile, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	secrets := t.TempDir()
	apiKeySecret := filepath.Join(secrets, "urnet_key")
	userSecret := filepath.Join(secrets, "urnet_user")
	passwordSecret := filepath.Join(secrets, "urnet_password")
	for p, v := range map[string]string{
		apiKeySecret:   testAPIKey('K') + "\n",
		userSecret:     "synthetic-user@example.invalid\n",
		passwordSecret: "synthetic-password-value\n",
	} {
		if err := os.WriteFile(p, []byte(v), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(t *testing.T, input string, tty bool) string {
		t.Helper()
		w := exec.Command("bash", "uninstall.sh")
		if tty {
			scriptBin, err := exec.LookPath("script")
			if err != nil {
				t.Skipf("script(1) not available: %v", err)
			}
			w = exec.Command(scriptBin, "-q", "-e", "-c", "bash uninstall.sh", "/dev/null")
		}
		w.Env = append(os.Environ(),
			"HOME="+home,
			"PATH="+uninstallSafePath(t),
			apiKeyFileEnv+"="+apiKeySecret,
			userAuthFileEnv+"="+userSecret,
			passwordFileEnv+"="+passwordSecret,
		)
		w.Stdin = strings.NewReader(input)
		out, err := w.CombinedOutput()
		if err != nil {
			t.Fatalf("uninstall.sh: %v\n%s", err, out)
		}
		return string(out)
	}

	out := run(t, "y\n", true)
	for p, want := range map[string]string{
		apiKeySecret:   testAPIKey('K') + "\n",
		userSecret:     "synthetic-user@example.invalid\n",
		passwordSecret: "synthetic-password-value\n",
	} {
		b, err := os.ReadFile(p)
		if err != nil || string(b) != want {
			t.Fatalf("uninstall touched secret file %s: %q %v", p, b, err)
		}
	}
	for _, gone := range []string{keyFile, tokenFile} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("dashboard credential %s still exists: %v", gone, err)
		}
	}
	for _, want := range []string{
		"Deleted saved API key file " + keyFile,
		"Deleted saved password sign-in token " + tokenFile,
		"were not touched",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("uninstall output missing %q:\n%s", want, out)
		}
	}
	for _, secret := range []string{key, token, "synthetic-password-value", "synthetic-user@example.invalid"} {
		if strings.Contains(out, secret) {
			t.Fatalf("uninstall output printed a secret %q:\n%s", secret, out)
		}
	}

	/* keeping the files prints their paths instead of deleting them */
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenFile, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
	out = run(t, "", false)
	if b, err := os.ReadFile(tokenFile); err != nil || string(b) != token {
		t.Fatalf("kept password token file = %q, %v", b, err)
	}
	if !strings.Contains(out, "Kept saved password sign-in token "+tokenFile) {
		t.Errorf("keep output missing the token path:\n%s", out)
	}
}
