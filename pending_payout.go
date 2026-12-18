package main

import (
	"encoding/json"
	"fmt"
	"net/http"
)

// pendingPayout reads the same account-scoped relay view as the mobile app.
// A pending amount is the increase in the committed cumulative root, not an
// epoch-specific entitlement. A failed or incomplete read must never be zero:
// a missing amount, a negative one, an explicit relay error or any unreadable
// pool fails the whole answer.
func handlePendingPayout(token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var result struct {
			State    string `json:"state"`
			Accounts []struct {
				Label     string `json:"label"`
				NoID      int64  `json:"no_id"`
				Pending   *int64 `json:"pending_rao"`
				Claimable *int64 `json:"claimable_rao"`
			} `json:"accounts"`
			UnavailablePools []json.RawMessage `json:"unavailable_pools"`
			Error            *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := fetchJSON(coordBaseURL+"/sn/claim-relay?partial=true", token, &result); err != nil ||
			result.Error != nil || result.State == "" || result.Accounts == nil || len(result.UnavailablePools) > 0 {
			http.Error(w, "Pending payout unavailable", http.StatusBadGateway)
			return
		}
		for _, a := range result.Accounts {
			if a.Pending == nil || *a.Pending < 0 {
				http.Error(w, "Pending payout unavailable", http.StatusBadGateway)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if err := json.NewEncoder(w).Encode(result); err != nil {
			fmt.Printf("pending payout response: %v\n", err)
		}
	}
}
