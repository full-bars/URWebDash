package main

import (
	"math"
	"strconv"
	"testing"
)

// The notices are typed by hand from the operator's published figures. These
// checks catch a typo that would otherwise show a wrong number on the page.

func TestPoolNoticesParse(t *testing.T) {
	p, err := parsePoolNotices(poolNoticesJSON)
	if err != nil {
		t.Fatalf("pool_notices.json does not parse: %v", err)
	}
	if len(p.Epochs) == 0 {
		t.Fatal("pool_notices.json has no epochs")
	}
}

func TestPoolNoticesEpochsHaveSource(t *testing.T) {
	p, err := parsePoolNotices(poolNoticesJSON)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range p.Epochs {
		if e.Source == "" {
			t.Errorf("epoch %d has no source", e.Epoch)
		}
	}
}

func TestPoolNoticesComponentsMatchAssigned(t *testing.T) {
	p, err := parsePoolNotices(poolNoticesJSON)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range p.Epochs {
		if len(e.Components) == 0 {
			continue
		}
		assigned, err := strconv.ParseFloat(e.AssignedAlpha, 64)
		if err != nil {
			t.Errorf("epoch %d: assigned_alpha %q is not a number", e.Epoch, e.AssignedAlpha)
			continue
		}
		sum := 0.0
		for _, c := range e.Components {
			v, err := strconv.ParseFloat(c.Alpha, 64)
			if err != nil {
				t.Errorf("epoch %d: component %q alpha %q is not a number", e.Epoch, c.Kind, c.Alpha)
				continue
			}
			sum += v
		}
		if math.Abs(sum-assigned) > 0.02 {
			t.Errorf("epoch %d: components sum to %.2f, assigned_alpha is %.2f", e.Epoch, sum, assigned)
		}
	}
}

func TestPoolNoticesEpochsUnique(t *testing.T) {
	p, err := parsePoolNotices(poolNoticesJSON)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[int]bool{}
	for _, e := range p.Epochs {
		if seen[e.Epoch] {
			t.Errorf("epoch %d appears more than once", e.Epoch)
		}
		seen[e.Epoch] = true
	}
}

func TestPoolNoticesAssignmentState(t *testing.T) {
	p, err := parsePoolNotices(poolNoticesJSON)
	if err != nil {
		t.Fatal(err)
	}
	valid := map[string]bool{"none": true, "scheduled": true, "confirmed": true}
	for _, e := range p.Epochs {
		if !valid[e.AssignmentState] {
			t.Errorf("epoch %d: assignment_state %q is not none, scheduled or confirmed", e.Epoch, e.AssignmentState)
			continue
		}
		if e.AssignmentState == "none" {
			continue
		}
		assigned, err := strconv.ParseFloat(e.AssignedAlpha, 64)
		if err != nil || assigned <= 0 {
			t.Errorf("epoch %d: %s needs an assigned_alpha above zero, got %q", e.Epoch, e.AssignmentState, e.AssignedAlpha)
		}
		if len(e.Components) == 0 {
			t.Errorf("epoch %d: %s needs at least one component", e.Epoch, e.AssignmentState)
		}
	}
}

func TestPoolNoticesBadJSONIsIgnored(t *testing.T) {
	if _, err := parsePoolNotices([]byte("{not json")); err == nil {
		t.Fatal("a broken file must return an error")
	}
}
