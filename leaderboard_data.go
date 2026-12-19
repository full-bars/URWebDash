package main

// leaderboardDataEarner is the public portion of an upstream Data leaderboard row.
// Private rows must never cross the dashboard's server boundary.
type leaderboardDataEarner struct {
	NetworkID         string  `json:"network_id,omitempty"`
	NetworkName       string  `json:"network_name,omitempty"`
	NetMiBCount       float64 `json:"net_mib_count"`
	IsPublic          bool    `json:"is_public"`
	ContainsProfanity bool    `json:"contains_profanity"`
}

func publicLeaderboardEarners(rows []leaderboardDataEarner) []leaderboardDataEarner {
	out := make([]leaderboardDataEarner, 0, len(rows))
	for _, row := range rows {
		if !row.IsPublic {
			continue
		}
		if row.ContainsProfanity {
			row.NetworkName = ""
		}
		out = append(out, row)
	}
	return out
}
