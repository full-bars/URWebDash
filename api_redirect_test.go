package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Every coordinator client that carries the bearer token refuses redirects,
// so the credential is never sent to another URL or scheme.
func TestCoordinatorClientsRefuseRedirects(t *testing.T) {
	var targets int
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targets++
		w.WriteHeader(http.StatusOK)
	}))
	defer dest.Close()
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dest.URL+"/next", http.StatusFound)
	}))
	defer src.Close()

	clients := map[string]*http.Client{
		"httpClient":      httpClient,
		"fetchJSONClient": fetchJSONClient,
		"leaderboard":     newLeaderboardClient(src.URL, testAPIKey('A')).http,
		"wallet":          walletHTTPClient,
	}
	req, err := http.NewRequest("GET", src.URL+"/network/user", nil)
	if err != nil {
		t.Fatal(err)
	}
	key := testAPIKey('R')
	req.Header.Set("Authorization", "Bearer "+key)
	for name, client := range clients {
		if client.CheckRedirect == nil {
			t.Fatalf("%s has no CheckRedirect", name)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s request: %v", name, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusFound {
			t.Fatalf("%s status = %d, want the unfollowed 302", name, resp.StatusCode)
		}
	}
	if targets != 0 {
		t.Fatalf("redirect target received %d requests, want 0 (bearer token leaked)", targets)
	}
}
