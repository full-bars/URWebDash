package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

/*
nodeFixture names a file exec.LookPath("node") can find on goos, and the
PATHEXT that search needs. Windows looks for an executable extension, so a
plain "node" file is never found there however complete the install; the Linux
and macOS runners find the extensionless script the test job installs.
*/
func nodeFixture(goos string) (name, pathext string) {
	if goos == "windows" {
		return "node.exe", ".COM;.EXE;.BAT;.CMD"
	}
	return "node", ""
}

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
		name, pathext := nodeFixture(runtime.GOOS)
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatalf("write fake node: %v", err)
		}
		t.Setenv("CI", "true")
		t.Setenv("PATH", dir)
		if pathext != "" {
			/* Windows finds node.exe through PATHEXT, not as a bare name */
			t.Setenv("PATHEXT", pathext)
		}
		if err := requireNodeInCI(); err != nil {
			t.Fatalf("requireNodeInCI = %v, want nil with node on PATH", err)
		}
	})
}

// The CI guard must find node on every platform the test job installs it on:
// Windows resolves the executable extension, so the fixture there is node.exe
// and the search needs PATHEXT; Unix finds the extensionless script.
func TestNodeFixture(t *testing.T) {
	cases := []struct{ goos, name, pathext string }{
		{"linux", "node", ""},
		{"darwin", "node", ""},
		{"windows", "node.exe", ".COM;.EXE;.BAT;.CMD"},
	}
	for _, c := range cases {
		name, pathext := nodeFixture(c.goos)
		if name != c.name || pathext != c.pathext {
			t.Errorf("nodeFixture(%q) = %q, %q; want %q, %q", c.goos, name, pathext, c.name, c.pathext)
		}
	}
}
