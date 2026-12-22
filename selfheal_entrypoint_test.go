package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// The container only watches the dashboard, so the entrypoint has to bring a
// dead poller back.
func TestEntrypointRestartsThePoller(t *testing.T) {
	root := t.TempDir()
	stub := func(name, body string) {
		if err := os.WriteFile(filepath.Join(root, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	runs := filepath.Join(root, "runs")
	stub("id", "echo 1000\n")
	stub("sleep", "exit 0\n")
	/* the third run ends the restart loop, so nothing outlives the test */
	stub("urwebdash", `if [ "$1" = run ]; then
  echo x >> "`+runs+`"
  [ "$(grep -c x "`+runs+`")" -lt 3 ] || kill "$PPID"
  exit 1
fi
while [ "$(grep -c x "`+runs+`" 2>/dev/null || echo 0)" -lt 3 ]; do /bin/sleep 0.02; done
`)
	jwt := filepath.Join(root, "jwt")
	if err := os.WriteFile(jwt, []byte("a.b.c"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", entrypointScript)
	cmd.Env = append(os.Environ(), "PATH="+root+":"+os.Getenv("PATH"), "JWT_PATH="+jwt)
	cmd.WaitDelay = time.Second
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
}
