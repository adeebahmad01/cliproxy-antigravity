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

func skipOnWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("command hooks are installed on Unix only")
	}
}

func readHooksMembers(t *testing.T, path string) []jsonMember {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	members, err := decodeJSONObject(raw)
	if err != nil {
		t.Fatalf("hooks.json is not a JSON object: %v\n%s", err, raw)
	}
	return members
}

func hooksMember(t *testing.T, members []jsonMember, key string) json.RawMessage {
	t.Helper()
	for _, m := range members {
		if m.key == key {
			return m.value
		}
	}
	t.Fatalf("hooks.json has no %q entry", key)
	return nil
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
	path := filepath.Join(spool, searchRecordPrefix+name)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func backdate(t *testing.T, path string, age time.Duration) {
	t.Helper()
	old := time.Now().Add(-age)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

const goSearchResult = "The search for \"latest go\" returned the following summary:\nGo 1.27.4 is the latest stable release[1][2].\n\n" +
	"[1] [go.dev](https://vertexaisearch.cloud.google.com/grounding-api-redirect/AAA=)\n" +
	"[2] [github.com](https://vertexaisearch.cloud.google.com/grounding-api-redirect/BBB==)\n\n" +
	"Note: Source URLs are HTTP redirects; check where they resolve if you need the direct link."

var googleSearchTools = []byte(`{"tools":[{"googleSearch":{}}]}`)

func geminiSearchRequest() rpcExecutorRequest {
	return rpcExecutorRequest{Format: "gemini", Model: "agy/m", OriginalRequest: googleSearchTools}
}

func TestSearchTurnInstallsHookInAccountHomeOnly(t *testing.T) {
	skipOnWindows(t)
	useTempStagingDir(t)
	home, workdir := t.TempDir(), t.TempDir()
	turn := startSearchTurn(geminiSearchRequest(), pluginConfig{AccountHome: home, Workdir: workdir})
	defer turn.end()
	if turn == nil || !turn.grounding {
		t.Fatal("a Gemini search turn with an account home must install the hook")
	}
	path := searchHooksPath(home)
	if !strings.HasPrefix(path, filepath.Join(home, ".gemini", "config")+string(filepath.Separator)) {
		t.Fatalf("hook must live in the account's global agy config, got %s", path)
	}
	command := searchHookCommand(t, hooksMember(t, readHooksMembers(t, path), searchHookName))
	if !strings.Contains(command, turn.spool) {
		t.Fatalf("hook command must write into the spool %s, got %q", turn.spool, command)
	}
	if raw, _ := os.ReadFile(path); strings.Contains(string(raw), `\u0026`) {
		t.Fatalf("hook command must be stored unescaped, got %s", raw)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != newHooksFileMode {
		t.Fatalf("a new hooks.json must be private, got %v (%v)", info.Mode().Perm(), err)
	}
	if _, err := os.Stat(filepath.Join(workdir, ".agents")); err == nil {
		t.Fatal("the hook must never be written into the project workdir")
	}

	before, _ := os.ReadFile(path)
	backdate(t, path, time.Hour)
	stamp, _ := os.Stat(path)
	if !ensureSearchHook(home, turn.spool) {
		t.Fatal("second install must succeed")
	}
	after, _ := os.ReadFile(path)
	again, _ := os.Stat(path)
	if string(before) != string(after) || !again.ModTime().Equal(stamp.ModTime()) {
		t.Fatal("installing the hook twice must not rewrite hooks.json")
	}
}

func TestWriteSearchHookKeepsOrderModeAndSymlinkTarget(t *testing.T) {
	skipOnWindows(t)
	useTempStagingDir(t)
	spool, err := ensureSearchSpoolDir()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	shared := filepath.Join(t.TempDir(), "shared-hooks.json")
	existing := `{
  "zeta": {"PostToolUse": [{"matcher": "run_command", "hooks": [{"type": "command", "command": "./zeta.sh"}]}]},
  "cliproxy-antigravity-search": {"PostToolUse": []},
  "alpha": {"PreToolUse": []}
}`
	if err := os.WriteFile(shared, []byte(existing), 0o640); err != nil {
		t.Fatal(err)
	}
	path := searchHooksPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(shared, path); err != nil {
		t.Fatal(err)
	}

	if !ensureSearchHook(home, spool) {
		t.Fatal("search hook must be merged into an existing hooks.json")
	}
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("a symlinked hooks.json must stay a symlink, got %v (%v)", info.Mode(), err)
	}
	if info, err := os.Stat(shared); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("the file mode must be kept, got %v (%v)", info.Mode().Perm(), err)
	}
	members := readHooksMembers(t, shared)
	var keys []string
	for _, m := range members {
		keys = append(keys, m.key)
	}
	if !reflect.DeepEqual(keys, []string{"zeta", searchHookName, "alpha"}) {
		t.Fatalf("entries must keep their order, got %v", keys)
	}
	var zeta map[string]any
	if err := json.Unmarshal(hooksMember(t, members, "zeta"), &zeta); err != nil || zeta["PostToolUse"] == nil {
		t.Fatalf("other entries must be kept, got %s", hooksMember(t, members, "zeta"))
	}
	searchHookCommand(t, hooksMember(t, members, searchHookName))
}

func TestEnsureSearchHookRefusesInvalidHooksFile(t *testing.T) {
	skipOnWindows(t)
	useTempStagingDir(t)
	spool, err := ensureSearchSpoolDir()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	path := searchHooksPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, broken := range []string{`{"lint-checker": [`, `["not", "an", "object"]`, `{"a": {}} trailing`} {
		if err := os.WriteFile(path, []byte(broken), 0o644); err != nil {
			t.Fatal(err)
		}
		if ensureSearchHook(home, spool) {
			t.Fatalf("hooks.json %q must turn grounding off, not be replaced", broken)
		}
		if got, _ := os.ReadFile(path); string(got) != broken {
			t.Fatalf("an unreadable hooks.json must stay untouched, got %s", got)
		}
	}
}

func TestSearchTurnWithoutAccountHomeInstallsNothing(t *testing.T) {
	useTempStagingDir(t)
	cwd, _ := os.Getwd()
	turn := startSearchTurn(geminiSearchRequest(), pluginConfig{})
	defer turn.end()
	if turn == nil || turn.grounding {
		t.Fatal("without an account home the turn still runs, with grounding off")
	}
	if _, err := os.Stat(filepath.Join(cwd, ".agents", "hooks.json")); err == nil {
		t.Fatal("the hook must never be written into the process working directory")
	}
}

func TestSearchTurnIsNilWithoutGoogleSearch(t *testing.T) {
	useTempStagingDir(t)
	turn := startSearchTurn(rpcExecutorRequest{Format: "gemini", OriginalRequest: []byte(`{"contents":[]}`)}, pluginConfig{AccountHome: t.TempDir()})
	if turn != nil {
		t.Fatal("a request without Google Search must not start a search turn")
	}
	turn.setConversation("c")
	if turn.groundingMetadata() != nil {
		t.Fatal("a nil turn reports nothing")
	}
	turn.end()
}

func TestSearchHookCommandCapturesInputIntoSpool(t *testing.T) {
	skipOnWindows(t)
	root := filepath.Join(t.TempDir(), "it's a spool dir")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	previous := stagingDirOverride
	stagingDirOverride = root
	t.Cleanup(func() { stagingDirOverride = previous })
	home := t.TempDir()
	turn := startSearchTurn(geminiSearchRequest(), pluginConfig{AccountHome: home})
	if turn == nil || !turn.grounding {
		t.Fatal("hook must install under a staging root with spaces and quotes")
	}
	command := searchHookCommand(t, hooksMember(t, readHooksMembers(t, searchHooksPath(home)), searchHookName))
	input := `{"conversationId":"c1","toolCall":{"id":"call_1","name":"search_web","args":{"query":"q"}},"result":"r"}`
	cmd := exec.Command("sh", "-c", command)
	cmd.Dir = filepath.Dir(searchHooksPath(home))
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("hook command failed: %v", err)
	}
	if strings.TrimSpace(string(out)) != "{}" {
		t.Fatalf("hook must answer agy with an empty JSON object, got %q", out)
	}
	matches, _ := filepath.Glob(filepath.Join(turn.spool, searchRecordPrefix+"*"))
	if len(matches) != 1 {
		t.Fatalf("hook must write exactly one record, got %v", matches)
	}
	got, _ := os.ReadFile(matches[0])
	if string(got) != input {
		t.Fatalf("record must hold the hook input verbatim, got %q", got)
	}
	if info, _ := os.Stat(matches[0]); info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("record must be private, got %v", info.Mode().Perm())
	}
	turn.setConversation("c1")
	meta := turn.groundingMetadata()
	if meta == nil || !reflect.DeepEqual(meta["webSearchQueries"], []string{"q"}) {
		t.Fatalf("the turn must report what its hook recorded, got %v", meta)
	}
}

func TestSearchSpoolSurvivesStagingSweep(t *testing.T) {
	useTempStagingDir(t)
	spool, err := ensureSearchSpoolDir()
	if err != nil {
		t.Fatal(err)
	}
	backdate(t, spool, 2*time.Hour)
	path, err := writePromptFile("prompt")
	if err != nil {
		t.Fatal(err)
	}
	removeStagedPrompt(path)
	if _, err := os.Stat(spool); err != nil {
		t.Fatalf("the staging sweep removed the search spool: %v", err)
	}
}

func TestCollectSearchCallsTakesThisTurnOfThisConversation(t *testing.T) {
	useTempStagingDir(t)
	spool, err := ensureSearchSpoolDir()
	if err != nil {
		t.Fatal(err)
	}
	earlier := writeSpoolFixture(t, spool, "earlier", "conv-1", "failed turn query", "failed", 1)
	backdate(t, earlier, time.Minute)
	since := time.Now().Add(-time.Second)
	writeSpoolFixture(t, spool, "b", "conv-1", "second query", "second", 7)
	writeSpoolFixture(t, spool, "a", "conv-1", "first query", "first", 3)
	other := writeSpoolFixture(t, spool, "c", "conv-2", "other", "other", 1)
	staleOther := writeSpoolFixture(t, spool, "d", "conv-3", "stale", "stale", 1)
	backdate(t, staleOther, 2*time.Hour)
	broken := filepath.Join(spool, searchRecordPrefix+"broken")
	if err := os.WriteFile(broken, []byte(`{"conversationId":`), 0o600); err != nil {
		t.Fatal(err)
	}
	backdate(t, broken, 2*time.Hour)
	lock := filepath.Join(spool, searchHooksLockName)
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	backdate(t, lock, 2*time.Hour)

	calls := collectSearchCalls(spool, "conv-1", since)
	want := []searchCall{{Query: "first query", Result: "first", StepIdx: 3}, {Query: "second query", Result: "second", StepIdx: 7}}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("collectSearchCalls = %+v, want %+v", calls, want)
	}
	if _, err := os.Stat(earlier); err == nil {
		t.Fatal("a record left by an earlier turn of the conversation must be removed, not reported")
	}
	if again := collectSearchCalls(spool, "conv-1", since); len(again) != 0 {
		t.Fatalf("a turn's results must be consumed, the next turn got %+v", again)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatal("results of another conversation must stay for that conversation")
	}
	for _, gone := range []string{staleOther, broken} {
		if _, err := os.Stat(gone); err == nil {
			t.Fatalf("stale record %s must be removed", filepath.Base(gone))
		}
	}
	if _, err := os.Stat(lock); err != nil {
		t.Fatal("the hooks lock file is not a record and must stay")
	}
	if got := collectSearchCalls(spool, "", since); got != nil {
		t.Fatalf("an unknown conversation must collect nothing, got %+v", got)
	}
}

func TestFailedSearchTurnLeavesNothingForTheNextTurn(t *testing.T) {
	skipOnWindows(t)
	useTempStagingDir(t)
	cfg := pluginConfig{AccountHome: t.TempDir()}
	failed := startSearchTurn(geminiSearchRequest(), cfg)
	record := writeSpoolFixture(t, failed.spool, "f", "conv-7", "failed query", goSearchResult, 2)
	failed.setConversation("conv-7")
	failed.end()
	if _, err := os.Stat(record); err == nil {
		t.Fatal("a turn that ends without reporting must remove its records")
	}

	leftover := writeSpoolFixture(t, failed.spool, "g", "conv-7", "unknown-session query", goSearchResult, 3)
	backdate(t, leftover, time.Second)
	next := startSearchTurn(geminiSearchRequest(), cfg)
	next.setConversation("conv-7")
	if meta := next.groundingMetadata(); meta != nil {
		t.Fatalf("the next turn must not report an earlier turn's searches, got %v", meta)
	}
}

func TestNonGeminiSearchTurnClearsItsRecords(t *testing.T) {
	useTempStagingDir(t)
	home := t.TempDir()
	turn := startSearchTurn(rpcExecutorRequest{Format: "openai", OriginalRequest: googleSearchTools}, pluginConfig{AccountHome: home})
	if turn == nil || turn.grounding {
		t.Fatal("a search turn with chat-completions output runs without grounding")
	}
	if _, err := os.Stat(searchHooksPath(home)); err == nil {
		t.Fatal("a turn that cannot carry groundingMetadata must not install the hook")
	}
	record := writeSpoolFixture(t, turn.spool, "o", "conv-o", "q", goSearchResult, 1)
	turn.setConversation("conv-o")
	if meta := turn.groundingMetadata(); meta != nil {
		t.Fatalf("chat-completions output must not carry grounding, got %v", meta)
	}
	turn.end()
	if _, err := os.Stat(record); err == nil {
		t.Fatal("a non-Gemini search turn must still remove its records")
	}
}

func TestCountTokensWritesNothingAndAnswersInTheOutputFormat(t *testing.T) {
	useTempStagingDir(t)
	home := t.TempDir()
	payload := []byte(`{"model":"agy/m","messages":[{"role":"user","content":"how many tokens is this"}]}`)
	for format, field := range map[string]string{"gemini": "totalTokens", "openai": "total_tokens"} {
		body, _ := json.Marshal(rpcExecutorRequest{Format: format, Model: "agy/m", Payload: payload, OriginalRequest: googleSearchTools, AuthMetadata: map[string]any{"home": home}})
		raw, err := handleMethod(methodExecutorCountTokens, body)
		if err != nil {
			t.Fatalf("%s count_tokens: %v", format, err)
		}
		var env struct {
			OK     bool `json:"ok"`
			Result struct {
				Payload []byte `json:"Payload"`
			} `json:"result"`
		}
		if err := json.Unmarshal(raw, &env); err != nil || !env.OK {
			t.Fatalf("%s: unexpected envelope %s (%v)", format, raw, err)
		}
		var counts map[string]int
		if err := json.Unmarshal(env.Result.Payload, &counts); err != nil || len(counts) != 1 || counts[field] <= 0 {
			t.Fatalf("%s output must count tokens as {%q: N}, got %s", format, field, env.Result.Payload)
		}
	}
	if _, err := os.Stat(searchHooksPath(home)); err == nil {
		t.Fatal("count_tokens must not install the search hook")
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
