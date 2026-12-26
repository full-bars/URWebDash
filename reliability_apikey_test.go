package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// An API key's reliability rows follow the account user id from /network/user,
// the same key a JWT for that account uses, so switching credentials or
// rotating the key keeps the saved history.
func TestReliabilityAPIKeyKeyedByUserID(t *testing.T) {
	resetCredentialGlobals(t)
	db := relDB(t)
	keyA, keyB := testAPIKey('A'), testAPIKey('B')
	apiKeyIdentityFetch = func(string) (apiKeyIdentity, error) {
		return apiKeyIdentity{UserID: "user-1", NetworkName: "net"}, nil
	}
	apiKeyNameAsync = func(f func()) { f() }

	w := relWin(4, relNow, func(int) float64 { return 0.4 })
	if err := pollReliability(db, keyA, func(string) (*reliabilityWindow, []byte, error) {
		return w, relRaw(t, w), nil
	}, relNow); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if n := relCount(t, db, "user-1"); n != 4 {
		t.Fatalf("rows under user id = %d, want 4", n)
	}
	if n := relCount(t, db, apiKeyLegacyKey(keyA)); n != 0 {
		t.Fatalf("rows left under key fingerprint = %d, want 0", n)
	}

	/* a JWT for the same account reads the same history */
	jwt := "h." + base64.RawURLEncoding.EncodeToString([]byte(`{"user_id":"user-1"}`)) + ".s"
	p, err := buildReliabilityPayload(db, reliabilityUser(db, jwt), 15, relNow)
	if err != nil || p.History.Saved != 4 || p.Window == nil {
		t.Fatalf("JWT payload = saved %d window %v err %v; want 4 rows", p.History.Saved, p.Window != nil, err)
	}

	/* rotating the key on the same account still reads the history */
	p, err = buildReliabilityPayload(db, reliabilityUser(db, keyB), 15, relNow)
	if err != nil || p.History.Saved != 4 || p.Window == nil {
		t.Fatalf("rotated key payload = saved %d window %v err %v; want 4 rows", p.History.Saved, p.Window != nil, err)
	}
	if !strings.Contains(reliabilityUser(db, keyB), "user-1") {
		t.Fatalf("rotated key history key = %q, want user-1", reliabilityUser(db, keyB))
	}
}

// History saved under the old key-fingerprint form and under the JWT user id
// form is joined under the user id, so neither is lost.
func TestReliabilityMigratesLegacyKeyHistory(t *testing.T) {
	resetCredentialGlobals(t)
	db := relDB(t)
	key := testAPIKey('A')
	legacy := apiKeyLegacyKey(key)
	old := relWin(3, relNow.Add(-2*time.Hour), func(int) float64 { return 0.2 })
	if _, err := storeReliability(db, legacy, old, relRaw(t, old), relNow.Add(-2*time.Hour)); err != nil {
		t.Fatalf("seed legacy: %v", err)
	}
	newer := relWin(2, relNow, func(int) float64 { return 0.8 })
	if _, err := storeReliability(db, "user-1", newer, relRaw(t, newer), relNow); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	apiKeyIdentityFetch = func(string) (apiKeyIdentity, error) {
		return apiKeyIdentity{UserID: "user-1", NetworkName: "net"}, nil
	}
	apiKeyNameAsync = func(f func()) { f() }

	h := handleReliability(db, key, func() time.Time { return relNow })
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest("GET", "/api/reliability?days=30", nil))
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var p reliabilityPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("payload: %v", err)
	}
	if p.History == nil || p.History.Saved != 5 {
		t.Fatalf("saved rows = %+v, want 5 (both forms)", p.History)
	}
	if p.Window == nil {
		t.Fatal("latest window lost after migration")
	}
	if n := relCount(t, db, legacy); n != 3 {
		t.Fatalf("legacy rows kept = %d, want 3 (copied, not deleted)", n)
	}
	if n := relCount(t, db, "user-1"); n != 5 {
		t.Fatalf("merged rows = %d, want 5", n)
	}
}

// A latest window saved only under the key fingerprint moves to the user id.
func TestReliabilityMigrationKeepsLegacyLatestWindow(t *testing.T) {
	resetCredentialGlobals(t)
	db := relDB(t)
	key := testAPIKey('B')
	legacy := apiKeyLegacyKey(key)
	w := relWin(2, relNow, func(int) float64 { return 0.7 })
	if _, err := storeReliability(db, legacy, w, relRaw(t, w), relNow); err != nil {
		t.Fatalf("seed legacy: %v", err)
	}
	older := relWin(1, relNow.Add(-3*time.Hour), func(int) float64 { return 0.1 })
	if _, err := storeReliability(db, "user-1", older, relRaw(t, older), relNow.Add(-3*time.Hour)); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM reliability_latest WHERE user_key='user-1'`); err != nil {
		t.Fatal(err)
	}
	apiKeyIdentityFetch = func(string) (apiKeyIdentity, error) {
		return apiKeyIdentity{UserID: "user-1", NetworkName: "net"}, nil
	}
	apiKeyNameAsync = func(f func()) { f() }

	p, err := buildReliabilityPayload(db, reliabilityUser(db, key), 30, relNow)
	if err != nil {
		t.Fatalf("payload: %v", err)
	}
	if p.Window == nil || p.FetchedMs != relNow.UnixMilli() {
		t.Fatalf("latest window = %v fetched %d, want the legacy window at %d", p.Window != nil, p.FetchedMs, relNow.UnixMilli())
	}
	if p.History.Saved != 3 {
		t.Fatalf("saved rows = %d, want 3", p.History.Saved)
	}
}

// A legacy key-fingerprint row does not return after an excuse when the next
// dashboard read merges the legacy rows into the account user id.
func TestExcusedBucketStaysOutAfterAccountMerge(t *testing.T) {
	resetCredentialGlobals(t)
	db := relDB(t)
	key := testAPIKey('E')
	legacy := apiKeyLegacyKey(key)
	w := relWin(3, relNow, func(int) float64 { return 0.5 })
	if _, err := storeReliability(db, legacy, w, relRaw(t, w), relNow); err != nil {
		t.Fatalf("seed legacy: %v", err)
	}
	apiKeyIdentityFetch = func(string) (apiKeyIdentity, error) {
		return apiKeyIdentity{UserID: "user-excuse", NetworkName: "net"}, nil
	}
	apiKeyNameAsync = func(f func()) { f() }

	p, err := buildReliabilityPayload(db, reliabilityUser(db, key), 15, relNow)
	if err != nil || p.History.Saved != 3 {
		t.Fatalf("payload before excuse = saved %d err %v, want 3", p.History.Saved, err)
	}
	w.Excused = []bool{false, true, false}
	if _, err := storeReliability(db, "user-excuse", w, relRaw(t, w), relNow); err != nil {
		t.Fatalf("excuse: %v", err)
	}
	p, err = buildReliabilityPayload(db, reliabilityUser(db, key), 15, relNow)
	if err != nil {
		t.Fatal(err)
	}
	if p.History.Saved != 2 {
		t.Fatalf("excused bucket returned after merge: saved %d, want 2", p.History.Saved)
	}
	/* a later real value for the bucket clears the excuse */
	w.Excused = []bool{false, false, false}
	if _, err := storeReliability(db, "user-excuse", w, relRaw(t, w), relNow); err != nil {
		t.Fatalf("restore: %v", err)
	}
	p, err = buildReliabilityPayload(db, "user-excuse", 15, relNow)
	if err != nil || p.History.Saved != 3 {
		t.Fatalf("payload after restore = saved %d err %v, want 3", p.History.Saved, err)
	}
}

// A row saved after the excuse is a newer observation, so the merge keeps it.
func TestNewerLegacyRowClearsAccountExcuse(t *testing.T) {
	resetCredentialGlobals(t)
	db := relDB(t)
	legacy := apiKeyLegacyKey(testAPIKey('N'))
	w := relWin(3, relNow, func(int) float64 { return 0.5 })
	w.Excused = []bool{false, true, false}
	if _, err := storeReliability(db, "user-new", w, relRaw(t, w), relNow); err != nil {
		t.Fatalf("excuse: %v", err)
	}
	w.Excused = []bool{false, false, false}
	later := relNow.Add(time.Minute)
	if _, err := storeReliability(db, legacy, w, relRaw(t, w), later); err != nil {
		t.Fatalf("newer legacy row: %v", err)
	}
	if err := mergeReliabilityUser(db, legacy, "user-new"); err != nil {
		t.Fatal(err)
	}
	p, err := buildReliabilityPayload(db, "user-new", 15, later)
	if err != nil || p.History.Saved != 3 {
		t.Fatalf("saved %d err %v, want 3", p.History.Saved, err)
	}
}

// A lookup failure falls back to the old fingerprint key so the saved history
// stays visible, and a later success moves it to the user id.
func TestReliabilityAPIKeyLookupFailureKeepsLegacyHistory(t *testing.T) {
	resetCredentialGlobals(t)
	db := relDB(t)
	key := testAPIKey('C')
	legacy := apiKeyLegacyKey(key)
	now := relNow
	apiKeyNameClock = func() time.Time { return now }
	apiKeyNameAsync = func(f func()) { f() }
	apiKeyIdentityFetch = func(string) (apiKeyIdentity, error) {
		return apiKeyIdentity{}, errors.New("offline")
	}
	w := relWin(2, relNow, func(int) float64 { return 0.6 })
	if err := pollReliability(db, key, func(string) (*reliabilityWindow, []byte, error) {
		return w, relRaw(t, w), nil
	}, now); err != nil {
		t.Fatalf("poll: %v", err)
	}
	if n := relCount(t, db, legacy); n != 2 {
		t.Fatalf("rows under fallback key = %d, want 2", n)
	}
	p, err := buildReliabilityPayload(db, reliabilityUser(db, key), 15, now)
	if err != nil || p.History.Saved != 2 || p.Window == nil {
		t.Fatalf("failure payload = saved %d window %v err %v; want the 2 fallback rows", p.History.Saved, p.Window != nil, err)
	}

	now = now.Add(2 * apiKeyNameRetry)
	apiKeyIdentityFetch = func(string) (apiKeyIdentity, error) {
		return apiKeyIdentity{UserID: "user-2", NetworkName: "net"}, nil
	}
	p, err = buildReliabilityPayload(db, reliabilityUser(db, key), 15, now)
	if err != nil || p.History.Saved != 2 {
		t.Fatalf("after lookup recovered: saved %d err %v, want 2", p.History.Saved, err)
	}
	if n := relCount(t, db, legacy); n != 2 {
		t.Fatalf("legacy fallback rows kept = %d, want 2", n)
	}
	if n := relCount(t, db, "user-2"); n != 2 {
		t.Fatalf("rows under user id = %d, want 2", n)
	}
}
