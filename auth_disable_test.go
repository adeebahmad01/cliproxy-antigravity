package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func writeTestAuthFile(t *testing.T, dir, name string, body map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal auth file: %v", err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write auth file: %v", err)
	}
	return path
}

// stubHostAuthSave installs a fake host.auth.save that persists the payload
// like the real host does, and returns the list of calls it captured.
func stubHostAuthSave(t *testing.T, dir string) *[]string {
	t.Helper()
	prev := authSave
	calls := []string{}
	authSave = func(method string, payload any) (json.RawMessage, error) {
		req, ok := payload.(hostAuthSaveRequest)
		if !ok {
			t.Fatalf("payload type = %T, want hostAuthSaveRequest", payload)
		}
		calls = append(calls, method+" "+req.Name)
		if method != "host.auth.save" {
			t.Fatalf("method = %q, want host.auth.save", method)
		}
		if err := os.WriteFile(filepath.Join(dir, req.Name), req.JSON, 0o600); err != nil {
			return nil, err
		}
		return json.RawMessage(`{"saved":true}`), nil
	}
	t.Cleanup(func() { authSave = prev })
	return &calls
}

func readTestAuthFile(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read auth file: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("parse auth file: %v", err)
	}
	return body
}

func TestDisableAgyAuthForHomeDisablesOnlyMatchingAgy(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	otherHome := t.TempDir()

	match := writeTestAuthFile(t, dir, "antigravity-match-account.json", map[string]any{
		"type": "agy", "email": "match@example.com", "home": home, "disabled": false,
	})
	other := writeTestAuthFile(t, dir, "antigravity-other-account.json", map[string]any{
		"type": "agy", "email": "other@example.com", "home": otherHome, "disabled": false,
	})
	native := writeTestAuthFile(t, dir, "antigravity-native.json", map[string]any{
		"type": "antigravity", "email": "native@example.com", "home": home, "disabled": false,
	})
	already := writeTestAuthFile(t, dir, "antigravity-already.json", map[string]any{
		"type": "agy", "email": "already@example.com", "home": home, "disabled": true,
	})
	calls := stubHostAuthSave(t, dir)

	paths, err := disableAgyAuthForHome(dir, home)
	if err != nil {
		t.Fatalf("disableAgyAuthForHome: %v", err)
	}
	if len(paths) != 1 || paths[0] != match {
		t.Fatalf("disabled paths = %v, want [%s]", paths, match)
	}
	if len(*calls) != 1 || (*calls)[0] != "host.auth.save "+filepath.Base(match) {
		t.Fatalf("host save calls = %v, want one for %s", *calls, filepath.Base(match))
	}

	if body := readTestAuthFile(t, match); body["disabled"] != true {
		t.Fatalf("matching auth disabled = %v, want true", body["disabled"])
	}
	if body := readTestAuthFile(t, match); body["email"] != "match@example.com" {
		t.Fatalf("matching auth lost its email: %v", body["email"])
	}
	for _, path := range []string{other, native} {
		if body := readTestAuthFile(t, path); body["disabled"] != false {
			t.Fatalf("%s was disabled = %v, want false", filepath.Base(path), body["disabled"])
		}
	}
	if body := readTestAuthFile(t, already); body["disabled"] != true {
		t.Fatalf("already-disabled auth changed to %v", body["disabled"])
	}
}

func TestDisableAgyAuthForHomeWithoutHomeMatchesHomelessStubs(t *testing.T) {
	dir := t.TempDir()
	homeless := writeTestAuthFile(t, dir, "antigravity-cli.json", map[string]any{
		"type": "agy", "email": "antigravity-cli", "disabled": false,
	})
	withHome := writeTestAuthFile(t, dir, "antigravity-home.json", map[string]any{
		"type": "agy", "email": "home@example.com", "home": t.TempDir(), "disabled": false,
	})
	stubHostAuthSave(t, dir)

	paths, err := disableAgyAuthForHome(dir, "")
	if err != nil {
		t.Fatalf("disableAgyAuthForHome: %v", err)
	}
	if len(paths) != 1 || paths[0] != homeless {
		t.Fatalf("disabled paths = %v, want [%s]", paths, homeless)
	}
	if body := readTestAuthFile(t, withHome); body["disabled"] != false {
		t.Fatalf("auth with a home was disabled = %v", body["disabled"])
	}
}

func TestDisableAuthFileRefusesConcurrentChange(t *testing.T) {
	dir := t.TempDir()
	path := writeTestAuthFile(t, dir, "antigravity-race.json", map[string]any{
		"type": "agy", "email": "old@example.com", "home": t.TempDir(), "disabled": false,
	})
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read auth file: %v", err)
	}
	// Simulate an operator/host write after the selection pass read the file.
	if err := os.WriteFile(path, []byte(`{"type":"agy","email":"new@example.com","disabled":false}
`), 0o600); err != nil {
		t.Fatalf("rewrite auth file: %v", err)
	}
	called := false
	prev := authSave
	authSave = func(string, any) (json.RawMessage, error) {
		called = true
		return nil, nil
	}
	t.Cleanup(func() { authSave = prev })

	if err := disableAuthFile(path, raw); err == nil {
		t.Fatal("disableAuthFile accepted a concurrently changed document")
	}
	if called {
		t.Fatal("host.auth.save was called for a concurrently changed document")
	}
	if body := readTestAuthFile(t, path); body["email"] != "new@example.com" {
		t.Fatalf("concurrent change was clobbered: %v", body)
	}
}
