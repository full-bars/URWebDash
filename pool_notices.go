package main

import (
	_ "embed"
	"encoding/json"
	"log"
)

// pool_notices.json holds the pool-wide funding per epoch. The operator
// publishes these figures in notices. Update the file by hand when a notice
// changes a figure. The amounts stay decimal strings, so no float rounding
// touches them before the page formats them.
//
//go:embed pool_notices.json
var poolNoticesJSON []byte

type poolNotices struct {
	Schema  int         `json:"schema"`
	ChainID int         `json:"chain_id"`
	PoolNo  int         `json:"pool_no_id"`
	Note    string      `json:"note"`
	Epochs  []poolEpoch `json:"epochs"`
}

type poolEpoch struct {
	Epoch           int             `json:"epoch"`
	Source          string          `json:"source"`
	CaptureAlpha    *string         `json:"capture_alpha"`
	AssignmentState string          `json:"assignment_state"`
	AssignedAlpha   string          `json:"assigned_alpha"`
	AssignedDate    string          `json:"assigned_date,omitempty"`
	Components      []poolComponent `json:"components"`
	LockedDeposit   string          `json:"locked_deposit_alpha,omitempty"`
	PaidWithEpoch   int             `json:"paid_with_epoch,omitempty"`
	Note            string          `json:"note"`
}

type poolComponent struct {
	Kind  string `json:"kind"`
	Alpha string `json:"alpha"`
}

// parsePoolNotices decodes the embedded notices file. It returns an error
// instead of panicking, so the caller can decide what to show.
func parsePoolNotices(raw []byte) (poolNotices, error) {
	var p poolNotices
	if err := json.Unmarshal(raw, &p); err != nil {
		return poolNotices{}, err
	}
	return p, nil
}

// loadPoolNotices returns the parsed notices for the dashboard payload. A
// parse failure is logged and leaves the Pool column empty, so the page keeps
// working without the figures.
func loadPoolNotices() poolNotices {
	p, err := parsePoolNotices(poolNoticesJSON)
	if err != nil {
		log.Printf("pool notices: ignoring pool_notices.json: %v", err)
		return poolNotices{Epochs: []poolEpoch{}}
	}
	if p.Epochs == nil {
		p.Epochs = []poolEpoch{}
	}
	return p
}
