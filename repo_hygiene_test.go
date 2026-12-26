package main

import (
	"os"
	"strings"
	"testing"
)

// Local secrets and runtime data must stay out of git and the Docker build
// context (the Dockerfile copies the checkout into a build stage). The
// documented secret-file names are excluded too, as a safety net for files
// created in the project directory by mistake.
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
		for _, want := range []string{".env", "data/", "urnet_key", "urnet_user", "urnet_password"} {
			if !entries[want] {
				t.Errorf("%s does not ignore %q", name, want)
			}
		}
	}
}

// The README keeps secret files outside the repository/build context instead
// of naming project-local files.
func TestREADMEKeepsSecretFilesOutsideProject(t *testing.T) {
	b, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	readme := string(b)
	for _, bad := range []string{"file: ./urnet_key", "file: ./urnet_user", "file: ./urnet_password"} {
		if strings.Contains(readme, bad) {
			t.Errorf("README still puts a secret file in the project: %q", bad)
		}
	}
	if !strings.Contains(readme, "Keep the secret files outside the repository and Docker build context") {
		t.Error("README does not say to keep secret files outside the repository and build context")
	}
}
