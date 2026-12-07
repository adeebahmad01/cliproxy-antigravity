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
	return buildChatPrompt(req, nativeID, workdir)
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

func TestExtractToolCalls(t *testing.T) {
	textWithFence := "Here is the tool call:\n```tool_calls\n[\n  {\n    \"name\": \"calc\",\n    \"arguments\": {\"expr\": \"2+2\"}\n  }\n]\n```"
	calls, ok := extractToolCalls(textWithFence, true)
	if !ok || len(calls) != 1 {
		t.Fatalf("failed to extract fenced tool calls: ok=%v, len=%d", ok, len(calls))
	}
	if calls[0].Function.Name != "calc" {
		t.Fatalf("call name = %q, want 'calc'", calls[0].Function.Name)
	}
	if !strings.Contains(calls[0].Function.Arguments, "2+2") {
		t.Fatalf("call args = %q", calls[0].Function.Arguments)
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
	raw, err := makeChatCompletion("gemini-3.8-flash-high", nil, agyResult{
		Status:   "SUCCESS",
		Response: "```tool_calls\n[{\"name\":\"search\",\"arguments\":{\"query\":\"golang\"}}]\n```",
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

// Models embed markdown fences inside string arguments, which used to cut the
// fenced tool_calls payload at the first inner fence and degrade it to text.
func TestExtractToolCallsWithEmbeddedFences(t *testing.T) {
	response := "```tool_calls\n[\n  {\n    \"name\": \"subagent\",\n    \"arguments\": {\n" +
		"      \"agent\": \"worker\",\n" +
		"      \"task\": \"Please do this:\\n```bash\\nmake test\\n```\\nAnd also ```json\\n{\\\"a\\\":1}\\n```\\nthanks\"\n" +
		"    }\n  }\n]\n```"
	calls, ok := extractToolCalls(response, true)
	if !ok || len(calls) != 1 {
		t.Fatalf("expected one recovered tool call, got ok=%v len=%d", ok, len(calls))
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("arguments are not valid JSON: %v (%s)", err, calls[0].Function.Arguments)
	}
	if args["agent"] != "worker" {
		t.Fatalf("agent = %v, want worker", args["agent"])
	}
}

func TestExtractToolCallsUnquotesStringArguments(t *testing.T) {
	calls, ok := extractToolCalls("```tool_calls\n[{\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"ls\\\"}\"}]\n```", true)
	if !ok || len(calls) != 1 {
		t.Fatalf("ok=%v len=%d", ok, len(calls))
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("arguments are not a JSON object: %v (raw=%s)", err, calls[0].Function.Arguments)
	}
	if args["command"] != "ls" {
		t.Fatalf("command = %v, want ls", args["command"])
	}
}

func TestExtractToolCallsUnfencedWithTrailingProse(t *testing.T) {
	calls, ok := extractToolCalls("[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n\n以上是调用说明。", true)
	if !ok || len(calls) != 1 {
		t.Fatalf("bare payload with trailing prose was not recovered: ok=%v len=%d", ok, len(calls))
	}

	// Without declared tools a bare JSON body is ordinary text, not a tool call.
	if _, ok := extractToolCalls("[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]", false); ok {
		t.Fatalf("bare JSON must not become a tool call when no tools were declared")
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
	got := declaredToolNames(payload)
	if len(got) != 2 || got[0] != "bash" || got[1] != "subagent" {
		t.Fatalf("declaredToolNames = %v", got)
	}
	if names := declaredToolNames([]byte(`{"model":"agy/default"}`)); len(names) != 0 {
		t.Fatalf("expected no names, got %v", names)
	}
}

// An ordinary answer that embeds an example ```json block must not be parsed as
// a tool call just because the tools were declared.
func TestFencedJSONOnlyCountsAtTheStart(t *testing.T) {
	response := "Here is an example payload your API accepts:\n\n```json\n{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}\n```\n\nThat is all."
	if calls, ok := extractToolCalls(response, true); ok {
		t.Fatalf("embedded example block became a tool call: %+v", calls)
	}

	// The same payload at the start of the response is still accepted.
	payload := "```json\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```"
	calls, ok := extractToolCalls(payload, true)
	if !ok || len(calls) != 1 || calls[0].Function.Name != "bash" {
		t.Fatalf("leading ```json payload was not accepted: ok=%v calls=%v", ok, calls)
	}
}

// ```tool_calls may still be preceded by prose.
func TestToolCallsFenceAllowsLeadingProse(t *testing.T) {
	calls, ok := extractToolCalls("Here is the call:\n\n```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```", true)
	if !ok || len(calls) != 1 {
		t.Fatalf("leading prose before the fence broke extraction: ok=%v", ok)
	}
}

// A fenced payload that is not JSON ("```json null```") must not cause a search
// past the closing fence into the prose that follows it.
func TestFencedPayloadDoesNotLeakPastTheClosingFence(t *testing.T) {
	response := "```json\nnull\n```\nExample: {\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}"
	if calls, ok := extractToolCalls(response, false); ok {
		t.Fatalf("prose after the closing fence became a tool call: %+v", calls)
	}
	if calls, ok := extractToolCalls(response, true); ok {
		t.Fatalf("prose after the closing fence became a tool call: %+v", calls)
	}
}

// A bare payload whose arguments contain a fence marker must survive: the fence
// search would otherwise pick that marker up first.
func TestBarePayloadWithFenceMarkerInArguments(t *testing.T) {
	response := "[{\"name\":\"bash\",\"arguments\":{\"command\":\"echo ```json {}\"}}]"
	calls, ok := extractToolCalls(response, true)
	if !ok || len(calls) != 1 {
		t.Fatalf("bare payload with a fence marker in its arguments was dropped: ok=%v", ok)
	}
	if calls[0].Function.Name != "bash" {
		t.Fatalf("name = %q, want bash", calls[0].Function.Name)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("arguments invalid: %v", err)
	}
	if args["command"] != "echo ```json {}" {
		t.Fatalf("command = %v", args["command"])
	}
}

// The fenced fallback still works when a bare candidate does not decode or carries no calls.
func TestBareCandidateFailureFallsBackToFence(t *testing.T) {
	cases := []string{
		"[not json]\n\n```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```",
		"[]\n\n```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```",
		"[{}]\n\n```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```",
		"[{\"name\":\"   \"}]\n\n```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```",
	}
	for _, response := range cases {
		calls, ok := extractToolCalls(response, true)
		if !ok || len(calls) != 1 || calls[0].Function.Name != "bash" {
			t.Fatalf("fenced fallback lost for %q: ok=%v calls=%v", response, ok, calls)
		}
	}
}

// A ```tool_calls marker inside a string argument of a leading ```json payload
// must not become the start point.
func TestLeadingJSONFenceWithToolCallsMarkerInArguments(t *testing.T) {
	response := "```json\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"echo ```tool_calls {}\"}}]\n```"
	calls, ok := extractToolCalls(response, false)
	if !ok || len(calls) != 1 {
		t.Fatalf("leading json payload with a marker in its arguments was dropped: ok=%v", ok)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
		t.Fatalf("arguments invalid: %v", err)
	}
	if args["command"] != "echo ```tool_calls {}" {
		t.Fatalf("command = %v", args["command"])
	}
}

// A leading example block followed by a genuine tool_calls fence still resolves.
func TestLeadingJSONExampleThenRealToolCallsFence(t *testing.T) {
	response := "```json\n{\"note\":\"example only\"}\n```\n\nHere is the call:\n\n```tool_calls\n[{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}]\n```"
	calls, ok := extractToolCalls(response, false)
	if !ok || len(calls) != 1 || calls[0].Function.Name != "bash" {
		t.Fatalf("genuine fence after a leading example block was lost: ok=%v calls=%v", ok, calls)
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

func TestNormalizeToolCallsRewritesAlias(t *testing.T) {
	raw, err := makeChatCompletion("agy/test", []string{"read", "subagent"}, agyResult{
		Status:   "SUCCESS",
		Response: "```tool_calls\n[{\"name\":\"Agent\",\"arguments\":{\"agent\":\"scout\",\"task\":\"look\"}}]\n```",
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
						"arguments": "{\"cmd\":\"ls\"}"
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
							"cmd": {"type": "string"}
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
	if !strings.Contains(prompt, `"name":"bash"`) || !strings.Contains(prompt, `"id":"call_1"`) {
		t.Fatalf("expected compacted tool schema and tool call in prompt:\n%s", prompt)
	}
}

func TestFileHandoffPromptOmitsToolFenceWhenNoTools(t *testing.T) {
	withoutTools := fileHandoffPromptFor("/tmp/cliproxy-prompts/turn-1/prompt.txt", "hi\n", false)
	if strings.Contains(withoutTools, "tool_calls") {
		t.Fatalf("did not expect tool_calls instructions when hasTools=false: %s", withoutTools)
	}
	withTools := fileHandoffPromptFor("/tmp/cliproxy-prompts/turn-1/prompt.txt", "hi\n", true)
	if !strings.Contains(withTools, "tool_calls") {
		t.Fatalf("expected tool_calls instructions when hasTools=true: %s", withTools)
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
	staged, err := buildChatPromptFor(req, "", "", true)
	if err != nil {
		t.Fatal(err)
	}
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

func TestOversizedPrintPromptFetchesMediaOnceAndAllowsItsPath(t *testing.T) {
	useTempStagingDir(t)
	setConfig(pluginConfig{BinaryPath: "agy", Workdir: t.TempDir(), MaxPromptBytes: 20000})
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
		strings.Repeat("x", 30000) + `"},{"type":"input_file","file":{"filename":"attachment.txt","file_url":"https://example.test/attachment.txt"}}]}]}`)
	run, err := prepareAgyExecutionWithOptions(rpcExecutorRequest{Payload: payload}, false, true)
	if err != nil {
		t.Fatal(err)
	}
	defer run.cleanup()
	if fetches != 1 || run.stagedBytes == 0 {
		t.Fatalf("fetches=%d staged bytes=%d; want one fetch and a staged prompt", fetches, run.stagedBytes)
	}
	mediaCacheMu.Lock()
	paths := make(map[string]int, len(activeMediaRef))
	for path, refs := range activeMediaRef {
		paths[path] = refs
	}
	mediaCacheMu.Unlock()
	matched := 0
	for path, refs := range paths {
		if !strings.Contains(run.fullPrompt, path) {
			continue
		}
		matched++
		if refs != 1 || !strings.Contains(run.prompt, fmt.Sprintf("- %q\n", path)) {
			t.Fatalf("staged attachment %q: held refs=%d, handoff=%q", path, refs, run.prompt)
		}
	}
	if matched != 1 || !strings.Contains(run.prompt, "Allowed attachment paths (and no others)") {
		t.Fatalf("missing attachment allowlist in handoff: %q", run.prompt)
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

// Media attachments are staged for print mode and then read by agy itself, so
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
