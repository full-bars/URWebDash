package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// clearPasswordSecretEnv clears the documented and older prefixed password
// file variables so an alias test starts from a clean environment.
func clearPasswordSecretEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		userAuthFileEnv, passwordFileEnv,
		legacyUserAuthFileEnv, legacyPasswordFileEnv,
	} {
		t.Setenv(name, "")
	}
}

// Older password builds exported URNETWORK_USER_AUTH_FILE and
// URNETWORK_PASSWORD_FILE. Those installs keep working as aliases, while the
// documented USER_AUTH_FILE and PASSWORD_FILE names win when both are set.
func TestPasswordSecretEnvAliases(t *testing.T) {
	t.Run("legacy pair resolves", func(t *testing.T) {
		clearPasswordSecretEnv(t)
		t.Setenv(legacyUserAuthFileEnv, "/run/secrets/legacy_user")
		t.Setenv(legacyPasswordFileEnv, "/run/secrets/legacy_password")
		cfg, set, err := passwordSecretConfigFromEnv()
		if err != nil || !set || cfg.userAuthFile != "/run/secrets/legacy_user" || cfg.passwordFile != "/run/secrets/legacy_password" {
			t.Fatalf("passwordSecretConfigFromEnv = %+v, %v, %v", cfg, set, err)
		}
	})

	t.Run("documented names win when both are set", func(t *testing.T) {
		clearPasswordSecretEnv(t)
		t.Setenv(legacyUserAuthFileEnv, "/old_user")
		t.Setenv(legacyPasswordFileEnv, "/old_password")
		t.Setenv(userAuthFileEnv, "/new_user")
		t.Setenv(passwordFileEnv, "/new_password")
		cfg, set, err := passwordSecretConfigFromEnv()
		if err != nil || !set || cfg.userAuthFile != "/new_user" || cfg.passwordFile != "/new_password" {
			t.Fatalf("passwordSecretConfigFromEnv = %+v, %v, %v", cfg, set, err)
		}
	})

	t.Run("mixed names complete a pair", func(t *testing.T) {
		clearPasswordSecretEnv(t)
		t.Setenv(userAuthFileEnv, "/new_user")
		t.Setenv(legacyPasswordFileEnv, "/legacy_password")
		cfg, set, err := passwordSecretConfigFromEnv()
		if err != nil || !set || cfg.userAuthFile != "/new_user" || cfg.passwordFile != "/legacy_password" {
			t.Fatalf("passwordSecretConfigFromEnv = %+v, %v, %v", cfg, set, err)
		}
	})

	t.Run("legacy half pair is an error", func(t *testing.T) {
		for _, set := range []string{legacyUserAuthFileEnv, legacyPasswordFileEnv} {
			clearPasswordSecretEnv(t)
			t.Setenv(set, "/only/one")
			cfg, ok, err := passwordSecretConfigFromEnv()
			if err == nil || ok || cfg != (passwordSecretConfig{}) {
				t.Fatalf("passwordSecretConfigFromEnv = %+v, %v, %v; want a pair error", cfg, ok, err)
			}
			if !strings.Contains(err.Error(), userAuthFileEnv) || !strings.Contains(err.Error(), passwordFileEnv) {
				t.Fatalf("error = %v, want both documented names", err)
			}
		}
	})
}

// systemd units written by an earlier password build carry the prefixed names.
// parseServiceEnv maps them to the documented names, and an environment using
// the older names still selects and writes the documented source.
func TestServiceEnvLegacyAliases(t *testing.T) {
	t.Run("preserved unit lines keep the legacy source", func(t *testing.T) {
		got := parseServiceEnv(
			"Environment=URNETWORK_USER_AUTH_FILE=/run/secrets/old_user\n" +
				"Environment=URNETWORK_PASSWORD_FILE=/run/secrets/old_password\n")
		if got[userAuthFileEnv] != "/run/secrets/old_user" || got[passwordFileEnv] != "/run/secrets/old_password" {
			t.Fatalf("parseServiceEnv = %#v", got)
		}
		if _, ok := got[legacyUserAuthFileEnv]; ok {
			t.Fatalf("parseServiceEnv kept the legacy user key: %#v", got)
		}
		if _, ok := got[legacyPasswordFileEnv]; ok {
			t.Fatalf("parseServiceEnv kept the legacy password key: %#v", got)
		}
	})

	t.Run("documented unit lines win over legacy lines", func(t *testing.T) {
		got := parseServiceEnv(
			"Environment=URNETWORK_USER_AUTH_FILE=/old_user\n" +
				"Environment=USER_AUTH_FILE=/new_user\n" +
				"Environment=URNETWORK_PASSWORD_FILE=/old_password\n" +
				"Environment=PASSWORD_FILE=/new_password\n")
		if got[userAuthFileEnv] != "/new_user" || got[passwordFileEnv] != "/new_password" {
			t.Fatalf("parseServiceEnv = %#v", got)
		}
	})

	t.Run("later assignment wins and an empty assignment resets", func(t *testing.T) {
		got := parseServiceEnv(
			"Environment=" + apiKeyFileEnv + "=/old/key\n" +
				"Environment=" + apiKeyFileEnv + "=/new/key\n" +
				"Environment=API_KEY_PATH=/old/state\n" +
				"Environment=API_KEY_PATH=/new/state\n")
		if got[apiKeyFileEnv] != "/new/key" || got["API_KEY_PATH"] != "/new/state" {
			t.Fatalf("parseServiceEnv = %#v, want the later values", got)
		}
		got = parseServiceEnv(
			"Environment=" + apiKeyFileEnv + "=/old/key\n" +
				"Environment=URNETWORK_USER_AUTH_FILE=/old_user\n" +
				"Environment=\n" +
				"Environment=URWEBDASH_HOME=/new/state\n")
		if _, ok := got[apiKeyFileEnv]; ok {
			t.Fatalf("parseServiceEnv kept a key file after an empty Environment=: %#v", got)
		}
		if _, ok := got[userAuthFileEnv]; ok {
			t.Fatalf("parseServiceEnv kept a legacy key after an empty Environment=: %#v", got)
		}
		if got["URWEBDASH_HOME"] != "/new/state" {
			t.Fatalf("parseServiceEnv lost the assignment after the reset: %#v", got)
		}
	})

	t.Run("legacy preserved names are rewritten as documented names", func(t *testing.T) {
		clearPasswordSecretEnv(t)
		for _, name := range []string{apiKeyFileEnv, "API_KEY_PATH", "URWEBDASH_HOME"} {
			t.Setenv(name, "")
		}
		lines, err := serviceEnvLines(map[string]string{
			legacyUserAuthFileEnv: "/run/secrets/old_user",
			legacyPasswordFileEnv: "/run/secrets/old_password",
		})
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(lines, "")
		if !strings.Contains(joined, "Environment="+userAuthFileEnv+"=/run/secrets/old_user\n") ||
			!strings.Contains(joined, "Environment="+passwordFileEnv+"=/run/secrets/old_password\n") {
			t.Fatalf("serviceEnvLines = %q, want documented names", joined)
		}
		if strings.Contains(joined, legacyUserAuthFileEnv) || strings.Contains(joined, legacyPasswordFileEnv) {
			t.Fatalf("serviceEnvLines kept legacy names: %q", joined)
		}
	})

	t.Run("legacy environment names are written as documented names", func(t *testing.T) {
		clearPasswordSecretEnv(t)
		for _, name := range []string{apiKeyFileEnv, "API_KEY_PATH", "URWEBDASH_HOME"} {
			t.Setenv(name, "")
		}
		dir := t.TempDir()
		u := filepath.Join(dir, "urnet_user")
		p := filepath.Join(dir, "urnet_password")
		if err := os.WriteFile(u, []byte("synthetic-user@example.invalid\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("synthetic-password-value\n"), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(legacyUserAuthFileEnv, u)
		t.Setenv(legacyPasswordFileEnv, p)
		lines, err := serviceEnvLines(nil)
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(lines, "")
		if !strings.Contains(joined, "Environment="+userAuthFileEnv+"="+u+"\n") ||
			!strings.Contains(joined, "Environment="+passwordFileEnv+"="+p+"\n") {
			t.Fatalf("serviceEnvLines = %q, want documented names", joined)
		}
		if strings.Contains(joined, legacyUserAuthFileEnv) || strings.Contains(joined, legacyPasswordFileEnv) {
			t.Fatalf("serviceEnvLines kept legacy names: %q", joined)
		}
		if err := checkInstalledCredentialConfigWith(nil); err != nil {
			t.Fatalf("checkInstalledCredentialConfigWith: %v", err)
		}
		if !installedCredentialWith(t.TempDir(), nil) {
			t.Fatal("installedCredentialWith missed the legacy alias pair")
		}
	})
}
