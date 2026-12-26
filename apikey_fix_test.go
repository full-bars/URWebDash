package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Both saved credential forms count, so a key-only install starts its units.
func TestInstalledCredentialChecksJWTAndAPIKey(t *testing.T) {
	/* only the saved files are under test here */
	t.Setenv("URNETWORK_API_KEY", "")
	t.Setenv(apiKeyFileEnv, "")
	t.Setenv(userAuthFileEnv, "")
	t.Setenv(passwordFileEnv, "")
	for _, c := range []struct {
		name string
		jwt  string
		key  string
		want bool
	}{
		{"neither", "", "", false},
		{"jwt only", "h.eyJ.s", "", true},
		{"api key only", "", testAPIKey('A'), true},
		{"whitespace jwt", " \n", "", false},
		{"whitespace key", "", " \t\n", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := t.TempDir()
			if c.jwt != "" {
				dir := filepath.Join(home, ".urnetwork")
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "jwt"), []byte(c.jwt), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if c.key != "" {
				dir := filepath.Join(home, ".urwebdash")
				if err := os.MkdirAll(dir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "api_key"), []byte(c.key), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if got := installedCredential(home); got != c.want {
				t.Fatalf("installedCredential = %v, want %v", got, c.want)
			}
		})
	}
}

// A read error on the key file must not silently switch to another credential.
func TestReadJWTKeyFileReadErrorIsReturned(t *testing.T) {
	resetCredentialGlobals(t)
	dir := t.TempDir()
	keyDir := filepath.Join(dir, "api_key")
	if err := os.Mkdir(keyDir, 0700); err != nil {
		t.Fatal(err)
	}
	jwtFile := filepath.Join(dir, "credential")
	jwtToken := "h.eyJ1c2VyX2lkIjoidTEifQ.s"
	if err := os.WriteFile(jwtFile, []byte(jwtToken), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("JWT_PATH", jwtFile)
	t.Setenv("API_KEY_PATH", keyDir)
	t.Setenv("URNETWORK_API_KEY", "")
	got, err := readJWT()
	if err == nil || !strings.Contains(err.Error(), keyDir) {
		t.Fatalf("readJWT = %q, %v; want a read error naming %s", got, err, keyDir)
	}
	if strings.Contains(err.Error(), jwtToken) {
		t.Fatalf("read error leaked the JWT: %v", err)
	}
}

// setupTokenTo also reports a key-file read error instead of using the JWT.
func TestSetupTokenToKeyFileReadErrorIsReturned(t *testing.T) {
	dir := t.TempDir()
	keyDir := filepath.Join(dir, "api_key")
	if err := os.Mkdir(keyDir, 0700); err != nil {
		t.Fatal(err)
	}
	jwtFile := filepath.Join(dir, "credential")
	if err := os.WriteFile(jwtFile, []byte("provider-token"), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	asked := false
	d := setupTokenDeps{
		path:       jwtFile,
		apiKeyPath: keyDir,
		out:        &out,
		ask: func(string) string {
			asked = true
			return ""
		},
		getenv:   func(string) string { return "" },
		exchange: func(string) (string, error) { t.Fatal("exchange called"); return "", nil },
		write:    writeTokenFile,
	}
	err := setupTokenTo(d)
	if err == nil || !strings.Contains(err.Error(), keyDir) {
		t.Fatalf("setupTokenTo = %v, want a read error naming %s", err, keyDir)
	}
	if asked {
		t.Fatal("setupTokenTo prompted after the key-file read error")
	}
	if b, _ := os.ReadFile(jwtFile); string(b) != "provider-token" {
		t.Fatalf("JWT file changed to %q", b)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// The secret prompt reads with echo off, so the pasted key is not shown on
// the terminal or in its scrollback. The helper runs inside a real pty.
func TestAskSecretDoesNotEcho(t *testing.T) {
	if os.Getenv("URWEBDASH_ASK_SECRET_HELPER") == "1" {
		got := askSecret("api key: ")
		if err := os.WriteFile(os.Getenv("URWEBDASH_ASK_SECRET_OUT"), []byte(got), 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	scriptBin, err := exec.LookPath("script")
	if err != nil {
		t.Skipf("script(1) not available: %v", err)
	}
	key := testAPIKey('S')
	outFile := filepath.Join(t.TempDir(), "secret")
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	quoted := "'" + strings.ReplaceAll(bin, "'", `'\''`) + "'"
	cmd := exec.Command(scriptBin, "-q", "-e", "-c", quoted+" -test.run=^TestAskSecretDoesNotEcho$", "/dev/null")
	cmd.Env = append(os.Environ(), "URWEBDASH_ASK_SECRET_HELPER=1", "URWEBDASH_ASK_SECRET_OUT="+outFile)
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), "api key: ") {
		if time.Now().After(deadline) {
			in.Close()
			_ = cmd.Wait()
			t.Fatalf("prompt never appeared; terminal output: %q", out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	/* give term.ReadPassword time to turn echo off before typing */
	time.Sleep(100 * time.Millisecond)
	if _, err := io.WriteString(in, key+"\n"); err != nil {
		t.Fatalf("write secret: %v", err)
	}
	in.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("pty helper: %v\nterminal output: %q", err, out.String())
	}
	b, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read helper output: %v; terminal output: %q", err, out.String())
	}
	if string(b) != key {
		t.Fatalf("secret read length %d, want %d", len(b), len(key))
	}
	if strings.Contains(out.String(), key) {
		t.Fatalf("terminal output echoed the secret: %q", out.String())
	}
}
