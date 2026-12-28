package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// sentWebhook is the subset of a Discord webhook body the mention tests look at.
type sentWebhook struct {
	Content         string            `json:"content"`
	Embeds          []json.RawMessage `json:"embeds"`
	AllowedMentions *struct {
		Parse []string `json:"parse"`
	} `json:"allowed_mentions"`
}

func decodeSentWebhook(t *testing.T, body string) sentWebhook {
	t.Helper()
	var p sentWebhook
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		t.Fatalf("sent body is not JSON: %v (%q)", err, body)
	}
	return p
}

// captureWebhookBody swaps the transport so a test can read the exact body that
// would have gone to Discord. No request leaves the test.
func captureWebhookBody(t *testing.T) *string {
	t.Helper()
	old := sendDiscordWebhookJSON
	body := ""
	sendDiscordWebhookJSON = func(url, b string) (int, error) {
		body = b
		return http.StatusNoContent, nil
	}
	t.Cleanup(func() { sendDiscordWebhookJSON = old })
	return &body
}

func TestPayoutAlertMentionsFollowTheSwitch(t *testing.T) {
	cases := []struct {
		name  string
		saved string
		env   string
		want  bool
	}{
		{"default off", "", "", false},
		{"saved off", "0\n", "", false},
		{"saved on", "1\n", "", true},
		{"env on overrides saved off", "0\n", "1", true},
		{"env off overrides saved on", "1\n", "0", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("URWEBDASH_HOME", t.TempDir())
			t.Setenv("WEBHOOK_PAYOUT_HERE", tc.env)
			t.Setenv("DISCORD_WEBHOOK_URL", "https://discord.com/api/webhooks/1/abc")
			if tc.saved != "" {
				if err := writeFileAtomic(webhookPayoutHerePath(), []byte(tc.saved), 0600); err != nil {
					t.Fatal(err)
				}
			}
			got := captureWebhookBody(t)
			if err := deliverPayoutAlert("💰 **New Payout** ⏳ Pending\nAmount: $1.00"); err != nil {
				t.Fatal(err)
			}
			p := decodeSentWebhook(t, *got)
			if p.AllowedMentions == nil {
				t.Fatalf("payout alert has no allowed_mentions: %q", *got)
			}
			if tc.want {
				if !strings.HasPrefix(p.Content, "@here ") {
					t.Fatalf("content = %q, want a leading @here tag", p.Content)
				}
				if len(p.AllowedMentions.Parse) != 1 || p.AllowedMentions.Parse[0] != "everyone" {
					t.Fatalf("allowed_mentions.parse = %v, want [everyone]", p.AllowedMentions.Parse)
				}
			} else {
				if strings.Contains(p.Content, "@here") || strings.Contains(p.Content, "@everyone") {
					t.Fatalf("content = %q, must not carry a mention", p.Content)
				}
				if p.AllowedMentions.Parse == nil || len(p.AllowedMentions.Parse) != 0 {
					t.Fatalf("allowed_mentions.parse = %v, want an empty list", p.AllowedMentions.Parse)
				}
			}
			if !strings.Contains(p.Content, "New Payout") {
				t.Fatalf("content = %q, lost the alert text", p.Content)
			}
		})
	}
}

func TestSpikeAlertsNeverAllowMentions(t *testing.T) {
	t.Setenv("URWEBDASH_HOME", t.TempDir())
	t.Setenv("WEBHOOK_PAYOUT_HERE", "1")
	at := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	for _, style := range alertStyles {
		body := formatSpikeAlert(style, time.Hour, 8, 18, at)
		if strings.Contains(body, "@here") || strings.Contains(body, "@everyone") {
			t.Fatalf("%s carries a mention: %s", style, body)
		}
		p := decodeSentWebhook(t, body)
		if p.AllowedMentions == nil || p.AllowedMentions.Parse == nil || len(p.AllowedMentions.Parse) != 0 {
			t.Fatalf("%s allowed_mentions = %+v, want an empty parse list", style, p.AllowedMentions)
		}
	}
}

func TestOtherWebhookMessagesDisableMentions(t *testing.T) {
	got := captureWebhookBody(t)
	if _, err := sendDiscordWebhook("https://discord.com/api/webhooks/1/abc", "⚠️ @here root missed"); err != nil {
		t.Fatal(err)
	}
	p := decodeSentWebhook(t, *got)
	if p.Content != "⚠️ @here root missed" {
		t.Fatalf("content = %q, want the original text", p.Content)
	}
	if p.AllowedMentions == nil || p.AllowedMentions.Parse == nil || len(p.AllowedMentions.Parse) != 0 {
		t.Fatalf("allowed_mentions = %+v, want an empty parse list", p.AllowedMentions)
	}
}

func TestWebhookTestHonorsPayoutHereSwitch(t *testing.T) {
	for _, on := range []bool{false, true} {
		for _, style := range []string{"plain-lines", "embed"} {
			name := style + " off"
			if on {
				name = style + " on"
			}
			t.Run(name, func(t *testing.T) {
				t.Setenv("URWEBDASH_HOME", t.TempDir())
				env := "0"
				if on {
					env = "1"
				}
				t.Setenv("WEBHOOK_PAYOUT_HERE", env)
				got := captureWebhookBody(t)
				enc, err := json.Marshal(map[string]string{
					"url":   "https://discord.com/api/webhooks/1/abc",
					"style": style,
				})
				if err != nil {
					t.Fatal(err)
				}
				req := httptest.NewRequest(http.MethodPost, "/api/webhook-test", bytes.NewReader(enc))
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				handleWebhookTest(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
				}
				if *got == "" {
					t.Fatal("nothing was sent")
				}
				p := decodeSentWebhook(t, *got)
				if p.AllowedMentions == nil {
					t.Fatalf("test alert has no allowed_mentions: %q", *got)
				}
				if on {
					if !strings.Contains(p.Content, "@here") {
						t.Fatalf("content = %q, want an @here tag", p.Content)
					}
					if len(p.AllowedMentions.Parse) != 1 || p.AllowedMentions.Parse[0] != "everyone" {
						t.Fatalf("allowed_mentions.parse = %v, want [everyone]", p.AllowedMentions.Parse)
					}
				} else {
					if strings.Contains(*got, "@here") || strings.Contains(*got, "@everyone") {
						t.Fatalf("test alert carries a mention with the switch off: %q", *got)
					}
					if p.AllowedMentions.Parse == nil || len(p.AllowedMentions.Parse) != 0 {
						t.Fatalf("allowed_mentions.parse = %v, want an empty list", p.AllowedMentions.Parse)
					}
				}
				if style == "embed" && len(p.Embeds) != 1 {
					t.Fatalf("sent %d embeds, want 1 (%q)", len(p.Embeds), *got)
				}
			})
		}
	}
}

func TestRunTestWebhookHonorsPayoutHereSwitch(t *testing.T) {
	for _, on := range []bool{false, true} {
		name := "off"
		if on {
			name = "on"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("URWEBDASH_HOME", t.TempDir())
			env := "0"
			if on {
				env = "1"
			}
			t.Setenv("WEBHOOK_PAYOUT_HERE", env)
			got := captureWebhookBody(t)
			var stdout, stderr bytes.Buffer
			if code := runTestWebhook("https://discord.com/api/webhooks/1/abc", &stdout, &stderr); code != 0 {
				t.Fatalf("exit %d: %s", code, stderr.String())
			}
			p := decodeSentWebhook(t, *got)
			if p.AllowedMentions == nil {
				t.Fatalf("test alert has no allowed_mentions: %q", *got)
			}
			if on {
				if !strings.Contains(p.Content, "@here") {
					t.Fatalf("content = %q, want an @here tag", p.Content)
				}
				if len(p.AllowedMentions.Parse) != 1 || p.AllowedMentions.Parse[0] != "everyone" {
					t.Fatalf("allowed_mentions.parse = %v, want [everyone]", p.AllowedMentions.Parse)
				}
			} else {
				if strings.Contains(*got, "@here") || strings.Contains(*got, "@everyone") {
					t.Fatalf("test alert carries a mention with the switch off: %q", *got)
				}
				if p.AllowedMentions.Parse == nil || len(p.AllowedMentions.Parse) != 0 {
					t.Fatalf("allowed_mentions.parse = %v, want an empty list", p.AllowedMentions.Parse)
				}
			}
		})
	}
}

func TestHandleWebhookPayoutHere_SavesSwitch(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("URWEBDASH_HOME", dir)
	t.Setenv("WEBHOOK_PAYOUT_HERE", "")
	get := func() map[string]any {
		req := httptest.NewRequest(http.MethodGet, "/api/webhook-payout-here", nil)
		rec := httptest.NewRecorder()
		handleWebhookPayoutHere(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET status %d: %s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("GET body: %v", err)
		}
		return out
	}
	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/webhook-payout-here", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handleWebhookPayoutHere(rec, req)
		return rec
	}

	if v := get(); v["payout_here"] != false || v["source"] != "" {
		t.Fatalf("default GET = %v, want payout_here false and an empty source", v)
	}

	rec := post(`{"payout_here":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST true status %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out["payout_here"] != true || out["saved"] != true || out["source"] != "file" {
		t.Fatalf("POST true = %v", out)
	}
	if b, err := os.ReadFile(webhookPayoutHerePath()); err != nil || strings.TrimSpace(string(b)) != "1" {
		t.Fatalf("saved file = %q, %v", b, err)
	}
	if fi, err := os.Stat(webhookPayoutHerePath()); err != nil || fi.Mode().Perm() != 0600 {
		t.Fatalf("saved file mode = %v, %v", fi, err)
	}
	if v := get(); v["payout_here"] != true || v["source"] != "file" {
		t.Fatalf("GET after on = %v", v)
	}

	rec = post(`{"payout_here":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST false status %d: %s", rec.Code, rec.Body.String())
	}
	if b, err := os.ReadFile(webhookPayoutHerePath()); err != nil || strings.TrimSpace(string(b)) != "0" {
		t.Fatalf("saved file after off = %q, %v", b, err)
	}
	if v := get(); v["payout_here"] != false {
		t.Fatalf("GET after off = %v", v)
	}

	if rec := post(`{}`); rec.Code == http.StatusOK {
		t.Fatalf("empty body accepted: %s", rec.Body.String())
	}
	if b, err := os.ReadFile(webhookPayoutHerePath()); err != nil || strings.TrimSpace(string(b)) != "0" {
		t.Fatalf("rejected POST changed the file: %q, %v", b, err)
	}
	if rec := post(`{"payout_here":`); rec.Code == http.StatusOK {
		t.Fatalf("bad JSON accepted: %s", rec.Body.String())
	}

	req := httptest.NewRequest(http.MethodDelete, "/api/webhook-payout-here", nil)
	rec = httptest.NewRecorder()
	handleWebhookPayoutHere(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE status %d, want 405", rec.Code)
	}
}

func TestHandleWebhookPayoutHereReportsEnvOverride(t *testing.T) {
	t.Setenv("URWEBDASH_HOME", t.TempDir())
	t.Setenv("WEBHOOK_PAYOUT_HERE", "1")
	req := httptest.NewRequest(http.MethodPost, "/api/webhook-payout-here", strings.NewReader(`{"payout_here":false}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handleWebhookPayoutHere(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out["payout_here"] != true || out["saved"] != false || out["source"] != "env" {
		t.Fatalf("POST with env = %v, want payout_here true, saved false, source env", out)
	}
}

func TestWebhookTestMentionOnPreviewPayloads(t *testing.T) {
	cases := []struct {
		name        string
		content     string
		on          bool
		wantContent string
		wantEmbeds  int
	}{
		{"plain off", "hello there", false, "hello there", 0},
		{"plain on", "hello there", true, "@here hello there", 0},
		{"json embed off", `{"embeds":[{"title":"Hero"}]}`, false, "", 1},
		{"json embed on", `{"embeds":[{"title":"Hero"}]}`, true, "@here", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("URWEBDASH_HOME", t.TempDir())
			env := "0"
			if tc.on {
				env = "1"
			}
			t.Setenv("WEBHOOK_PAYOUT_HERE", env)
			got := captureWebhookBody(t)
			enc, err := json.Marshal(map[string]string{
				"url":     "https://discord.com/api/webhooks/1/abc",
				"content": tc.content,
			})
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/api/webhook-test", bytes.NewReader(enc))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handleWebhookTest(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			p := decodeSentWebhook(t, *got)
			if p.Content != tc.wantContent {
				t.Fatalf("content = %q, want %q", p.Content, tc.wantContent)
			}
			if len(p.Embeds) != tc.wantEmbeds {
				t.Fatalf("embeds = %d, want %d", len(p.Embeds), tc.wantEmbeds)
			}
			if p.AllowedMentions == nil {
				t.Fatalf("test alert has no allowed_mentions: %q", *got)
			}
			if tc.on {
				if len(p.AllowedMentions.Parse) != 1 || p.AllowedMentions.Parse[0] != "everyone" {
					t.Fatalf("allowed_mentions.parse = %v, want [everyone]", p.AllowedMentions.Parse)
				}
			} else if p.AllowedMentions.Parse == nil || len(p.AllowedMentions.Parse) != 0 {
				t.Fatalf("allowed_mentions.parse = %v, want an empty list", p.AllowedMentions.Parse)
			}
		})
	}
}

func TestContentWebhookBodyDisablesMentions(t *testing.T) {
	p := decodeSentWebhook(t, contentWebhookBody("@here poller outage"))
	if p.Content != "@here poller outage" {
		t.Fatalf("content = %q, want the original text", p.Content)
	}
	if p.AllowedMentions == nil || p.AllowedMentions.Parse == nil || len(p.AllowedMentions.Parse) != 0 {
		t.Fatalf("allowed_mentions = %+v, want an empty parse list", p.AllowedMentions)
	}
}

func TestWebhookPayoutHereCheckboxOnPage(t *testing.T) {
	page := readPage(t)
	section := sliceBetween(t, page, `<div id="section-webhook" class="section">`, `<div id="section-sources" class="section">`)
	if !strings.Contains(section, `id="wh-payout-here"`) {
		t.Fatal("webhook section has no payout @here checkbox")
	}
	if !strings.Contains(section, "tag @here on PAYOUT notifications") {
		t.Fatal("webhook section is missing the payout @here label")
	}
	start := strings.Index(section, `id="wh-payout-here"`)
	inputStart := strings.LastIndex(section[:start], "<input")
	inputEnd := start + strings.Index(section[start:], ">")
	if inputStart < 0 || inputEnd < inputStart {
		t.Fatalf("could not read the checkbox input around %q", section[start:start+40])
	}
	if strings.Contains(section[inputStart:inputEnd], "checked") {
		t.Fatalf("payout @here checkbox starts checked: %s", section[inputStart:inputEnd])
	}
	for _, want := range []string{"/api/webhook-payout-here", "loadPayoutHere", "whSavePayoutHere"} {
		if !strings.Contains(page, want) {
			t.Errorf("index.html is missing %q", want)
		}
	}
}

func TestPayoutHereCheckboxLogic(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed; skipping page-logic test")
	}
	page := readPage(t)
	harness := funcBody(t, page, "async function loadPayoutHere(){") + "\n" +
		funcBody(t, page, "async function whSavePayoutHere(cb){") + `
let fail = 0;
const eq = (n, got, want) => {
  if (String(got) !== String(want)) { fail++; console.log('FAIL ' + n + ': got ' + JSON.stringify(got) + ' want ' + JSON.stringify(want)); }
};
const has = (n, hay, needle) => {
  if (String(hay).indexOf(needle) < 0) { fail++; console.log('FAIL ' + n + ': ' + JSON.stringify(hay) + ' is missing ' + JSON.stringify(needle)); }
};
const els = {};
const el = id => (els[id] = els[id] || { id: id, checked: false, disabled: false, textContent: '' });
global.document = { getElementById: id => el(id) };
let calls = [];
let response = { ok: true, json: async () => ({ ok: true, payout_here: false, source: '' }) };
global.fetch = async (u, o) => { calls.push({ u: u, o: o }); return response; };
(async () => {
  await loadPayoutHere();
  eq('load off', el('wh-payout-here').checked, false);
  response = { ok: true, json: async () => ({ ok: true, payout_here: true, source: 'file' }) };
  await loadPayoutHere();
  eq('load on', el('wh-payout-here').checked, true);
  calls = [];
  response = { ok: true, json: async () => ({ ok: true, payout_here: true, saved: true, source: 'file' }) };
  const cb = el('wh-payout-here'); cb.checked = true; cb.disabled = false;
  await whSavePayoutHere(cb);
  eq('one post', calls.length, 1);
  eq('post url', calls[0].u, '/api/webhook-payout-here');
  eq('post method', calls[0].o.method, 'POST');
  eq('post body', calls[0].o.body, '{"payout_here":true}');
  eq('stays on', cb.checked, true);
  eq('re-enabled', cb.disabled, false);
  has('tag note', el('wh-note').textContent, 'tag @here');
  response = { ok: false, status: 500, json: async () => ({ error: 'disk full' }) };
  cb.checked = true;
  await whSavePayoutHere(cb);
  eq('reverts on failure', cb.checked, false);
  has('failure note', el('wh-note').textContent, 'not saved');
  response = { ok: true, json: async () => ({ ok: true, payout_here: false, saved: true, source: 'env' }) };
  cb.checked = true;
  await whSavePayoutHere(cb);
  eq('env value wins', cb.checked, false);
  has('env note', el('wh-note').textContent, 'WEBHOOK_PAYOUT_HERE');
  if (fail) { console.log(fail + ' assertion(s) failed'); process.exit(1); }
  console.log('__node_done__');
})().catch(e => { console.log('FAIL unexpected ' + e); });
`
	runNodeAsync(t, node, harness)
}

func TestPayoutHereDocumented(t *testing.T) {
	readme, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readEnvTable(t), "| `WEBHOOK_PAYOUT_HERE` |") {
		t.Error("README env table has no WEBHOOK_PAYOUT_HERE row")
	}
	for _, want := range []string{"GET /api/webhook-payout-here", "POST /api/webhook-payout-here"} {
		if !strings.Contains(string(readme), want) {
			t.Errorf("README API table is missing %q", want)
		}
	}
	example, err := os.ReadFile("example.env")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(example), "#WEBHOOK_PAYOUT_HERE=") {
		t.Error("example.env has no WEBHOOK_PAYOUT_HERE entry")
	}
	notes, err := os.ReadFile("CHANGELOG.md")
	if err != nil {
		t.Fatal(err)
	}
	s := string(notes)
	i := strings.Index(s, "## Unreleased")
	if i < 0 {
		t.Fatal("CHANGELOG.md has no Unreleased section")
	}
	rest := s[i+len("## Unreleased"):]
	if j := strings.Index(rest, "\n## "); j >= 0 {
		rest = rest[:j]
	}
	if !strings.Contains(rest, "@here") {
		t.Error("CHANGELOG.md Unreleased has no release note line for the payout @here switch")
	}
}
