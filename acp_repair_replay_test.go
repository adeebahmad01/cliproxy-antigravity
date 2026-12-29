package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// failingRepairACP answers the first prompt with ACP_FIRST_REPLY (optionally
// preceded by a thought chunk), then exits the worker on the second prompt so
// the repair turn fails retryably. Later prompts answer ACP_THIRD_REPLY.
const failingRepairACP = `#!/bin/sh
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
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-%s","configOptions":[{"id":"model","category":"model","options":[{"value":"gemini-4-hydrogen","name":"Gemini 4 Hydrogen"}]}],"models":{"availableModels":[{"modelId":"gemini-4-hydrogen-xhigh","name":"Gemini 4 Hydrogen (XHigh)"}]}}}\n' "$id" "$session_n"
      ;;
    session/set_model)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/prompt)
      printf '%s\n' "$line" >> "$ACP_PROMPT_LOG"
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      count=0
      if [ -f "$ACP_PROMPT_COUNT" ]; then
        count=$(cat "$ACP_PROMPT_COUNT")
      fi
      count=$((count + 1))
      printf '%s\n' "$count" > "$ACP_PROMPT_COUNT"
      if [ "$count" -eq 1 ]; then
        if [ -n "$ACP_FIRST_THOUGHT" ]; then
          printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"planning"}}}}\n' "$sid"
        fi
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%s}}}}\n' "$sid" "$ACP_FIRST_REPLY"
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
        continue
      fi
      if [ "$count" -eq 2 ]; then
        exit 1
      fi
      printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%s}}}}\n' "$sid" "$ACP_THIRD_REPLY"
      printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
      ;;
    session/close)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
`

const nativeReplanFailureACP = `#!/bin/sh
if [ "$1" != "acp" ]; then
  if [ "$1" = "models" ]; then
    printf 'gemini-4-hydrogen-xhigh\tGemini 4 Hydrogen (XHigh)\n'
    exit 0
  fi
  exit 1
fi
echo "$$" >> "$ACP_PID_LOG"
session_n=0
reply='<function_calls><invoke name=\"read_file\"><parameter>foo</parameter></invoke></function_calls>'
while IFS= read -r line; do
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  method=$(printf '%s' "$line" | sed -n 's/.*"method":"\([^"]*\)".*/\1/p')
  case "$method" in
    initialize)
      printf '{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1}}\n' "$id"
      ;;
    session/new)
      session_n=$((session_n + 1))
      printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-%s","configOptions":[{"id":"model","category":"model","options":[{"value":"gemini-4-hydrogen","name":"Gemini 4 Hydrogen"}]}],"models":{"availableModels":[{"modelId":"gemini-4-hydrogen-xhigh","name":"Gemini 4 Hydrogen (XHigh)"}]}}}\n' "$id" "$session_n"
      ;;
    session/set_model)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
    session/prompt)
      printf '%s\n' "$line" >> "$ACP_PROMPT_LOG"
      sid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      count=0
      if [ -f "$ACP_PROMPT_COUNT" ]; then
        count=$(cat "$ACP_PROMPT_COUNT")
      fi
      count=$((count + 1))
      printf '%s\n' "$count" > "$ACP_PROMPT_COUNT"
      case "$count" in
        1)
          printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
          ;;
        2)
          printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"tool_call_update","content":{"type":"text","text":""}}}}\n' "$sid"
          printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"%s"}}}}\n' "$sid" "$reply"
          printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
          ;;
        3)
          exit 1
          ;;
        *)
          printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"replayed"}}}}\n' "$sid"
          printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"end_turn"}}\n' "$id"
          ;;
      esac
      ;;
    session/close)
      printf '{"jsonrpc":"2.0","id":%s,"result":{}}\n' "$id"
      ;;
  esac
done
`

func setupFailingRepairACP(t *testing.T, first, third string, thought bool) (pluginConfig, string) {
	t.Helper()
	useTempModelCache(t)
	cfg, _, _, promptLog := setupFakeACP(t)
	cfg.AccountHome = t.TempDir()
	signInAccount(t, cfg.AccountHome, "repair-replay@example.com")
	if err := os.WriteFile(cfg.BinaryPath, []byte(failingRepairACP), 0o755); err != nil {
		t.Fatal(err)
	}
	countPath := t.TempDir() + "/count"
	t.Setenv("ACP_PROMPT_COUNT", countPath)
	firstJSON, _ := json.Marshal(first)
	thirdJSON, _ := json.Marshal(third)
	t.Setenv("ACP_FIRST_REPLY", string(firstJSON))
	t.Setenv("ACP_THIRD_REPLY", string(thirdJSON))
	if thought {
		t.Setenv("ACP_FIRST_THOUGHT", "1")
	}
	return cfg, promptLog
}

func setupNativeReplanFailureACP(t *testing.T) (pluginConfig, string) {
	t.Helper()
	useTempModelCache(t)
	cfg, _, _, promptLog := setupFakeACP(t)
	cfg.AccountHome = t.TempDir()
	signInAccount(t, cfg.AccountHome, "native-replan@example.com")
	if err := os.WriteFile(cfg.BinaryPath, []byte(nativeReplanFailureACP), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACP_PROMPT_COUNT", t.TempDir()+"/count")
	return cfg, promptLog
}

func TestACPRepairReplayPreservesOriginalErrorMetadata(t *testing.T) {
	original := pRetryableErrorAfter("agy_rate_limit", "quota exhausted", http.StatusTooManyRequests, 42)
	wrapped := acpRepairReplayError(original, true)
	if !errors.Is(wrapped, errACPRepairReplay) {
		t.Fatal("wrapped error lost the replay marker")
	}
	stripped := stripACPRepairReplay(wrapped)
	if stripped == nil {
		t.Fatal("stripping the replay marker returned nil")
	}
	if errors.Is(stripped, errACPRepairReplay) {
		t.Fatal("stripping the replay marker left the marker behind")
	}
	pe := asPluginError(stripped)
	if pe.Code != "agy_rate_limit" || !pe.Retryable || pe.RetryAfterSeconds != 42 || pe.HTTPStatus != http.StatusTooManyRequests || pe.Message != "quota exhausted" {
		t.Fatalf("metadata lost: %+v", *pe)
	}
	if got := acpRepairReplayError(original, false); got != original {
		t.Fatalf("non-retryable error changed: %v", got)
	}
	if got := stripACPRepairReplay(original); got != original {
		t.Fatalf("plain error changed: %v", got)
	}
}

func TestACPRepairReplayPreservedAfterWorkerExit(t *testing.T) {
	cfg, promptLog := setupFailingRepairACP(t, malformedEditCall, "recovered", false)
	req := rpcExecutorRequest{Payload: []byte(`{"messages":[{"role":"user","content":"edit"}],"tools":[` + typedEditTool + `]}`)}
	_, _, err := executeNonStreamACP(req, cfg, agyOptions{HasTools: true})
	if err == nil {
		t.Fatal("repair worker exit was reported as success")
	}
	pe := asPluginError(err)
	if pe.Code != "agy_execution_error" || !pe.Retryable || pe.HTTPStatus != http.StatusBadGateway {
		t.Fatalf("lost original error metadata: %+v", *pe)
	}
	raw, readErr := os.ReadFile(promptLog)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if got := strings.Count(strings.TrimSpace(string(raw)), "\n") + 1; got != 2 {
		t.Fatalf("got %d prompts, want 2", got)
	}
}

func TestACPEmptyRepairFailureStillReplaysWithoutNativeActivity(t *testing.T) {
	cfg, promptLog := setupFailingRepairACP(t, "", "recovered", false)
	cfg.EmptyResponseRepairAttempts = 1
	req := rpcExecutorRequest{Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`)}
	result, _, err := executeNonStreamACP(req, cfg, agyOptions{})
	if err != nil || result.Response != "recovered" {
		t.Fatalf("response=%q err=%v, want replayed recovery", result.Response, err)
	}
	raw, readErr := os.ReadFile(promptLog)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if got := strings.Count(strings.TrimSpace(string(raw)), "\n") + 1; got != 3 {
		t.Fatalf("got %d prompts, want initial, continuation, and full replay", got)
	}
}

func TestACPEmptyContinuationNativeActivityBlocksReplanReplay(t *testing.T) {
	cfg, promptLog := setupNativeReplanFailureACP(t)
	cfg.EmptyResponseRepairAttempts = 1
	cfg.ToolCallRepairAttempts = 1
	cfg.ACPRecoveryTimeout = 5 * time.Second

	emit, closeFn := chatStreamEmitChunk, chatStreamClose
	defer func() { chatStreamEmitChunk, chatStreamClose = emit, closeFn }()
	var out strings.Builder
	var terminal error
	closed := 0
	chatStreamEmitChunk = func(_ string, b []byte) error { out.Write(b); return nil }
	chatStreamClose = func(_ string, err error) { terminal = err; closed++ }
	req := rpcExecutorRequest{
		StreamID: "empty-native-replan",
		Payload:  []byte(`{"messages":[{"role":"user","content":"inspect"}],"tools":[` + readFileTool + `]}`),
	}
	executeStreamACP(req, cfg, agyOptions{HasTools: true})

	raw, err := os.ReadFile(promptLog)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(strings.TrimSpace(string(raw)), "\n") + 1; got != 3 {
		t.Fatalf("got %d prompts, want initial, continuation, and failed replan only", got)
	}
	if closed != 1 || terminal == nil {
		t.Fatalf("closed=%d terminal=%v, want one surfaced terminal error", closed, terminal)
	}
	if strings.Contains(out.String(), "replayed") {
		t.Fatalf("full replay occurred after native activity: %s", out.String())
	}
}

func TestACPStreamReplayGateUsesCommittedOutput(t *testing.T) {
	const broken = `<function_calls><invoke name="read_file"><parameter>bad.go</parameter></invoke></function_calls>`
	for _, tc := range []struct {
		name       string
		first      string
		thought    bool
		tools      string
		recovery   time.Duration
		wantText   string
		wantReplay bool
		wantErr    bool
	}{
		{
			name:       "buffered markup replays",
			first:      malformedEditCall,
			tools:      typedEditTool,
			recovery:   0,
			wantText:   "recovered",
			wantReplay: true,
		},
		{
			name:     "committed reasoning blocks replay",
			first:    malformedEditCall,
			thought:  true,
			tools:    typedEditTool,
			recovery: 0,
			wantText: "planning",
			wantErr:  true,
		},
		{
			name:     "committed text blocks replay",
			first:    "Checking.\n" + broken,
			tools:    readFileTool + `,` + typedEditTool,
			recovery: 5 * time.Second,
			wantText: "Checking.",
			wantErr:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, promptLog := setupFailingRepairACP(t, tc.first, "recovered", tc.thought)
			cfg.ACPRecoveryTimeout = tc.recovery
			emit, closeFn := chatStreamEmitChunk, chatStreamClose
			defer func() { chatStreamEmitChunk, chatStreamClose = emit, closeFn }()
			var out strings.Builder
			var terminal error
			closed := 0
			chatStreamEmitChunk = func(_ string, b []byte) error { out.Write(b); return nil }
			chatStreamClose = func(_ string, e error) { terminal = e; closed++ }
			req := rpcExecutorRequest{StreamID: "repair-replay", Payload: []byte(`{"messages":[{"role":"user","content":"edit"}],"tools":[` + tc.tools + `]}`)}
			executeStreamACP(req, cfg, agyOptions{HasTools: true})
			raw, err := os.ReadFile(promptLog)
			if err != nil {
				t.Fatal(err)
			}
			prompts := strings.Count(strings.TrimSpace(string(raw)), "\n") + 1
			wantPrompts := 2
			if tc.wantReplay {
				wantPrompts = 3
			}
			if prompts != wantPrompts {
				t.Fatalf("got %d prompts, want %d", prompts, wantPrompts)
			}
			if closed != 1 || !strings.Contains(out.String(), tc.wantText) {
				t.Fatalf("closed=%d stream=%s", closed, out.String())
			}
			if tc.wantErr {
				if terminal == nil {
					t.Fatal("expected terminal error")
				}
				pe := asPluginError(terminal)
				if pe.Code != "agy_execution_error" || !pe.Retryable {
					t.Fatalf("lost original error metadata: %+v", *pe)
				}
				if strings.Contains(out.String(), "recovered") {
					t.Fatal("replayed after committed output")
				}
				return
			}
			if terminal != nil || strings.Contains(out.String(), "function_calls") || strings.Contains(out.String(), "line one") {
				t.Fatalf("unexpected terminal=%v stream=%s", terminal, out.String())
			}
		})
	}
}
