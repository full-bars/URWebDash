package main

// The page is rendered on the server and makes no client fetch, so nothing
// fills the payout cache on an ordinary visit: the old page used to call
// /api/payout-stats from the browser. These helpers prime it at serve startup,
// keep it warm, and let a render ask for a refresh without waiting for it.
//
// The cache itself stays guarded by payoutCacheMu; readers copy the slice under
// the lock, exactly as the API handlers do.

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

var (
	payoutPrimeMu       sync.Mutex
	payoutPrimeInFlight bool
	payoutPrimeLast     time.Time
)

// minPayoutPrimeGap stops a burst of page loads from firing a fetch each.
const minPayoutPrimeGap = 30 * time.Second

// primePayoutCache refreshes the payout cache once. It reports whether a
// refresh actually ran, so callers can tell "already fresh" from "failed".
func primePayoutCache(token string) (bool, error) {
	payoutPrimeMu.Lock()
	if payoutPrimeInFlight {
		payoutPrimeMu.Unlock()
		return false, nil
	}
	if time.Since(payoutPrimeLast) < minPayoutPrimeGap {
		payoutPrimeMu.Unlock()
		return false, nil
	}
	payoutPrimeInFlight = true
	payoutPrimeLast = time.Now()
	payoutPrimeMu.Unlock()

	defer func() {
		payoutPrimeMu.Lock()
		payoutPrimeInFlight = false
		payoutPrimeMu.Unlock()
	}()

	started := time.Now()
	resp, err := payoutSource(token)
	if err != nil {
		payoutCacheMu.Lock()
		payoutLastError = err.Error()
		payoutCacheMu.Unlock()
		return true, err
	}
	if resp.Error != nil {
		payoutCacheMu.Lock()
		payoutLastError = resp.Error.Message
		payoutCacheMu.Unlock()
		return true, fmt.Errorf("%s", resp.Error.Message)
	}

	/* points and reliability are a separate endpoint; the payout table is still
	   worth showing without them, and a failure carries the last known figures
	   forward instead of zeroing them */
	entries, perr := fetchPoints(token)
	totalPoints := applyPoints(resp.AccountPayments, entries, perr == nil)
	if !storePayoutCache(resp.AccountPayments, totalPoints, started) {
		/* a fetch that began earlier landed after a newer one: keep the newer */
		return true, nil
	}

	fmt.Printf("[payout] prime: %d payments from %s\n", len(resp.AccountPayments),
		map[bool]string{true: "fixture", false: "coordinator"}[strings.TrimSpace(os.Getenv("PAYOUT_FIXTURE_FILE")) != ""])

	/* Seed the store, never announce from it. The prime runs at startup and
	   re-reads the whole payment list, so announcing here turns every restart
	   into a burst of alerts for payments that are already known. Fixture data
	   must not reach the store at all: a recorded payment would fire a real
	   alert and leave fake ids behind. The regular poll is the announcer. */
	if strings.TrimSpace(os.Getenv("PAYOUT_FIXTURE_FILE")) != "" {
		return true, nil /* fixture data never reaches the store */
	}
	syncPayoutNotifyStore(resp.AccountPayments, false)
	return true, nil
}

/*
applyPoints fills each payment's points and reliability from the points
endpoint's answer and returns the total. When ok is false the endpoint failed:
the previous cache's figures are carried forward by payment id, so a transient
failure does not turn a section that already had correct numbers into zeros.
*/
func applyPoints(payments []payoutRecord, entries []pointEntry, ok bool) float64 {
	if !ok {
		payoutCacheMu.RLock()
		prev := make(map[string]payoutRecord, len(payoutCache))
		for _, p := range payoutCache {
			prev[p.PaymentID] = p
		}
		total := payoutLastPoints
		payoutCacheMu.RUnlock()
		for i := range payments {
			if old, found := prev[payments[i].PaymentID]; found {
				payments[i].PointsEarned = old.PointsEarned
				payments[i].ReliabilityPts = old.ReliabilityPts
			}
		}
		return total
	}
	pointsByPayment := make(map[string]float64)
	reliabilityByPayment := make(map[string]float64)
	var total float64
	for _, pe := range entries {
		pointsByPayment[pe.AccountPaymentID] += float64(pe.PointValue) / 1e6
		total += float64(pe.PointValue) / 1e6
		if pe.Event == "payout_reliability" {
			reliabilityByPayment[pe.AccountPaymentID] += float64(pe.PointValue) / 1e6
		}
	}
	for i := range payments {
		payments[i].PointsEarned = pointsByPayment[payments[i].PaymentID]
		payments[i].ReliabilityPts = reliabilityByPayment[payments[i].PaymentID]
	}
	return total
}

/*
storePayoutCache installs a fetched payment list and reports whether it did.
started is when that fetch began: a slow fetch whose answer lands after a newer
one must not replace the newer list and mark it fresh.
*/
func storePayoutCache(payments []payoutRecord, points float64, started time.Time) bool {
	payoutCacheMu.Lock()
	defer payoutCacheMu.Unlock()
	if !payoutCacheFetchAt.IsZero() && started.Before(payoutCacheFetchAt) {
		return false
	}
	now := time.Now()
	payoutCache = payments
	payoutCacheTime = now
	payoutCacheFetchAt = started
	payoutLastError = ""
	payoutLastUpdate = now.UTC().Format(time.RFC3339)
	payoutLastPoints = points
	return true
}

// startPayoutPrimer keeps the cache warm for as long as the server runs. The
// first refresh happens immediately so the first visitor sees data.
func startPayoutPrimer(token string) {
	if token == "" {
		return
	}
	go func() {
		if _, err := primePayoutCache(token); err != nil {
			fmt.Printf("[payout] prime failed: %v\n", err)
		}
		ticker := time.NewTicker(10 * time.Minute)
		defer ticker.Stop()
		for range ticker.C {
			if _, err := primePayoutCache(token); err != nil {
				fmt.Printf("[payout] prime failed: %v\n", err)
			}
		}
	}()
}

// primePayoutCacheAsync asks for a refresh without blocking a render: a cold
// page load starts the fetch and shows the section empty this time.
func primePayoutCacheAsync(token string) {
	if token == "" {
		return
	}
	payoutCacheMu.RLock()
	empty := len(payoutCache) == 0
	payoutCacheMu.RUnlock()
	if !empty {
		return
	}
	go func() {
		if _, err := primePayoutCache(token); err != nil {
			fmt.Printf("[payout] prime failed: %v\n", err)
		}
	}()
}
