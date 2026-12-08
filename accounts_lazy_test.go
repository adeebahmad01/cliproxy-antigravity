package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

func writeLazyAuthFile(t *testing.T, authDir, name, email, home string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"type": "agy", "email": email, "home": home})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(authDir, name), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAccountsListDoesNotProbeLimits(t *testing.T) {
	authDir := t.TempDir()
	setAuthDir(authDir)
	t.Cleanup(func() { setAuthDir("") })
	home := t.TempDir()
	signInAccount(t, home, "lazy@example.com")
	writeLazyAuthFile(t, authDir, "antigravity-lazy@example.com.json", "lazy@example.com", home)
	calls := stubLimits(t, fixtureLimits(t), nil)

	resp := handleManagement(managementRequest{Method: "GET", Path: "/v0/management/agy/accounts"})
	var report accountsReport
	if err := json.Unmarshal(resp.Body, &report); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d err=%v body=%s", resp.StatusCode, err, resp.Body)
	}
	if len(report.Accounts) != 1 || !report.Accounts[0].SignedIn || len(report.Accounts[0].Groups) != 0 {
		t.Fatalf("report = %#v", report)
	}
	if *calls != 0 {
		t.Fatalf("listing accounts probed limits %d times", *calls)
	}
}

func TestAccountLimitsRoute(t *testing.T) {
	authDir := t.TempDir()
	setAuthDir(authDir)
	t.Cleanup(func() { setAuthDir("") })
	home := t.TempDir()
	signInAccount(t, home, "one@example.com")
	writeLazyAuthFile(t, authDir, "antigravity-one@example.com.json", "one@example.com", home)
	if err := os.WriteFile(filepath.Join(authDir, "codex-other.json"), []byte(`{"type":"codex"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	calls := stubLimits(t, fixtureLimits(t), nil)

	limitsRoute := func(query url.Values) managementResponse {
		return handleManagement(managementRequest{Method: "GET", Path: "/v0/management/agy/limits", Query: query})
	}
	file := "antigravity-one@example.com.json"

	resp := limitsRoute(url.Values{"file": {file}})
	var report limitsReport
	if err := json.Unmarshal(resp.Body, &report); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d err=%v body=%s", resp.StatusCode, err, resp.Body)
	}
	if len(report.Groups) != 2 || report.FetchedAt == "" || *calls != 1 {
		t.Fatalf("report=%#v calls=%d", report, *calls)
	}
	if resp.Headers.Get("Cache-Control") != "no-store" {
		t.Fatal("account limits must not be stored by HTTP caches")
	}

	_ = limitsRoute(url.Values{"file": {file}})
	if *calls != 1 {
		t.Fatalf("cached limits fetched again: calls=%d", *calls)
	}

	_ = limitsRoute(url.Values{"file": {file}, "refresh": {"1"}})
	if *calls != 2 {
		t.Fatalf("refresh did not refetch: calls=%d", *calls)
	}

	// A directory with a .json name fails ReadFile even when the test runs as root.
	if err := os.Mkdir(filepath.Join(authDir, "directory.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]int{
		"../secret.json":   http.StatusBadRequest,
		"note.txt":         http.StatusBadRequest,
		"missing.json":     http.StatusNotFound,
		"codex-other.json": http.StatusNotFound,
		"directory.json":   http.StatusInternalServerError,
	} {
		if resp := limitsRoute(url.Values{"file": {file}}); resp.StatusCode != want {
			t.Errorf("file %q: status=%d, want %d; body=%s", file, resp.StatusCode, want, resp.Body)
		}
	}
}
