package main

import (
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
)

func TestPendingPayoutRelay(t *testing.T) {
	body := `{"state":"running","accounts":[{"label":"Pool 1","no_id":1,"pending_rao":1500000000,"claimable_rao":2000000000},{"pending_rao":2000000000}]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sn/claim-relay" || r.URL.Query().Get("partial") != "true" ||
			r.Header.Get("Authorization") != "Bearer secret" {
			t.Errorf("incorrect relay request: %s %s", r.URL.String(), r.Header.Get("Authorization"))
		}
		w.Write([]byte(body))
	}))
	defer server.Close()
	old := coordBaseURL
	coordBaseURL = server.URL
	defer func() { coordBaseURL = old }()
	call := func(method string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		handlePendingPayout("secret").ServeHTTP(w, httptest.NewRequest(method, "/api/pending-payout", nil))
		return w
	}
	w := call(http.MethodGet)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"pending_rao":1500000000`) ||
		!strings.Contains(w.Body.String(), `"state":"running"`) {
		t.Fatalf("response %d: %s", w.Code, w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("cache control %q", w.Header().Get("Cache-Control"))
	}
	if strings.Contains(w.Body.String(), "secret") {
		t.Fatal("token leaked in the response")
	}
	if w := call(http.MethodPost); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST response %d", w.Code)
	}
}

func TestPendingPayoutRejectsUnavailableOrIncompleteAnswers(t *testing.T) {
	for name, body := range map[string]string{
		"relay error":         `{"error":{"message":"ledger unavailable"},"accounts":[]}`,
		"missing accounts":    `{"state":"running"}`,
		"missing state":       `{"accounts":[{"pending_rao":1,"claimable_rao":2}]}`,
		"unavailable pool":    `{"state":"running","accounts":[{"pending_rao":1,"claimable_rao":2}],"unavailable_pools":[{"no_id":2}]}`,
		"missing pending":     `{"state":"running","accounts":[{"claimable_rao":2}]}`,
		"negative pending":    `{"state":"running","accounts":[{"pending_rao":-1,"claimable_rao":2}]}`,
		"non numeric pending": `{"state":"running","accounts":[{"pending_rao":"1","claimable_rao":2}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(body))
			}))
			defer server.Close()
			old := coordBaseURL
			coordBaseURL = server.URL
			t.Cleanup(func() { coordBaseURL = old })
			w := httptest.NewRecorder()
			handlePendingPayout("secret").ServeHTTP(w, httptest.NewRequest("GET", "/api/pending-payout", nil))
			if w.Code != http.StatusBadGateway {
				t.Fatalf("response %d: %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestPendingPayoutAllowsAnEmptyAccountList(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"state":"running","accounts":[]}`))
	}))
	defer server.Close()
	old := coordBaseURL
	coordBaseURL = server.URL
	t.Cleanup(func() { coordBaseURL = old })
	w := httptest.NewRecorder()
	handlePendingPayout("secret").ServeHTTP(w, httptest.NewRequest("GET", "/api/pending-payout", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"accounts":[]`) {
		t.Fatalf("response %d: %s", w.Code, w.Body.String())
	}
}

func TestPendingPayoutCards(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	code := sliceBetween(t, indexHTML, "const PENDING_ALPHA_SYMBOL=", "setTimeout(refreshPendingPayout,0);")
	runNode(t, node, `
const nodes={};
function parent(){return {child:null,querySelector(){return this.child},appendChild(c){this.child=c;c.owner=this}}}
nodes['served-top']=parent();nodes['pr-cards']=parent();
const document={getElementById(id){return nodes[id]},createElement(){return {value:{},sub:{},querySelector(s){return s==='.value'?this.value:this.sub},remove(){this.owner.child=null}}}};
let D={price:{alphaUsd:2}}, hideBal=false, currency='USD';
function money(v){return (currency==='USD'?'$':'€')+(v*(currency==='USD'?1:0.5)).toFixed(2)}
`+code+`
function check(x,m){if(!x)throw Error(m)}
renderPendingCards();check(!nodes['pr-cards'].child,'unknown');
pendingPayout=0;pendingPayoutAt=Date.now();renderPendingCards();check(!nodes['pr-cards'].child,'zero');
pendingPayout=(549493400000+49)/1e9;renderPendingCards();let c=nodes['pr-cards'].child;
check(c.value.textContent==='+549.4934 א'&&c.sub.textContent==='$1098.99','amount and USD');
check(!!nodes['served-top'].child,'data stats');currency='EUR';renderPendingCards();check(nodes['pr-cards'].child.sub.textContent==='€549.49','currency');
hideBal=true;renderPendingCards();check(nodes['pr-cards'].child.value.textContent==='••••'&&nodes['pr-cards'].child.sub.textContent==='••••','hide');
pendingPayoutAt=Date.now()-1800001;renderPendingCards();check(!nodes['pr-cards'].child,'stale');
`)
}
