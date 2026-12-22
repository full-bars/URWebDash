package main

import (
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"testing"
)

func TestCanceledPaymentIsNotPending(t *testing.T) {
	payments := []payoutRecord{{PaymentID: "c", Canceled: true, PayoutNanoCents: 1e9, AmountUnknown: true}}
	if total := enrichPayoutEstimates(payments); total != 0 || payments[0].EstimatedAmount != nil {
		t.Fatalf("canceled payment counted as pending: %v", total)
	}
}

func TestUnknownTokenAmountStaysNull(t *testing.T) {
	for body, want := range map[string]string{
		`{"token_amount":null}`: `"token_amount":null`,
		`{}`:                    `"token_amount":null`,
		`{"token_amount":0}`:    `"token_amount":0`,
		`{"token_amount":2.5}`:  `"token_amount":2.5`,
	} {
		var p payoutRecord
		if err := json.Unmarshal([]byte(body), &p); err != nil {
			t.Fatal(err)
		}
		out, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(out), want) {
			t.Errorf("%s: got %s", body, out)
		}
	}
}

func TestLegacyNetworkDoesNotGuess(t *testing.T) {
	for want, chains := range map[string]map[string]bool{
		"MATIC":   {"MATIC": true},
		"mixed":   {"MATIC": true, "SOL": true},
		"unknown": {},
	} {
		if got := legacyNetwork(chains); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestFailedPayoutAlertIsRetried(t *testing.T) {
	resetPayoutState(t)
	t.Setenv("PAYOUT_NOTIFY_STORE", t.TempDir()+"/notify.json")
	notifyStoreMu.Lock()
	notifyStore, notifyStoreSeeded = map[string]notifyRecord{}, true
	payoutAlertAttempts = map[string]int{}
	notifyStoreMu.Unlock()
	old := payoutSend
	defer func() {
		payoutSend = old
		notifyStoreMu.Lock()
		notifyStore, notifyStoreSeeded = nil, false
		notifyStoreMu.Unlock()
	}()
	calls, fail := 0, true
	payoutSend = func(string) error {
		calls++
		if fail {
			return errors.New("down")
		}
		return nil
	}
	fresh := []payoutRecord{{PaymentID: "p", TxHash: "tx", Completed: true}}
	syncPayoutNotifyStore(fresh, true)
	fail = false
	syncPayoutNotifyStore(fresh, true)
	syncPayoutNotifyStore(fresh, true)
	if calls != 2 {
		t.Fatalf("sends = %d, want a failure, one retry and no repeat", calls)
	}
}

func TestSettingsPreviewDoesNotChangeAlerts(t *testing.T) {
	sel := sliceBetween(t, indexHTML, "function whSelect(id){", "async function initWebhookStyle")
	if strings.Contains(sel, "fetch(") {
		t.Fatal("choosing a style tile must not post")
	}
	if strings.Contains(indexHTML, `id="wh-threshold"`) || strings.Contains(indexHTML, "Epoch finalized</label>") {
		t.Fatal("unwired alert controls are back")
	}
}

func TestSuperviseBothStopsTheSibling(t *testing.T) {
	// whichever process exits first, the other is stopped and reaped
	for _, pollerFirst := range []bool{true, false} {
		quick := exec.Command("/bin/sh", "-c", "exit 3")
		slow := exec.Command("/bin/sh", "-c", "exec sleep 30")
		poller, serve := quick, slow
		if !pollerFirst {
			poller, serve = slow, quick
		}
		if err := superviseBoth(poller, serve); err == nil {
			t.Fatal("a failed child must be reported")
		}
		if slow.ProcessState == nil {
			t.Fatal("sibling was not reaped")
		}
	}
}

func TestServiceUnitsUseTheInstalledBinary(t *testing.T) {
	units := serviceUnits("op", "/opt/urw/urwebdash")
	for name, body := range units {
		if !strings.Contains(body, "ExecStart=/opt/urw/urwebdash ") {
			t.Errorf("%s does not use the given binary:\n%s", name, body)
		}
	}
	for _, bad := range []string{"relative/urwebdash", "/home/a b/urwebdash", "/x/%h/urwebdash"} {
		if checkUnitPath(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestStalledDashboardReadDoesNotStopRefresh(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	refresh := sliceBetween(t, indexHTML, "let dashPolling=", "setInterval(()=>{ if(!document.hidden) refreshDashData(); }")
	runNodeAsync(t, node, `const document={hidden:false,getElementById(){return null}};
let D={}, epLive=null;
console.warn=()=>{};
const fetch=async()=>({ok:true,json:()=>new Promise(()=>{})});
`+refresh+`
(async()=>{
 DASH_READ_DEADLINE=1;
 await refreshDashData();
 if(dashPolling) throw Error('a stalled body still holds the refresh');
 console.log('__node_done__');
})().catch(e=>{console.error(e);process.exitCode=1});`)
}

func TestStalePayoutReadRetriesSooner(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	fns := sliceBetween(t, indexHTML, "let payoutFailures=0", "async function refreshPayoutData(){")
	runNodeAsync(t, node, `let payoutReadAt=Date.now();
`+fns+`
(async()=>{
 payoutRetryAfterFailure();
 const now=Date.now();
 if(payoutDue(now)) throw Error('due at once: no backoff');
 if(!payoutDue(now+31000)) throw Error('not retried after 30s');
 payoutRetryAfterFailure();
 if(payoutDue(now+31000)) throw Error('second wait did not grow');
 console.log('__node_done__');
})().catch(e=>{console.error(e);process.exitCode=1});`)
}

func TestZeroBlockValuesReplaceOldOnes(t *testing.T) {
	for _, field := range []string{"D.epoch.elapsedBlocks??epLive.done", "D.epoch.leftBlocks??epLive.left"} {
		if !strings.Contains(indexHTML, field) {
			t.Errorf("zero would keep the old value: missing %s", field)
		}
	}
}
