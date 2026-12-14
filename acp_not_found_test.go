package main

import (
	"encoding/json"
	"strings"
	"testing"
)

const observedNotFound = "\n⚠ NOT_FOUND (code 404): Requested entity was not found.\n"

func TestACPNotFoundBanner(t *testing.T) {
	for _, text := range []string{observedNotFound, strings.Replace(strings.ToLower(observedNotFound), "⚠", "⚠️", 1)} {
		for i := 1; i <= len(text); i++ {
			if !streamHeldForLeadingBanner(text[:i], 0) {
				t.Errorf("released after %d bytes: %q", i, text[:i])
				break
			}
		}
		if streamHeldForLeadingBanner(text+"This is an example.", 0) {
			t.Errorf("held trailing explanation after %q", text)
		}
		_, err := acpTurnResult("test", text, agyUsage{})
		pe := asPluginError(err)
		if pe.Code != "agy_upstream_not_found" || pe.HTTPStatus != 502 || !pe.Retryable {
			t.Errorf("unexpected classification: %+v", pe)
		}
	}
	for _, text := range []string{"The API returned " + observedNotFound, "⚠ Your app returned a 404.", strings.TrimPrefix(observedNotFound, "\n⚠ "), observedNotFound + "This is an example.", "⚠ NOT_FOUND (code 404): Another message."} {
		r, err := acpTurnResult("test", text, agyUsage{})
		if err != nil || r.Response != text {
			t.Errorf("changed ordinary reply %q: %v", text, err)
		}
	}
}

func TestACPNonStreamNotFound(t *testing.T) {
	useTempModelCache(t)
	reply, _ := json.Marshal(observedNotFound)
	t.Setenv("ACP_TEST_REPLY_JSON", string(reply))
	cfg, _, _, _ := setupFakeACP(t)
	cfg.AccountHome = t.TempDir()
	signInAccount(t, cfg.AccountHome, "acp@example.com")
	req := rpcExecutorRequest{Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`)}
	_, _, err := executeNonStreamACP(req, cfg, agyOptions{})
	if err == nil || asPluginError(err).Code != "agy_upstream_not_found" {
		t.Fatalf("expected upstream error, got %v", err)
	}
}
