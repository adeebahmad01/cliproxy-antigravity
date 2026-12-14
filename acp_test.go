package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeACPAgy implements enough of `agy acp` JSON-RPC over stdin/stdout to exercise
// resident reuse, model selection, permission denial, session reuse, and crash recovery.
const fakeACPAgy = `#!/bin/sh
if [ "$1" != "acp" ]; then
  if [ "$1" = "models" ]; then
    printf 'gemini-4-hydrogen-xhigh\tGemini 4 Hydrogen (XHigh)\n'
    exit 0
  fi
  exit 1
fi
echo "$$" >> "$ACP_PID_LOG"
session_n=0
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  method=$(printf '%s' "$line" | sed -n 's/.*"method":"\([^"]*\)".*/\1/p')
  case "$method" in
    initialize)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    session/new)
      session_n=$((session_n + 1))
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-%s","configOptions":[{"id":"model","category":"model","options":[{"value":"gemini-4-hydrogen","name":"Gemini 4 Hydrogen"}]}],"models":{"availableModels":[{"modelId":"gemini-4-hydrogen-xhigh","name":"Gemini 4 Hydrogen (XHigh)"},{"modelId":"gemini-4-hydrogen-max","name":"Gemini 4 Hydrogen (Max)"}]}}}\n' "$id" "$session_n"
      ;;
    session/set_model)
      model=$(printf '%s' "$line" | sed -n 's/.*"modelId":"\([^"]*\)".*/\1/p')
      printf '%s\n' "$model" >> "$ACP_MODEL_LOG"
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/prompt)
      printf '%s\n' "$line" >> "$ACP_PROMPT_LOG"
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      if [ -n "$ACP_TEST_FIRST_KIND" ]; then
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"%s","content":{"type":"text","text":%s}}}}\n' "$sid" "$ACP_TEST_FIRST_KIND" "$ACP_TEST_FIRST_TEXT"
        if [ "$ACP_TEST_SILENT" = 1 ]; then
          continue
        fi
        sleep 0.4
        if [ "$ACP_TEST_FIRST_KIND" = agent_thought_chunk ]; then
          printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"answer"}}}}\n' "$sid"
        fi
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
        continue
      fi
      if [ -n "$ACP_TEST_TOS_ERROR" ]; then
        if [ "$ACP_TEST_LICENSE_BANNER" = "1" ]; then
          printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"⚠ You do not have a valid license of this product."}}}}\n' "$sid"
        fi
        printf '{"jsonrpc":"2.0","id":%s,"error":%s}\n' "$id" "$ACP_TEST_TOS_ERROR"
        continue
      fi
      if [ "$ACP_TEST_DELAY_AFTER_THOUGHT" = "1" ]; then
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"planning"}}}}\n' "$sid"
        sleep 0.06
      fi
      if [ -n "$ACP_TEST_REPLY_JSON" ]; then
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%s}}}}\n' "$sid" "$ACP_TEST_REPLY_JSON"
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
        continue
      fi
      if [ "$ACP_TEST_LICENSE_BANNER" = "1" ]; then
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"%s"}}}}\n' "$sid" '\u00a0'
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"⚠ You do not have a valid license of this product."}}}}\n' "$sid"
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
        continue
      fi
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"**Thinking** it over"}}}}\n' "$sid"
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"acp ok (%s)"}}}}\n' "$sid" "$sid"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":4,"cachedReadTokens":5,"thoughtTokens":1}}}\n' "$id"
      ;;
    session/cancel)
      printf '%s\n' "$line" >> "$ACP_PROMPT_LOG"
      ;;
    session/close)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
`

func setupFakeACP(t *testing.T) (pluginConfig, string, string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("stub agy acp is a shell script")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	if err := os.WriteFile(bin, []byte(fakeACPAgy), 0o755); err != nil {
		t.Fatal(err)
	}
	pidLog := filepath.Join(dir, "pids.log")
	modelLog := filepath.Join(dir, "models.log")
	promptLog := filepath.Join(dir, "prompts.log")
	t.Setenv("ACP_PID_LOG", pidLog)
	t.Setenv("ACP_MODEL_LOG", modelLog)
	t.Setenv("ACP_PROMPT_LOG", promptLog)

	cfg := defaultConfig()
	cfg.BinaryPath = bin
	cfg.Mode = modeACP
	cfg.Workdir = dir
	resetACPQuiesceForTest()
	setConfig(cfg)
	t.Cleanup(func() {
		closeAllACP()
		resetACPQuiesceForTest()
		setConfig(defaultConfig())
	})
	return cfg, pidLog, modelLog, promptLog
}

func TestConfigModeParsingAndDefault(t *testing.T) {
	cfg, err := parsePluginConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != modePrint {
		t.Fatalf("default Mode = %q, want %q", cfg.Mode, modePrint)
	}
	cfg, err = parsePluginConfig([]byte("mode: acp\nconv_debug_file: ~/conv.jsonl\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != modeACP || !strings.HasSuffix(cfg.ConvDebugFile, "conv.jsonl") {
		t.Fatalf("parsed config = %+v", cfg)
	}
	if _, err := parsePluginConfig([]byte("mode: invalid\n")); err == nil {
		t.Fatal("expected error for invalid mode")
	}
}

func TestACPModelChoiceSupportsExtendedEfforts(t *testing.T) {
	models := acpModelSet{
		Bases: []acpModelOption{{ID: "gemini-4-hydrogen"}},
		Variants: []acpModelOption{
			{ID: "gemini-4-hydrogen-xhigh"},
			{ID: "gemini-4-hydrogen-max"},
		},
	}
	if got := acpModelChoice(agyOptions{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "xhigh"}, models); got != "gemini-4-hydrogen-xhigh" {
		t.Fatalf("got %q, want gemini-4-hydrogen-xhigh", got)
	}
	if got := acpModelChoice(agyOptions{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "max"}, models); got != "gemini-4-hydrogen-max" {
		t.Fatalf("got %q, want gemini-4-hydrogen-max", got)
	}
	if got := acpModelChoice(agyOptions{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "low"}, models); got != "gemini-4-hydrogen" {
		t.Fatalf("missing variant should fall back to base model, got %q", got)
	}
}

func TestExecuteStreamACPStreamsThoughtsAsReasoningContent(t *testing.T) {
	useTempModelCache(t)
	cfg, _, _, _ := setupFakeACP(t)
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "acp@example.com")

	prevEmit, prevClose := chatStreamEmitChunk, chatStreamClose
	t.Cleanup(func() { chatStreamEmitChunk, chatStreamClose = prevEmit, prevClose })
	var stream strings.Builder
	chatStreamEmitChunk = func(_ string, chunk []byte) error {
		stream.Write(chunk)
		return nil
	}
	var closeErr error
	chatStreamClose = func(_ string, err error) { closeErr = err }

	req := rpcExecutorRequest{
		StreamID:     "s-thoughts",
		Model:        "agy/gemini-4-hydrogen",
		AuthMetadata: map[string]any{"type": providerID, "home": acctHome},
		Payload:      []byte(`{"model":"agy/gemini-4-hydrogen","stream":true,"messages":[{"role":"user","content":"hello"}]}`),
	}
	cfg.AccountHome = acctHome
	executeStreamACP(req, cfg, agyOptions{NativeModel: "gemini-4-hydrogen"})
	if closeErr != nil {
		t.Fatalf("stream closed with error: %v", closeErr)
	}

	s := stream.String()
	thought := strings.Index(s, `"reasoning_content":"**Thinking** it over"`)
	reply := strings.Index(s, `"content":"acp ok (`)
	if thought < 0 || reply < thought || strings.Count(s, "Thinking") != 1 {
		t.Fatalf("want the thought as reasoning_content once, before the reply content; got %s", s)
	}
}

func TestACPFirstResponseTimeout(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "nonstream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			useTempModelCache(t)
			t.Setenv("ACP_TEST_FIRST_KIND", "agent_thought_chunk")
			t.Setenv("ACP_TEST_FIRST_TEXT", `" \t\u00a0"`)
			t.Setenv("ACP_TEST_SILENT", "1")
			base, _, _, log := setupFakeACP(t)
			cfg, err := parsePluginConfig([]byte("mode: acp\nacp_first_response_timeout: 150ms\n"))
			if err != nil {
				t.Fatal(err)
			}
			cfg.BinaryPath, cfg.Workdir, cfg.AccountHome = base.BinaryPath, base.Workdir, t.TempDir()
			signInAccount(t, cfg.AccountHome, "acp@example.com")
			prevEmit, prevClose, prevInterval := chatStreamEmitChunk, chatStreamClose, streamKeepaliveOverride
			t.Cleanup(func() {
				chatStreamEmitChunk, chatStreamClose, streamKeepaliveOverride = prevEmit, prevClose, prevInterval
			})
			streamKeepaliveOverride = 5 * time.Millisecond
			var payload bytes.Buffer
			chatStreamEmitChunk = func(_ string, b []byte) error { payload.Write(b); return nil }
			chatStreamClose = func(_ string, e error) { err = e }
			req := rpcExecutorRequest{StreamID: "silent", Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`)}
			start := time.Now()
			if stream {
				executeStreamACP(req, cfg, agyOptions{})
			} else {
				_, _, err = executeNonStreamACP(req, cfg, agyOptions{})
			}
			if err == nil || asPluginError(err).Code != "agy_timeout" || asPluginError(err).HTTPStatus != 504 || !asPluginError(err).Retryable || payload.Len() != 0 || time.Since(start) > 2*time.Second {
				t.Fatalf("error=%v bytes=%d elapsed=%v", err, payload.Len(), time.Since(start))
			}
			for deadline := time.Now().Add(time.Second); ; {
				raw, _ := os.ReadFile(log)
				if bytes.Count(raw, []byte(`"method":"session/prompt"`)) == 1 && bytes.Count(raw, []byte(`"method":"session/cancel"`)) == 1 && bytes.Count(raw, []byte(`"sessionId":"sess-1"`)) == 2 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("want one prompt and matching cancel: %s", raw)
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

func TestACPFirstResponseProgress(t *testing.T) {
	for _, tc := range []struct{ name, kind, text, want string }{
		{"thought", "agent_thought_chunk", "planning", `"reasoning_content":"planning"`},
		{"answer", "agent_message_chunk", "answer", `"content":"answer"`},
		{"tool", "agent_message_chunk", `<function_calls><invoke name="edit"><parameter name="change">{"text":"ok"}</parameter></invoke></function_calls>`, `"tool_calls":[`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempModelCache(t)
			text, _ := json.Marshal(tc.text)
			t.Setenv("ACP_TEST_FIRST_KIND", tc.kind)
			t.Setenv("ACP_TEST_FIRST_TEXT", string(text))
			cfg, _, _, _ := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "acp@example.com")
			cfg.ACPFirstResponseTimeout = 200 * time.Millisecond
			cfg.ACPDeferStreamStart = true
			req := rpcExecutorRequest{StreamID: "progress", Payload: []byte(`{"messages":[{"role":"user","content":"hello"}],"tools":[` + typedEditTool + `]}`)}
			opts := agyOptions{HasTools: true}
			result, _, err := executeNonStreamACP(req, cfg, opts)
			if err != nil || result.Response == "" {
				t.Fatalf("nonstream response=%q err=%v", result.Response, err)
			}
			prevEmit, prevClose, prevInterval := chatStreamEmitChunk, chatStreamClose, streamKeepaliveOverride
			t.Cleanup(func() {
				chatStreamEmitChunk, chatStreamClose, streamKeepaliveOverride = prevEmit, prevClose, prevInterval
			})
			streamKeepaliveOverride = 5 * time.Millisecond
			var payload strings.Builder
			chatStreamEmitChunk = func(_ string, b []byte) error { payload.Write(b); return nil }
			chatStreamClose = func(_ string, e error) { err = e }
			executeStreamACP(req, cfg, opts)
			before, _, found := strings.Cut(payload.String(), tc.want)
			if err != nil || !found || strings.Contains(before, `"content":""`) {
				t.Fatalf("stream=%s err=%v", payload.String(), err)
			}
		})
	}
}

func TestACPDeferredStreamStart(t *testing.T) {
	for _, tc := range []struct {
		name, reply, code string
		status            int
	}{
		{"capacity", "⚠ Our servers are experiencing high traffic right now, please try again in a minute. (UNAVAILABLE (code 503): No capacity available for model test on the server)", "agy_upstream_unavailable", 503},
		{"quota", "⚠ Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 30m.", "agy_rate_limit", 429},
		{"malformed", malformedEditCall, "invalid_tool_call", 502},
		{"text", "answer", "", 0},
		{"tool", `<function_calls><invoke name="edit"><parameter name="change">{"text":"ok"}</parameter></invoke></function_calls>`, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempModelCache(t)
			reply, _ := json.Marshal(tc.reply)
			t.Setenv("ACP_TEST_DELAY_AFTER_THOUGHT", "1")
			t.Setenv("ACP_TEST_REPLY_JSON", string(reply))
			cfg, _, _, _ := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "acp@example.com")
			cfg.ACPDeferStreamStart = true
			prevEmit, prevClose, prevInterval := chatStreamEmitChunk, chatStreamClose, streamKeepaliveOverride
			t.Cleanup(func() {
				chatStreamEmitChunk, chatStreamClose, streamKeepaliveOverride = prevEmit, prevClose, prevInterval
			})
			streamKeepaliveOverride = 5 * time.Millisecond
			var stream strings.Builder
			chatStreamEmitChunk = func(_ string, raw []byte) error { stream.Write(raw); return nil }
			var closeErr error
			chatStreamClose = func(_ string, err error) { closeErr = err }
			req := rpcExecutorRequest{StreamID: "deferred", Payload: []byte(`{"messages":[{"role":"user","content":"hello"}],"tools":[` + typedEditTool + `]}`)}
			executeStreamACP(req, cfg, agyOptions{HasTools: true})
			if tc.code != "" {
				pe := asPluginError(closeErr)
				if pe.Code != tc.code || pe.HTTPStatus != tc.status || stream.Len() != 0 {
					t.Fatalf("want %s/%d before any payload, got %s/%d after %d bytes", tc.code, tc.status, pe.Code, pe.HTTPStatus, stream.Len())
				}
				if tc.status == 429 && pe.RetryAfterSeconds != 1800 {
					t.Fatalf("lost quota reset: %+v", pe)
				}
				return
			}
			want := `"content":"answer"`
			if tc.name == "tool" {
				want = `"tool_calls":[`
			}
			text := stream.String()
			thought := `"reasoning_content":"planning"`
			before, _, _ := strings.Cut(text, thought)
			if closeErr != nil || strings.Count(text, thought) != 1 || strings.Count(text, want) != 1 || strings.Index(text, thought) > strings.Index(text, want) || strings.Contains(before, `"content":""`) {
				t.Fatalf("unexpected response: err=%v stream=%.400s", closeErr, text)
			}
		})
	}
}

func TestMalformedToolCallACP(t *testing.T) {
	useTempModelCache(t)
	reply, err := json.Marshal(malformedEditCall)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACP_TEST_REPLY_JSON", string(reply))
	cfg, _, _, _ := setupFakeACP(t)
	cfg.AccountHome = t.TempDir()
	signInAccount(t, cfg.AccountHome, "acp@example.com")
	req := rpcExecutorRequest{
		StreamID: "s-malformed-tool",
		Payload:  []byte(`{"messages":[{"role":"user","content":"edit this"}],"tools":[` + typedEditTool + `]}`),
	}
	opts := agyOptions{HasTools: true}
	if _, _, err := executeNonStreamACP(req, cfg, opts); err == nil || asPluginError(err).Code != "invalid_tool_call" {
		t.Fatalf("non-stream error = %v, want invalid_tool_call", err)
	}
	prevEmit, prevClose := chatStreamEmitChunk, chatStreamClose
	t.Cleanup(func() { chatStreamEmitChunk, chatStreamClose = prevEmit, prevClose })
	var stream strings.Builder
	chatStreamEmitChunk = func(_ string, raw []byte) error { stream.Write(raw); return nil }
	var closeErr error
	chatStreamClose = func(_ string, err error) { closeErr = err }
	executeStreamACP(req, cfg, opts)
	if closeErr == nil || asPluginError(closeErr).Code != "invalid_tool_call" || stream.Len() != 0 {
		t.Fatalf("expected only invalid_tool_call; got err=%v stream=%q", closeErr, stream.String())
	}
}

func TestExecuteStreamACPHoldsSplitUnicodeLicenseBanner(t *testing.T) {
	useTempModelCache(t)
	t.Setenv("ACP_TEST_LICENSE_BANNER", "1")
	cfg, _, _, _ := setupFakeACP(t)
	cfg.AutoDisableTOS = false
	setConfig(cfg)
	cfg.AccountHome = t.TempDir()
	signInAccount(t, cfg.AccountHome, "acp@example.com")

	prevEmit, prevClose := chatStreamEmitChunk, chatStreamClose
	t.Cleanup(func() { chatStreamEmitChunk, chatStreamClose = prevEmit, prevClose })
	var stream strings.Builder
	chatStreamEmitChunk = func(_ string, chunk []byte) error {
		stream.Write(chunk)
		return nil
	}
	var closeErr error
	chatStreamClose = func(_ string, err error) { closeErr = err }
	req := rpcExecutorRequest{
		StreamID:     "s-license-banner",
		Model:        "agy/gemini-4-hydrogen",
		AuthMetadata: map[string]any{"type": providerID, "home": cfg.AccountHome},
		Payload:      []byte(`{"model":"agy/gemini-4-hydrogen","stream":true,"messages":[{"role":"user","content":"hello"}]}`),
	}
	executeStreamACP(req, cfg, agyOptions{NativeModel: "gemini-4-hydrogen"})
	if closeErr == nil || asPluginError(closeErr).Code != "agy_license_unavailable" {
		t.Fatalf("stream close error = %v, want agy_license_unavailable", closeErr)
	}
	if stream.Len() != 0 {
		t.Fatalf("whitespace/banner was emitted as successful SSE: %q", stream.String())
	}
}

func TestACPResidentExecutionAndSessionReuse(t *testing.T) {
	useTempModelCache(t)
	cfg, pidLog, modelLog, promptLog := setupFakeACP(t)
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "acp@example.com")
	authMeta := map[string]any{"type": providerID, "home": acctHome}

	// Turn 1: starts one resident agy acp (shared by discovery + execution) and opens sess-1.
	req1 := rpcExecutorRequest{
		Model:        "agy/gemini-4-hydrogen:xhigh",
		AuthMetadata: authMeta,
		Payload:      []byte(`{"model":"agy/gemini-4-hydrogen:xhigh","messages":[{"role":"user","content":"hello"}]}`),
	}
	resp1, err := executeNonStream(req1)
	if err != nil {
		t.Fatalf("turn 1 failed: %v", err)
	}
	var body1 map[string]any
	if err := json.Unmarshal(resp1.Payload, &body1); err != nil {
		t.Fatal(err)
	}
	content1, _ := body1["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"].(string)
	if content1 != "acp ok (sess-2)" {
		t.Fatalf("unexpected turn 1 response: %s", resp1.Payload)
	}
	if _, exists := body1["conversation_id"]; exists {
		t.Fatalf("ACP response must not expose raw session ID as conversation_id: %s", resp1.Payload)
	}
	usage := body1["usage"].(map[string]any)
	// inputTokens(10) + cachedReadTokens(5) = 15 prompt_tokens
	if usage["prompt_tokens"] != float64(15) {
		t.Fatalf("prompt_tokens = %v, want 15", usage["prompt_tokens"])
	}

	// Turn 2: repeats turn 1's transcript -> reuses sess-2 on the same resident PID!
	req2 := rpcExecutorRequest{
		Model:        "agy/gemini-4-hydrogen:xhigh",
		AuthMetadata: authMeta,
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen:xhigh","messages":[
			{"role":"user","content":"hello"},
			{"role":"assistant","content":"` + content1 + `"},
			{"role":"user","content":"follow up"}
		]}`),
	}
	resp2, err := executeNonStream(req2)
	if err != nil {
		t.Fatalf("turn 2 failed: %v", err)
	}
	var body2 map[string]any
	_ = json.Unmarshal(resp2.Payload, &body2)
	if body2["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["content"] != content1 {
		t.Fatalf("expected %s reuse, got: %s", content1, resp2.Payload)
	}

	pidsRaw, _ := os.ReadFile(pidLog)
	if lines := strings.Fields(string(pidsRaw)); len(lines) != 1 {
		t.Fatalf("expected 1 resident process across turns, got %d (%v)", len(lines), lines)
	}
	modelsRaw, _ := os.ReadFile(modelLog)
	if !strings.Contains(string(modelsRaw), "gemini-4-hydrogen-xhigh") {
		t.Fatalf("expected xhigh model variant selected, got %q", string(modelsRaw))
	}
	levels := map[string][]string{}
	cfg.AccountHome = acctHome
	for _, m := range discoverModels(cfg) {
		levels[m.ID] = m.Thinking.Levels
	}
	if fmt.Sprint(levels["agy/gemini-4-hydrogen"]) != "[xhigh max]" || len(levels["agy/gemini-4-hydrogen-xhigh"]) != 0 {
		t.Fatalf("effort levels should come from the model's agy variants, got %v", levels)
	}
	promptsRaw, _ := os.ReadFile(promptLog)
	promptLines := strings.Split(strings.TrimSpace(string(promptsRaw)), "\n")
	if len(promptLines) != 2 {
		t.Fatalf("expected 2 prompts, got %d", len(promptLines))
	}
	if strings.Contains(promptLines[1], "hello") {
		t.Fatalf("reused session prompt should only send follow-up turn, got %s", promptLines[1])
	}
}

func TestUseACPFallsBackToPrintForConversationID(t *testing.T) {
	cfg := defaultConfig()
	cfg.Mode = modeACP
	if !useACP(cfg, agyOptions{}) {
		t.Fatal("expected ACP when mode=acp and no conversation_id")
	}
	if useACP(cfg, agyOptions{ConversationID: "agy.v1.abc"}) {
		t.Fatal("requests with conversation_id must stay on print mode")
	}
	if useACP(cfg, agyOptions{HasVideo: true}) {
		t.Fatal("video requests must stay on print mode")
	}
	cfg.Mode = modePrint
	if useACP(cfg, agyOptions{}) {
		t.Fatal("mode=print must not use ACP")
	}
}

func TestACPMediaRouting(t *testing.T) {
	for _, tc := range []struct {
		name, block string
		wantACP     bool
		resource    bool
	}{
		{"text", `{"type":"text","text":"plain"}`, true, false},
		{"image", `{"type":"image_url","image_url":{"url":"data:image/png;base64,AA=="}}`, true, false},
		{"audio", `{"type":"input_audio","input_audio":{"data":"UklGRgAAAABXQVZFZm10IA==","format":"wav"}}`, true, true},
		{"file", `{"type":"file","file":{"filename":"a.pdf","file_data":"JVBERg=="}}`, true, true},
		{"input_file", `{"type":"input_file","file":{"filename":"a.pdf","file_data":"JVBERg=="}}`, true, true},
		{"video_url", `{"type":"video_url","video_url":{"url":"data:video/mp4;base64,AA=="}}`, false, false},
		{"input_video", `{"type":"input_video","input_video":{"data":"AA=="}}`, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.Mode, cfg.Workdir = modeACP, t.TempDir()
			payload := []byte(`{"messages":[{"role":"user","content":[` + tc.block + `]}]}`)
			req := rpcExecutorRequest{Payload: payload}
			opts, _ := parseExecutionOptions(req, cfg)
			if useACP(cfg, opts) != tc.wantACP {
				t.Fatalf("useACP = %v, want %v", !tc.wantACP, tc.wantACP)
			}
			if tc.resource {
				chatReq, err := decodeChatRequest(payload)
				if err != nil {
					t.Fatal(err)
				}
				blocks, refs, err := buildACPBlocks(&acpPlan{cfg: cfg, opts: opts, chatReq: chatReq})
				defer releaseMediaRefs(refs)
				if err != nil || len(blocks) != 2 || blocks[1]["type"] != "resource_link" || len(refs) != 1 {
					t.Fatalf("expected a staged ACP resource_link: blocks=%v refs=%v err=%v", blocks, refs, err)
				}
			}
		})
	}
}

func TestACPMediaRoutingIgnoresHistoricalVideo(t *testing.T) {
	cfg := defaultConfig()
	cfg.Mode, cfg.Workdir = modeACP, t.TempDir()
	payload := []byte(`{"messages":[{"role":"user","content":[{"type":"video_url","video_url":{"url":"https://example.test/expired.mp4"}},{"type":"input_audio","input_audio":{"data":"UklGRgAAAABXQVZFZm10IA==","format":"wav"}},{"type":"file","file":{"filename":"a.pdf","file_data":"JVBERg=="}}]},{"role":"assistant","content":"reviewed"},{"role":"user","content":"follow-up"}]}`)
	opts, _ := parseExecutionOptions(rpcExecutorRequest{Payload: payload}, cfg)
	if !useACP(cfg, opts) {
		t.Error("an old video should not force print mode")
	}
	chatReq, err := decodeChatRequest(payload)
	if err != nil {
		t.Fatal(err)
	}
	var attachments []acpPromptBlock
	prompt, err := buildChatPromptWithAttachments(chatReq, "", cfg.Workdir, false, &attachments, nil)
	defer releaseMediaRefs(mediaPathsFromBlocks(attachments))
	// Inline audio and files are replayed so a fresh ACP session still sees them;
	// the remote video is not fetched again.
	if err != nil || len(attachments) != 2 {
		t.Fatalf("expected the inline historical audio and file to be replayed: err=%v attachments=%v", err, attachments)
	}
	for _, a := range attachments {
		if a["type"] != "resource_link" {
			t.Errorf("expected resource_link attachments, got %v", a)
		}
	}
	if !strings.Contains(prompt, "[Earlier video attachment not reloaded]") {
		t.Errorf("missing marker for historical remote video: %q", prompt)
	}
	for _, label := range []string{"audio", "file"} {
		if strings.Contains(prompt, "[Earlier "+label+" attachment not reloaded]") {
			t.Errorf("inline historical %s should be replayed, not marked: %q", label, prompt)
		}
	}
}

func TestACPHistoricalMediaReplay(t *testing.T) {
	previous := remoteFetchClientOverride
	remoteFetchClientOverride = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("historical remote media must not be fetched: %s", r.URL)
		return nil, errors.New("expired")
	})}
	t.Cleanup(func() { remoteFetchClientOverride = previous })
	workdir := t.TempDir()
	cases := []struct {
		name, content, marker string
		attachments           int
	}{
		{"audio", `[{"type":"text","text":"listen"},{"type":"input_audio","input_audio":{"data":"UklGRgAAAABXQVZFZm10IA==","format":"wav"}}]`, "", 1},
		{"audio data URL", `[{"type":"input_audio","input_audio":{"data":"data:audio/wav;base64,UklGRgAAAABXQVZFZm10IA==","format":"wav"}}]`, "", 1},
		{"file data", `[{"type":"file","file":{"filename":"a.pdf","file_data":"JVBERg=="}}]`, "", 1},
		{"remote file", `[{"type":"file","file":{"filename":"a.pdf","file_url":"https://example.test/a.pdf"}}]`, "[Earlier file attachment not reloaded]", 0},
		{"remote video", `[{"type":"input_video","input_video":{"url":"HTTPS://example.test/v.mp4"}}]`, "[Earlier video attachment not reloaded]", 0},
		{"bad audio", `[{"type":"input_audio","input_audio":{"data":"!!not base64!!","format":"wav"}}]`, "[Earlier audio attachment not reloaded]", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := chatCompletionRequest{Messages: []chatMessage{
				{Role: "user", Content: json.RawMessage(tc.content)},
				{Role: "assistant", Content: json.RawMessage(`"noted"`)},
				{Role: "user", Content: json.RawMessage(`"what was it?"`)},
			}}
			var attachments []acpPromptBlock
			prompt, err := buildChatPromptWithAttachments(req, "", workdir, false, &attachments, nil)
			defer releaseMediaRefs(mediaPathsFromBlocks(attachments))
			if err != nil || len(attachments) != tc.attachments {
				t.Fatalf("err=%v attachments=%v", err, attachments)
			}
			if tc.marker != "" && !strings.Contains(prompt, tc.marker) {
				t.Errorf("missing %q: %q", tc.marker, prompt)
			}
			if tc.marker == "" && !strings.Contains(prompt, "[Attached ") {
				t.Errorf("replayed attachment not labelled: %q", prompt)
			}
		})
	}
}

func TestPrintModeSkipsHistoricalInlineMedia(t *testing.T) {
	req := chatCompletionRequest{Messages: []chatMessage{
		{Role: "user", Content: json.RawMessage(`[{"type":"input_audio","input_audio":{"data":"UklGRgAAAABXQVZFZm10IA==","format":"wav"}}]`)},
		{Role: "assistant", Content: json.RawMessage(`"noted"`)},
		{Role: "user", Content: json.RawMessage(`"what was it?"`)},
	}}
	prompt, refs, err := buildChatPromptTracked(req, "", t.TempDir())
	defer releaseMediaRefs(refs)
	if err != nil || len(refs) != 0 || !strings.Contains(prompt, "[Earlier audio attachment not reloaded]") {
		t.Fatalf("print mode should keep skipping historical media: err=%v refs=%v prompt=%q", err, refs, prompt)
	}
}

func TestACPMediaRoutingIgnoresUnresolvedFileID(t *testing.T) {
	cfg := defaultConfig()
	cfg.Mode, cfg.Workdir = modeACP, t.TempDir()
	payload := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"keep this"},{"type":"input_file","file_id":"f1"},{"type":"file","file":{"filename":"a.pdf","file_data":"JVBERg=="}}]}]}`)
	opts, _ := parseExecutionOptions(rpcExecutorRequest{Payload: payload}, cfg)
	if !useACP(cfg, opts) {
		t.Fatal("file_id must not force print mode")
	}
	chatReq, err := decodeChatRequest(payload)
	if err != nil {
		t.Fatal(err)
	}
	blocks, refs, err := buildACPBlocks(&acpPlan{cfg: cfg, opts: opts, chatReq: chatReq})
	defer releaseMediaRefs(refs)
	if err != nil || len(blocks) != 2 || !strings.Contains(fmt.Sprint(blocks[0]["text"]), "keep this") || blocks[1]["type"] != "resource_link" || len(refs) != 1 {
		t.Fatalf("expected text and one usable file: blocks=%v refs=%v err=%v", blocks, refs, err)
	}
}

func TestACPFollowUpPromptGuardsSlashCommands(t *testing.T) {
	msg := []chatMessage{{Role: "user", Content: json.RawMessage(`"/usage"`)}}
	out, err := buildFollowUpPrompt(msg, false, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if startsWithSlash(out) {
		t.Fatalf("slash-command follow-up must be wrapped, got %q", out)
	}
	if !strings.Contains(out, "--- message role=user ---") || !strings.Contains(out, "/usage") {
		t.Fatalf("unexpected wrapped follow-up: %q", out)
	}

	normal := []chatMessage{{Role: "user", Content: json.RawMessage(`"normal question"`)}}
	out2, err := buildFollowUpPrompt(normal, false, "", nil)
	if err != nil || out2 != "normal question" {
		t.Fatalf("normal follow-up = %q, %v", out2, err)
	}
}

func TestACPQuiesceAndShutdown(t *testing.T) {
	_, pidLog, _, _ := setupFakeACP(t)
	c, err := acquireACP(currentConfig())
	if err != nil {
		t.Fatal(err)
	}
	if !c.alive() {
		t.Fatal("resident should be alive")
	}
	if _, err := os.Stat(pidLog); err != nil {
		t.Fatal(err)
	}
	if _, err := handleMethod(methodPluginShutdown, nil); err != nil {
		t.Fatal(err)
	}
	if c.alive() {
		t.Fatal("plugin.shutdown must close resident")
	}
	if err := beginACPWork(); err == nil {
		t.Fatal("expected ACP work to be rejected after quiesce/shutdown")
	}
}

func TestACPRetiresDisabledAndLastAccountWithoutKillingBusyTurns(t *testing.T) {
	env := newDiscoveryEnv(t)
	a := env.account(t, "acct-a", true)
	b := env.account(t, "acct-b", true)
	env.authFile(t, "a.json", `{"type":"agy","home":"`+a+`"}`)
	env.authFile(t, "b.json", `{"type":"agy","home":"`+b+`"}`)
	mustForAuth(t, "a", a)
	mustForAuth(t, "b", b)

	fakeRes := func(home string) *acpClient {
		return &acpClient{key: "fake:" + home, home: home, cmd: &exec.Cmd{}, in: nopWriteCloser{}, dead: make(chan struct{})}
	}
	residentA, residentB := fakeRes(a), fakeRes(b)
	residentB.busy.Store(1)
	acpPool.Lock()
	acpPool.clients = map[string]*acpClient{residentA.key: residentA, residentB.key: residentB}
	acpPool.Unlock()
	t.Cleanup(func() {
		acpPool.Lock()
		acpPool.clients = map[string]*acpClient{}
		acpPool.Unlock()
	})

	env.authFile(t, "b.json", `{"type":"agy","disabled":true,"home":"`+b+`"}`)
	reconcileAccounts()

	time.Sleep(150 * time.Millisecond)
	if !residentB.alive() {
		t.Fatal("busy resident was killed mid-turn")
	}
	if !residentA.alive() {
		t.Fatal("enabled resident was closed")
	}
	residentB.busy.Store(0)
	deadline := time.Now().Add(3 * time.Second)
	for residentB.alive() && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if residentB.alive() {
		t.Fatal("idle disabled resident was not closed")
	}

	// Disable the last remaining account: residentA must also be retired.
	env.authFile(t, "a.json", `{"type":"agy","disabled":true,"home":"`+a+`"}`)
	reconcileAccounts()
	deadline = time.Now().Add(3 * time.Second)
	for residentA.alive() && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if residentA.alive() {
		t.Fatal("last disabled account resident was not retired")
	}
}

func TestACPPermissionRequestDenialAndAllow(t *testing.T) {
	var buf bytes.Buffer
	denyClient := &acpClient{in: nopWriteCloserBuf{&buf}, skipPermissions: false}
	denyClient.answerAgentRequest(acpMessage{
		ID:     json.RawMessage("1"),
		Method: "session/request_permission",
		Params: json.RawMessage(`{"options":[{"optionId":"allow-once","kind":"allow_once"}]}`),
	})
	if !strings.Contains(buf.String(), `"outcome":"cancelled"`) {
		t.Fatalf("expected cancelled permission outcome, got %s", buf.String())
	}

	buf.Reset()
	allowClient := &acpClient{in: nopWriteCloserBuf{&buf}, skipPermissions: true}
	allowClient.answerAgentRequest(acpMessage{
		ID:     json.RawMessage("2"),
		Method: "session/request_permission",
		Params: json.RawMessage(`{"options":[{"optionId":"allow-once","kind":"allow_once"}]}`),
	})
	if !strings.Contains(buf.String(), `"optionId":"allow-once"`) {
		t.Fatalf("expected selected allow option, got %s", buf.String())
	}
}

type nopWriteCloser struct{}

func (nopWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (nopWriteCloser) Close() error                { return nil }

type nopWriteCloserBuf struct{ *bytes.Buffer }

func (nopWriteCloserBuf) Close() error { return nil }

func TestSSRFBlocksLoopbackAndPrivateURLs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("secret"))
	}))
	defer srv.Close()

	if _, err := acpImageBlock(srv.URL + "/img.png"); err == nil {
		t.Fatal("expected loopback httptest URL to be blocked by SSRF check")
	}
	for _, blocked := range []string{
		"http://example.com/cleartext.png",
		"http://169.254.169.254/latest/meta-data/",
		"https://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/internal.png",
		"http://192.168.1.1/router.png",
		"http://localhost/local.png",
		"http://[::1]/v6.png",
		"https://user:secret@example.com/private.png",
		"file:///etc/passwd",
	} {
		if _, err := acpImageBlock(blocked); err == nil {
			t.Errorf("expected %q to be blocked", blocked)
		}
	}
	if !isDisallowedIP(net.ParseIP("100.64.0.1")) {
		t.Fatal("expected CGNAT IP to be disallowed")
	}

	// Verify CheckRedirect strips Referer before forwarding to a redirect target and blocks HTTP downgrade.
	client := newSSRFSafeHTTPClient()
	redirectReq, _ := http.NewRequest(http.MethodGet, "https://cdn.example.com/target.png", nil)
	redirectReq.Header.Set("Referer", "https://signed.example.com/secret?token=abc")
	prevReq, _ := http.NewRequest(http.MethodGet, "https://signed.example.com/secret?token=abc", nil)
	if err := client.CheckRedirect(redirectReq, []*http.Request{prevReq}); err != nil {
		t.Fatalf("valid public redirect failed: %v", err)
	}
	if got := redirectReq.Header.Get("Referer"); got != "" {
		t.Fatalf("expected Referer to be stripped on redirect, got %q", got)
	}
	httpRedirectReq, _ := http.NewRequest(http.MethodGet, "http://cdn.example.com/downgrade.png", nil)
	if err := client.CheckRedirect(httpRedirectReq, []*http.Request{prevReq}); err == nil {
		t.Fatal("expected redirect to HTTP URL to be rejected")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRemoteAttachmentFetchValidPublicHost(t *testing.T) {
	prev := remoteFetchClientOverride
	remoteFetchClientOverride = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/png"}},
				Body:       io.NopCloser(strings.NewReader("png-bytes")),
			}, nil
		}),
	}
	t.Cleanup(func() { remoteFetchClientOverride = prev })

	block, err := acpImageBlock("https://example.com/diagram.png")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if block["type"] != "image" || block["mimeType"] != "image/png" {
		t.Fatalf("unexpected block: %+v", block)
	}
}

func TestACPMediaSniffingAndStaging(t *testing.T) {
	workdir := t.TempDir()
	keep := map[string]bool{}
	t.Cleanup(func() {
		var paths []string
		for p := range keep {
			paths = append(paths, p)
		}
		releaseMediaRefs(paths)
	})

	// PCM16 wraps as WAV; m4a labeled as mp3 sniffs as audio/mp4.
	pcmBlock, label, err := acpMediaBlock(map[string]any{
		"type":        "input_audio",
		"input_audio": map[string]any{"data": base64.StdEncoding.EncodeToString([]byte{1, 2, 3, 4}), "format": "pcm16"},
	}, workdir, keep)
	if err != nil || label != "audio" || pcmBlock["mimeType"] != "audio/wav" {
		t.Fatalf("pcm16: block=%+v label=%q err=%v", pcmBlock, label, err)
	}
	wavPath := strings.TrimPrefix(pcmBlock["uri"].(string), "file://")
	wavBytes, err := os.ReadFile(wavPath)
	if err != nil || !bytes.HasPrefix(wavBytes, []byte("RIFF")) {
		t.Fatalf("staged WAV missing RIFF header: %v", err)
	}

	m4aHeader := append([]byte{0, 0, 0, 24}, []byte("ftypM4A ")...)
	m4aBlock, _, err := acpMediaBlock(map[string]any{
		"type":        "input_audio",
		"input_audio": map[string]any{"data": base64.StdEncoding.EncodeToString(m4aHeader), "format": "mp3"},
	}, workdir, keep)
	if err != nil || m4aBlock["mimeType"] != "audio/mp4" {
		t.Fatalf("m4a sniff failed: block=%+v err=%v", m4aBlock, err)
	}

	pdfBlock, label, err := acpMediaBlock(map[string]any{
		"type": "file",
		"file": map[string]any{"filename": "doc.pdf", "file_data": base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\n"))},
	}, workdir, keep)
	if err != nil || label != "file" || pdfBlock["mimeType"] != "application/pdf" {
		t.Fatalf("pdf: block=%+v label=%q err=%v", pdfBlock, label, err)
	}
}

func TestACPMediaCacheEviction(t *testing.T) {
	dir := t.TempDir()
	mediaDir := filepath.Join(dir, acpMediaDir)
	if err := os.MkdirAll(mediaDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Expired file (> TTL) and stale staging media-*.tmp file are evicted when staging a new file.
	expired := filepath.Join(mediaDir, "old.pdf")
	staleTmp := filepath.Join(mediaDir, "media-orphan.tmp")
	finalTmp := filepath.Join(mediaDir, "payload.tmp")
	_ = os.WriteFile(expired, []byte("old"), 0o600)
	_ = os.WriteFile(staleTmp, []byte("tmp"), 0o600)
	_ = os.WriteFile(finalTmp, []byte("final-tmp"), 0o600)
	oldTime := time.Now().Add(-acpMediaCacheTTL - time.Hour)
	_ = os.Chtimes(expired, oldTime, oldTime)
	_ = os.Chtimes(staleTmp, oldTime, oldTime)
	recentOld := time.Now().Add(-time.Hour)
	_ = os.Chtimes(finalTmp, recentOld, recentOld)

	// Create acpMediaCacheMaxFiles extra files so count eviction triggers too.
	for i := 0; i < acpMediaCacheMaxFiles+2; i++ {
		p := filepath.Join(mediaDir, fmt.Sprintf("extra-%03d.bin", i))
		_ = os.WriteFile(p, []byte("x"), 0o600)
		ts := time.Now().Add(-time.Duration(i+1) * time.Second)
		_ = os.Chtimes(p, ts, ts)
	}

	kept, err := stageMedia([]byte("%PDF-1.7\nfresh"), "application/pdf", "fresh.pdf", dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseMediaRefs([]string{kept})
	if _, err := os.Stat(kept); err != nil {
		t.Fatalf("kept file missing: %v", err)
	}
	if _, err := os.Stat(expired); !os.IsNotExist(err) {
		t.Fatal("expired file was not evicted")
	}
	if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
		t.Fatal("stale media-*.tmp file was not evicted")
	}
	if _, err := os.Stat(finalTmp); !os.IsNotExist(err) {
		t.Fatal("oldest non-staging .tmp file should be counted and evicted cleanly")
	}
	entries, _ := os.ReadDir(mediaDir)
	if len(entries) > acpMediaCacheMaxFiles {
		t.Fatalf("expected <= %d files after eviction, got %d", acpMediaCacheMaxFiles, len(entries))
	}
}

func TestACPPlanSessionReuseSkipsHistoricalAttachmentFetch(t *testing.T) {
	setupFakeACP(t)
	cfg := currentConfig()
	opts := agyOptions{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "xhigh"}

	turn1Payload := []byte(`{"model":"agy/gemini-4-hydrogen:xhigh","messages":[
		{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://expired.example.com/gone.png"}}]}
	]}`)
	chat1, err := decodeChatRequest(turn1Payload)
	if err != nil {
		t.Fatal(err)
	}
	fakeClient := &acpClient{dead: make(chan struct{})}
	plan1 := &acpPlan{scope: convScope(cfg, opts), tools: chat1.Tools, messages: chat1.Messages, chatReq: chat1, opts: opts, cfg: cfg}
	plan1.retainConv(&acpConv{client: fakeClient, sessionID: "sess-hist"}, "saw it", nil, false)
	t.Cleanup(dropAllConvs)

	// Subsequent turn includes the old expired URL in history: planACP must hit reuse without fetching it.
	prev := remoteFetchClientOverride
	remoteFetchClientOverride = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("unexpected historical fetch for %s", r.URL.String())
		}),
	}
	t.Cleanup(func() { remoteFetchClientOverride = prev })

	turn2Req := rpcExecutorRequest{
		Model: "agy/gemini-4-hydrogen:xhigh",
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen:xhigh","messages":[
			{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://expired.example.com/gone.png"}}]},
			{"role":"assistant","content":"saw it"},
			{"role":"user","content":"follow up"}
		]}`),
	}
	plan2, err := planACP(turn2Req, opts, cfg)
	if err != nil {
		t.Fatalf("planACP failed on cached session with expired historical URL: %v", err)
	}
	if plan2.reuse == nil || plan2.reuse.sessionID != "sess-hist" {
		t.Fatalf("expected retained session reuse, got %+v", plan2.reuse)
	}
}

func TestACPResolveSessionWorkdirAndSetModelErrorClassification(t *testing.T) {
	wd := resolveSessionWorkdir("")
	if !filepath.IsAbs(wd) {
		t.Fatalf("resolveSessionWorkdir(\"\") = %q, want absolute path", wd)
	}
	if !isACPModelRejection(&acpRPCError{Code: -32602, Message: "invalid params"}) {
		t.Fatal("expected -32602 to classify as model rejection")
	}
	if isACPModelRejection(&acpRPCError{Code: -32601, Message: "method not found"}) {
		t.Fatal("-32601 method not found must not classify as model_not_found")
	}
	if isACPModelRejection(&acpRPCError{Code: -32603, Message: "rate limit exceeded"}) {
		t.Fatal("-32603 rate limit must not classify as model_not_found")
	}
}

func TestACPFollowUpMediaFailureKeepsRetainedSessionAndWorkdirScope(t *testing.T) {
	setupFakeACP(t)
	cfgA := currentConfig()
	cfgA.Workdir = t.TempDir()
	cfgB := cfgA
	cfgB.Workdir = t.TempDir()
	opts := agyOptions{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "xhigh"}

	if convScope(cfgA, opts) == convScope(cfgB, opts) {
		t.Fatal("expected convScope to isolate conversations across different workdirs")
	}

	turn1Payload := []byte(`{"model":"agy/gemini-4-hydrogen:xhigh","messages":[
		{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://expired.example.com/gone.png"}}]}
	]}`)
	chat1, err := decodeChatRequest(turn1Payload)
	if err != nil {
		t.Fatal(err)
	}
	var closeBuf bytes.Buffer
	fakeClient := &acpClient{dead: make(chan struct{}), in: nopWriteCloserBuf{&closeBuf}}
	plan1 := &acpPlan{scope: convScope(cfgA, opts), tools: chat1.Tools, messages: chat1.Messages, chatReq: chat1, opts: opts, cfg: cfgA}
	plan1.retainConv(&acpConv{client: fakeClient, sessionID: "sess-retain"}, "saw it", nil, false)
	t.Cleanup(dropAllConvs)

	// Under cfgB (different workdir), lookup must miss.
	turn2DifferentWorkdir := rpcExecutorRequest{
		Model: "agy/gemini-4-hydrogen:xhigh",
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen:xhigh","messages":[
			{"role":"user","content":"look"},
			{"role":"assistant","content":"saw it"},
			{"role":"user","content":"follow up"}
		]}`),
	}
	if p, err := planACP(turn2DifferentWorkdir, opts, cfgB); err != nil || p.reuse != nil {
		t.Fatalf("expected workdir miss without reuse, got p=%+v err=%v", p, err)
	}

	// Follow-up media fetch fails (503) under cfgA: must NOT close sess-retain or re-fetch expired historical URL.
	prev := remoteFetchClientOverride
	allowFollowUp := false
	remoteFetchClientOverride = &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if strings.Contains(r.URL.Host, "expired.example.com") {
				return nil, fmt.Errorf("unexpected historical fetch for %s", r.URL.String())
			}
			if !allowFollowUp {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("unavailable")),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/png"}},
				Body:       io.NopCloser(strings.NewReader("ok-img")),
			}, nil
		}),
	}
	t.Cleanup(func() { remoteFetchClientOverride = prev })

	turn2Req := rpcExecutorRequest{
		Model: "agy/gemini-4-hydrogen:xhigh",
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen:xhigh","messages":[
			{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"https://expired.example.com/gone.png"}}]},
			{"role":"assistant","content":"saw it"},
			{"role":"user","content":[{"type":"text","text":"now this"},{"type":"image_url","image_url":{"url":"https://cdn.example.com/new.png"}}]}
		]}`),
	}
	if _, err := planACP(turn2Req, opts, cfgA); err == nil {
		t.Fatal("expected follow-up attachment failure")
	}
	if closeBuf.Len() != 0 {
		t.Fatalf("retained session must stay open on follow-up failure, got close write: %q", closeBuf.String())
	}

	// Subsequent retry when attachment becomes available must still reuse sess-retain.
	allowFollowUp = true
	plan2, err := planACP(turn2Req, opts, cfgA)
	if err != nil {
		t.Fatalf("expected retry to succeed: %v", err)
	}
	if plan2.reuse == nil || plan2.reuse.sessionID != "sess-retain" {
		t.Fatalf("expected retained session sess-retain on retry, got %+v", plan2.reuse)
	}
}

func TestACPMessageContentReleasesEarlierMediaOnInvalidBlockTypeAndVideoStringURL(t *testing.T) {
	workdir := t.TempDir()
	keep := map[string]bool{}
	videoBlock, label, err := acpMediaBlock(map[string]any{
		"type":      "input_video",
		"video_url": "data:video/mp4;base64," + base64.StdEncoding.EncodeToString([]byte{0, 0, 0, 24, 'f', 't', 'y', 'p', 'm', 'p', '4', '2'}),
	}, workdir, keep)
	if err != nil || label != "video" || videoBlock["type"] != "resource_link" {
		t.Fatalf("expected string video_url to stage as resource_link, got block=%+v label=%q err=%v", videoBlock, label, err)
	}
	releaseMediaRefs(mediaPathsFromBlocks([]acpPromptBlock{videoBlock}))

	// Invalid content in message 2 must release media staged in message 1.
	msgs := []chatMessage{
		{Role: "user", Content: json.RawMessage(fmt.Sprintf(`[{"type":"input_audio","input_audio":{"data":%q,"format":"wav"}}]`, base64.StdEncoding.EncodeToString([]byte("RIFF\x00\x00\x00\x00WAVEfmt "))))},
		{Role: "user", Content: json.RawMessage(`{"unexpected":"object"}`)},
	}
	var attachments []acpPromptBlock
	_, err = buildFollowUpPrompt(msgs, false, workdir, &attachments)
	if err == nil {
		t.Fatal("expected error for object content")
	}
	mediaCacheMu.Lock()
	refs := len(activeMediaRef)
	mediaCacheMu.Unlock()
	if refs != 0 {
		t.Fatalf("expected all active media refs released on error, got %d remaining", refs)
	}
}

func TestACPProtectedMediaCountLimitAndWriteCancellationAndTempShutdown(t *testing.T) {
	dir := t.TempDir()
	requestKeep := map[string]bool{}
	t.Cleanup(func() {
		var paths []string
		for p := range requestKeep {
			paths = append(paths, p)
		}
		releaseMediaRefs(paths)
	})
	for i := 0; i < acpMediaCacheMaxFiles; i++ {
		p, err := stageMedia([]byte(fmt.Sprintf("file-%d", i)), "text/plain", fmt.Sprintf("f-%d.txt", i), dir, requestKeep)
		if err != nil {
			t.Fatalf("unexpected error staging file %d: %v", i, err)
		}
		requestKeep[p] = true
	}
	_, err := stageMedia([]byte("overflow-file"), "text/plain", "overflow.txt", dir, requestKeep)
	var pe *pluginError
	if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 RequestEntityTooLarge for >acpMediaCacheMaxFiles protected files, got %v", err)
	}

	// Pre-enqueue ctx cancellation must NOT shut down the resident client.
	client := &acpClient{
		writeCh:  make(chan acpWriteReq),
		pending:  map[int64]chan acpReply{},
		sessions: map[string]*acpSink{},
		dead:     make(chan struct{}),
		in:       nopWriteCloser{},
		cmd:      &exec.Cmd{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := client.call(ctx, "session/prompt", map[string]any{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if !client.alive() {
		t.Fatal("client must stay alive when ctx expires before enqueue")
	}

	// Temporary discovery clients tracked in acpPool.temps must be closed by retireAllACP.
	resetACPQuiesceForTest()
	t.Cleanup(resetACPQuiesceForTest)
	temp := &acpClient{
		dead: make(chan struct{}),
		in:   nopWriteCloser{},
		cmd:  &exec.Cmd{},
	}
	acpPool.Lock()
	acpPool.temps[temp] = struct{}{}
	acpPool.Unlock()
	retireAllACP()
	if temp.alive() {
		t.Fatal("expected retireAllACP to shut down tracked temporary discovery client")
	}
}

func TestACPMaxPromptActionErrorReturns413AndRestoresSession(t *testing.T) {
	setConfig(pluginConfig{BinaryPath: "agy", Mode: modeACP, MaxPromptBytes: 20000, MaxPromptAction: promptActionError})
	t.Cleanup(func() {
		dropAllConvs()
		setConfig(defaultConfig())
	})
	cfg := currentConfig()
	opts := agyOptions{NativeModel: "gemini-4-hydrogen"}

	// 1. Fresh request exceeding MaxPromptBytes rejects with 413 request_scoped.
	blob := strings.Repeat("x", 30000)
	fullReq := rpcExecutorRequest{
		Model:   "agy/gemini-4-hydrogen",
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":"` + blob + `"}]}`),
	}
	_, err := planACP(fullReq, opts, cfg)
	var pe *pluginError
	if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusRequestEntityTooLarge || pe.Code != errorCodeRequestScoped {
		t.Fatalf("expected 413 %s for oversized ACP full prompt, got %v", errorCodeRequestScoped, err)
	}

	// 2. Reused session with oversized follow-up restores the session and rejects with 413.
	priorMsgs := []chatMessage{
		{Role: "user", Content: json.RawMessage(`"hi"`)},
		{Role: "assistant", Content: json.RawMessage(`"hello"`)},
	}
	client := &acpClient{
		dead: make(chan struct{}),
		in:   nopWriteCloser{},
		cmd:  &exec.Cmd{},
	}
	key := convKey(convScope(cfg, opts), nil, priorMsgs)
	putConv(key, &acpConv{client: client, sessionID: "sess-1"})

	followReq := rpcExecutorRequest{
		Model:   "agy/gemini-4-hydrogen",
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"},{"role":"user","content":"` + blob + `"}]}`),
	}
	_, err = planACP(followReq, opts, cfg)
	if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusRequestEntityTooLarge || pe.Code != errorCodeRequestScoped {
		t.Fatalf("expected 413 %s for oversized ACP follow-up, got %v", errorCodeRequestScoped, err)
	}
	if restored := takeConv(key); restored == nil || restored.sessionID != "sess-1" {
		t.Fatalf("expected cached ACP session to be restored after 413 error, got %+v", restored)
	}
}

func TestACPStagesOversizedFullPrompt(t *testing.T) {
	useTempStagingDir(t)
	setConfig(pluginConfig{BinaryPath: "agy", Mode: modeACP, MaxPromptBytes: 20000, MaxPromptAction: promptActionStage})
	t.Cleanup(func() {
		dropAllConvs()
		setConfig(defaultConfig())
	})
	cfg := currentConfig()
	opts := agyOptions{NativeModel: "gemini-4-hydrogen"}
	blob := strings.Repeat("x", 30000)
	req := rpcExecutorRequest{
		Model:   "agy/gemini-4-hydrogen",
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":"` + blob + ` END-OF-REQUEST"}]}`),
	}

	plan, err := planACP(req, opts, cfg)
	if err != nil {
		t.Fatalf("oversized ACP prompt should be staged, got %v", err)
	}
	handoff, _ := plan.full[0]["text"].(string)
	if len(plan.full) != 1 || len(handoff) > 4096 || strings.Contains(handoff, blob) {
		t.Fatalf("expected one short handoff block, got %d blocks and %d bytes", len(plan.full), len(handoff))
	}
	staged, err := os.ReadFile(stagedPathFromHandoff(t, handoff))
	if err != nil {
		t.Fatalf("staged file missing: %v", err)
	}
	// agy cuts inline input from the tail, so the end of the request is what staging must preserve.
	if !strings.HasPrefix(string(staged), bridgePreamble(true, false, false)) || !strings.HasSuffix(strings.TrimSpace(string(staged)), "END-OF-REQUEST") {
		t.Fatalf("staged file must carry the staged read policy and the whole request, got %d bytes", len(staged))
	}
	if plan.stagedBytes != len(staged) {
		t.Fatalf("stagedBytes = %d, file size = %d", plan.stagedBytes, len(staged))
	}
	plan.release()
	if entries, _ := os.ReadDir(promptStagingDir()); len(entries) != 0 {
		t.Fatalf("staging root not empty after release: %v", entries)
	}

	cfg.MaxPromptBytes = 0
	inline, err := planACP(req, opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if text, _ := inline.full[0]["text"].(string); !strings.Contains(text, blob) || inline.stagedBytes != 0 {
		t.Fatalf("max_prompt_bytes=0 must keep the ACP prompt inline, staged=%d", inline.stagedBytes)
	}
}

func TestACPStagesOversizedFollowUpOnReusedSession(t *testing.T) {
	useTempStagingDir(t)
	setConfig(pluginConfig{BinaryPath: "agy", Mode: modeACP, MaxPromptBytes: 20000, MaxPromptAction: promptActionStage})
	t.Cleanup(func() {
		dropAllConvs()
		setConfig(defaultConfig())
	})
	cfg := currentConfig()
	opts := agyOptions{NativeModel: "gemini-4-hydrogen", HasTools: true}
	priorMsgs := []chatMessage{
		{Role: "user", Content: json.RawMessage(`"earlier question"`)},
		{Role: "assistant", Content: json.RawMessage(`"earlier answer"`)},
	}
	client := &acpClient{
		dead: make(chan struct{}),
		in:   nopWriteCloser{},
		cmd:  &exec.Cmd{},
	}
	blob := strings.Repeat("y", 30000)
	req := rpcExecutorRequest{
		Model:   "agy/gemini-4-hydrogen",
		Payload: []byte(`{"model":"agy/gemini-4-hydrogen","tools":[{"type":"function","function":{"name":"sample"}}],"messages":[{"role":"user","content":"earlier question"},{"role":"assistant","content":"earlier answer"},{"role":"user","content":"` + blob + `"}]}`),
	}
	putConv(convKey(convScope(cfg, opts), declaredTools(req.Payload), priorMsgs), &acpConv{client: client, sessionID: "sess-1"})
	plan, err := planACP(req, opts, cfg)
	if err != nil {
		t.Fatalf("oversized ACP follow-up should be staged, got %v", err)
	}
	if plan.reuse == nil || plan.reuse.sessionID != "sess-1" {
		t.Fatalf("oversized follow-up must keep the reused session, got %+v", plan.reuse)
	}
	handoff, _ := plan.follow[0]["text"].(string)
	if !strings.Contains(handoff, "<function_calls>") || strings.Contains(handoff, "tool_calls JSON") {
		t.Fatalf("staged follow-up must advertise the current tool format, got %q", handoff)
	}
	staged, err := os.ReadFile(stagedPathFromHandoff(t, handoff))
	if err != nil {
		t.Fatalf("staged file missing: %v", err)
	}
	if len(handoff) > 4096 || !strings.Contains(string(staged), blob) || strings.Contains(string(staged), "earlier question") {
		t.Fatalf("follow-up file must hold only the new messages, got handoff=%d staged=%d bytes", len(handoff), len(staged))
	}
	plan.release()
	if entries, _ := os.ReadDir(promptStagingDir()); len(entries) != 0 {
		t.Fatalf("staging root not empty after release: %v", entries)
	}
}

func TestACPStagedPromptReachesAgyAsHandoffAndIsRemoved(t *testing.T) {
	useTempModelCache(t)
	useTempStagingDir(t)
	cfg, _, _, promptLog := setupFakeACP(t)
	cfg.MaxPromptBytes = 20000
	setConfig(cfg)
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "acp@example.com")

	blob := strings.Repeat("z", 30000)
	resp, err := executeNonStream(rpcExecutorRequest{
		Model:        "agy/gemini-4-hydrogen:xhigh",
		AuthMetadata: map[string]any{"type": providerID, "home": acctHome},
		Payload:      []byte(`{"model":"agy/gemini-4-hydrogen:xhigh","messages":[{"role":"user","content":"` + blob + `"}]}`),
	})
	if err != nil {
		t.Fatalf("staged ACP turn failed: %v", err)
	}
	if resp.Headers.Get(promptStagedHeader) == "" || resp.Metadata["agy_prompt_staged_bytes"] == nil {
		t.Fatalf("staged ACP turn must report its size, headers=%v metadata=%v", resp.Headers, resp.Metadata)
	}
	prompts, _ := os.ReadFile(promptLog)
	if !strings.Contains(string(prompts), "READ THIS FIRST") || strings.Contains(string(prompts), blob) {
		t.Fatalf("agy must receive the short handoff instead of the oversized prompt, got %d bytes", len(prompts))
	}
	if entries, _ := os.ReadDir(promptStagingDir()); len(entries) != 0 {
		t.Fatalf("staged file not removed after the turn: %v", entries)
	}
}

// syncBuf is a goroutine-safe sink for an acpClient's stdin: sessions are closed asynchronously.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuf) Close() error { return nil }
func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func waitForClose(t *testing.T, buf *syncBuf, sessionID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(buf.String(), `"session/close"`) || !strings.Contains(buf.String(), sessionID) {
		if time.Now().After(deadline) {
			t.Fatalf("session %s was not closed; client input: %q", sessionID, buf.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestACPSessionTTLsFollowConfig(t *testing.T) {
	setupFakeACP(t)
	t.Cleanup(dropAllConvs)
	cfg := currentConfig()
	cfg.ACPSessionIdleTTL = 12 * time.Hour
	cfg.ACPOneShotSessionTTL = 2 * time.Minute
	opts := agyOptions{NativeModel: "gemini-3.8-flash"}
	client := &acpClient{dead: make(chan struct{}), in: &syncBuf{}, pending: map[int64]chan acpReply{}}

	oneShot, err := decodeChatRequest([]byte(`{"model":"agy/gemini-3.8-flash","messages":[{"role":"user","content":"rate this"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	c1 := &acpConv{client: client, sessionID: "sess-oneshot"}
	(&acpPlan{scope: convScope(cfg, opts), messages: oneShot.Messages, chatReq: oneShot, opts: opts, cfg: cfg}).retainConv(c1, "ok", nil, false)
	if c1.ttl() != 2*time.Minute {
		t.Fatalf("tool-less turn kept for %v, want 2m", c1.ttl())
	}

	agent, err := decodeChatRequest([]byte(`{"model":"agy/gemini-3.8-flash","messages":[{"role":"user","content":"work"}],
		"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	c2 := &acpConv{client: client, sessionID: "sess-agent"}
	(&acpPlan{scope: convScope(cfg, opts), tools: agent.Tools, messages: agent.Messages, chatReq: agent, opts: opts, cfg: cfg}).retainConv(c2, "done", nil, false)
	if c2.ttl() != 12*time.Hour {
		t.Fatalf("tool turn kept for %v, want 12h", c2.ttl())
	}
}

// An expired session must not be resumed even when no later insertion has swept the cache.
func TestACPExpiredSessionIsNotReusedOnLookup(t *testing.T) {
	t.Cleanup(dropAllConvs)
	buf := &syncBuf{}
	client := &acpClient{dead: make(chan struct{}), in: buf, pending: map[int64]chan acpReply{}}

	stale := &acpConv{client: client, sessionID: "sess-stale", idleTTL: time.Minute}
	other := &acpConv{client: client, sessionID: "sess-other-stale", idleTTL: time.Minute}
	fresh := &acpConv{client: client, sessionID: "sess-fresh", idleTTL: time.Minute}
	putConv("k-stale", stale)
	putConv("k-other", other)
	putConv("k-fresh", fresh)
	past := time.Now().Add(-2 * time.Minute)
	acpConvs.Lock()
	stale.lastUsed, other.lastUsed = past, past
	acpConvs.Unlock()

	if got := takeConv("k-stale"); got != nil {
		t.Fatalf("expired session was reused: %+v", got)
	}
	waitForClose(t, buf, "sess-stale")
	// The lookup also sweeps other expired entries, without touching live ones.
	waitForClose(t, buf, "sess-other-stale")
	acpConvs.Lock()
	_, otherLeft := acpConvs.m["k-other"]
	_, freshLeft := acpConvs.m["k-fresh"]
	acpConvs.Unlock()
	if otherLeft || !freshLeft {
		t.Fatalf("sweep: other expired kept=%v, fresh kept=%v", otherLeft, freshLeft)
	}
	if got := takeConv("k-fresh"); got != fresh {
		t.Fatalf("live session not returned: %+v", got)
	}
}

func TestACPSessionCacheSizeFollowsConfig(t *testing.T) {
	t.Cleanup(dropAllConvs)
	prev := currentConfig()
	t.Cleanup(func() { setConfig(prev) })
	cfg := prev
	cfg.ACPSessionCacheSize = 16
	setConfig(cfg)
	client := &acpClient{dead: make(chan struct{}), in: &syncBuf{}, pending: map[int64]chan acpReply{}}
	for i := 0; i < 20; i++ {
		putConv(fmt.Sprintf("k-%d", i), &acpConv{client: client, sessionID: fmt.Sprintf("s-%d", i)})
	}
	acpConvs.Lock()
	n := len(acpConvs.m)
	acpConvs.Unlock()
	if n != 16 {
		t.Fatalf("cache holds %d sessions, want 16", n)
	}
}

// Lowering acp_session_cache_size trims the cache at once, without waiting for another insertion.
func TestACPLoweredCacheSizeAppliesImmediately(t *testing.T) {
	t.Cleanup(dropAllConvs)
	prev := currentConfig()
	t.Cleanup(func() { setConfig(prev) })
	cfg := prev
	cfg.ACPSessionCacheSize = 256
	setConfig(cfg)
	buf := &syncBuf{}
	client := &acpClient{dead: make(chan struct{}), in: buf, pending: map[int64]chan acpReply{}}
	for i := 0; i < 20; i++ {
		putConv(fmt.Sprintf("k-%d", i), &acpConv{client: client, sessionID: fmt.Sprintf("s-%d", i)})
		time.Sleep(time.Millisecond) // distinct lastUsed so the LRU order is deterministic
	}
	cfg.ACPSessionCacheSize = 16
	setConfig(cfg)
	acpConvs.Lock()
	n := len(acpConvs.m)
	_, oldestLeft := acpConvs.m["k-0"]
	_, newestLeft := acpConvs.m["k-19"]
	acpConvs.Unlock()
	if n != 16 || oldestLeft || !newestLeft {
		t.Fatalf("after lowering the cap: %d sessions, oldest kept=%v, newest kept=%v", n, oldestLeft, newestLeft)
	}
	waitForClose(t, buf, `"s-0"`)
}

// An insertion racing with a lowered cap never leaves the cache above the new cap: the cap is read
// under the same lock as the insertion.
func TestACPCacheSizeChangeRacingInsertions(t *testing.T) {
	t.Cleanup(dropAllConvs)
	prev := currentConfig()
	t.Cleanup(func() { setConfig(prev) })
	client := &acpClient{dead: make(chan struct{}), in: &syncBuf{}, pending: map[int64]chan acpReply{}}
	for round := 0; round < 20; round++ {
		dropAllConvs()
		cfg := prev
		cfg.ACPSessionCacheSize = 256
		setConfig(cfg)
		for i := 0; i < 40; i++ {
			putConv(fmt.Sprintf("pre-%d-%d", round, i), &acpConv{client: client, sessionID: "s"})
		}
		var wg sync.WaitGroup
		for w := 0; w < 4; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				for i := 0; i < 25; i++ {
					putConv(fmt.Sprintf("r-%d-%d-%d", round, w, i), &acpConv{client: client, sessionID: "s"})
				}
			}(w)
		}
		cfg.ACPSessionCacheSize = 16
		setConfig(cfg)
		wg.Wait()
		acpConvs.Lock()
		n := len(acpConvs.m)
		acpConvs.Unlock()
		if n > 16 {
			t.Fatalf("round %d: cache holds %d sessions after lowering the cap to 16", round, n)
		}
	}
}

// An empty reply keeps the session for an exact retry of that turn only.
func TestACPEmptyReplyKeepsSessionForExactRetryOnly(t *testing.T) {
	setupFakeACP(t)
	cfg := currentConfig()
	cfg.Workdir = t.TempDir()
	opts := agyOptions{NativeModel: "gemini-4-neon", ReasoningEffort: "high"}
	t.Cleanup(dropAllConvs)

	turn1, err := decodeChatRequest([]byte(`{"model":"agy/gemini-4-neon:high","messages":[{"role":"user","content":"start"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	buf := &syncBuf{}
	client := &acpClient{dead: make(chan struct{}), in: buf, pending: map[int64]chan acpReply{}}
	conv := &acpConv{client: client, sessionID: "sess-empty"}
	(&acpPlan{scope: convScope(cfg, opts), tools: turn1.Tools, messages: turn1.Messages, chatReq: turn1, opts: opts, cfg: cfg}).retainConv(conv, "first answer", nil, false)

	request := func(next string) rpcExecutorRequest {
		return rpcExecutorRequest{Model: "agy/gemini-4-neon:high", Payload: []byte(`{"model":"agy/gemini-4-neon:high","messages":[
			{"role":"user","content":"start"},
			{"role":"assistant","content":"first answer"},
			{"role":"user","content":"` + next + `"}
		]}`)}
	}

	// Turn 2 continues the session, then agy answers with no text.
	plan2, err := planACP(request("next step"), opts, cfg)
	if err != nil || plan2.reuse != conv {
		t.Fatalf("turn 2: expected reuse of sess-empty, got plan=%+v err=%v", plan2, err)
	}
	plan2.retainConv(plan2.reuse, "  ", nil, false)

	// A different follow-up sharing the prefix must not continue a session that already saw "next step".
	other, err := planACP(request("something else"), opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if other.reuse != nil {
		t.Fatalf("different follow-up resumed the session kept after the empty reply")
	}

	// The exact retry continues the session and resends the turn with a note.
	retry, err := planACP(request("next step"), opts, cfg)
	if err != nil || retry.reuse != conv {
		t.Fatalf("retry: expected reuse of sess-empty, got plan=%+v err=%v", retry, err)
	}
	text := fmt.Sprint(retry.follow[0]["text"])
	if !strings.HasPrefix(text, emptyRetryNote) || !strings.Contains(text, "next step") || strings.Contains(text, "first answer") {
		t.Fatalf("retry: expected the note and only the new turn, got %q", text)
	}
	if strings.Contains(buf.String(), "sess-empty") {
		t.Fatalf("the kept session was closed: %q", buf.String())
	}

	// A successful retry is stored under the normal key for the next turn.
	retry.retainConv(retry.reuse, "second answer", nil, false)
	next, err := planACP(rpcExecutorRequest{Model: "agy/gemini-4-neon:high", Payload: []byte(`{"model":"agy/gemini-4-neon:high","messages":[
		{"role":"user","content":"start"},
		{"role":"assistant","content":"first answer"},
		{"role":"user","content":"next step"},
		{"role":"assistant","content":"second answer"},
		{"role":"user","content":"third"}
	]}`)}, opts, cfg)
	if err != nil || next.reuse != conv {
		t.Fatalf("turn after the retry: expected reuse, got plan=%+v err=%v", next, err)
	}
}

// A first turn that ends empty has no history worth keeping and is closed as before.
func TestACPEmptyFirstTurnClosesSession(t *testing.T) {
	setupFakeACP(t)
	cfg := currentConfig()
	opts := agyOptions{NativeModel: "gemini-4-neon"}
	t.Cleanup(dropAllConvs)
	turn, err := decodeChatRequest([]byte(`{"model":"agy/gemini-4-neon","messages":[{"role":"user","content":"start"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	buf := &syncBuf{}
	client := &acpClient{dead: make(chan struct{}), in: buf, pending: map[int64]chan acpReply{}}
	(&acpPlan{scope: convScope(cfg, opts), messages: turn.Messages, chatReq: turn, opts: opts, cfg: cfg}).retainConv(&acpConv{client: client, sessionID: "sess-first"}, "", nil, false)
	waitForClose(t, buf, "sess-first")
	acpConvs.Lock()
	n := len(acpConvs.m)
	acpConvs.Unlock()
	if n != 0 {
		t.Fatalf("first-turn empty reply kept %d sessions", n)
	}
}

// A fresh session whose full prompt was staged never saw the history inline, so an empty reply
// closes it instead of keeping it for a retry that would continue without the history.
func TestACPEmptyReplyAfterStagedFullPromptClosesSession(t *testing.T) {
	setupFakeACP(t)
	cfg := currentConfig()
	cfg.Workdir = t.TempDir()
	cfg.MaxPromptBytes = 20000
	opts := agyOptions{NativeModel: "gemini-4-neon"}
	t.Cleanup(dropAllConvs)
	big := strings.Repeat("x", 30000)
	plan, err := planACP(rpcExecutorRequest{Model: "agy/gemini-4-neon", Payload: []byte(`{"model":"agy/gemini-4-neon","messages":[
		{"role":"user","content":"start"},
		{"role":"assistant","content":"` + big + `"},
		{"role":"user","content":"next step"}
	]}`)}, opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.release()
	if plan.reuse != nil || len(plan.staged) != 1 {
		t.Fatalf("expected a staged full prompt on a fresh session, reuse=%v staged=%v", plan.reuse, plan.staged)
	}
	buf := &syncBuf{}
	client := &acpClient{dead: make(chan struct{}), in: buf, pending: map[int64]chan acpReply{}}
	plan.retainConv(&acpConv{client: client, sessionID: "sess-staged"}, "", nil, false)
	waitForClose(t, buf, "sess-staged")
	acpConvs.Lock()
	n := len(acpConvs.m)
	acpConvs.Unlock()
	if n != 0 {
		t.Fatalf("kept %d sessions after an empty reply to a staged full prompt", n)
	}
}

func trimTestPlan(t *testing.T, cfg pluginConfig, body string) *acpPlan {
	t.Helper()
	chatReq, err := decodeChatRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	opts := agyOptions{NativeModel: "gemini-4-neon", ReasoningEffort: "high"}
	return &acpPlan{scope: convScope(cfg, opts), tools: chatReq.Tools, messages: chatReq.Messages, chatReq: chatReq, opts: opts, cfg: cfg}
}

func TestACPTrimDoesNotFetchHistoricalVideo(t *testing.T) {
	previous := remoteFetchClientOverride
	remoteFetchClientOverride = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("trim must not fetch historical video: %s", r.URL.Path)
		return nil, errors.New("expired video")
	})}
	t.Cleanup(func() { remoteFetchClientOverride = previous })
	cfg := defaultConfig()
	cfg.Workdir = t.TempDir()
	cfg.MaxPromptBytes = 1200
	cfg.MaxPromptAction = promptActionTrim
	body := `{"messages":[{"role":"user","content":[{"type":"text","text":"first request"},{"type":"video_url","video_url":{"url":"https://example.test/old.mp4"}}]},{"role":"assistant","content":"` + strings.Repeat("x", 2400) + `"},{"role":"user","content":"follow-up"}]}`
	p := trimTestPlan(t, cfg, body)
	defer p.release()
	blocks, refs, err := buildACPBlocks(p)
	defer releaseMediaRefs(refs)
	if err != nil || len(refs) != 0 || len(blocks) != 1 || len(p.staged) != 0 {
		t.Fatalf("expected an inline trimmed prompt with no attachments: err=%v blocks=%d refs=%v staged=%v", err, len(blocks), refs, p.staged)
	}
	text := fmt.Sprint(blocks[0]["text"])
	for _, want := range []string{"first request", "[Earlier video attachment not reloaded]", "omitted", "follow-up"} {
		if !strings.Contains(text, want) {
			t.Errorf("trimmed prompt missing %q: %q", want, text)
		}
	}
}

func TestACPTrimDropsMiddleNotTail(t *testing.T) {
	setupFakeACP(t)
	cfg := currentConfig()
	cfg.Workdir = t.TempDir()
	cfg.MaxPromptBytes = 100000
	cfg.MaxPromptAction = promptActionTrim
	big := strings.Repeat("x", 20000)
	msgs := `{"role":"system","content":"rules"},{"role":"user","content":"the task"}`
	for i := 0; i < 20; i++ {
		msgs += fmt.Sprintf(`,{"role":"assistant","content":"step %d %s"},{"role":"user","content":"result %d"}`, i, big, i)
	}
	msgs += `,{"role":"user","content":"NEWEST REQUEST"}`
	body := `{"model":"agy/gemini-4-neon:high","messages":[` + msgs + `]}`

	p := trimTestPlan(t, cfg, body)
	blocks, _, err := buildACPBlocks(p)
	if err != nil {
		t.Fatal(err)
	}
	defer p.release()
	text := fmt.Sprint(blocks[0]["text"])
	if len(text) > cfg.MaxPromptBytes || len(p.staged) != 0 {
		t.Fatalf("prompt is %d bytes (limit %d), staged=%v", len(text), cfg.MaxPromptBytes, p.staged)
	}
	for _, want := range []string{"rules", "the task", "NEWEST REQUEST", "result 19", "omitted"} {
		if !strings.Contains(text, want) {
			t.Fatalf("trimmed prompt lost %q", want)
		}
	}
	if strings.Contains(text, "step 0 ") {
		t.Fatal("the oldest middle message should have been dropped")
	}

	// Under the limit nothing changes.
	cfg.MaxPromptBytes = len(text) * 10
	p2 := trimTestPlan(t, cfg, body)
	blocks, _, err = buildACPBlocks(p2)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmt.Sprint(blocks[0]["text"]), "omitted") {
		t.Fatal("trimmed a prompt that fits")
	}
}

// When the kept head and the newest message cannot fit even with all middle history dropped, the
// full prompt is staged rather than forwarded oversized (where agy would cut its tail).
func TestACPTrimFallsBackToStagingWhenHeadDoesNotFit(t *testing.T) {
	setupFakeACP(t)
	cfg := currentConfig()
	cfg.Workdir = t.TempDir()
	cfg.MaxPromptBytes = 50000
	cfg.MaxPromptAction = promptActionTrim
	task := strings.Repeat("t", 60000)
	body := `{"model":"agy/gemini-4-neon:high","messages":[{"role":"system","content":"rules"},{"role":"user","content":"` + task + `"},
		{"role":"assistant","content":"middle"},{"role":"user","content":"NEWEST REQUEST"}]}`

	p := trimTestPlan(t, cfg, body)
	blocks, _, err := buildACPBlocks(p)
	if err != nil {
		t.Fatal(err)
	}
	defer p.release()
	text := fmt.Sprint(blocks[0]["text"])
	if len(p.staged) != 1 || len(text) > cfg.MaxPromptBytes || !strings.Contains(text, "READ THIS FIRST") {
		t.Fatalf("expected a staged handoff, got staged=%v, %d-byte prompt", p.staged, len(text))
	}
	staged, err := os.ReadFile(p.staged[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(staged), "NEWEST REQUEST") || !strings.Contains(string(staged), "middle") || strings.Contains(string(staged), "omitted") {
		t.Fatal("the staged file should hold the full, untrimmed prompt")
	}
}

// The kept tail never starts with tool results whose assistant tool call was dropped.
func TestACPTrimDoesNotOrphanToolResults(t *testing.T) {
	setupFakeACP(t)
	cfg := currentConfig()
	cfg.Workdir = t.TempDir()
	cfg.MaxPromptBytes = 60000
	cfg.MaxPromptAction = promptActionTrim
	big := strings.Repeat("x", 20000)
	msgs := `{"role":"user","content":"the task"}`
	for i := 0; i < 6; i++ {
		// Large assistant turns and small results, so the cheapest cut lands right before a result.
		msgs += fmt.Sprintf(`,{"role":"assistant","content":"thinking %d %s","tool_calls":[{"id":"c%d","type":"function","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c%d","content":"RESULT-%d"}`, i, big, i, i, i)
	}
	msgs += `,{"role":"user","content":"NEWEST REQUEST"}`
	p := trimTestPlan(t, cfg, `{"model":"agy/gemini-4-neon:high","messages":[`+msgs+`],
		"tools":[{"type":"function","function":{"name":"read","parameters":{"type":"object"}}}]}`)
	blocks, _, err := buildACPBlocks(p)
	if err != nil {
		t.Fatal(err)
	}
	defer p.release()
	text := fmt.Sprint(blocks[0]["text"])
	if len(p.staged) != 0 || !strings.Contains(text, "omitted") || !strings.Contains(text, "NEWEST REQUEST") {
		t.Fatalf("expected an inline trimmed prompt, staged=%v", p.staged)
	}
	// The first message after the omission note must not be a tool result.
	after := text[strings.Index(text, "omitted"):]
	next := strings.Index(after, " role=")
	if next < 0 || strings.HasPrefix(after[next:], " role=tool") {
		t.Fatalf("kept history starts with an orphaned tool result:\n%.400s", after)
	}
}

func TestACPTurnResultClassifiesErrorBannerRegardlessOfUsage(t *testing.T) {
	usage := agyUsage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15}
	banner := "⚠ Our servers are experiencing high traffic right now, please try again in a minute. (UNAVAILABLE (code 503): No capacity available for model gemini-4-hydrogen-high on the server)"
	if _, err := acpTurnResult("conv-1", banner, usage); err == nil {
		t.Fatal("expected an error banner turn to fail even when usage is non-zero")
	} else if pe := asPluginError(err); pe.Code != "agy_upstream_unavailable" || pe.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("got %s/%d, want agy_upstream_unavailable/503", pe.Code, pe.HTTPStatus)
	}

	licenseBanner := "⚠ You do not have a valid license of this product. Please contact your administrator to request a license. Also, please try using the latest version and logging in again."
	if _, err := acpTurnResult("conv-1", licenseBanner, usage); err == nil {
		t.Fatal("expected license banner turn to fail even when usage is non-zero")
	} else if pe := asPluginError(err); pe.Code != "agy_license_unavailable" || pe.HTTPStatus != http.StatusServiceUnavailable || !pe.Retryable {
		t.Fatalf("got %s/%d retryable=%v, want agy_license_unavailable/503 retryable", pe.Code, pe.HTTPStatus, pe.Retryable)
	}

	quotaBanner := "⚠ Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 98h43m51s."
	if _, err := acpTurnResult("conv-1", quotaBanner, agyUsage{}); err == nil {
		t.Fatal("expected quota banner turn to fail even with zero usage")
	} else if pe := asPluginError(err); pe.Code != "agy_rate_limit" || pe.HTTPStatus != http.StatusTooManyRequests || !pe.Retryable || pe.RetryAfterSeconds != 355431 {
		t.Fatalf("got %s/%d retryable=%v after=%d, want agy_rate_limit/429 retryable=true after=355431", pe.Code, pe.HTTPStatus, pe.Retryable, pe.RetryAfterSeconds)
	}

	answer := "⚠ Heads up: the build finished successfully, see the log for details."
	res, err := acpTurnResult("conv-1", answer, usage)
	if err != nil {
		t.Fatalf("ordinary ⚠ answer should succeed, got %v", err)
	}
	if res.Response != answer || res.Usage.TotalTokens != 15 || res.ConversationID != "conv-1" || res.Status != "SUCCESS" {
		t.Fatalf("unexpected result: %#v", res)
	}

	kubernetesAnswer := "⚠ There is no capacity available in your Kubernetes cluster. Add a node."
	res, err = acpTurnResult("conv-2", kubernetesAnswer, usage)
	if err != nil {
		t.Fatalf("ordinary answer mentioning capacity should succeed, got %v", err)
	}
	if res.Response != kubernetesAnswer {
		t.Fatalf("unexpected result: %#v", res)
	}
}

// The accepted TOS wording "for violating the Terms of Service" must classify
// as a credential error and honor AutoDisableTOS.
func TestACPTurnResultTOSWordingDoesNotDisable(t *testing.T) {
	banner := "⚠ This service has been disabled in this account for violating the Terms of Service. Please submit an appeal."
	usage := agyUsage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15}
	orig := currentConfig()
	defer setConfig(orig)
	for _, autoDisable := range []bool{true, false} {
		cfg := orig
		cfg.AutoDisableTOS = autoDisable
		setConfig(cfg)
		_, err := acpTurnResult("conv-1", banner, usage)
		if err == nil {
			t.Fatalf("auto-disable=%v: expected TOS banner to fail", autoDisable)
		}
		pe := asPluginError(err)
		wantCode := "agy_permission_denied"
		if pe.Code != wantCode || pe.HTTPStatus != http.StatusForbidden || pe.Retryable {
			t.Fatalf("auto-disable=%v: got %s/%d retryable=%v, want %s/403 non-retryable", autoDisable, pe.Code, pe.HTTPStatus, pe.Retryable, wantCode)
		}
	}
}

func TestStreamHeldForLeadingBanner(t *testing.T) {
	cases := []struct {
		streamed string
		emitted  int
		want     bool
	}{
		{"", 0, true},
		{" ", 0, true},
		{"\n\t ", 0, true},
		{" hello", 0, false},
		{"\u00a0", 0, true},
		{"\u2003 hello", 0, false},
		{"⚠ No capacity available", 0, true},
		{" \n⚠ No capacity available", 0, true},
		{"\u00a0⚠ No capacity available", 0, true},
		{"\xe2", 0, true},
		{"\xe2\x9a", 0, true},
		{"⚠ H", 0, false},
		{"⚠ Heads up: the build finished successfully", 0, false},
		{"⚠ Individual quota reached is a dashboard metric", 0, false},
		{"⚠ Individual quota reached.", 0, true},
		{"⚠ This service has been dis", 0, true},
		{"⚠ this service has been disabled in this account", 0, true},
		{"⚠ You do not have a valid", 0, true},
		{"⚠ Eligibility check failed", 0, true},
		{"⚠ Antigravity weekly limit", 0, true},
		{"hello", 5, false},
		{"⚠ later", 5, false},
	}
	for _, tc := range cases {
		if got := streamHeldForLeadingBanner(tc.streamed, tc.emitted); got != tc.want {
			t.Fatalf("streamHeldForLeadingBanner(%q, %d) = %v, want %v", tc.streamed, tc.emitted, got, tc.want)
		}
	}
}

func TestStreamCouldBeErrorBannerQuotaColon(t *testing.T) {
	banner := "individual quota reached: please upgrade your subscription. resets in 1h."
	if !agyErrorBanner("⚠ Individual quota reached: Please upgrade your subscription. Resets in 1h.") {
		t.Fatal("classifier should accept the colon form")
	}
	if !streamCouldBeErrorBanner(banner) {
		t.Fatal("stream guard must hold text the classifier accepts")
	}
	if streamCouldBeErrorBanner("individual quota reached is a dashboard metric") {
		t.Fatal("ordinary prose should still stream")
	}
}

func TestPrintModeMarksMissingAudioData(t *testing.T) {
	req := chatCompletionRequest{Messages: []chatMessage{
		{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"keep this"},{"type":"input_audio","input_audio":{"data":"","format":"wav"}},{"type":"input_file","file_id":"f1"}]`)},
	}}
	prompt, refs, err := buildChatPromptTracked(req, "", t.TempDir())
	defer releaseMediaRefs(refs)
	if err != nil || len(refs) != 0 || !strings.Contains(prompt, "keep this") || strings.Count(prompt, "[Attachment unavailable]") != 1 {
		t.Fatalf("missing audio should be marked unavailable and file IDs skipped: err=%v refs=%v prompt=%q", err, refs, prompt)
	}
}
