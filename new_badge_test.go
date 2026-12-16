package main

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// Every "new" badge in the menu carries a date and starts hidden, so none can
// stay up forever.
func TestNewBadgesExpire(t *testing.T) {
	page, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	dated := regexp.MustCompile(`^<span class="new" data-since="\d{4}-\d{2}-\d{2}" hidden>`)
	for _, tag := range regexp.MustCompile(`<span class="new"[^>]*>`).FindAllString(string(page), -1) {
		if !dated.MatchString(tag) {
			t.Errorf("badge without an expiry date: %s", tag)
		}
	}
	if !strings.Contains(string(page), "NEW_BADGE_DAYS") {
		t.Error("the expiry script is missing")
	}
}
