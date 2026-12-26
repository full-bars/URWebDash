package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func clearServiceInstallEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"URNETWORK_API_KEY", apiKeyFileEnv, userAuthFileEnv, passwordFileEnv,
		legacyUserAuthFileEnv, legacyPasswordFileEnv,
		"API_KEY_PATH", "URWEBDASH_HOME",
	} {
		t.Setenv(name, "")
	}
}

// installServices checks the proposed credential before writing any unit or
// reloading systemd. A reinstall that would replace working units with a
// configuration that cannot load fails before touching the files; a first
// install without a token still writes and enables the units.
func TestInstallServicesChecksProposedCredentialFirst(t *testing.T) {
	key := testAPIKey('I')
	writeKey := func(t *testing.T, path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(key+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	seedUnits := func(t *testing.T, unitDir, envLine string) (string, string) {
		t.Helper()
		units := serviceUnits("op", "/opt/urw/urwebdash", envLine)
		runPath := filepath.Join(unitDir, "urwebdash-run.service")
		servePath := filepath.Join(unitDir, "urwebdash-serve.service")
		if err := os.WriteFile(runPath, []byte(units["urwebdash-run.service"]), 0644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(servePath, []byte(units["urwebdash-serve.service"]), 0644); err != nil {
			t.Fatal(err)
		}
		return runPath, servePath
	}
	recorder := func() (func(...string) error, *[][]string) {
		var calls [][]string
		return func(args ...string) error {
			calls = append(calls, append([]string(nil), args...))
			return nil
		}, &calls
	}

	for _, c := range []struct {
		name       string
		oldKeyPath bool
		homeKey    bool
		stateHome  bool
	}{
		{"old units select a working saved key file", true, false, false},
		{"old units use the default saved key", false, true, false},
		{"old units use a working URWEBDASH_HOME key", false, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			clearServiceInstallEnv(t)
			home := t.TempDir()
			unitDir := t.TempDir()
			envLine := ""
			switch {
			case c.oldKeyPath:
				oldKey := filepath.Join(home, "old_key")
				writeKey(t, oldKey)
				envLine = "Environment=API_KEY_PATH=" + oldKey + "\n"
			case c.homeKey:
				writeKey(t, filepath.Join(home, ".urwebdash", "api_key"))
			case c.stateHome:
				state := filepath.Join(home, "state")
				writeKey(t, filepath.Join(state, "api_key"))
				envLine = "Environment=URWEBDASH_HOME=" + state + "\n"
			}
			runPath, servePath := seedUnits(t, unitDir, envLine)
			beforeRun, _ := os.ReadFile(runPath)
			beforeServe, _ := os.ReadFile(servePath)
			missing := filepath.Join(home, "missing_key")
			t.Setenv("API_KEY_PATH", missing)
			run, calls := recorder()
			err := installServices("op", home, "/opt/urw/urwebdash", unitDir, run)
			if err == nil || !strings.Contains(err.Error(), "no usable credential") {
				t.Fatalf("installServices error = %v, want refusal naming no usable credential", err)
			}
			if len(*calls) != 0 {
				t.Fatalf("systemctl calls after refusal = %v, want none", *calls)
			}
			afterRun, _ := os.ReadFile(runPath)
			afterServe, _ := os.ReadFile(servePath)
			if string(afterRun) != string(beforeRun) || string(afterServe) != string(beforeServe) {
				t.Fatal("installServices modified the working units after a failed credential check")
			}
		})
	}

	t.Run("malformed selected key is rejected before writing any unit", func(t *testing.T) {
		clearServiceInstallEnv(t)
		home := t.TempDir()
		unitDir := t.TempDir()
		bad := filepath.Join(home, "bad_key")
		if err := os.WriteFile(bad, []byte("urn_short\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("API_KEY_PATH", bad)
		run, calls := recorder()
		err := installServices("op", home, "/opt/urw/urwebdash", unitDir, run)
		if err == nil || !strings.Contains(err.Error(), "not valid") {
			t.Fatalf("installServices error = %v, want a malformed key error", err)
		}
		if entries, _ := os.ReadDir(unitDir); len(entries) != 0 {
			t.Fatalf("units were written after a failed check: %v", entries)
		}
		if len(*calls) != 0 {
			t.Fatalf("systemctl calls after refusal = %v, want none", *calls)
		}
	})

	t.Run("credential paths under tmp are rejected before writing any unit", func(t *testing.T) {
		refusePrivateTmp(t)
		for _, c := range []struct{ name, value string }{
			{apiKeyFileEnv, "/tmp/urwebdash-key"},
			{"URWEBDASH_HOME", "/var/tmp/urwebdash-state"},
		} {
			t.Run(c.name, func(t *testing.T) {
				clearServiceInstallEnv(t)
				home := t.TempDir()
				unitDir := t.TempDir()
				t.Setenv(c.name, c.value)
				run, calls := recorder()
				err := installServices("op", home, "/opt/urw/urwebdash", unitDir, run)
				if err == nil || !strings.Contains(err.Error(), "/tmp") {
					t.Fatalf("installServices error = %v, want a /tmp refusal", err)
				}
				if entries, _ := os.ReadDir(unitDir); len(entries) != 0 {
					t.Fatalf("units were written after a failed check: %v", entries)
				}
				if len(*calls) != 0 {
					t.Fatalf("systemctl calls after refusal = %v, want none", *calls)
				}
			})
		}
	})

	t.Run("first install without a token still works", func(t *testing.T) {
		clearServiceInstallEnv(t)
		home := t.TempDir()
		unitDir := t.TempDir()
		run, calls := recorder()
		if err := installServices("op", home, "/opt/urw/urwebdash", unitDir, run); err != nil {
			t.Fatalf("first install without a token = %v", err)
		}
		for _, name := range []string{"urwebdash-run.service", "urwebdash-serve.service"} {
			if _, err := os.Stat(filepath.Join(unitDir, name)); err != nil {
				t.Fatalf("first install did not write %s: %v", name, err)
			}
		}
		if len(*calls) != 2 || (*calls)[0][0] != "daemon-reload" || (*calls)[1][0] != "enable" {
			t.Fatalf("systemctl calls on tokenless install = %v, want daemon-reload then enable", *calls)
		}
		for _, c := range *calls {
			if c[0] == "restart" {
				t.Fatalf("tokenless install restarted units: %v", c)
			}
		}
	})

	t.Run("missing API_KEY_PATH falls through to a provider JWT", func(t *testing.T) {
		clearServiceInstallEnv(t)
		home := t.TempDir()
		unitDir := t.TempDir()
		jwtDir := filepath.Join(home, ".urnetwork")
		if err := os.MkdirAll(jwtDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(jwtDir, "jwt"), []byte(syntheticSessionToken("net", "user-1", time.Now().Add(time.Hour))), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("API_KEY_PATH", filepath.Join(home, "missing_key"))
		run, calls := recorder()
		if err := installServices("op", home, "/opt/urw/urwebdash", unitDir, run); err != nil {
			t.Fatalf("installServices with JWT fallback = %v", err)
		}
		sawRestart := false
		for _, c := range *calls {
			if c[0] == "restart" {
				sawRestart = true
			}
		}
		if !sawRestart {
			t.Fatalf("systemctl calls = %v, want restart when the JWT credential exists", *calls)
		}
	})
}
