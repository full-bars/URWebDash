package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// requireNodeInCI guards the whole package from TestMain (price_rpc_test.go):
// it refuses to run in CI when node is missing. The JS behaviour tests skip
// without node so a contributor's machine does not need it, but that same
// skip in CI would hide the whole frontend suite while the build stayed
// green. The test job installs node (.github/workflows/test.yml), so this
// guard only fires when that install breaks.
func requireNodeInCI() error {
	if !ciEnvSet(os.Getenv("CI")) {
		return nil
	}
	if _, err := exec.LookPath("node"); err != nil {
		return fmt.Errorf("node is required in CI but was not found in PATH: %w", err)
	}
	return nil
}

// ciEnvSet treats an empty or "false" value as local. GitHub Actions and most
// other runners export CI=true; some local shells export CI=false.
func ciEnvSet(v string) bool {
	v = strings.TrimSpace(v)
	return v != "" && !strings.EqualFold(v, "false")
}

func TestCIEnvSet(t *testing.T) {
	cases := map[string]bool{
		"":      false,
		"  ":    false,
		"false": false,
		"FALSE": false,
		"true":  true,
		"1":     true,
	}
	for value, want := range cases {
		if got := ciEnvSet(value); got != want {
			t.Errorf("ciEnvSet(%q) = %v, want %v", value, got, want)
		}
	}
}

func TestRequireNodeInCI(t *testing.T) {
	t.Run("local run skips without node", func(t *testing.T) {
		t.Setenv("CI", "")
		t.Setenv("PATH", t.TempDir())
		if err := requireNodeInCI(); err != nil {
			t.Fatalf("requireNodeInCI = %v, want nil outside CI", err)
		}
	})

	t.Run("CI=false skips without node", func(t *testing.T) {
		t.Setenv("CI", "false")
		t.Setenv("PATH", t.TempDir())
		if err := requireNodeInCI(); err != nil {
			t.Fatalf("requireNodeInCI = %v, want nil when CI=false", err)
		}
	})

	t.Run("CI fails without node", func(t *testing.T) {
		t.Setenv("CI", "true")
		t.Setenv("PATH", t.TempDir())
		if err := requireNodeInCI(); err == nil {
			t.Fatal("requireNodeInCI = nil, want an error when CI has no node")
		}
	})

	t.Run("CI passes with node", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(dir+"/node", []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatalf("write fake node: %v", err)
		}
		t.Setenv("CI", "true")
		t.Setenv("PATH", dir)
		if err := requireNodeInCI(); err != nil {
			t.Fatalf("requireNodeInCI = %v, want nil with node on PATH", err)
		}
	})
}
