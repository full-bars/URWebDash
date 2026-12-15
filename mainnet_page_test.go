package main

import (
	"strings"
	"testing"
)

func TestMainnetTextExtraction(t *testing.T) {
	input := `<html><script>outside</script><main><section><h2>Notice</h2><p>Hello <a href="/details">world</a> <a href="javascript:alert(1)">bad</a><script>evil</script></p></section><section><h2>Milestones</h2><ul><li>Epoch 1</li></ul></section></main></html>`
	got, err := mainnetMarkdown(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"## Notice", "[world](https://ur.xyz/details)", "## Milestones", "- Epoch 1"} {
		if !strings.Contains(got, v) {
			t.Errorf("missing %q in %q", v, got)
		}
	}
	for _, v := range []string{"<script>", "evil", "javascript:", "outside"} {
		if strings.Contains(got, v) {
			t.Errorf("unexpected %q in %q", v, got)
		}
	}
	if _, err := mainnetMarkdown("<p>no main</p>"); err == nil {
		t.Fatal("missing main accepted")
	}
}
