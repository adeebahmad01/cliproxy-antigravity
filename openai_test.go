package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func testChatPrompt(t *testing.T, payload []byte, nativeID, workdir string) (string, error) {
	t.Helper()
	req, err := decodeChatRequest(payload)
	if err != nil {
		return "", err
	}
	prompt, refs, err := buildChatPromptTracked(req, nativeID, workdir)
	releaseMediaRefs(refs)
	return prompt, err
}

func TestBuildPromptPreservesConversationRoles(t *testing.T) {
	payload := []byte(`{
      "model":"agy/default",
      "messages":[
        {"role":"system","content":"Be concise."},
        {"role":"user","content":"Hello"},
        {"role":"assistant","content":"Hi"},
        {"role":"user","content":[{"type":"text","text":"Explain Go."}]}
      ]
    }`)
	prompt, err := testChatPrompt(t, payload, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"role=system", "Be concise.", "role=user", "Explain Go."} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestBuildPromptResumedConversation(t *testing.T) {
	payload := []byte(`{
      "model":"agy/default",
      "conversation_id":"conv-abc",
      "messages":[
        {"role":"user","content":"First turn"},
        {"role":"assistant","content":"First answer"},
        {"role":"user","content":"Second turn"}
      ]
    }`)
	prompt, err := testChatPrompt(t, payload, "conv-abc", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt, "First turn") {
		t.Fatalf("resumed prompt should not duplicate prior user message:\n%s", prompt)
	}
	if strings.Contains(prompt, "First answer") {
		t.Fatalf("resumed prompt should not duplicate prior assistant message:\n%s", prompt)
	}
	if !strings.Contains(prompt, "Second turn") {
		t.Fatalf("resumed prompt missing latest user turn:\n%s", prompt)
	}
}

func TestBuildPromptStagesBase64Image(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "cliproxy-img-test-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpDir)

	fakePNG := base64.StdEncoding.EncodeToString([]byte("fake-png-content-data"))
	payload := []byte(`{
      "model":"agy/default",
      "messages":[
        {
          "role":"user",
          "content":[
            {"type":"text","text":"Look at this image"},
            {"type":"image_url","image_url":{"url":"data:image/png;base64,` + fakePNG + `"}}
          ]
        }
      ]
    }`)

	prompt, err := testChatPrompt(t, payload, "", tmpDir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "[Attached image:") || !strings.Contains(prompt, ".png") {
		t.Fatalf("expected staged image tag in prompt, got:\n%s", prompt)
	}
}

func TestBuildPromptInjectsClientToolsInstruction(t *testing.T) {
	payload := []byte(`{
      "model":"agy/default",
      "messages":[{"role":"user","content":"What is the weather?"}],
      "tools":[
        {
          "type":"function",
          "function":{"name":"get_weather","description":"Get current weather"}
        }
      ]
    }`)

	prompt, err := testChatPrompt(t, payload, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "[SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING]") {
		t.Fatalf("expected tool calling instructions in prompt:\n%s", prompt)
	}
	if !strings.Contains(prompt, "get_weather") {
		t.Fatalf("expected tool schema in prompt:\n%s", prompt)
	}
}

func TestMakeChatCompletionRejectsEmptyResponse(t *testing.T) {
	for _, response := range []string{"", "   \n\t "} {
		_, err := makeChatCompletion("agy/gemini-4-argon-high", nil, agyResult{
			Status:   "SUCCESS",
			Response: response,
		})
		if err == nil {
			t.Fatalf("empty response %q produced a completion instead of an error", response)
		}
		var coded *pluginError
		if !errors.As(err, &coded) || coded.Code != "empty_assistant_response" {
			t.Fatalf("error = %v, want empty_assistant_response", err)
		}
		if coded.HTTPStatus != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502", coded.HTTPStatus)
		}
	}
}

func TestMakeChatCompletionMapsToolCalls(t *testing.T) {
	raw, err := makeChatCompletion("gemini-3.8-flash-high", declaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"search","parameters":{"properties":{"query":{"type":"string"}}}}}]}`)), agyResult{
		Status:   "SUCCESS",
		Response: "<function_calls>\n<invoke name=\"search\">\n<parameter name=\"query\">golang</parameter>\n</invoke>\n</function_calls>",
	})
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	choices := body["choices"].([]any)
	choice0 := choices[0].(map[string]any)
	if choice0["finish_reason"] != "tool_calls" {
		t.Fatalf("finish_reason = %v, want 'tool_calls'", choice0["finish_reason"])
	}
	msg := choice0["message"].(map[string]any)
	if msg["content"] != nil {
		t.Fatalf("content should be nil for tool_calls, got %v", msg["content"])
	}
	toolCalls := msg["tool_calls"].([]any)
	if len(toolCalls) != 1 {
		t.Fatalf("expected 1 tool call, got %d", len(toolCalls))
	}
}

func TestMakeChatCompletionMapsUsageAndConversation(t *testing.T) {
	raw, err := makeChatCompletion("agy/test", nil, agyResult{
		ConversationID: "conv-xyz-99",
		Status:         "SUCCESS",
		Response:       "done",
		Usage: agyUsage{
			InputTokens: 10, OutputTokens: 5, ThinkingTokens: 2, CacheReadTokens: 3, TotalTokens: 15,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if body["model"] != "agy/test" {
		t.Fatalf("model = %#v", body["model"])
	}
	if body["conversation_id"] != "conv-xyz-99" {
		t.Fatalf("conversation_id = %#v, want 'conv-xyz-99'", body["conversation_id"])
	}
	choices := body["choices"].([]any)
	message := choices[0].(map[string]any)["message"].(map[string]any)
	if message["content"] != "done" {
		t.Fatalf("content = %#v", message["content"])
	}
}

func TestMakeChatChunkIncludesConversationID(t *testing.T) {
	raw := makeChatChunk("id", 1, "agy/test", map[string]any{"content": "hello"}, nil, nil, "conv-stream-1")
	if !json.Valid(raw) || !strings.Contains(string(raw), `"conversation_id":"conv-stream-1"`) {
		t.Fatalf("expected conversation_id in JSON chunk: %s", raw)
	}
}

func TestMakeChatUsageChunkHasEmptyChoices(t *testing.T) {
	raw := makeChatChunk("id", 1, "agy/test", map[string]any{}, nil, map[string]any{"total_tokens": 1}, "")
	if !json.Valid(raw) || !strings.Contains(string(raw), `"choices":[]`) {
		t.Fatalf("unexpected usage chunk: %s", raw)
	}
}

func TestBuildPromptPutsToolInstructionBeforeMessages(t *testing.T) {
	payload := []byte(`{
      "model":"agy/default",
      "messages":[{"role":"user","content":"Hello"}],
      "tools":[{"type":"function","function":{"name":"bash","description":"Run commands"}}]
    }`)

	prompt, err := testChatPrompt(t, payload, "", "")
	if err != nil {
		t.Fatal(err)
	}
	toolIdx := strings.Index(prompt, "[SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING]")
	msgIdx := strings.Index(prompt, "--- message 1")
	if toolIdx < 0 || msgIdx < 0 {
		t.Fatalf("prompt is missing the tool instruction or the first message:\n%s", prompt[:200])
	}
	if toolIdx > msgIdx {
		t.Fatalf("tool instruction must precede the conversation so tail truncation cannot drop it")
	}
}

func TestNormalizeArgumentsKeepsPlainObject(t *testing.T) {
	if got := normalizeArguments(json.RawMessage(`{"command":"ls"}`)); got != `{"command":"ls"}` {
		t.Fatalf("got %q", got)
	}
	if got := normalizeArguments(nil); got != "{}" {
		t.Fatalf("nil arguments = %q, want {}", got)
	}
	if got := normalizeArguments(json.RawMessage(`"not json"`)); got != `"not json"` {
		t.Fatalf("non-JSON string should be left alone, got %q", got)
	}
	if got := normalizeArguments(json.RawMessage(`"null"`)); got != "{}" {
		t.Fatalf("quoted null arguments = %q, want {}", got)
	}
}

func TestNormalizeArgumentsCompactsPrettyJSON(t *testing.T) {
	pretty := json.RawMessage("{\n  \"command\": \"ls -la\",\n  \"nested\": {\n    \"ok\": true\n  }\n}")
	got := normalizeArguments(pretty)
	if strings.ContainsAny(got, "\r\n") {
		t.Fatalf("expected single-line JSON, got %q", got)
	}
	if got != `{"command":"ls -la","nested":{"ok":true}}` {
		t.Fatalf("unexpected compacted JSON: %q", got)
	}

	doublePretty := json.RawMessage(`"{\n  \"expr\": \"2+2\"\n}"`)
	if got := normalizeArguments(doublePretty); got != `{"expr":"2+2"}` {
		t.Fatalf("unexpected compacted double-encoded JSON: %q", got)
	}
}

func TestStreamWantsUsage(t *testing.T) {
	noInclude := []byte(`{"model":"agy/default","messages":[{"role":"user","content":"hi"}]}`)
	withInclude := []byte(`{"model":"agy/default","stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`)

	cases := []struct {
		name string
		req  rpcExecutorRequest
		want bool
	}{
		{"openai path without include_usage", rpcExecutorRequest{Payload: noInclude, Metadata: map[string]any{"request_path": "/v1/chat/completions"}}, false},
		{"openai path with include_usage", rpcExecutorRequest{Payload: withInclude, Metadata: map[string]any{"request_path": "/v1/chat/completions"}}, true},
		{"completions path without include_usage", rpcExecutorRequest{Payload: noInclude, Metadata: map[string]any{"request_path": "/v1/completions"}}, false},
		{"gemini path even with SourceFormat openai", rpcExecutorRequest{Payload: noInclude, SourceFormat: "openai", Metadata: map[string]any{"request_path": "/v1beta/models/agy/default:streamGenerateContent"}}, true},
		{"claude path without include_usage", rpcExecutorRequest{Payload: noInclude, SourceFormat: "openai", Metadata: map[string]any{"request_path": "/v1/messages"}}, true},
		{"responses path without include_usage", rpcExecutorRequest{Payload: noInclude, SourceFormat: "openai", Metadata: map[string]any{"request_path": "/v1/responses"}}, true},
		{"non-openai source format without path", rpcExecutorRequest{Payload: noInclude, SourceFormat: "gemini"}, true},
		{"empty path and openai format", rpcExecutorRequest{Payload: noInclude, SourceFormat: "openai"}, false},
	}
	for _, tc := range cases {
		if got := streamWantsUsage(tc.req); got != tc.want {
			t.Errorf("%s: streamWantsUsage = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestDeclaredToolNames(t *testing.T) {
	payload := []byte(`{"tools":[{"type":"function","function":{"name":"bash"}},{"type":"function","function":{"name":"subagent"}}]}`)
	got := toolNamesFromSpecs(declaredTools(payload))
	if len(got) != 2 || got[0] != "bash" || got[1] != "subagent" {
		t.Fatalf("declaredTools names = %v", got)
	}
	if names := declaredTools([]byte(`{"model":"agy/default"}`)); len(names) != 0 {
		t.Fatalf("expected no names, got %v", names)
	}
}

func TestResolveToolNameIsStrict(t *testing.T) {
	declared := []string{"read", "bash", "subagent", "codemode", "tools:search", "read-file"}
	cases := map[string]string{
		"subagent":      "subagent", // exact
		"Bash":          "bash",     // case-insensitive
		"Agent":         "subagent", // explicit alias
		"agent":         "subagent",
		"tools:search":  "tools:search",
		"search":        "tools:search",  // delimiter-safe namespace match
		"mcp:read-file": "read-file",     // namespace prefix over kebab-case tool name
		"write-file":    "write-file",    // hyphenated tool names must not match on trailing word
		"file":          "file",          // bare suffix after hyphen must not snap to read-file
		"write_file":    "write_file",    // unknown stays untouched
		"readSomething": "readSomething", // no suffix matching
	}
	for input, want := range cases {
		if got := resolveToolName(input, declared); got != want {
			t.Fatalf("resolveToolName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestResolveToolNameSkipsAmbiguousNamespace(t *testing.T) {
	declared := []string{"fs:read", "net:read"}
	if got := resolveToolName("read", declared); got != "read" {
		t.Fatalf("ambiguous segment match must not be guessed, got %q", got)
	}
}

func TestParseToolCallsRewritesAlias(t *testing.T) {
	tools := declaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"read"}},{"type":"function","function":{"name":"subagent","parameters":{"properties":{"agent":{"type":"string"}}}}}]}`))
	raw, err := makeChatCompletion("agy/test", tools, agyResult{
		Status:   "SUCCESS",
		Response: "<function_calls>\n<invoke name=\"Agent\">\n<parameter name=\"agent\">scout</parameter>\n</invoke>\n</function_calls>",
	})
	if err != nil {
		t.Fatal(err)
	}
	var payload struct {
		Choices []struct {
			Message struct {
				ToolCalls []openAIToolCall `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Choices) == 0 || len(payload.Choices[0].Message.ToolCalls) != 1 {
		t.Fatalf("no tool call in payload: %s", raw)
	}
	if got := payload.Choices[0].Message.ToolCalls[0].Function.Name; got != "subagent" {
		t.Fatalf("tool name = %q, want subagent", got)
	}
}

func TestToolInstructionPinsExactNames(t *testing.T) {
	payload := []byte(`{"model":"agy/default","messages":[{"role":"user","content":"hi"}],
      "tools":[{"type":"function","function":{"name":"subagent","description":"delegate"}},
               {"type":"function","function":{"name":"bash","description":"run"}}]}`)
	prompt, err := testChatPrompt(t, payload, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "never a paraphrase") || !strings.Contains(prompt, "subagent, bash") {
		t.Fatalf("tool instruction does not pin exact names:\n%s", prompt[:400])
	}
}

func stagedRequest(t *testing.T, promptBytes int) rpcExecutorRequest {
	t.Helper()
	blob := strings.Repeat("x", promptBytes)
	payload := []byte(`{"model":"agy/default","messages":[{"role":"user","content":"` + blob + `"}]}`)
	req := rpcExecutorRequest{Model: "agy/default", Payload: payload}
	return req
}

func TestPrepareAgyExecutionStagesOnlyWhenConfigured(t *testing.T) {
	useTempStagingDir(t)
	setConfig(pluginConfig{BinaryPath: "agy", MaxPromptBytes: 200000})
	t.Cleanup(func() { setConfig(defaultConfig()) })

	// Under the threshold: inline prompt, nothing staged, nothing to clean up.
	run, err := prepareAgyExecution(stagedRequest(t, 1000))
	if err != nil {
		t.Fatal(err)
	}
	if run.stagedBytes != 0 || run.cleanup != nil {
		t.Fatalf("small request was staged: %d", run.stagedBytes)
	}

	// Over the threshold: staged, handoff prompt names the file, cleanup removes it.
	run, err = prepareAgyExecution(stagedRequest(t, 220000))
	if err != nil {
		t.Fatal(err)
	}
	if run.stagedBytes <= 200000 {
		t.Fatalf("stagedBytes = %d, want the full prompt size", run.stagedBytes)
	}
	if len(run.prompt) > 4096 {
		t.Fatalf("handoff prompt is %d bytes, expected the short wrapper", len(run.prompt))
	}
	path := stagedPathFromHandoff(t, run.prompt)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("staged file missing: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("staged file mode = %04o, want 0600", perm)
	}
	if run.stagedBytes != int(info.Size()) {
		t.Fatalf("stagedBytes = %d, file size = %d", run.stagedBytes, info.Size())
	}
	run.cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("staged file not removed: %v", err)
	}
	if entries, _ := os.ReadDir(promptStagingDir()); len(entries) != 0 {
		t.Fatalf("staging root not empty after cleanup: %v", entries)
	}
}

// useTempStagingDir isolates the shared staging root for a test.
func useTempStagingDir(t *testing.T) {
	t.Helper()
	previous := stagingDirOverride
	dir := filepath.Join(t.TempDir(), "cliproxy-prompts")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stagingDirOverride = dir
	t.Cleanup(func() { stagingDirOverride = previous })
}

func stagedPathFromHandoff(t *testing.T, handoff string) string {
	t.Helper()
	start := strings.Index(handoff, promptStagingDir())
	if start < 0 {
		t.Fatalf("handoff does not reference the staging dir: %s", handoff)
	}
	rest := handoff[start:]
	end := strings.IndexAny(rest, " \n")
	if end < 0 {
		end = len(rest)
	}
	return rest[:end]
}

// Staging is enabled by default at 150000 bytes, and max_prompt_bytes: 0 disables it.
func TestPrepareAgyExecutionStagesByDefaultAndRespectsZeroDisable(t *testing.T) {
	useTempStagingDir(t)
	setConfig(defaultConfig())
	t.Cleanup(func() { setConfig(defaultConfig()) })

	run, err := prepareAgyExecution(stagedRequest(t, 220000))
	if err != nil {
		t.Fatal(err)
	}
	if run.cleanup != nil {
		defer run.cleanup()
	}
	if run.stagedBytes <= 200000 || run.promptBytes <= 200000 {
		t.Fatalf("expected default config to stage oversized prompt, got staged=%d prompt=%d", run.stagedBytes, run.promptBytes)
	}

	disabled := defaultConfig()
	disabled.MaxPromptBytes = 0
	setConfig(disabled)
	runDisabled, err := prepareAgyExecution(stagedRequest(t, 220000))
	if err != nil {
		t.Fatal(err)
	}
	if runDisabled.stagedBytes != 0 || runDisabled.cleanup != nil {
		t.Fatalf("max_prompt_bytes=0 still staged a request: %d", runDisabled.stagedBytes)
	}
}

func TestBuildChatPromptCompactsToolsAndToolCalls(t *testing.T) {
	payload := []byte(`{
		"model": "agy/default",
		"messages": [
			{"role": "user", "content": "hi"},
			{"role": "assistant", "content": null, "tool_calls": [
				{
					"id": "call_1",
					"type": "function",
					"function": {
						"name": "bash",
						"arguments": "{\"cmd\":\"ls\",\"note\":\"\\r\\nline\\r\\n\"}"
					}
				}
			]}
		],
		"tools": [
			{
				"type": "function",
				"function": {
					"name": "bash",
					"description": "run command",
					"parameters": {
						"type": "object",
						"properties": {
							"cmd": {"type": "string"},
							"note": {"type": "string"}
						}
					}
				}
			}
		]
	}`)
	req, err := decodeChatRequest(payload)
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := buildChatPrompt(req, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt, "\n\t") || strings.Contains(prompt, "\n\t\t") {
		t.Fatalf("expected tools/tool_calls JSON to be compacted, got:\n%s", prompt)
	}
	if !strings.Contains(prompt, `"name":"bash"`) || !strings.Contains(prompt, "<invoke name=\"bash\" id=\"call_1\">\n<parameter name=\"cmd\">ls</parameter>\n<parameter name=\"note\">\n\r\nline\r\n\n</parameter>\n</invoke>") {
		t.Fatalf("expected compacted tool schema and tool call in prompt:\n%s", prompt)
	}
}

func TestFileHandoffPromptOmitsToolFenceWhenNoTools(t *testing.T) {
	withoutTools := fileHandoffPromptFor("/tmp/cliproxy-prompts/turn-1/prompt.txt", "hi\n", false)
	if strings.Contains(withoutTools, "function_calls") {
		t.Fatalf("did not expect function_calls instructions when hasTools=false: %s", withoutTools)
	}
	withTools := fileHandoffPromptFor("/tmp/cliproxy-prompts/turn-1/prompt.txt", "hi\n", true)
	if !strings.Contains(withTools, "function_calls") {
		t.Fatalf("expected function_calls instructions when hasTools=true: %s", withTools)
	}
}

func TestStagedEmptyResponseIncludesRemediationAndPromptHeaders(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub is a shell script")
	}
	useTempStagingDir(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	script := "#!/bin/sh\ncat >/dev/null 2>&1\nprintf '{\"status\":\"SUCCESS\",\"response\":\"\"}\\n'\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	setConfig(pluginConfig{BinaryPath: bin, MaxPromptBytes: 4096, MaxPromptAction: promptActionStage})
	t.Cleanup(func() { setConfig(defaultConfig()) })

	_, err := executeNonStream(stagedRequest(t, 8000))
	var pe *pluginError
	if !errors.As(err, &pe) || pe.Code != "empty_assistant_response" {
		t.Fatalf("expected empty_assistant_response, got %#v", err)
	}
	if !strings.Contains(pe.Message, "staging") || !strings.Contains(pe.Message, "max_prompt_bytes: 0") {
		t.Fatalf("expected staged remediation in error message, got %q", pe.Message)
	}
}

// The staged copy keeps the tool contract at the top (PR #26 ordering) and the
// preamble permits reading exactly the one staged file.
func TestStagedPromptKeepsContractAndReadPolicy(t *testing.T) {
	payload := []byte(`{"model":"agy/default","messages":[{"role":"user","content":"hi"}],
      "tools":[{"type":"function","function":{"name":"bash","description":"run"}}]}`)
	req, err := decodeChatRequest(payload)
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := buildChatPrompt(req, "", "")
	if err != nil {
		t.Fatal(err)
	}
	staged := withStagedPreamble(prompt)
	if !strings.Contains(staged, bridgeReadPolicyStaged) {
		t.Fatal("staged prompt does not use the staged read policy")
	}
	if strings.Contains(staged, bridgeReadPolicy) {
		t.Fatal("staged prompt still carries the no-read policy")
	}
	toolIdx := strings.Index(staged, "[SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING]")
	msgIdx := strings.Index(staged, "--- message 1")
	if toolIdx < 0 || msgIdx < 0 || toolIdx > msgIdx {
		t.Fatalf("tool contract must lead the staged file (%d vs %d)", toolIdx, msgIdx)
	}
	if !strings.Contains(fileHandoffPromptFor(filepath.Join(promptStagingDir(), "prompt_x.txt"), "hi\n", true), "Do not read any other file") {
		t.Fatal("handoff does not forbid reading other files")
	}
}

// The handoff lists read_file ranges that cover every line once, each within agy's per-call limits.
func TestStagedReadChunksCoverFileWithinReadLimits(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 3000; i++ {
		fmt.Fprintf(&b, "line %d %s\n", i, strings.Repeat("x", i%300))
	}
	long := strings.Repeat("y", 100000)
	text := b.String() + long + "\n" + "tail\n"
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")

	next, longParts := 1, 0
	for _, c := range stagedReadChunks(text) {
		if c.start == 3001 {
			if c.end != 3001 || c.offset != longParts*agyReadMaxBytes {
				t.Fatalf("unexpected split chunk %+v", c)
			}
			longParts++
			if c.offset+agyReadMaxBytes >= len("3001: ")+len(long)+1 {
				next = c.start + 1
			}
			continue
		}
		if c.start != next || c.end < c.start || c.end-c.start+1 > agyReadMaxLines {
			t.Fatalf("chunk %+v does not continue at line %d within %d lines", c, next, agyReadMaxLines)
		}
		size := 0
		for n := c.start; n <= c.end; n++ {
			size += len(fmt.Sprint(n)) + 2 + len(lines[n-1]) + 1
		}
		if size > agyReadMaxBytes {
			t.Fatalf("chunk %+v renders %d bytes, over %d", c, size, agyReadMaxBytes)
		}
		next = c.end + 1
	}
	if next != len(lines)+1 || longParts != 3 {
		t.Fatalf("chunks end at line %d of %d with %d long-line parts", next-1, len(lines), longParts)
	}
	handoff := fileHandoffPromptFor("/tmp/p.txt", text, true)
	if !strings.Contains(handoff, "StartLine=3001 EndLine=3001 ByteOffset=92160") || !strings.Contains(handoff, "in parallel") {
		t.Fatalf("handoff misses the explicit read plan:\n%s", handoff)
	}
	if followUp := followUpHandoffPrompt("/tmp/p.txt", text, true); !strings.Contains(followUp, "StartLine=3001 EndLine=3001 ByteOffset=92160") {
		t.Fatalf("follow-up handoff misses the explicit read plan:\n%s", followUp)
	}
	huge := strings.Repeat("\n", (maxReadPlanCalls+1)*agyReadMaxLines)
	if handoff := fileHandoffPromptFor("/tmp/p.txt", huge, true); strings.Contains(handoff, "StartLine=") || !strings.Contains(handoff, "keep reading") || len(handoff) > 4096 {
		t.Fatalf("oversized read plan was not replaced by the short instruction (%d bytes)", len(handoff))
	}
}

// count_tokens must reflect the conversation, not the short handoff.
func TestPromptForTokenCountUsesFullPromptWhenStaged(t *testing.T) {
	setConfig(pluginConfig{BinaryPath: "agy", MaxPromptBytes: 200000})
	t.Cleanup(func() { setConfig(defaultConfig()) })
	req := stagedRequest(t, 220000)
	run, err := prepareAgyExecution(req)
	if err != nil {
		t.Fatal(err)
	}
	if run.cleanup != nil {
		defer run.cleanup()
	}
	full := promptForTokenCount(req, run)
	if len(full) <= len(run.prompt) {
		t.Fatalf("token count prompt = %d bytes, want the full conversation (%d)", len(full), len(run.prompt))
	}
	if estimateTokens(full) <= estimateTokens(run.prompt) {
		t.Fatal("estimated tokens were computed from the handoff")
	}
}

// A staged file must be removed when agy fails as well, not only on success.
func TestStagedPromptRemovedOnFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub is a shell script")
	}
	useTempStagingDir(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	// Record that it was invoked, then fail: the staged file must still be removed.
	marker := filepath.Join(dir, "invoked")
	script := "#!/bin/sh\ncat >/dev/null 2>&1\ntouch " + marker + "\nexit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	setConfig(pluginConfig{BinaryPath: bin, MaxPromptBytes: 4096})
	t.Cleanup(func() { setConfig(defaultConfig()) })

	req := stagedRequest(t, 8000)
	// Prove staging happens for this request before the turn runs.
	prepared, err := prepareAgyExecution(req)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.stagedBytes == 0 {
		t.Fatal("request was not staged, so this test would not exercise cleanup")
	}
	prepared.cleanup()

	if _, err := executeNonStream(req); err == nil {
		t.Fatal("expected the stubbed agy failure to surface")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("stub agy was not invoked: %v", err)
	}
	if entries, _ := os.ReadDir(promptStagingDir()); len(entries) != 0 {
		t.Fatalf("staged file leaked after a failed turn: %v", entries)
	}
}

// A staging root another local user could control must be refused.
func TestEnsurePrivateStagingDirRejectsLoosePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows reports 0777 for every writable directory")
	}
	previous := stagingDirOverride
	base := t.TempDir()
	dir := filepath.Join(base, "cliproxy-prompts")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	stagingDirOverride = dir
	t.Cleanup(func() { stagingDirOverride = previous })

	if _, err := ensurePrivateStagingDir(); err == nil {
		t.Fatal("expected a 0777 staging directory to be rejected")
	}
	if _, err := writePromptFile("payload"); err == nil {
		t.Fatal("expected staging into a world-writable directory to fail")
	}
}

// Each staged prompt lives in its own directory, so its name is not predictable.
func TestWritePromptFileIsolatesEachTurn(t *testing.T) {
	useTempStagingDir(t)
	first, err := writePromptFile("same payload")
	if err != nil {
		t.Fatal(err)
	}
	second, err := writePromptFile("same payload")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(first) == filepath.Dir(second) {
		t.Fatalf("two turns share a staging directory: %s", filepath.Dir(first))
	}
	if !strings.HasPrefix(filepath.Base(filepath.Dir(first)), "turn-") {
		t.Fatalf("staging directory is not per-turn: %s", filepath.Dir(first))
	}
	removeStagedPrompt(first)
	removeStagedPrompt(second)
	if entries, _ := os.ReadDir(promptStagingDir()); len(entries) != 0 {
		t.Fatalf("staging root not empty: %v", entries)
	}
}

// The sweep removes abandoned directories but never one a running turn still reads.
func TestWritePromptFileSweepSkipsActiveTurns(t *testing.T) {
	useTempStagingDir(t)
	active, err := writePromptFile("long turn")
	if err != nil {
		t.Fatal(err)
	}
	abandoned := filepath.Join(promptStagingDir(), "turn-abandoned")
	if err := os.Mkdir(abandoned, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	for _, dir := range []string{filepath.Dir(active), abandoned} {
		if err := os.Chtimes(dir, old, old); err != nil {
			t.Fatal(err)
		}
	}

	next, err := writePromptFile("another request")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(active); err != nil {
		t.Fatalf("sweep removed the staged prompt of a running turn: %v", err)
	}
	if _, err := os.Stat(abandoned); !os.IsNotExist(err) {
		t.Fatalf("abandoned staging directory was not swept: %v", err)
	}

	removeStagedPrompt(active)
	removeStagedPrompt(next)
	if entries, _ := os.ReadDir(promptStagingDir()); len(entries) != 0 {
		t.Fatalf("staging root not empty: %v", entries)
	}
}

func TestIsPathUnder(t *testing.T) {
	base := filepath.Join(string(filepath.Separator), "home", "user")
	cases := map[string]bool{
		filepath.Join(base, "cliproxy-prompts"): true,
		base:                                    true,
		filepath.Join(base, "cliproxy-prompts", "x"):                         true,
		filepath.Join(string(filepath.Separator), "tmp", "cliproxy-prompts"): false,
		filepath.Join(string(filepath.Separator), "home", "user2"):           false,
	}
	for path, want := range cases {
		if got := isPathUnder(path, base); got != want {
			t.Fatalf("isPathUnder(%q, %q) = %v, want %v", path, base, got, want)
		}
	}
}

func TestMaxPromptActionErrorReturns413WithoutStaging(t *testing.T) {
	useTempStagingDir(t)
	setConfig(pluginConfig{BinaryPath: "agy", MaxPromptBytes: 20000, MaxPromptAction: promptActionError})
	t.Cleanup(func() { setConfig(defaultConfig()) })

	req := stagedRequest(t, 40000)
	_, err := prepareAgyExecution(req)
	var pe *pluginError
	if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusRequestEntityTooLarge || pe.Code != errorCodeRequestScoped || pe.Retryable {
		t.Fatalf("expected non-retryable 413 %s, got %#v", errorCodeRequestScoped, err)
	}
	if entries, _ := os.ReadDir(promptStagingDir()); len(entries) != 0 {
		t.Fatalf("error action wrote a staging file: %v", entries)
	}

	// count_tokens still estimates the full prompt rather than failing with 413.
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := handleMethod(methodExecutorCountTokens, body)
	if err != nil {
		t.Fatalf("count_tokens failed under max_prompt_action=error: %v", err)
	}
	var env struct {
		OK     bool `json:"ok"`
		Result struct {
			Payload []byte `json:"Payload"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || !env.OK {
		t.Fatalf("unexpected count_tokens envelope: %s (%v)", raw, err)
	}
	var tok struct {
		TotalTokens int `json:"total_tokens"`
	}
	if err := json.Unmarshal(env.Result.Payload, &tok); err != nil {
		t.Fatal(err)
	}
	if tok.TotalTokens < 5000 {
		t.Fatalf("expected full-prompt token count >= 5000, got %d", tok.TotalTokens)
	}
}

func TestPromptForTokenCountUsesFullPromptOnManagedResumeAndHandoff(t *testing.T) {
	useTempStagingDir(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	setConfig(pluginConfig{BinaryPath: "agy", MaxPromptBytes: 20000})
	t.Cleanup(func() { setConfig(defaultConfig()) })

	origDir := t.TempDir()
	handoffHome := t.TempDir()
	convID := conversationRef{NativeID: "native-123", Home: sessionHome(origDir), Managed: true}.clientID()
	if convID == "" {
		t.Fatal("failed to mint conversation ID")
	}

	blob := strings.Repeat("b", 30000)
	payload := []byte(`{"model":"agy/default","conversation_id":"` + convID + `","messages":[{"role":"user","content":"earlier"},{"role":"assistant","content":"ok"},{"role":"user","content":"` + blob + `"}]}`)

	// 1. Managed resume on the owning account.
	resumeReq := rpcExecutorRequest{
		Model:        "agy/default",
		AuthID:       "auth-1",
		AuthMetadata: map[string]any{"home": origDir},
		Payload:      payload,
	}

	run, err := prepareAgyExecution(resumeReq)
	if err != nil {
		t.Fatal(err)
	}
	if run.cleanup != nil {
		defer run.cleanup()
	}
	if run.stagedBytes == 0 {
		t.Fatal("expected resume request to be staged")
	}
	full := promptForTokenCount(resumeReq, run)
	if len(full) <= len(run.prompt) || !strings.Contains(full, blob) {
		t.Fatalf("resume promptForTokenCount returned %d bytes instead of full prompt", len(full))
	}

	// 1b. Managed resume where the large message precedes the last assistant reply and
	// the new follow-up is short: count_tokens must still reflect the full history.
	earlyPayload := []byte(`{"model":"agy/default","conversation_id":"` + convID + `","messages":[{"role":"user","content":"` + blob + `"},{"role":"assistant","content":"ok"},{"role":"user","content":"next"}]}`)
	earlyResumeReq := rpcExecutorRequest{
		Model:        "agy/default",
		AuthID:       "auth-1",
		AuthMetadata: map[string]any{"home": origDir},
		Payload:      earlyPayload,
	}
	earlyRun, err := prepareAgyExecution(earlyResumeReq)
	if err != nil {
		t.Fatal(err)
	}
	if earlyRun.stagedBytes != 0 {
		t.Fatalf("short follow-up on native resume should not stage, got %d", earlyRun.stagedBytes)
	}
	earlyCountPrompt := promptForTokenCount(earlyResumeReq, earlyRun)
	if !strings.Contains(earlyCountPrompt, blob) {
		t.Fatalf("expected native-resume count_tokens prompt to include earlier history, got %d bytes", len(earlyCountPrompt))
	}
	earlyBody, err := json.Marshal(earlyResumeReq)
	if err != nil {
		t.Fatal(err)
	}
	earlyRaw, err := handleMethod(methodExecutorCountTokens, earlyBody)
	if err != nil {
		t.Fatalf("count_tokens failed on native resume: %v", err)
	}
	var earlyEnv struct {
		OK     bool `json:"ok"`
		Result struct {
			Payload []byte `json:"Payload"`
		} `json:"result"`
	}
	if err := json.Unmarshal(earlyRaw, &earlyEnv); err != nil || !earlyEnv.OK {
		t.Fatalf("unexpected count_tokens envelope: %s (%v)", earlyRaw, err)
	}
	var earlyTok struct {
		TotalTokens int `json:"total_tokens"`
	}
	if err := json.Unmarshal(earlyEnv.Result.Payload, &earlyTok); err != nil {
		t.Fatal(err)
	}
	if earlyTok.TotalTokens < 7000 {
		t.Fatalf("expected count_tokens on native resume with 30KB earlier history >= 7000, got %d", earlyTok.TotalTokens)
	}

	// 2. Explicit cross-account handoff with a large history.
	headers := http.Header{}
	headers.Set(handoffHeader, "true")
	handoffReq := rpcExecutorRequest{
		Model:        "agy/default",
		AuthID:       "auth-2",
		AuthMetadata: map[string]any{"home": handoffHome},
		Headers:      headers,
		Payload:      payload,
	}
	handoffRun, err := prepareAgyExecution(handoffReq)
	if err != nil {
		t.Fatal(err)
	}
	if handoffRun.cleanup != nil {
		defer handoffRun.cleanup()
	}
	if handoffRun.stagedBytes == 0 {
		t.Fatal("expected handoff request to be staged")
	}
	fullHandoff := promptForTokenCount(handoffReq, handoffRun)
	if len(fullHandoff) <= len(handoffRun.prompt) || !strings.Contains(fullHandoff, blob) {
		t.Fatalf("handoff promptForTokenCount returned %d bytes instead of full prompt", len(fullHandoff))
	}
}

func TestChatStreamKeepaliveAndStopOrdering(t *testing.T) {
	req := rpcExecutorRequest{
		StreamID: "stream-keepalive",
		Model:    "agy/default",
	}
	out := newChatStream(req, "")

	var mu sync.Mutex
	var events []string
	var sawKeepalive = make(chan struct{})
	var closeOnce sync.Once
	out.emitChunk = func(_ string, payload []byte) error {
		mu.Lock()
		defer mu.Unlock()
		text := string(payload)
		events = append(events, text)
		if strings.Contains(text, `"content":""`) {
			closeOnce.Do(func() { close(sawKeepalive) })
		}
		return nil
	}
	out.closeStream = func(_ string, _ error) {
		mu.Lock()
		events = append(events, "CLOSE")
		mu.Unlock()
	}

	out.startKeepalive(5*time.Millisecond, nil)
	select {
	case <-sawKeepalive:
	case <-time.After(time.Second):
		out.stopKeepalive()
		t.Fatal("timed out waiting for keepalive chunk")
	}
	out.setConversationID("agy.v1.updated")
	out.stopKeepalive()

	finish := "stop"
	if err := out.emit(map[string]any{}, &finish, nil); err != nil {
		t.Fatal(err)
	}
	out.finish()

	mu.Lock()
	defer mu.Unlock()
	if len(events) < 5 {
		t.Fatalf("expected role, keepalive, finish, [DONE], CLOSE; got %d events: %v", len(events), events)
	}
	if !strings.Contains(events[0], `"role":"assistant"`) {
		t.Fatalf("first event should be role delta, got %s", events[0])
	}
	if !strings.Contains(events[len(events)-3], `"finish_reason":"stop"`) {
		t.Fatalf("expected finish_reason=stop before [DONE], got %s", events[len(events)-3])
	}
	if events[len(events)-2] != "data: [DONE]\n\n" || events[len(events)-1] != "CLOSE" {
		t.Fatalf("expected [DONE] then CLOSE at end, got %v", events[len(events)-2:])
	}
}

func TestExecuteStreamKillsSilentAgyOnKeepaliveError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	// Emit init so keepalive starts, then stay silent well past the test deadline.
	script := "#!/bin/sh\ncat >/dev/null 2>&1\nprintf '{\"event\":\"init\",\"conversation_id\":\"c1\"}\\n'\nsleep 30\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	prevInterval := streamKeepaliveOverride
	prevEmit := chatStreamEmitChunk
	prevClose := chatStreamClose
	streamKeepaliveOverride = 10 * time.Millisecond
	t.Cleanup(func() {
		streamKeepaliveOverride = prevInterval
		chatStreamEmitChunk = prevEmit
		chatStreamClose = prevClose
	})

	emitErr := errors.New("client disconnected")
	var closedErr error
	var mu sync.Mutex
	chatStreamEmitChunk = func(_ string, _ []byte) error {
		return emitErr
	}
	chatStreamClose = func(_ string, err error) {
		mu.Lock()
		closedErr = err
		mu.Unlock()
	}

	run := agyExecution{
		cfg:    pluginConfig{BinaryPath: bin, PrintTimeout: "30s"},
		opts:   agyOptions{OutputFormat: "stream-json"},
		prompt: "hi",
	}
	req := rpcExecutorRequest{StreamID: "s-keepalive-err", Model: "agy/default"}

	done := make(chan struct{})
	go func() {
		executeStream(req, run)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("executeStream hung after keepalive emission failed")
	}

	mu.Lock()
	defer mu.Unlock()
	if !errors.Is(closedErr, emitErr) {
		t.Fatalf("expected stream to close with %v, got %v", emitErr, closedErr)
	}
}

const typedEditTool = `{"type":"function","function":{"name":"edit","parameters":{"properties":{"change":{"type":"object"}}}}}`

const malformedEditCall = `<function_calls><invoke name="edit"><parameter name="change">{"text":"line one
line two"}</parameter></invoke></function_calls>`

func TestMalformedToolCallNonStreaming(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(typedEditTool)}
	for name, render := range map[string]func(agyResult, []json.RawMessage) ([]byte, error){
		"OpenAI": func(result agyResult, tools []json.RawMessage) ([]byte, error) {
			return makeChatCompletion("m", tools, result)
		},
		"Gemini": func(result agyResult, tools []json.RawMessage) ([]byte, error) {
			return makeGeminiResponse("m", tools, result, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, response := range []string{echoCall + echoSuffix, malformedEditCall, strings.TrimSuffix(malformedEditCall, "</function_calls>"), `<function_calls><invoke name="edit"><parameter name="change">{"text":"</function_calls>private text`} {
				payload, err := render(agyResult{Response: response}, tools)
				if pe := asPluginError(err); pe.Code != "invalid_tool_call" || pe.HTTPStatus != 422 || pe.Retryable || pe.RetryAfterSeconds != 0 || strings.Contains(err.Error(), "line one") || len(payload) != 0 {
					t.Fatalf("expected an error without raw arguments; got err=%v payload=%s", err, payload)
				}
			}
			for _, response := range []string{"Example: " + malformedEditCall, "<function_calls> is the opening tag.", "<function_calls>\nExample markup\n</function_calls>"} {
				if _, err := render(agyResult{Response: response}, tools); err != nil {
					t.Fatalf("ordinary prose rejected: %v", err)
				}
			}
			if _, err := render(agyResult{Response: malformedEditCall}, nil); err != nil {
				t.Fatalf("markup with no client tools should stay text: %v", err)
			}
		})
	}
}

func TestExecuteStreamReconcilesTerminalResponse(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub is a shell script")
	}
	const wrapper = `<function_calls><invoke name="sample"></invoke></function_calls>`
	const prefix = `<function_calls>`
	const rejected = wrapper + "\nA plain note."
	const parameter = `<function_calls><invoke name="sample"><parameter name="label">`
	const parameterEnd = `</parameter></invoke></function_calls>`
	const toolPayload = `{"tools":[{"type":"function","function":{"name":"sample","parameters":{"properties":{"label":{"type":"string"}}}}},` + typedEditTool + `]}`
	for _, tt := range []struct {
		name, delta, final, content string
		calls                       int
		errCode                     string
	}{
		{name: "sent prose cannot become a call", delta: "A plain note.", final: wrapper, content: "A plain note."},
		{name: "held delta disagrees with final call", delta: prefix + " ", final: wrapper, content: wrapper},
		{name: "final completes held call", delta: prefix, final: wrapper, calls: 1},
		{name: "final trims leading whitespace from held prefix", delta: " \n" + prefix, final: wrapper, calls: 1},
		{name: "final trims outer whitespace from complete held call", delta: "\n" + wrapper + "\r\n", final: wrapper, calls: 1},
		{name: "final changes whitespace inside held parameter", delta: parameter + "note ", final: parameter + "note" + parameterEnd, content: parameter + "note" + parameterEnd},
		{name: "final only call", final: wrapper, calls: 1},
		{name: "malformed typed call", delta: prefix, final: malformedEditCall, errCode: "invalid_tool_call"},
		{name: "malformed final differs from held call", delta: parameter + "different", final: malformedEditCall, errCode: "invalid_tool_call"},
		{name: "final only prose", final: "A plain note.", content: "A plain note."},
		{name: "blank final falls back to delta call", delta: wrapper, final: " \n", calls: 1},
		{name: "blank final falls back to sent prose", delta: "A plain note.", final: " \n", content: "A plain note."},
		{name: "held wrapper followed by simulated result", delta: wrapper, final: wrapper + echoSuffix, errCode: "invalid_tool_call"},
		{name: "held wrapper rejected by final suffix", delta: wrapper, final: rejected, content: rejected},
		{name: "held prefix replaced by terminal text", delta: prefix, final: "A plain note.", content: "A plain note."},
		{name: "sent prose extended by final suffix", delta: "A plain", final: "A plain note.", content: "A plain note."},
		{name: "sent prose not repeated", delta: "A plain note.", final: "A plain note.", content: "A plain note."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), "agy")
			delta, err := json.Marshal(map[string]any{"event": "step_update", "step_update": map[string]any{"step_type": "agent_response", "text_delta": tt.delta}})
			if err != nil {
				t.Fatal(err)
			}
			result, err := json.Marshal(map[string]any{"event": "result", "result": agyResult{Status: "SUCCESS", Response: tt.final}})
			if err != nil {
				t.Fatal(err)
			}
			script := "#!/bin/sh\ncat >/dev/null\ncat <<'NDJSON'\n" + string(delta) + "\n" + string(result) + "\nNDJSON\n"
			if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			prevEmit, prevClose := chatStreamEmitChunk, chatStreamClose
			t.Cleanup(func() { chatStreamEmitChunk, chatStreamClose = prevEmit, prevClose })
			var content strings.Builder
			var calls int
			var finish string
			var closed bool
			var closeErr error
			chatStreamEmitChunk = func(_ string, raw []byte) error {
				payload := strings.TrimSpace(strings.TrimPrefix(string(raw), "data: "))
				if payload == "[DONE]" {
					return nil
				}
				var chunk struct {
					Choices []struct {
						Delta struct {
							Content   string           `json:"content"`
							ToolCalls []openAIToolCall `json:"tool_calls"`
						} `json:"delta"`
						Finish string `json:"finish_reason"`
					} `json:"choices"`
				}
				if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
					return err
				}
				for _, choice := range chunk.Choices {
					content.WriteString(choice.Delta.Content)
					calls += len(choice.Delta.ToolCalls)
					if choice.Finish != "" {
						finish = choice.Finish
					}
				}
				return nil
			}
			chatStreamClose = func(_ string, err error) { closed, closeErr = true, err }
			executeStream(rpcExecutorRequest{StreamID: "s-terminal", Model: "agy/default", Payload: []byte(toolPayload)}, agyExecution{
				cfg:    pluginConfig{BinaryPath: bin, PrintTimeout: "3s"},
				opts:   agyOptions{HasTools: true, OutputFormat: "stream-json"},
				prompt: "hi",
			})
			if tt.errCode != "" {
				if !closed || closeErr == nil || asPluginError(closeErr).Code != tt.errCode || content.Len() != 0 || calls != 0 || finish != "" {
					t.Fatalf("expected only %s; got closed=%v err=%v content=%q calls=%d finish=%q", tt.errCode, closed, closeErr, content.String(), calls, finish)
				}
				return
			}
			wantFinish := "stop"
			if tt.calls > 0 {
				wantFinish = "tool_calls"
			}
			if !closed || closeErr != nil || content.String() != tt.content || calls != tt.calls || finish != wantFinish {
				t.Fatalf("closed=%v err=%v: got content=%q calls=%d finish=%q; want content=%q calls=%d finish=%q", closed, closeErr, content.String(), calls, finish, tt.content, tt.calls, wantFinish)
			}
		})
	}
}

func TestParseToolCallsInvokeFormat(t *testing.T) {
	tools := declaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"bash","parameters":{"properties":{"command":{"type":"string"},"timeout":{"type":"number"},"mode":{"enum":["42"]},"pattern":{"anyOf":[{"type":"string"}]}}}}}]}`))
	response := "<function_calls>\n<invoke name=\"Bash\">\n<parameter name=\"command\">rg -n 'version\\s*=' \"a b\"\necho done</parameter>\n<parameter name=\"timeout\">30</parameter>\n</invoke>\n<invoke name=\"bash\" id=\"call_1\">\n<parameter name=\"command\">printf '</invoke>'</parameter>\n<parameter name=\"mode\">42</parameter>\n<parameter name=\"pattern\">7</parameter>\n</invoke>\n</function_calls>"
	calls, ok := parseToolCalls(response, tools)
	if !ok || len(calls) != 2 {
		t.Fatalf("expected two calls, got ok=%v calls=%v", ok, calls)
	}
	if calls[0].Function.Name != "bash" || calls[0].Function.Arguments != `{"command":"rg -n 'version\\s*=' \"a b\"\necho done","timeout":30}` {
		t.Fatalf("unexpected first call: %s %s", calls[0].Function.Name, calls[0].Function.Arguments)
	}
	if calls[1].Function.Arguments != `{"command":"printf '\u003c/invoke\u003e'","mode":"42","pattern":"7"}` {
		t.Fatalf("a closing tag in a value or a string enum must survive, got %s", calls[1].Function.Arguments)
	}
	if _, ok := parseToolCalls(`Example: <invoke name="bash"></invoke>`, tools); ok {
		t.Fatal("a block quoted inside prose must stay text")
	}
	if calls, ok := parseToolCalls("```tool_calls\n<invoke name=\"bash\">\n<parameter name=\"command\">ls</parameter>\n</invoke>\n```", tools); !ok || calls[0].Function.Arguments != `{"command":"ls"}` {
		t.Fatalf("the earlier ```tool_calls fence must still parse, got ok=%v calls=%v", ok, calls)
	}
}

func TestParseToolCallsDecodesOnlyKnownParameterKinds(t *testing.T) {
	for _, tt := range []struct{ name, schema, value, want string }{
		{"allOf string", `{"allOf":[{"type":"string"}]}`, `true`, `"true"`},
		{"allOf numeric with untyped branch", `{"allOf":[{"description":"count"},{"type":"integer"}]}`, `123`, `123`},
		{"allOf narrows a union", `{"type":["string","integer"],"allOf":[{"type":"string"}]}`, `123`, `"123"`},
		{"unresolved reference", `{"$ref":"#/$defs/label"}`, `123`, `"123"`},
		{"description only", `{"description":"label"}`, `123`, `"123"`},
		{"unconstrained union branch", `{"anyOf":[{"type":"integer"},{}]}`, `123`, `"123"`},
		{"declared boolean", `{"type":"boolean"}`, `true`, `true`},
		{"nullable integer", `{"type":["integer","null"]}`, `null`, `null`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tools := declaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"sample","parameters":{"properties":{"value":` + tt.schema + `}}}}]}`))
			response := `<function_calls><invoke name="sample"><parameter name="value">` + tt.value + `</parameter></invoke></function_calls>`
			calls, ok := parseToolCalls(response, tools)
			if !ok || len(calls) != 1 || calls[0].Function.Arguments != `{"value":`+tt.want+`}` {
				t.Fatalf("expected value %s, got ok=%v calls=%v", tt.want, ok, calls)
			}
		})
	}
}

func TestParseToolCallsRejectsMalformedTypedScalars(t *testing.T) {
	tools := declaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"sample","parameters":{"properties":{"count":{"type":"integer"},"flag":{"type":"boolean"}}}}}]}`))
	for name, param := range map[string]string{
		"integer as text":   `<parameter name="count">oops</parameter>`,
		"integer as string": `<parameter name="count">"42"</parameter>`,
		"empty integer":     `<parameter name="count"></parameter>`,
		"boolean as text":   `<parameter name="flag">True</parameter>`,
	} {
		t.Run(name, func(t *testing.T) {
			response := `<function_calls><invoke name="sample">` + param + `</invoke></function_calls>`
			if calls, ok := parseToolCalls(response, tools); ok || len(calls) != 0 {
				t.Fatalf("expected text, got ok=%v calls=%v", ok, calls)
			}
		})
	}
}

func TestBuildChatPromptKeepsUndecodableToolArguments(t *testing.T) {
	payload := []byte(`{"model":"agy/default","messages":[{"role":"user","content":"hi"},
		{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"printf '\\x'\"}"}}]}],
		"tools":[{"type":"function","function":{"name":"bash"}}]}`)
	req, err := decodeChatRequest(payload)
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := buildChatPrompt(req, "", "")
	if err != nil {
		t.Fatal(err)
	}
	// The undecodable call is replayed as its original JSON, escaped once more.
	if !strings.Contains(prompt, `printf '\\x'`) || strings.Contains(prompt, `<invoke name="bash"`) {
		t.Fatalf("undecodable arguments were dropped from replay:\n%s", prompt)
	}
}

func TestParseToolCallsTrimsOneBoundaryLineBreak(t *testing.T) {
	tools := declaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"sample","parameters":{"properties":{"path":{"type":"string"}}}}}]}`))
	for _, tt := range []struct{ name, value, want string }{
		{"LF", "\n/tmp/a\n", "/tmp/a"},
		{"CRLF", "\r\n/tmp/a\r\n", "/tmp/a"},
		{"extra line breaks and spaces", "\r\n\n  a\nb  \r\n\n", "\n  a\nb  \r\n"},
		{"spaces and tabs", " \ta\t ", " \ta\t "},
		{"opening only", "\na", "a"},
		{"closing only", "a\n", "a"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			response := `<function_calls><invoke name="sample"><parameter name="path">` + tt.value + `</parameter></invoke></function_calls>`
			calls, ok := parseToolCalls(response, tools)
			if !ok || len(calls) != 1 {
				t.Fatalf("expected one call, got ok=%v calls=%v", ok, calls)
			}
			var args map[string]string
			if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil || args["path"] != tt.want {
				t.Fatalf("got path %q, err=%v; want %q", args["path"], err, tt.want)
			}
		})
	}
}

func TestParseToolCallsWrapperValidation(t *testing.T) {
	tools := declaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"sample","parameters":{"properties":{"label":{"type":"string"}}}}},{"type":"function","function":{"name":"no_args"}}]}`))
	const invoke = `<invoke name="sample"></invoke>`
	const opening = `<function_calls>`
	const closing = `</function_calls>`
	if calls, ok := parseToolCalls("```tool_calls\r\n"+invoke+"\r\n```", tools); !ok || len(calls) != 1 {
		t.Fatalf("expected the legacy fence with CRLF to parse, got ok=%v calls=%v", ok, calls)
	}
	for name, response := range map[string]string{
		"XML example in prose":    "Example: " + opening + invoke + closing,
		"fenced example in prose": "Example:\n```tool_calls\n" + invoke + "\n```",
		"unwrapped invoke":        invoke,
		"unclosed XML wrapper":    opening + invoke,
		"unclosed fence":          "```tool_calls\n" + invoke,
		"inline fence opening":    "```tool_calls" + invoke + "\n```",
		"inline fence closing":    "```tool_calls\n" + invoke + "```",
		"text after wrapper":      opening + invoke + closing + " Example text",
		"incomplete second call":  opening + invoke + `<invoke name="sample">` + closing,
		"unknown second tool":     opening + invoke + `<invoke name="other"></invoke>` + closing,
		"malformed parameter":     opening + invoke + `<invoke name="sample"><parameter name="label">note </parameter> more text</parameter></invoke>` + closing,
		"duplicate parameter":     opening + invoke + `<invoke name="sample"><parameter name="label">one</parameter><parameter name="label">two</parameter></invoke>` + closing,
		"undeclared parameter":    opening + invoke + `<invoke name="sample"><parameter name="extra">note</parameter></invoke>` + closing,
		"no parameters declared":  opening + invoke + `<invoke name="no_args"><parameter name="label">note</parameter></invoke>` + closing,
	} {
		t.Run(name, func(t *testing.T) {
			if calls, ok := parseToolCalls(response, tools); ok || len(calls) != 0 {
				t.Fatalf("expected text, got ok=%v calls=%v", ok, calls)
			}
		})
	}
}

func TestParseToolCallsLeavesJSONExamplesAsText(t *testing.T) {
	tools := declaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"sample"}}]}`))
	const object = `{"name":"sample","arguments":{"label":"a note"}}`
	for _, response := range []string{object, "```tool_calls\n" + object + "\n```", "```tool_calls\n[" + object + "]\n```"} {
		if calls, ok := parseToolCalls(response, tools); ok || len(calls) != 0 {
			t.Errorf("expected %q as text, got ok=%v calls=%v", response, ok, calls)
		}
	}
}

func TestParseToolCallsRejectsMalformedContainerParameters(t *testing.T) {
	tools := declaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"sample","parameters":{"properties":{"record":{"type":"object"},"items":{"type":"array"},"either":{"anyOf":[{"type":"object"},{"type":"array"}]},"note":{"type":["string","object"]},"count":{"oneOf":[{"type":"number"},{"type":"object"}]},"requiredRecord":{"type":"object","anyOf":[{"required":["label"]}]},"nullableRecord":{"type":["object","null"]},"unconstrainedChoice":{"anyOf":[{"type":"object"},{}]},"onlyRecord":{"type":["object","array"],"allOf":[{"type":"object"}]}}}}}]}`))
	const first = `<invoke name="sample"></invoke>`
	for _, tt := range []struct{ name, param, value, want string }{
		{"empty object", "record", "", ""},
		{"unfinished object", "record", `{"label":`, ""},
		{"unfinished array", "items", `["label"`, ""},
		{"array instead of object", "record", `[]`, ""},
		{"object instead of array", "items", `{}`, ""},
		{"quoted object", "record", `"{}"`, ""},
		{"scalar instead of container", "either", `5`, ""},
		{"string alternative stays verbatim", "note", "  {note \\s  ", `{"note":"  {note \\s  "}`},
		{"number alternative stays numeric", "count", `5`, `{"count":5}`},
		{"malformed object with an untyped subschema", "requiredRecord", `{"label":`, ""},
		{"malformed nullable object", "nullableRecord", `{"label":`, ""},
		{"null alternative stays null", "nullableRecord", `null`, `{"nullableRecord":null}`},
		{"unconstrained alternative allows text", "unconstrainedChoice", `note`, `{"unconstrainedChoice":"note"}`},
		{"allOf keeps the allowed container", "onlyRecord", `{}`, `{"onlyRecord":{}}`},
		{"allOf rejects the excluded container", "onlyRecord", `[]`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			response := `<function_calls>` + first + `<invoke name="sample"><parameter name="` + tt.param + `">` + tt.value + `</parameter></invoke></function_calls>`
			calls, ok := parseToolCalls(response, tools)
			if tt.want == "" {
				if ok || len(calls) != 0 {
					t.Fatalf("expected the entire batch to stay text, got ok=%v calls=%v", ok, calls)
				}
			} else if !ok || len(calls) != 2 || calls[1].Function.Arguments != tt.want {
				t.Fatalf("expected two calls and %s as the second call's arguments, got ok=%v calls=%v", tt.want, ok, calls)
			}
		})
	}
}

func TestParseToolCallsNestedStringSchemas(t *testing.T) {
	tools := declaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"ask_user","parameters":{"properties":{"message":{"type":"string"},"requestedSchema":{"type":"object","properties":{"db":{"type":"string"}}},"items":{"type":"array","items":{"type":"object","properties":{"label":{"type":"string"}}}},"paths":{"anyOf":[{"type":"string"},{"type":"array","items":{"type":"string"}}]},"count":{"type":"integer","description":"number, not a \"string\""},"note":{"type":"string"}}}}}]}`))
	response := "<function_calls>\n" +
		"<invoke name=\"ask_user\">\n" +
		"<parameter name=\"message\">Pick one</parameter>\n" +
		"<parameter name=\"requestedSchema\">{\"properties\":{\"db\":{\"type\":\"string\"}}}</parameter>\n" +
		"<parameter name=\"items\">[{\"label\":\"first\"}]</parameter>\n" +
		"<parameter name=\"paths\">[\"src\",\"test\"]</parameter>\n" +
		"<parameter name=\"count\">5</parameter>\n" +
		"<parameter name=\"note\">{\"keep\":\"as string\"}</parameter>\n" +
		"</invoke>\n" +
		"</function_calls>"

	calls, ok := parseToolCalls(response, tools)
	if !ok || len(calls) != 1 {
		t.Fatalf("expected one call, got ok=%v calls=%v", ok, calls)
	}
	const want = `{"count":5,"items":[{"label":"first"}],"message":"Pick one","note":"{\"keep\":\"as string\"}","paths":["src","test"],"requestedSchema":{"properties":{"db":{"type":"string"}}}}`
	if got := calls[0].Function.Arguments; got != want {
		t.Fatalf("arguments:\n got %s\nwant %s", got, want)
	}
}

func TestWithStagedPreambleKeepsMediaReadPolicy(t *testing.T) {
	media := bridgePreamble(false, true, false) + "hello"
	staged := withStagedPreamble(media)
	if !strings.HasPrefix(staged, bridgePreamble(true, true, false)) {
		t.Fatal("media prompt did not upgrade to the staged+media read policy")
	}
	if !strings.HasSuffix(staged, "hello") {
		t.Fatal("media prompt body changed while upgrading its read policy")
	}

	resumed := bridgeReadPolicyMedia + "hi"
	if got := withStagedPreamble(resumed); !strings.HasPrefix(got, bridgeReadPolicyStagedMedia) || !strings.HasSuffix(got, "hi") {
		t.Fatal("resumed media prompt did not upgrade its read policy")
	}

	plain := bridgePreamble(false, false, false) + "hi"
	if got := withStagedPreamble(plain); !strings.HasPrefix(got, bridgePreamble(true, false, false)) {
		t.Fatal("plain prompt did not upgrade to the staged read policy")
	}
}

func TestOversizedPrintPromptFetchesMediaOnceAndAllowsItsPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub is a shell script")
	}
	useTempStagingDir(t)
	workdir := t.TempDir()
	binary := filepath.Join(workdir, "agy")
	// Check the files from the child process, before executor cleanup runs.
	const stub = `#!/bin/sh
set -eu
handoff=$(cat)
request=$(printf '%s\n' "$handoff" | sed -n 's/^- read_file Path=\(.*\) StartLine=.*/\1/p' | sed -n '1p')
media=$(printf '%s\n' "$handoff" | sed -n 's/^- "\(.*\.txt\)"$/\1/p')
image=$(printf '%s\n' "$handoff" | sed -n 's/^- "\(.*\.png\)"$/\1/p')
if [ -z "$request" ] || [ -z "$media" ] || [ -z "$image" ]; then exit 10; fi
printf '%s\n' "$handoff" | grep -F 'After reading the request, read only the attachments listed below' >/dev/null
if printf '%s\n' "$handoff" | grep -F 'Do not read any other file.' >/dev/null; then exit 11; fi
grep -F 'only the files listed under Staged attachments' "$request" >/dev/null
grep -F -- "- \"$media\"" "$request" >/dev/null
grep -F -- "- \"$image\"" "$request" >/dev/null
grep -F -- "@$media" "$request" >/dev/null
[ "$(cat "$media")" = 'attachment contents' ]
[ "$(cat "$image")" = 'inline image bytes' ]
printf '%s\n' "$request" > seen-request
printf '%s\n' '{"status":"SUCCESS","response":"read both attachments"}'
`
	if err := os.WriteFile(binary, []byte(stub), 0o700); err != nil {
		t.Fatal(err)
	}
	setConfig(pluginConfig{BinaryPath: binary, Mode: modePrint, Workdir: workdir, MaxPromptBytes: 20000})
	t.Cleanup(func() { setConfig(defaultConfig()) })

	fetches := 0
	prev := remoteFetchClientOverride
	remoteFetchClientOverride = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		fetches++
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/plain"}},
			Body:       io.NopCloser(strings.NewReader("attachment contents\n")),
		}, nil
	})}
	t.Cleanup(func() { remoteFetchClientOverride = prev })
	payload := []byte(`{"model":"agy/default","messages":[{"role":"user","content":[{"type":"text","text":"` +
		strings.Repeat("x", 30000) + `"},{"type":"input_file","file":{"filename":"attachment.txt","file_url":"https://example.test/attachment.txt"}},` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,` + base64.StdEncoding.EncodeToString([]byte("inline image bytes")) + `"}}]}]}`)
	res, err := executeNonStream(rpcExecutorRequest{Payload: payload})
	if err != nil {
		t.Fatalf("print execution failed: %v", err)
	}
	if fetches != 1 || res.Headers.Get(promptStagedHeader) == "" || !strings.Contains(string(res.Payload), "read both attachments") {
		t.Fatalf("fetches=%d headers=%v reply=%s", fetches, res.Headers, res.Payload)
	}
	request, err := os.ReadFile(filepath.Join(workdir, "seen-request"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(strings.TrimSpace(string(request))); !os.IsNotExist(err) {
		t.Fatalf("staged request was not removed: %v", err)
	}
}

// Media attachments are staged under the workdir and then read by agy itself, so
// the prompt must permit reading exactly the attachment paths it names instead
// of carrying the no-read bridge policy.
func TestMediaPromptUsesAttachmentReadPolicy(t *testing.T) {
	workdir := t.TempDir()
	audio := base64.StdEncoding.EncodeToString([]byte("RIFF\x00\x00\x00\x00WAVEfmt "))
	payload := []byte(`{"model":"agy/default","messages":[{"role":"user","content":[{"type":"text","text":"transcribe this"},{"type":"input_audio","input_audio":{"data":"` + audio + `","format":"wav"}}]}]}`)
	prompt, err := testChatPrompt(t, payload, "", workdir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, bridgeReadPolicyMedia) {
		t.Fatal("media prompt does not use the attachment read policy")
	}
	if strings.Contains(prompt, bridgeReadPolicy) {
		t.Fatal("media prompt still carries the no-read policy")
	}
	if !strings.Contains(prompt, "[Attached audio]") {
		t.Fatal("media prompt does not mention the staged attachment")
	}
}

// Media turns inside a resumed conversation must keep attachment-scoped read
// permission: agy already holds the previous turn's no-read instruction.
func TestResumedMediaPromptUsesAttachmentReadPolicy(t *testing.T) {
	audio := base64.StdEncoding.EncodeToString([]byte("RIFF\x00\x00\x00\x00WAVEfmt "))
	media := `{"type":"input_audio","input_audio":{"data":"` + audio + `","format":"wav"}}`

	single := []byte(`{"model":"agy/default","messages":[{"role":"user","content":[{"type":"text","text":"transcribe"},` + media + `]}]}`)
	prompt, err := testChatPrompt(t, single, "conv-123", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, bridgeReadPolicyMedia) {
		t.Fatal("resumed single-message media prompt does not use the attachment read policy")
	}
	if strings.Contains(prompt, bridgeReadPolicy) {
		t.Fatal("resumed single-message media prompt still carries the no-read policy")
	}
	if !strings.Contains(prompt, "[Attached audio]") {
		t.Fatal("resumed single-message media prompt does not mention the staged attachment")
	}

	multi := []byte(`{"model":"agy/default","messages":[{"role":"user","content":"first"},{"role":"user","content":[{"type":"text","text":"transcribe"},` + media + `]}]}`)
	prompt, err = testChatPrompt(t, multi, "conv-123", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, bridgeReadPolicyMedia) {
		t.Fatal("resumed multi-message media prompt does not use the attachment read policy")
	}
	if strings.Contains(prompt, bridgeReadPolicy) {
		t.Fatal("resumed multi-message media prompt still carries the no-read policy")
	}

	text := []byte(`{"model":"agy/default","messages":[{"role":"user","content":"hello"}]}`)
	prompt, err = testChatPrompt(t, text, "conv-123", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt, bridgeReadPolicy) {
		t.Fatal("resumed text prompt should not carry a bridge read policy")
	}
}

// Print-mode media refs must stay held until agy exits, while auxiliary prompt
// builds (token counting) must not pin the staged files.
func TestPrintMediaCompatibility(t *testing.T) {
	const payload = `{"model":"agy/default","messages":[{"role":"user","content":[{"type":"text","text":"keep history"},{"type":"video_url","video_url":{"url":"https://example.test/old.mp4?signature=private"}}]},{"role":"assistant","content":"previous answer"},{"role":"user","content":[{"type":"text","text":"keep this"},{"type":"input_file","file_id":"file-abc"},{"type":"input_video","input_video":{"url":"https://example.test/current.mp4"}},{"type":"video_url","video_url":{"url":"https://example.test/broken.mp4?signature=private"}},{"type":"input_audio","input_audio":{"data":"data:audio/wav;base64,UklGRgAAAABXQVZFZm10IA==","format":"wav"}}]}]}`
	var fetched []string
	previous := remoteFetchClientOverride
	remoteFetchClientOverride = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		fetched = append(fetched, r.URL.Path)
		if r.URL.Path != "/current.mp4" {
			return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader("expired"))}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"video/mp4"}}, Body: io.NopCloser(strings.NewReader("test video"))}, nil
	})}
	t.Cleanup(func() { remoteFetchClientOverride = previous })
	req, err := decodeChatRequest([]byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	workdir := t.TempDir()
	if _, err := buildChatPrompt(req, "", workdir); err != nil || len(fetched) != 0 {
		t.Fatalf("preview: err=%v fetched=%v", err, fetched)
	}
	prompt, refs, err := buildChatPromptTracked(req, "", workdir)
	defer releaseMediaRefs(refs)
	if err != nil || len(refs) != 2 || !strings.Contains(prompt, "[Earlier video attachment not reloaded]") || !strings.Contains(prompt, "keep history") || !strings.Contains(prompt, "keep this") || !strings.Contains(prompt, "[Attached audio]") || !strings.Contains(prompt, "[Attached video]") || strings.Count(prompt, "[Attachment unavailable]") != 1 || strings.Contains(prompt, "signature=") {
		t.Fatalf("print: err=%v refs=%v prompt=%q", err, refs, prompt)
	}
	if len(fetched) != 2 || fetched[0] != "/current.mp4" || fetched[1] != "/broken.mp4" {
		t.Fatalf("unexpected downloads: %v", fetched)
	}
	for _, path := range fetched {
		if path == "/old.mp4" {
			t.Fatal("historical media was downloaded again")
		}
	}
	if ext := mediaExtension("application/octet-stream", "test.a\nb"); ext != ".bin" {
		t.Fatalf("unsafe extension: %q", ext)
	}
}

func TestPrintMediaRefsHeldUntilExecution(t *testing.T) {
	workdir := t.TempDir()
	audio := base64.StdEncoding.EncodeToString([]byte("RIFF\x00\x00\x00\x00WAVEfmt "))
	payload := []byte(`{"model":"agy/default","messages":[{"role":"user","content":[{"type":"text","text":"transcribe"},{"type":"input_audio","input_audio":{"data":"` + audio + `","format":"wav"}}]}]}`)
	req, err := decodeChatRequest(payload)
	if err != nil {
		t.Fatal(err)
	}

	prompt, refs, err := buildChatPromptTracked(req, "", workdir)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "[Attached audio]") {
		t.Fatal("tracked prompt does not mention the staged attachment")
	}
	if len(refs) != 1 {
		t.Fatalf("staged refs = %d, want 1", len(refs))
	}

	mediaCacheMu.Lock()
	held := activeMediaRef[refs[0]]
	mediaCacheMu.Unlock()
	if held != 1 {
		t.Fatalf("held refs = %d, want 1", held)
	}

	releaseMediaRefs(refs)
	mediaCacheMu.Lock()
	held = activeMediaRef[refs[0]]
	mediaCacheMu.Unlock()
	if held != 0 {
		t.Fatalf("held refs after release = %d, want 0", held)
	}

	if _, err := buildChatPrompt(req, "", workdir); err != nil {
		t.Fatal(err)
	}
	mediaCacheMu.Lock()
	held = activeMediaRef[refs[0]]
	mediaCacheMu.Unlock()
	if held != 0 {
		t.Fatalf("auxiliary build left %d refs held, want 0", held)
	}
}

// Streaming clients require choices[].delta.tool_calls[].index on every call,
// including the first one at index 0 (issue #77).
func TestToolCallsMarshalIndex(t *testing.T) {
	tools := declaredTools([]byte(`{"tools":[{"type":"function","function":{"name":"bash","parameters":{"properties":{"command":{"type":"string"}}}}}]}`))
	invoke := func(cmd string) string {
		return "<invoke name=\"bash\">\n<parameter name=\"command\">" + cmd + "</parameter>\n</invoke>\n"
	}
	calls, ok := parseToolCalls("<function_calls>\n"+invoke("ls")+invoke("pwd")+"</function_calls>", tools)
	if !ok || len(calls) != 2 {
		t.Fatalf("expected two calls, got ok=%v calls=%v", ok, calls)
	}
	raw, err := json.Marshal(map[string]any{"tool_calls": calls})
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		ToolCalls []map[string]any `json:"tool_calls"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	for i, call := range decoded.ToolCalls {
		if got, present := call["index"]; !present || got != float64(i) {
			t.Fatalf("tool call %d: index = %v (present=%v), want %d in %s", i, got, present, i, raw)
		}
	}
}

func TestPrintMediaRefusesLocalImages(t *testing.T) {
	for _, ref := range []string{t.TempDir(), "file://" + t.TempDir(), "relative.png"} {
		payload := fmt.Sprintf(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":%q}},{"type":"input_audio","input_audio":{"data":"data:audio/wav;base64,UklGRgAAAABXQVZFZm10IA=="}}]}]}`, ref)
		prompt, err := testChatPrompt(t, []byte(payload), "", t.TempDir())
		if err != nil || strings.Contains(prompt, ref) || !strings.Contains(prompt, "[Attachment unavailable]") || !strings.Contains(prompt, "[Attached audio]") {
			t.Fatalf("local image reference was not safely skipped: err=%v prompt=%q", err, prompt)
		}
	}
}

func TestMediaKeepsHistoricalInlineImagesWithoutFetchingURLs(t *testing.T) {
	const payload = `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}},{"type":"image_url","image_url":{"url":"https://example.test/expired.png?sig=private"}}]},{"role":"assistant","content":"a dot"},{"role":"user","content":"what color?"}]}`
	prompt, err := testChatPrompt(t, []byte(payload), "", t.TempDir())
	if err != nil || !strings.Contains(prompt, "[Attached image:") || !strings.Contains(prompt, "[Earlier image not reloaded]") || strings.Contains(prompt, "sig=private") {
		t.Fatalf("image history was not preserved: err=%v prompt=%q", err, prompt)
	}
	req, err := decodeChatRequest([]byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	previous := remoteFetchClientOverride
	remoteFetchClientOverride = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("historical image should not be fetched: %s", r.URL.Path)
		return nil, errors.New("expired image URL")
	})}
	t.Cleanup(func() { remoteFetchClientOverride = previous })
	var attachments []acpPromptBlock
	prompt, err = buildChatPromptWithAttachments(req, "", t.TempDir(), false, &attachments, nil)
	if err != nil || len(attachments) != 1 || attachments[0]["type"] != "image" || !strings.Contains(prompt, "[Earlier image not reloaded]") {
		t.Fatalf("ACP did not preserve image history: err=%v attachments=%v prompt=%q", err, attachments, prompt)
	}
}

func TestPrintMediaSurvivesToolCallContinuation(t *testing.T) {
	const payload = `{"messages":[{"role":"user","content":"earlier"},{"role":"assistant","tool_calls":[ ],"content":"answered"},{"role":"user","content":[{"type":"text","text":"SECOND REQUEST"},{"type":"input_audio","input_audio":{"data":"data:audio/wav;base64,UklGRgAAAABXQVZFZm10IA=="}}]},{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"result"}]}`
	t.Run("stateless", func(t *testing.T) {
		prompt, err := testChatPrompt(t, []byte(payload), "", t.TempDir())
		for _, want := range []string{"SECOND REQUEST", "[Attached audio]", "tool_call_id=call_1", bridgeReadPolicyMedia} {
			if err != nil || !strings.Contains(prompt, want) {
				t.Fatalf("stateless prompt missing %q: err=%v prompt=%q", want, err, prompt)
			}
		}
	})
	t.Run("native resume", func(t *testing.T) {
		prompt, err := testChatPrompt(t, []byte(payload), "resumed", t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		const want = "--- message 1 role=tool tool_call_id=call_1 ---\nresult\n"
		if prompt != want {
			t.Fatalf("native resume should send only the new tool result; got %q, want %q", prompt, want)
		}
	})
}
func TestParseToolCallsKeepsLiteralParameterOpeningInStringValue(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"write","parameters":{"properties":{"content":{"type":"string"}}}}}`)}
	response := "<function_calls><invoke name=\"write\"><parameter name=\"content\">Literal: <parameter\nname=\"x\"></parameter></invoke></function_calls>"
	calls, ok, err := decodeToolReply(response, tools)
	if err != nil || !ok || len(calls) != 1 {
		t.Fatalf("parse failed: ok=%v err=%v calls=%v", ok, err, calls)
	}
	var args map[string]string
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatal(err)
	}
	if args["content"] != "Literal: <parameter\nname=\"x\">" {
		t.Fatalf("content = %q", args["content"])
	}
	editTools := []json.RawMessage{json.RawMessage(typedEditTool)}
	object := `<function_calls><invoke name="edit"><parameter name="change">{"text":"Literal: <parameter name=\"x\">"}</parameter></invoke></function_calls>`
	calls, ok, err = decodeToolReply(object, editTools)
	if err != nil || !ok || len(calls) != 1 {
		t.Fatalf("object parse failed: ok=%v err=%v calls=%v", ok, err, calls)
	}
	var objectArgs struct {
		Change struct{ Text string }
	}
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &objectArgs); err != nil {
		t.Fatal(err)
	}
	if objectArgs.Change.Text != `Literal: <parameter name="x">` {
		t.Fatalf("argument value changed: %s", calls[0].Function.Arguments)
	}
}

func TestParseToolCallsAllowsLiteralInvokedTagInStringParameter(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"write","parameters":{"properties":{"content":{"type":"string"}}}}}`)}
	response := "<function_calls><invoke name=\"write\"><parameter name=\"content\">Literal: </invoke><invoked></parameter></invoke></function_calls>"
	calls, ok, err := decodeToolReply(response, tools)
	if err != nil || !ok || len(calls) != 1 {
		t.Fatalf("parse failed: ok=%v err=%v calls=%v", ok, err, calls)
	}
	var args map[string]string
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatal(err)
	}
	if args["content"] != "Literal: </invoke><invoked>" {
		t.Fatalf("content = %q", args["content"])
	}
}

func TestParseToolCallsRejectsMalformedInvocationTransitionInStringParameter(t *testing.T) {
	tools := []json.RawMessage{
		json.RawMessage(`{"type":"function","function":{"name":"write","parameters":{"properties":{"path":{"type":"string"},"content":{"type":"string"}}}}}`),
		json.RawMessage(`{"type":"function","function":{"name":"read_file","parameters":{"properties":{"path":{"type":"string"}}}}}`),
	}
	for _, tc := range []struct{ name, opening string }{
		{"single_quotes", `<invoke name='read_file'>`},
		{"newline_before_name", "<invoke\nname=\"read_file\">"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := `<function_calls><invoke name="write"><parameter name="path">out.txt</parameter><parameter name="content">a</invoke>` + tc.opening + `<parameter name="path">b</parameter></invoke></function_calls>`
			calls, ok, err := decodeToolReply(response, tools)
			if err == nil || ok || len(calls) != 0 {
				t.Fatalf("malformed invocation was absorbed: ok=%v err=%v calls=%v", ok, err, calls)
			}
		})
	}
}

func TestParseToolCallsRejectsStringParameterAbsorbingInvocation(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(readFileTool)}
	response := `<function_calls><invoke name="read_file"><parameter name="path">a</invoke><invoke name="read_file"><parameter name="path">b</parameter></invoke></function_calls>`
	calls, ok, err := decodeToolReply(response, tools)
	if err == nil || ok || len(calls) != 0 {
		t.Fatalf("ambiguous invocation was accepted: ok=%v err=%v calls=%v", ok, err, calls)
	}
}

func TestParseToolCallsPreservesManyLiteralParameterOpenings(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(typedEditTool)}
	text := strings.Repeat(`<parameter `, 2000)
	object, _ := json.Marshal(map[string]string{"text": text})
	response := `<function_calls><invoke name="edit"><parameter name="change">` + string(object) + `</parameter></invoke></function_calls>`
	calls, ok, err := decodeToolReply(response, tools)
	if err != nil || !ok || len(calls) != 1 {
		t.Fatalf("parse failed: ok=%v err=%v calls=%v", ok, err, calls)
	}
	var args struct {
		Change struct{ Text string }
	}
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatal(err)
	}
	if args.Change.Text != text {
		t.Fatal("literal parameter text changed")
	}
}

func TestDecodeToolReplyRecoversMissingParameterClose(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"edit","parameters":{"properties":{"change":{"type":"object"},"note":{"type":"string"}}}}}`)}
	const start = `<function_calls><invoke name="edit"><parameter name="change">`
	const end = `</invoke></function_calls>`
	large := `{"text":"` + strings.Repeat("a", 12*1024) + `"}`
	for _, tc := range []struct{ name, next, want string }{
		{"before invoke close", "", `{"change":` + large + `}`},
		{"before next parameter", `<parameter name="note">ok</parameter>`, `{"change":` + large + `,"note":"ok"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, ok, err := decodeToolReply(start+large+"\n"+tc.next+end, tools)
			if err != nil || !ok || len(calls) != 1 || calls[0].Function.Arguments != tc.want {
				t.Fatalf("expected one recovered call with unchanged arguments; ok=%v len=%d err=%v", ok, len(calls), err)
			}
		})
	}
}

func TestDecodeToolReplyMixedParameterClosures(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"edit","parameters":{"properties":{"change":{"type":"object"},"note":{"type":"string"}}}}}`)}
	const call = `<invoke name="edit"><parameter name="change">`
	response := `<function_calls>
` + call + `{"order":1}</invoke>
` + call + `{"order":2}</parameter><parameter name="note">  keep spaces  </parameter></invoke>
` + call + `{"order":3}<parameter name="note">ok</parameter></invoke>
` + call + `{"order":4}</invoke>
` + call + `{"order":5}</invoke>
</function_calls>`
	want := []string{
		`{"change":{"order":1}}`,
		`{"change":{"order":2},"note":"  keep spaces  "}`,
		`{"change":{"order":3},"note":"ok"}`,
		`{"change":{"order":4}}`,
		`{"change":{"order":5}}`,
	}
	calls, ok, err := decodeToolReply(response, tools)
	if err != nil || !ok || len(calls) != len(want) {
		t.Fatalf("expected %d calls; ok=%v len=%d err=%v", len(want), ok, len(calls), err)
	}
	for i, call := range calls {
		if call.Index != i || call.Function.Name != "edit" || call.Function.Arguments != want[i] {
			t.Fatalf("call %d: index=%d name=%q args=%s; want edit %s", i, call.Index, call.Function.Name, call.Function.Arguments, want[i])
		}
	}
}

func TestDecodeToolReplyRejectsRestartedWrapperTransition(t *testing.T) {
	tools := []json.RawMessage{
		json.RawMessage(`{"type":"function","function":{"name":"write","parameters":{"properties":{"path":{"type":"string"},"content":{"type":"string"}}}}}`),
		json.RawMessage(`{"type":"function","function":{"name":"read_file","parameters":{"properties":{"path":{"type":"string"}}}}}`),
	}
	response := `<function_calls><invoke name="write"><parameter name="path">out.txt</parameter><parameter name="content">a</invoke></function_calls><function_calls><invoke name="read_file"><parameter name="path">b</parameter></invoke></function_calls>`
	if _, reason := parseToolCallsWithReason(response, tools, toolNamesFromSpecs(tools)); reason != "invalid_unclosed_parameter_value" {
		t.Fatalf("reason = %q, want invalid_unclosed_parameter_value", reason)
	}
	calls, ok, err := decodeToolReply(response, tools)
	if len(calls) != 0 || ok || err == nil || asPluginError(err).Code != "invalid_tool_call" {
		t.Fatalf("expected restarted-wrapper batch to be rejected; ok=%v len=%d err=%v", ok, len(calls), err)
	}
	literal := `<function_calls><invoke name="write"><parameter name="path">out.txt</parameter><parameter name="content"><invoked>finished</invoked></parameter></invoke></function_calls>`
	calls, ok, err = decodeToolReply(literal, tools)
	if err != nil || !ok || len(calls) != 1 {
		t.Fatalf("literal <invoked> text should stay valid; ok=%v len=%d err=%v", ok, len(calls), err)
	}
	var args struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if json.Unmarshal([]byte(calls[0].Function.Arguments), &args) != nil || args.Content != "<invoked>finished</invoked>" {
		t.Fatalf("literal content changed: %s", calls[0].Function.Arguments)
	}
}

func TestDecodeToolReplyRejectsUnsafeParameterRecovery(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"edit","parameters":{"properties":{"change":{"type":"object"},"note":{"type":"string"}}}}}`)}
	const start = `<function_calls><invoke name="edit">`
	const end = `</invoke></function_calls>`
	for _, tc := range []struct{ name, params, reason string }{
		{"truncated large object", `<parameter name="change">{"text":"private` + strings.Repeat("a", 12*1024), "invalid_unclosed_parameter_value"},
		{"wrong container kind", `<parameter name="change">[]`, "invalid_unclosed_parameter_value"},
		{"raw text", `<parameter name="note">private`, "invalid_unclosed_parameter_value"},
		{"duplicate after missing close", `<parameter name="change">{}<parameter name="change">{}</parameter>`, "duplicate_parameter"},
		{"undeclared after missing close", `<parameter name="change">{}<parameter name="extra">private</parameter>`, "undeclared_parameter"},
		{"invalid second invoke", `<parameter name="change">{}</invoke><invoke name="edit"><parameter name="change">{`, "invalid_unclosed_parameter_value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := start + tc.params + end
			if _, reason := parseToolCallsWithReason(response, tools, toolNamesFromSpecs(tools)); reason != tc.reason {
				t.Fatalf("reason=%q, want %q", reason, tc.reason)
			}
			calls, ok, err := decodeToolReply(response, tools)
			if len(calls) != 0 || ok || err == nil || asPluginError(err).Code != "invalid_tool_call" || strings.Contains(err.Error(), "private") {
				t.Fatalf("expected sanitized rejection of the entire block; ok=%v len=%d err=%v", ok, len(calls), err)
			}
		})
	}
}
