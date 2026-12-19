package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// All production Go files are checked; there are no intended exceptions.
func TestNoGreekAlphaInDisplaySources(t *testing.T) {
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	paths = append(paths, "index.html")
	for _, path := range paths {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "\u03b1") {
			t.Errorf("%s contains the old Greek alpha symbol", path)
		}
	}
}
