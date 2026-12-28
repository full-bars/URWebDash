package main

import (
	"os/exec"
	"strings"
	"testing"
)

// The Webhook tab must say in plain words that alerts are off when no webhook
// is saved, and the notice must go away once a webhook is saved.
func TestWebhookTabShowsAlertsOffNotice(t *testing.T) {
	section := sliceBetween(t, indexHTML, `id="section-webhook"`, `id="section-sources"`)
	if !strings.Contains(section, `id="wh-off"`) {
		t.Fatal("the Webhook tab has no notice element for a missing webhook")
	}
	if !strings.Contains(section, `role="status"`) {
		t.Error("the notice must be announced to screen readers (role=status)")
	}
	for _, want := range []string{"Alerts are off.", "No webhook is saved", "no Discord notifications are sent"} {
		if !strings.Contains(section, want) {
			t.Errorf("the no-webhook notice is missing %q", want)
		}
	}
	notice := sliceBetween(t, section, `id="wh-off"`, `>`)
	if !strings.Contains(notice, "hidden") {
		t.Errorf("the notice must start hidden until the saved webhook is read: %q", notice)
	}
	// the notice sits above the webhook cards, before the URL box
	if i, j := strings.Index(section, `id="wh-off"`), strings.Index(section, `id="wh-url"`); i < 0 || j < 0 || i > j {
		t.Errorf("the notice must sit above the webhook URL card (wh-off at %d, wh-url at %d)", i, j)
	}
	css := indexHTML
	if !strings.Contains(css, ".wh-off{") || !strings.Contains(css, ".wh-off[hidden]{display:none}") {
		t.Error("the notice needs a style that hides it on [hidden] and stands out when shown")
	}
}

// loadWebhook drives the notice: shown only when the read succeeded and no
// webhook is saved; hidden for a saved one and hidden when the read failed.
func TestWebhookNoticeFollowsTheSavedState(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	page := readPage(t)
	harness := pageFormatters(t, page) +
		funcBody(t, page, "async function loadWebhook(){") + `
let fail = 0;
const eq = (n, got, want) => {
  if (String(got) !== String(want)) { fail++; console.log('FAIL ' + n + ': got ' + JSON.stringify(got) + ' want ' + JSON.stringify(want)); }
};
const els = {};
const el = id => (els[id] = els[id] || { id: id, innerHTML: '', textContent: '', value: '', placeholder: '', focus() {} });
global.document = { getElementById: id => el(id) };
el('wh-off').hidden = true;
let state;
global.fetch = async () => ({ json: async () => state });
(async () => {
  state = { configured: false, source: '' };
  await loadWebhook();
  eq('notice shown with no webhook', el('wh-off').hidden, false);
  eq('state line says not configured', el('wh-state').innerHTML.includes('Not configured'), true);

  state = { configured: true, source: 'file', url_masked: 'https://discord.com/api/webhooks/1/ab…' };
  await loadWebhook();
  eq('notice hidden with a saved webhook', el('wh-off').hidden, true);

  global.fetch = async () => { throw new Error('request failed'); };
  el('wh-off').hidden = true;
  await loadWebhook();
  eq('notice stays hidden when the read failed', el('wh-off').hidden, true);
  eq('failed read is explained', el('wh-state').textContent.includes('Could not read the saved webhook'), true);
  if (fail) { console.log(fail + ' assertion(s) failed'); process.exit(1); }
  console.log('__node_done__');
})().catch(e => { console.log('FAIL threw: ' + (e && e.message)); process.exit(1); });
`
	runNodeAsync(t, node, harness)
}
