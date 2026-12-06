package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func readHooksFile(t *testing.T, workdir string) map[string]json.RawMessage {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(workdir, ".agents", "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var hooks map[string]json.RawMessage
	if err := json.Unmarshal(raw, &hooks); err != nil {
		t.Fatalf("hooks.json is not a JSON object: %v\n%s", err, raw)
	}
	return hooks
}

func searchHookCommand(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var spec struct {
		PostToolUse []struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
			} `json:"hooks"`
		} `json:"PostToolUse"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	if len(spec.PostToolUse) != 1 || spec.PostToolUse[0].Matcher != "search_web" || len(spec.PostToolUse[0].Hooks) != 1 {
		t.Fatalf("search hook must be one PostToolUse group matching search_web, got %s", raw)
	}
	h := spec.PostToolUse[0].Hooks[0]
	if h.Type != "command" || h.Command == "" || h.Timeout <= 0 {
		t.Fatalf("search hook handler must be a command with a timeout, got %s", raw)
	}
	return h.Command
}

func writeSpoolFixture(t *testing.T, spool, name, conversationID, query, result string, stepIdx int) string {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"conversationId": conversationID,
		"hookEventName":  "PostToolUse",
		"stepIdx":        stepIdx,
		"toolCall":       map[string]any{"id": "call_" + name, "name": "search_web", "args": map[string]any{"query": query}},
		"result":         result,
		"error":          "",
	})
	path := filepath.Join(spool, name+".json")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const goSearchResult = "The search for \"latest go\" returned the following summary:\nGo 1.27.4 is the latest stable release[1][2].\n\n" +
	"[1] [go.dev](https://vertexaisearch.cloud.google.com/grounding-api-redirect/AAA=)\n" +
	"[2] [github.com](https://vertexaisearch.cloud.google.com/grounding-api-redirect/BBB==)\n\n" +
	"Note: Source URLs are HTTP redirects; check where they resolve if you need the direct link."

func TestEnsureSearchHookWritesNamedPostToolUseHook(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("command hooks are installed on Unix only")
	}
	useTempStagingDir(t)
	workdir := t.TempDir()
	spool, ok := ensureSearchHook(workdir)
	if !ok || spool == "" {
		t.Fatal("search hook must be installed for a configured workdir")
	}
	hooks := readHooksFile(t, workdir)
	command := searchHookCommand(t, hooks[searchHookName])
	if !strings.Contains(command, spool) {
		t.Fatalf("hook command must write into the spool %s, got %q", spool, command)
	}
	before, _ := os.ReadFile(filepath.Join(workdir, ".agents", "hooks.json"))
	if _, ok := ensureSearchHook(workdir); !ok {
		t.Fatal("second install must succeed")
	}
	after, _ := os.ReadFile(filepath.Join(workdir, ".agents", "hooks.json"))
	if string(before) != string(after) {
		t.Fatal("installing the hook twice must not rewrite hooks.json")
	}
}

func TestEnsureSearchHookKeepsExistingHooks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("command hooks are installed on Unix only")
	}
	useTempStagingDir(t)
	workdir := t.TempDir()
	existing := `{
  "lint-checker": {"PostToolUse": [{"matcher": "run_command", "hooks": [{"command": "./lint.sh"}]}]},
  "cliproxy-antigravity-search": {"PostToolUse": []}
}`
	if err := os.MkdirAll(filepath.Join(workdir, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workdir, ".agents", "hooks.json"), []byte(existing), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := ensureSearchHook(workdir); !ok {
		t.Fatal("search hook must be merged into an existing hooks.json")
	}
	hooks := readHooksFile(t, workdir)
	var lint map[string]any
	if err := json.Unmarshal(hooks["lint-checker"], &lint); err != nil || lint["PostToolUse"] == nil {
		t.Fatalf("existing hooks must be kept, got %s", hooks["lint-checker"])
	}
	searchHookCommand(t, hooks[searchHookName])
}

func TestEnsureSearchHookRefusesInvalidHooksFile(t *testing.T) {
	useTempStagingDir(t)
	workdir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workdir, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	broken := []byte(`{"lint-checker": [`)
	path := filepath.Join(workdir, ".agents", "hooks.json")
	if err := os.WriteFile(path, broken, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := ensureSearchHook(workdir); ok {
		t.Fatal("an unreadable hooks.json must turn grounding off, not be replaced")
	}
	if got, _ := os.ReadFile(path); string(got) != string(broken) {
		t.Fatalf("an unreadable hooks.json must stay untouched, got %s", got)
	}
}

func TestEnsureSearchHookSkipsEmptyWorkdir(t *testing.T) {
	useTempStagingDir(t)
	cwd, _ := os.Getwd()
	if _, ok := ensureSearchHook(""); ok {
		t.Fatal("without a workdir the hook must not be installed")
	}
	if _, err := os.Stat(filepath.Join(cwd, ".agents", "hooks.json")); err == nil {
		t.Fatal("the hook must never be written into the process working directory")
	}
}

func TestSearchHookCommandCapturesInputIntoSpool(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("command hooks are installed on Unix only")
	}
	root := filepath.Join(t.TempDir(), "it's a spool dir")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	previous := stagingDirOverride
	stagingDirOverride = root
	t.Cleanup(func() { stagingDirOverride = previous })
	workdir := t.TempDir()
	spool, ok := ensureSearchHook(workdir)
	if !ok {
		t.Fatal("hook must install under a staging root with spaces and quotes")
	}
	command := searchHookCommand(t, readHooksFile(t, workdir)[searchHookName])
	input := `{"conversationId":"c1","toolCall":{"id":"call_1","name":"search_web","args":{"query":"q"}},"result":"r"}`
	cmd := exec.Command("sh", "-c", command)
	cmd.Dir = filepath.Join(workdir, ".agents")
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("hook command failed: %v", err)
	}
	if strings.TrimSpace(string(out)) != "{}" {
		t.Fatalf("hook must answer agy with an empty JSON object, got %q", out)
	}
	entries, _ := os.ReadDir(spool)
	if len(entries) != 1 {
		t.Fatalf("hook must write exactly one spool file, got %d", len(entries))
	}
	got, _ := os.ReadFile(filepath.Join(spool, entries[0].Name()))
	if string(got) != input {
		t.Fatalf("spool file must hold the hook input verbatim, got %q", got)
	}
	if info, _ := entries[0].Info(); info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("spool file must be private, got %v", info.Mode().Perm())
	}
}

func TestSearchSpoolSurvivesStagingSweep(t *testing.T) {
	useTempStagingDir(t)
	spool, err := ensureSearchSpoolDir()
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(spool, old, old); err != nil {
		t.Fatal(err)
	}
	path, err := writePromptFile("prompt")
	if err != nil {
		t.Fatal(err)
	}
	removeStagedPrompt(path)
	if _, err := os.Stat(spool); err != nil {
		t.Fatalf("the staging sweep removed the search spool: %v", err)
	}
}

func TestCollectSearchCallsTakesOnlyThisConversation(t *testing.T) {
	useTempStagingDir(t)
	spool, err := ensureSearchSpoolDir()
	if err != nil {
		t.Fatal(err)
	}
	writeSpoolFixture(t, spool, "b", "conv-1", "second query", "second", 7)
	writeSpoolFixture(t, spool, "a", "conv-1", "first query", "first", 3)
	other := writeSpoolFixture(t, spool, "c", "conv-2", "other", "other", 1)
	staleOther := writeSpoolFixture(t, spool, "d", "conv-3", "stale", "stale", 1)
	old := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(staleOther, old, old)
	if err := os.WriteFile(filepath.Join(spool, "broken.json"), []byte(`{"conversationId":`), 0o600); err != nil {
		t.Fatal(err)
	}

	calls := collectSearchCalls(spool, "conv-1")
	want := []searchCall{{Query: "first query", Result: "first", StepIdx: 3}, {Query: "second query", Result: "second", StepIdx: 7}}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("collectSearchCalls = %+v, want %+v", calls, want)
	}
	if again := collectSearchCalls(spool, "conv-1"); len(again) != 0 {
		t.Fatalf("a turn's results must be consumed, the next turn got %+v", again)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("results of another conversation must stay for that conversation")
	}
	if _, err := os.Stat(staleOther); err == nil {
		t.Fatal("stale results of an abandoned conversation must be removed")
	}
	if got := collectSearchCalls(spool, ""); got != nil {
		t.Fatalf("an empty conversation id must collect nothing, got %+v", got)
	}
}

func TestBuildGroundingMetadata(t *testing.T) {
	second := "The search for \"go downloads\" returned the following summary:\nDownloads are on go.dev[1].\n\n" +
		"[1] [go.dev](https://vertexaisearch.cloud.google.com/grounding-api-redirect/AAA=)\n" +
		"[2] [reddit.com](https://vertexaisearch.cloud.google.com/grounding-api-redirect/CCC=)\n"
	meta := buildGroundingMetadata([]searchCall{
		{Query: "latest go", Result: goSearchResult},
		{Query: "go downloads", Result: second},
		{Query: "latest go", Result: "no sources here"},
	})
	raw, _ := json.Marshal(meta)
	want := `{"groundingChunks":[` +
		`{"web":{"title":"go.dev","uri":"https://vertexaisearch.cloud.google.com/grounding-api-redirect/AAA="}},` +
		`{"web":{"title":"github.com","uri":"https://vertexaisearch.cloud.google.com/grounding-api-redirect/BBB=="}},` +
		`{"web":{"title":"reddit.com","uri":"https://vertexaisearch.cloud.google.com/grounding-api-redirect/CCC="}}],` +
		`"webSearchQueries":["latest go","go downloads"]}`
	if string(raw) != want {
		t.Fatalf("groundingMetadata =\n%s\nwant\n%s", raw, want)
	}
	queriesOnly, _ := json.Marshal(buildGroundingMetadata([]searchCall{{Query: "q", Result: "nothing cited"}}))
	if string(queriesOnly) != `{"webSearchQueries":["q"]}` {
		t.Fatalf("a search without sources must still report its query, got %s", queriesOnly)
	}
	if buildGroundingMetadata(nil) != nil {
		t.Fatal("no searches must give no groundingMetadata")
	}
}

func TestResponseGroundingNeedsSearchAndGeminiOutput(t *testing.T) {
	useTempStagingDir(t)
	spool, err := ensureSearchSpoolDir()
	if err != nil {
		t.Fatal(err)
	}
	search := []byte(`{"tools":[{"googleSearch":{}}]}`)
	cases := []struct {
		name string
		req  rpcExecutorRequest
	}{
		{"openai output", rpcExecutorRequest{Format: "openai", OriginalRequest: search}},
		{"no search tool", rpcExecutorRequest{Format: "gemini", OriginalRequest: []byte(`{"contents":[]}`)}},
	}
	for _, tc := range cases {
		writeSpoolFixture(t, spool, "x", "conv-9", "q", goSearchResult, 1)
		if got := responseGrounding(tc.req, "conv-9"); got != nil {
			t.Fatalf("%s: must not report grounding, got %v", tc.name, got)
		}
	}
	writeSpoolFixture(t, spool, "x", "conv-9", "q", goSearchResult, 1)
	got := responseGrounding(rpcExecutorRequest{Format: "gemini", OriginalRequest: search}, "conv-9")
	if got == nil || got["webSearchQueries"] == nil {
		t.Fatalf("gemini output with googleSearch must report grounding, got %v", got)
	}
}
