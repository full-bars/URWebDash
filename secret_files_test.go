package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// secretTestEnv points every credential path into a fresh temp dir.
type secretTestEnv struct {
	dir       string
	jwtFile   string
	keyFile   string
	stateDir  string
	secretDir string
}

func newSecretTestEnv(t *testing.T) secretTestEnv {
	t.Helper()
	dir := t.TempDir()
	e := secretTestEnv{
		dir:       dir,
		jwtFile:   filepath.Join(dir, "provider", "jwt"),
		keyFile:   filepath.Join(dir, "state", "api_key"),
		stateDir:  filepath.Join(dir, "state"),
		secretDir: filepath.Join(dir, "secrets"),
	}
	if err := os.MkdirAll(e.secretDir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("URWEBDASH_HOME", e.stateDir)
	t.Setenv("API_KEY_PATH", e.keyFile)
	t.Setenv("JWT_PATH", e.jwtFile)
	t.Setenv("URNETWORK_API_KEY", "")
	t.Setenv(apiKeyFileEnv, "")
	t.Setenv("URNETWORK_AUTH_CODE", "")
	for _, name := range []string{userAuthFileEnv, passwordFileEnv, legacyUserAuthFileEnv, legacyPasswordFileEnv} {
		t.Setenv(name, "")
	}
	return e
}

func (e secretTestEnv) writeSecret(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(e.secretDir, name)
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadJWTAPIKeyFile(t *testing.T) {
	key := testAPIKey('K')

	t.Run("valid file with trailing whitespace", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		path := e.writeSecret(t, "urnet_key", " "+key+"\n\t ")
		t.Setenv(apiKeyFileEnv, path)
		got, err := readJWT()
		if err != nil || got != key {
			t.Fatalf("readJWT = %q, %v; want trimmed key", got, err)
		}
		/* the key is used in place: never copied into the data folder or jwt path */
		if _, err := os.Stat(e.keyFile); !os.IsNotExist(err) {
			t.Fatalf("API key file source wrote %s: %v", e.keyFile, err)
		}
		if _, err := os.Stat(e.jwtFile); !os.IsNotExist(err) {
			t.Fatalf("API key file source wrote %s: %v", e.jwtFile, err)
		}
	})

	t.Run("precedence over saved key and jwt", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		savedKey := testAPIKey('S')
		if err := os.MkdirAll(filepath.Dir(e.keyFile), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(e.keyFile, []byte(savedKey), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(e.jwtFile), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(e.jwtFile, []byte("h.e30.s"), 0600); err != nil {
			t.Fatal(err)
		}
		path := e.writeSecret(t, "urnet_key", key+"\n")
		t.Setenv(apiKeyFileEnv, path)
		got, err := readJWT()
		if err != nil || got != key {
			t.Fatalf("readJWT = %q, %v; want the URNETWORK_API_KEY_FILE key", got, err)
		}
		if b, _ := os.ReadFile(e.keyFile); string(b) != savedKey {
			t.Fatalf("saved key file changed to %q", b)
		}
		if b, _ := os.ReadFile(e.jwtFile); string(b) != "h.e30.s" {
			t.Fatalf("jwt file changed to %q", b)
		}
	})

	t.Run("env key wins over file", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		path := e.writeSecret(t, "urnet_key", key+"\n")
		t.Setenv(apiKeyFileEnv, path)
		envKey := testAPIKey('E')
		t.Setenv("URNETWORK_API_KEY", envKey)
		got, err := readJWT()
		if err != nil || got != envKey {
			t.Fatalf("readJWT = %q, %v; want env key", got, err)
		}
	})

	t.Run("missing file is an error with no fallback", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		if err := os.MkdirAll(filepath.Dir(e.keyFile), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(e.keyFile, []byte(testAPIKey('S')), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(e.jwtFile), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(e.jwtFile, []byte("h.e30.s"), 0600); err != nil {
			t.Fatal(err)
		}
		missing := filepath.Join(e.secretDir, "missing")
		t.Setenv(apiKeyFileEnv, missing)
		_, err := readJWT()
		if err == nil || !strings.Contains(err.Error(), apiKeyFileEnv) || !strings.Contains(err.Error(), missing) {
			t.Fatalf("readJWT error = %v, want one naming %s and %s", err, apiKeyFileEnv, missing)
		}
	})

	t.Run("unreadable path is an error with no fallback", func(t *testing.T) {
		resetCredentialGlobals(t)
		e := newSecretTestEnv(t)
		if err := os.MkdirAll(filepath.Dir(e.keyFile), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(e.keyFile, []byte(testAPIKey('S')), 0600); err != nil {
			t.Fatal(err)
		}
		dirSecret := filepath.Join(e.secretDir, "as_dir")
		if err := os.Mkdir(dirSecret, 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(apiKeyFileEnv, dirSecret)
		_, err := readJWT()
		if err == nil || !strings.Contains(err.Error(), apiKeyFileEnv) || !strings.Contains(err.Error(), dirSecret) {
			t.Fatalf("readJWT error = %v, want one naming %s and %s", err, apiKeyFileEnv, dirSecret)
		}
		if os.Geteuid() != 0 {
			unreadable := e.writeSecret(t, "unreadable", key)
			if err := os.Chmod(unreadable, 0000); err != nil {
				t.Fatal(err)
			}
			cachedJWT = ""
			t.Setenv(apiKeyFileEnv, unreadable)
			_, err := readJWT()
			if err == nil || !strings.Contains(err.Error(), apiKeyFileEnv) || !strings.Contains(err.Error(), unreadable) {
				t.Fatalf("unreadable file error = %v, want one naming %s and %s", err, apiKeyFileEnv, unreadable)
			}
		}
	})

	t.Run("wrong content is an error without echoing it", func(t *testing.T) {
		for _, c := range []struct {
			name    string
			content string
		}{
			{"empty", " \n\t"},
			{"jwt", "h.e30.s"},
			{"short", "urn_short"},
			{"underscore", "urn_" + strings.Repeat("A", 51) + "_"},
			{"bad prefix", "abc_" + strings.Repeat("A", 52)},
		} {
			t.Run(c.name, func(t *testing.T) {
				resetCredentialGlobals(t)
				e := newSecretTestEnv(t)
				path := e.writeSecret(t, "bad_key", c.content)
				t.Setenv(apiKeyFileEnv, path)
				_, err := readJWT()
				if err == nil || !strings.Contains(err.Error(), apiKeyFileEnv) || !strings.Contains(err.Error(), path) {
					t.Fatalf("readJWT error = %v, want one naming %s and %s", err, apiKeyFileEnv, path)
				}
				if trimmed := strings.TrimSpace(c.content); trimmed != "" && strings.Contains(err.Error(), trimmed) {
					t.Fatalf("error echoed the file content: %v", err)
				}
			})
		}
	})
}
