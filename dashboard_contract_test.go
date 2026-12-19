package main

import (
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// The dashboard reads JSON through hand-written property names on both sides:
// a Go tag and a JS access. That is the bug class that shipped a blank amount
// ("the dashboard read the wrong field name"), and nothing checked it. This
// pins every key the server can emit against the names index.html reads, in
// both directions where the shape is unambiguous.
//
// The walk follows struct tags rather than a marshalled fixture so omitempty
// fields are covered too: a key that only appears when a value is present is
// exactly the one that breaks silently.

// contractPayloads are the payloads the page reads, named by endpoint.
var contractPayloads = []struct {
	name string
	typ  reflect.Type
}{
	{"dash-data", reflect.TypeOf(dashData{})},
	{"hist", reflect.TypeOf(dashHist{})},
	{"pay", reflect.TypeOf(dashPay{})},
	{"payout-stats", reflect.TypeOf(payoutRecord{})},
	{"trade-flow", reflect.TypeOf(tradeFlowPayload{})},
}

// contractUnread lists shapes that stop at the endpoint: the server publishes
// them for another consumer, or the page deliberately shows only part of the
// record. Every key listed here must still be emitted, so a stale exemption
// fails the test too.
var contractUnread = []struct {
	keys []string
	why  string
}{
	{[]string{"anchorMethod", "anchorMillis", "legacyBytes", "countedByEpoch"},
		"the served total's legacy-counter reconciliation; the page shows the total only"},
	{[]string{"paidBytes", "unpaidBytes", "paidTb", "unpaidTb"},
		"raw paid/unpaid counters; the page reads served bytes and points instead"},
	{[]string{"blockEndMillis", "blockSeconds", "epochLengthDays"},
		"epoch geometry the server derives; the page formats start and as-of times"},
	{[]string{"epochAsOfMillis", "samples"},
		"sample bookkeeping carried for other consumers; the intervals already say it"},
	{[]string{"fdvUsd"},
		"reported market depth, not rendered on the page"},
	{[]string{"poolNotices", "schema", "chain_id", "pool_no_id", "paid_with_epoch", "capture_alpha",
		"assignment_state", "assigned_alpha", "assigned_date", "components", "locked_deposit_alpha"},
		"pool-wide funding per epoch; the Payout Report reads it in the next change"},
	{[]string{"unclaimed"},
		"the themes print a dash until the coordinator reports a claim"},
	{[]string{"priceUsd"},
		"the live-activity table shows reported volume, not a per-trade price"},
	{[]string{"payment_id", "payout_nano_cents", "reliability_points", "canceled",
		"complete_time", "wallet_address", "estimated_amount"},
		"/api/payout-stats returns the coordinator's full record; the legacy table shows a subset"},
}

// contractOpaque keys are emitted whole and not walked: a palette is data, not
// a contract the page has to spell out field by field.
var contractOpaque = map[string]string{
	"brand": "the server's theme palette; the page's colours come from TOKENS",
}

func contractExempt() map[string]string {
	out := map[string]string{}
	for _, group := range contractUnread {
		for _, key := range group.keys {
			out[key] = group.why
		}
	}
	return out
}

// jsonKeys collects every key encoding/json can emit for a type. Embedded
// structs without a tag are flattened, exactly as the encoder does; opaque
// shapes are recorded but not descended into.
func jsonKeys(typ reflect.Type, seen map[reflect.Type]bool, out map[string]string, depth int) {
	if depth > 8 {
		return
	}
	for typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array {
		typ = typ.Elem()
	}
	if typ.Kind() != reflect.Struct || seen[typ] {
		return
	}
	seen[typ] = true
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if f.PkgPath != "" {
			continue
		}
		name := strings.Split(f.Tag.Get("json"), ",")[0]
		if name == "-" {
			continue
		}
		if name == "" && f.Anonymous {
			jsonKeys(f.Type, seen, out, depth+1)
			continue
		}
		if name == "" {
			name = f.Name
		}
		out[name] = f.Name
		if _, opaque := contractOpaque[name]; opaque {
			continue
		}
		jsonKeys(f.Type, seen, out, depth+1)
	}
}

// topKeys is the struct's own field set, without descending: the only reverse
// check that is unambiguous, because the page's D.<field> reads are top-level.
func topKeys(typ reflect.Type) map[string]bool {
	out := map[string]bool{}
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if f.PkgPath != "" {
			continue
		}
		name := strings.Split(f.Tag.Get("json"), ",")[0]
		if name == "-" {
			continue
		}
		if name == "" && f.Anonymous {
			continue
		}
		if name == "" {
			name = f.Name
		}
		out[name] = true
	}
	return out
}

// pageReadsKey reports whether index.html reads the key as a property: .key,
// ['key'], ["key"] or key: in an object literal. A bare substring would pass
// on comments and prose, which is how a rename slips through.
func pageReadsKey(key string) bool {
	if key == "" {
		return false
	}
	k := regexp.QuoteMeta(key)
	for _, pat := range []string{
		`\.` + k + `(?:[^A-Za-z0-9_$]|$)`,
		`['"]` + k + `['"]`,
		`(?:^|[^A-Za-z0-9_$])` + k + `\s*:`,
	} {
		if regexp.MustCompile(pat).MatchString(indexHTML) {
			return true
		}
	}
	return false
}

func TestDashboardJSONContract(t *testing.T) {
	exempt := contractExempt()
	seen := map[string]bool{}
	for _, group := range contractUnread {
		for _, key := range group.keys {
			if seen[key] {
				t.Errorf("whitelist key %q is listed twice", key)
			}
			seen[key] = true
			if group.why == "" {
				t.Errorf("whitelist key %q has no reason", key)
			}
		}
	}
	emitted := map[string]bool{}
	for _, p := range contractPayloads {
		keys := map[string]string{}
		jsonKeys(p.typ, map[reflect.Type]bool{}, keys, 0)
		for key, field := range keys {
			emitted[key] = true
			if _, ok := exempt[key]; ok {
				continue
			}
			if !pageReadsKey(key) {
				t.Errorf("%s emits %q (field %s), which index.html never reads", p.name, key, field)
			}
		}
	}
	for key, why := range exempt {
		if !emitted[key] {
			t.Errorf("whitelist entry %q (%s) is not emitted by any payload", key, why)
		}
	}
	for key, why := range contractOpaque {
		if why == "" {
			t.Errorf("opaque entry %q has no reason", key)
		}
		if !emitted[key] {
			t.Errorf("opaque entry %q (%s) is not emitted by any payload", key, why)
		}
	}
}

// TestDashboardPageReadsRealFields checks the other direction for the one shape
// that is unambiguous: the page reads the dashboard payload as D.<field>, so a
// typo there renders a blank panel and no test would notice.
func TestDashboardPageReadsRealFields(t *testing.T) {
	top := topKeys(reflect.TypeOf(dashData{}))
	re := regexp.MustCompile(`\bD\.([A-Za-z_$][A-Za-z0-9_$]*)`)
	seen := map[string]bool{}
	for _, m := range re.FindAllStringSubmatch(indexHTML, -1) {
		if seen[m[1]] {
			continue
		}
		seen[m[1]] = true
		if !top[m[1]] {
			t.Errorf("index.html reads D.%s, which dashData does not emit", m[1])
		}
	}
	if len(seen) < 10 {
		t.Fatalf("only %d D.<field> reads found; the scan stopped matching", len(seen))
	}
}
