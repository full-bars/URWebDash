package main

import (
	"os"
	"strings"
	"testing"
)

// Local secrets and runtime data must stay out of git and the Docker build
// context (the Dockerfile copies the checkout into a build stage).
func TestRepoIgnoresDotEnvAndData(t *testing.T) {
	for _, name := range []string{".gitignore", ".dockerignore"} {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		entries := map[string]bool{}
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			entries[line] = true
		}
		for _, want := range []string{".env", "data/"} {
			if !entries[want] {
				t.Errorf("%s does not ignore %q", name, want)
			}
		}
	}
}
