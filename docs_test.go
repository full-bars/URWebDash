package main

import (
	"os"
	"strings"
	"testing"
)

// readEnvTable returns the README's environment-variable table rows, so a
// check cannot pass on a name that only appears in the prose.
func readEnvTable(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	start := strings.Index(string(raw), "Environment variables:")
	if start < 0 {
		t.Fatal("README.md has no Environment variables section")
	}
	rest := string(raw[start:])
	end := strings.Index(rest, "\n###")
	if end < 0 {
		end = len(rest)
	}
	return rest[:end]
}

// A variable documented in the README table but missing from example.env is
// invisible to Docker installs, and the reverse is just as bad.
func TestDocumentedEnvVarsMatchExampleEnv(t *testing.T) {
	table := readEnvTable(t)
	example, err := os.ReadFile("example.env")
	if err != nil {
		t.Fatalf("read example.env: %v", err)
	}
	for _, name := range []string{"URWEBDASH_HOME", "COINGECKO_API_KEY", "BT_RPC_URL", "PRICE_RPC", "ROOTWATCH_RPC", "API_KEY_PATH", "URNETWORK_API_KEY"} {
		if !strings.Contains(table, "| `"+name+"` |") {
			t.Errorf("README env table has no row for %s", name)
		}
		if !strings.Contains(string(example), "#"+name+"=") {
			t.Errorf("example.env has no entry for %s", name)
		}
	}
}

// The Auto-refresh line states the page's timer cadence: dashboard data every
// 15s and payout stats every 5m. The numbers are the page's timers
// (index.html), so the wording has to move with them.
func TestREADMEAutoRefreshWording(t *testing.T) {
	raw, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	var line string
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(l, "- Auto-refresh:") {
			line = l
			break
		}
	}
	if line == "" {
		t.Fatal("README.md has no Auto-refresh bullet")
	}
	for _, want := range []string{"dashboard data every 15s", "payout stats every 5m"} {
		if !strings.Contains(line, want) {
			t.Errorf("Auto-refresh line %q does not say %q", line, want)
		}
	}
}
