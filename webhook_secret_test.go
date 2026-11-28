package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeWebhookToken is a synthetic secret. It must never reach logs or
// terminal output.
const fakeWebhookToken = "FAKE-SECRET-TOKEN-0123456789abcdef"

// deadWebhookURL returns a webhook URL whose server is already closed, so a
// post fails at the transport level.
func deadWebhookURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	u := srv.URL + "/api/webhooks/000000/" + fakeWebhookToken
	srv.Close()
	return u
}

// statusWebhookURL returns a webhook URL served by a stub that answers with
// the given HTTP status and body.
func statusWebhookURL(t *testing.T, code int, body string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(code)
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/api/webhooks/000000/" + fakeWebhookToken
}

func TestWebhookTransportErrorEmbedsURL(t *testing.T) {
	/* the raw error does carry the token, which is why it must not be printed */
	_, err := sendDiscordWebhookJSON(deadWebhookURL(t), `{"content":"x"}`)
	if err == nil {
		t.Fatal("want a transport error")
	}
	if !strings.Contains(err.Error(), fakeWebhookToken) {
		t.Skip("this Go version does not put the URL in transport errors")
	}
}

func TestPostDiscordNotification_TransportFailureHidesURL(t *testing.T) {
	var out bytes.Buffer
	postDiscordNotification(deadWebhookURL(t), `{"content":"x"}`, &out)
	got := out.String()
	if strings.Contains(got, fakeWebhookToken) || strings.Contains(got, "/api/webhooks/") {
		t.Fatalf("log line leaks the webhook URL: %q", got)
	}
	if !strings.Contains(got, "[webhook] webhook request failed") {
		t.Fatalf("log line = %q, want a generic transport failure", got)
	}
}

func TestPostDiscordNotification_HTTPErrorKeepsStatus(t *testing.T) {
	var out bytes.Buffer
	postDiscordNotification(statusWebhookURL(t, http.StatusUnauthorized, `{"message": "Invalid Webhook Token", "code": 50027}`), `{"content":"x"}`, &out)
	got := out.String()
	if strings.Contains(got, fakeWebhookToken) {
		t.Fatalf("log line leaks the webhook token: %q", got)
	}
	if !strings.Contains(got, "discord returned 401") || !strings.Contains(got, "Invalid Webhook Token") {
		t.Fatalf("log line = %q, want the HTTP status and Discord's reply", got)
	}
}

func TestPostDiscordNotification_SuccessLogsNothing(t *testing.T) {
	var out bytes.Buffer
	postDiscordNotification(statusWebhookURL(t, http.StatusNoContent, ""), `{"content":"x"}`, &out)
	if out.Len() != 0 {
		t.Fatalf("success logged %q", out.String())
	}
}

func TestRunTestWebhook_TransportFailureHidesURL(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := runTestWebhook(deadWebhookURL(t), &stdout, &stderr); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	all := stdout.String() + stderr.String()
	if strings.Contains(all, fakeWebhookToken) || strings.Contains(all, "/api/webhooks/") {
		t.Fatalf("output leaks the webhook URL: %q", all)
	}
	if !strings.Contains(stderr.String(), "webhook request failed") {
		t.Fatalf("stderr = %q, want a generic transport failure", stderr.String())
	}
}

func TestRunTestWebhook_HTTPErrorKeepsStatus(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := runTestWebhook(statusWebhookURL(t, http.StatusNotFound, `{"message": "Unknown Webhook", "code": 10015}`), &stdout, &stderr); code != 1 {
		t.Fatalf("exit code = %d, want 1", code)
	}
	all := stdout.String() + stderr.String()
	if strings.Contains(all, fakeWebhookToken) {
		t.Fatalf("output leaks the webhook token: %q", all)
	}
	if !strings.Contains(stderr.String(), "discord returned 404") || !strings.Contains(stderr.String(), "Unknown Webhook") {
		t.Fatalf("stderr = %q, want the HTTP status and Discord's reply", stderr.String())
	}
}

func TestRunTestWebhook_SuccessAndMissingURL(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := runTestWebhook(statusWebhookURL(t, http.StatusNoContent, ""), &stdout, &stderr); code != 0 {
		t.Fatalf("exit code = %d, stderr %q", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "sent successfully") {
		t.Fatalf("stdout = %q", stdout.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := runTestWebhook("", &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "no webhook URL configured") {
		t.Fatalf("empty URL: code %d, stderr %q", code, stderr.String())
	}
}
