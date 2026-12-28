package main

import (
	"encoding/json"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A stale stored geometry (the poll rejected while the epoch already ended)
// puts the head past finalize: pct is 100 and elapsedBlocks exceeds the span.
// The decorative glow, burst and delta sit at the bar's right edge, and the
// timeline prints a head marker: none of them may widen the page into a
// horizontal scrollbar.
func TestIndexHTML_EpochDecorationsStayInsideThePage(t *testing.T) {
	page := readPage(t)
	for _, want := range []string{
		".ep-wrap{position:relative;overflow-x:clip",
		".rw-ep-top{display:flex;align-items:center;justify-content:space-between;gap:6px;flex-wrap:wrap;",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("index.html is missing the fixture that keeps the epoch page inside the width: %q", want)
		}
	}
	if m := regexp.MustCompile(`\.rw-ep-item\{[^}]*min-width:(\d+)px`).FindStringSubmatch(page); m == nil {
		t.Error("rw-ep-item min-width missing")
	} else if n, _ := strconv.Atoi(m[1]); n < 190 {
		t.Errorf("rw-ep-item min-width = %dpx, too narrow for the 170px status pill", n)
	}

	db := testDB(t)
	now := time.Now()
	sn := snEpoch{Epoch: 11, StartBlock: 9700000, CommitBlock: 9760000, Finalize: 9774400, TEpochBlock: 58800}
	if err := storeSNEpoch(db, sn, now); err != nil {
		t.Fatal(err)
	}
	/* the stale geometry's previous epoch is settled and its end time is old:
	   the anchor estimate runs past finalize, exactly the live state after
	   every poll for the next epoch was rejected */
	alpha := int64(1_000_000_000)
	if err := storeEpochs(db, []epochRow{{
		Epoch: 10, Points: 10, AlphaRao: &alpha,
		StartMillis: now.Add(-27 * 24 * time.Hour).UnixMilli(),
		EndMillis:   now.Add(-20 * 24 * time.Hour).UnixMilli(),
	}}, now); err != nil {
		t.Fatal(err)
	}
	d, _, _ := buildDashData(db, "")
	if d.Epoch.Pct != 100 || d.Epoch.ElapsedBlocks <= sn.Finalize-sn.StartBlock {
		t.Fatalf("fixture did not reach the past-finalize state: %+v", d.Epoch)
	}
	payload, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}

	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	themes := sliceBetween(t, page, "/* ---- theme set ---- */", "/* ---- format set ---- */")
	helper := sliceBetween(t, page, "function EPR(e){", "function svSparkline(")
	escFn := sliceBetween(t, page, "const esc=s=>", "\n")
	runNode(t, node, `var window = {};
function clockFormat(d, l, o){ return d.toLocaleString(l || 'en-US', o); }
function walletExtra(){ return ''; }
function money(v){ return '$' + Number(v).toFixed(2); }
`+escFn+`
let D = `+string(payload)+`;
`+helper+themes+`
const full = JSON.parse(JSON.stringify(D));
for (const id of Object.keys(window.URTHEMES)) {
  D = JSON.parse(JSON.stringify(full));
  const out = window.URTHEMES[id].render(D);
  if (/NaN|undefined/.test(out)) throw Error(id + ': rendered NaN or undefined');
  if (id === 'timeline') {
    const hm = out.match(/class="head" style="([^"]*)"/);
    if (!hm) throw Error('timeline: no head marker');
    if (!/left:100%/.test(hm[1]) || !/translateX\(-100%\)/.test(hm[1]))
      throw Error('timeline: head marker not clamped at the right edge: ' + hm[1]);
    for (const m of out.matchAll(/class="seg"[^>]*><i style="width:([0-9.]+)%/g)) {
      if (Number(m[1]) > 100) throw Error('timeline: segment fill ' + m[1] + '% exceeds its segment');
    }
    for (const m of out.matchAll(/<div class="head" style="left:([0-9.]+)%/g)) {
      if (Number(m[1]) > 100) throw Error('timeline: head left ' + m[1] + '% exceeds the track');
    }
  }
  if (id === 'orbit') {
    for (const m of out.matchAll(/stroke-dasharray="([0-9.]+) ([0-9.]+)"/g)) {
      if (Number(m[1]) > 2 * Math.PI * 96 + 0.01) throw Error('orbit: progress arc longer than the ring: ' + m[0]);
    }
  }
}
console.log('ok');
`)
}
