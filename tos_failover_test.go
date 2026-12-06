package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestHandleTOSFailoverDisablesAuthAndReturnsRetryable(t *testing.T) {
	oldCfg := currentConfig()
	oldDir := currentAuthDir()
	t.Cleanup(func() {
		setConfig(oldCfg)
		setAuthDir(oldDir)
	})

	cfg := defaultConfig()
	cfg.AutoDisableTOS = true
	setConfig(cfg)

	dir := t.TempDir()
	setAuthDir(dir)
	home := t.TempDir()
	path := filepath.Join(dir, "antigravity-test-account.json")
	raw, _ := json.Marshal(map[string]any{
		"type": "agy", "email": "test@example.com", "home": home, "disabled": false,
	})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write auth file: %v", err)
	}
	stubHostAuthSave(t, dir)

	orig := pError(tosViolationCode, "You do not have a valid license of this product", http.StatusForbidden)
	got := handleTOSFailover(home, orig)

	var pe *pluginError
	if !errors.As(got, &pe) {
		t.Fatalf("failover error type = %T, want *pluginError", got)
	}
	if pe.Code != "agy_tos_disabled" {
		t.Fatalf("failover code = %q, want agy_tos_disabled", pe.Code)
	}
	if pe.HTTPStatus != http.StatusServiceUnavailable || !pe.Retryable || pe.RetryAfterSeconds != 1 {
		t.Fatalf("failover error = %+v, want 503 retryable after 1s", pe)
	}

	body := readTestAuthFile(t, path)
	if body["disabled"] != true {
		t.Fatalf("auth file disabled = %v, want true", body["disabled"])
	}
}

func TestHandleTOSFailoverPassesThroughOtherErrors(t *testing.T) {
	oldCfg := currentConfig()
	oldDir := currentAuthDir()
	t.Cleanup(func() {
		setConfig(oldCfg)
		setAuthDir(oldDir)
	})

	cfg := defaultConfig()
	cfg.AutoDisableTOS = true
	setConfig(cfg)

	dir := t.TempDir()
	setAuthDir(dir)
	home := t.TempDir()
	path := filepath.Join(dir, "antigravity-test-account.json")
	raw, _ := json.Marshal(map[string]any{
		"type": "agy", "email": "test@example.com", "home": home, "disabled": false,
	})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write auth file: %v", err)
	}

	other := pRetryableErrorAfter("agy_rate_limit", "weekly limit", http.StatusTooManyRequests, 60)
	if got := handleTOSFailover(home, other); got != other {
		t.Fatalf("non-TOS error changed: %v", got)
	}
	if body := readTestAuthFile(t, path); body["disabled"] != false {
		t.Fatalf("non-TOS error disabled the auth file: %v", body["disabled"])
	}
}

func TestHandleTOSFailoverWithoutAuthFileKeepsOriginalError(t *testing.T) {
	oldCfg := currentConfig()
	oldDir := currentAuthDir()
	t.Cleanup(func() {
		setConfig(oldCfg)
		setAuthDir(oldDir)
	})

	cfg := defaultConfig()
	cfg.AutoDisableTOS = true
	setConfig(cfg)

	setAuthDir(t.TempDir())
	orig := pError(tosViolationCode, "You do not have a valid license of this product", http.StatusForbidden)
	if got := handleTOSFailover(t.TempDir(), orig); got != orig {
		t.Fatalf("missing auth file changed the error: %v", got)
	}
}
