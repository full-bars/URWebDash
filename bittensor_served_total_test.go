package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestIndexHTML_BittensorServedTotal(t *testing.T) {
	data, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(data)
	for _, stale := range []string{"fmtBytes(D.traffic.paidBytes)", "fmtBytes(t.paidBytes"} {
		if strings.Contains(html, stale) {
			t.Errorf("legacy traffic expression remains: %s", stale)
		}
	}
	for _, snippet := range []string{
		`<div class="label">Traffic</div><div class="value">' + SV_TOTAL()`,
		`<span class="kk">Traffic</span><span>' + SV_TOTAL() + ' total served · ' + SV_WEEK()`,
		`<div class="k">total served</div><div class="v">' + SV_TOTAL()`,
		`<div class="k">Traffic</div><div class="v">' + SV_TOTAL()`,
		`traffic: SV_TOTAL() + ' total served · ' + SV_WEEK()`,
		`Traffic: <b>${SV_TOTAL()}</b> total served, <b>${SV_WEEK()}`,
		`<h3>Traffic</h3><div class="num">${SV_TOTAL()}`,
		`<h2>Traffic</h2><p><b>${SV_TOTAL()}</b> total served</p><p><b>${SV_WEEK()}`,
	} {
		if !strings.Contains(html, snippet) {
			t.Errorf("missing served traffic card: %s", snippet)
		}
	}
	if !strings.Contains(html, "function SV_TOTAL()") || !strings.Contains(html, "svBytes(D.served.total.bytes)") {
		t.Fatal("SV_TOTAL must format D.served.total.bytes")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	helper := sliceBetween(t, html, "function SV_TOTAL()", "function svSparkline(")
	runNode(t, node, `let D;`+helper+`
for (const value of [undefined, null, {}, {served:{}}, {served:{total:{}}}, {served:{total:{bytes:null}}}]) {
 D=value; if(SV_TOTAL() !== '—') throw Error('missing data must show a dash');
}
D={served:{total:{bytes:0}}}; if(SV_TOTAL() !== '0 B') throw Error('zero must be displayed');
D={served:{total:{bytes:1500000000}}}; if(SV_TOTAL() !== '1.50 GB') throw Error('served bytes not formatted');`)
}
