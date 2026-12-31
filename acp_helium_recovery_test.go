package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"strings"
	"testing"
	"time"
)

const heliumStringTool = `{"type":"function","function":{"name":"terminal","parameters":{"properties":{"command":{"type":"string"}},"required":["command"]}}}`

func promptCount(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return 0
	}
	return strings.Count(trimmed, "\n") + 1
}

func TestACPRepeatedMalformedLeadingFrameStopsAtImmediateBudget(t *testing.T) {
	for _, tc := range []struct {
		name, frame, tools string
	}{
		{
			name:  "other tag",
			frame: `<function_calls><invoke name="edit"><other>{"text":"x"}</other></invoke></function_calls>`,
			tools: typedEditTool,
		},
		{
			name:  "parameter opening",
			frame: `<function_calls><invoke name="edit"><parameter>{"text":"x"}</parameter></invoke></function_calls>`,
			tools: typedEditTool,
		},
		{
			name:  "invoke opening",
			frame: `<function_calls><invoke name="edit"><parameter name="change">{"text":"x"}</parameter><invoke name="edit"></invoke></invoke></function_calls>`,
			tools: typedEditTool,
		},
		{
			name:  "unclosed string value",
			frame: `<function_calls><invoke name="terminal"><parameter name="command">echo broken</invoke></function_calls>`,
			tools: heliumStringTool,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempModelCache(t)
			cfg, _, _, logPath := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "helium-recovery@example.com")
			cfg.ACPDeferStreamStart = true
			cfg.ACPRecoveryTimeout = 3 * time.Second
			cfg.ToolCallRepairAttempts = 2
			cfg.ToolCallRepairMaxExtended = 0
			first, _ := json.Marshal(tc.frame)
			t.Setenv("ACP_TEST_REPLY_JSON", string(first))
			t.Setenv("ACP_REPAIR_JSON", string(first))

			var stream strings.Builder
			var terminal error
			emit, closeFn := chatStreamEmitChunk, chatStreamClose
			t.Cleanup(func() { chatStreamEmitChunk, chatStreamClose = emit, closeFn })
			chatStreamEmitChunk = func(_ string, chunk []byte) error {
				stream.Write(chunk)
				return nil
			}
			chatStreamClose = func(_ string, err error) { terminal = err }

			req := rpcExecutorRequest{
				StreamID: "helium-repair-loop",
				Payload:  []byte(`{"messages":[{"role":"user","content":"inspect"}],"tools":[` + tc.tools + `]}`),
			}
			executeStreamACP(req, cfg, agyOptions{HasTools: true})

			if got := promptCount(t, logPath); got != 3 {
				t.Fatalf("prompt count = %d, want initial turn plus two immediate repairs", got)
			}
			pe := asPluginError(terminal)
			if pe == nil || pe.Code != errorCodeRequestScoped || pe.HTTPStatus != 422 {
				t.Fatalf("terminal error = %v, want request-scoped 422", terminal)
			}
			if strings.Contains(stream.String(), `"tool_calls"`) || strings.Contains(stream.String(), "function_calls") {
				t.Fatalf("malformed batch escaped: %s", stream.String())
			}
		})
	}
}

func TestACPRepeatedInspectionReplanStopsAtImmediateBudget(t *testing.T) {
	useTempModelCache(t)
	cfg, _, _, logPath := setupFakeACP(t)
	cfg.AccountHome = t.TempDir()
	signInAccount(t, cfg.AccountHome, "helium-replan@example.com")
	cfg.ACPDeferStreamStart = true
	cfg.ACPRecoveryTimeout = 3 * time.Second
	cfg.ToolCallRepairAttempts = 2
	cfg.ToolCallRepairMaxExtended = 0

	// Native activity on the initial turn requires a fresh inspection. Later
	// malformed replies deliberately omit that activity so the replan loop sees
	// the same wrapper failure repeatedly.
	script := strings.Replace(fakeACPAgy, `if [ -n "$ACP_EMPTY_EVENT" ]; then`, `if [ -n "$ACP_EMPTY_EVENT" ] && [ -z "$first_reply_sent" ]; then`, 1)
	if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACP_EMPTY_EVENT", "tool_call")
	frame := `<function_calls><invoke name="read_file"><parameter>sample.go</parameter></invoke></function_calls>`
	raw, _ := json.Marshal(frame)
	t.Setenv("ACP_TEST_REPLY_JSON", string(raw))
	t.Setenv("ACP_REPAIR_JSON", string(raw))

	var stream strings.Builder
	var terminal error
	emit, closeFn := chatStreamEmitChunk, chatStreamClose
	t.Cleanup(func() { chatStreamEmitChunk, chatStreamClose = emit, closeFn })
	chatStreamEmitChunk = func(_ string, chunk []byte) error {
		stream.Write(chunk)
		return nil
	}
	chatStreamClose = func(_ string, err error) { terminal = err }

	req := rpcExecutorRequest{
		StreamID: "helium-replan-loop",
		Payload:  []byte(`{"messages":[{"role":"user","content":"inspect"}],"tools":[` + readFileTool + `]}`),
	}
	executeStreamACP(req, cfg, agyOptions{HasTools: true})

	if got := promptCount(t, logPath); got != 3 {
		t.Fatalf("prompt count = %d, want initial turn plus two inspections", got)
	}
	pe := asPluginError(terminal)
	if pe == nil || pe.Code != errorCodeRequestScoped || pe.HTTPStatus != 422 {
		t.Fatalf("terminal error = %v, want request-scoped 422", terminal)
	}
	if strings.Contains(stream.String(), `"tool_calls"`) || strings.Contains(stream.String(), "function_calls") {
		t.Fatalf("malformed inspection escaped: %s", stream.String())
	}
}

func TestACPDefaultToolRepairExtendedBudget(t *testing.T) {
	if got := defaultConfig().ToolCallRepairMaxExtended; got != 1 {
		t.Fatalf("default extended repair budget = %d, want 1", got)
	}
}

func TestRecoverACPBatchSkipsRedundantDecodeOnExpectedConfirmation(t *testing.T) {
	useTempModelCache(t)
	cfg, _, _, _ := setupFakeACP(t)
	cfg.AccountHome = t.TempDir()
	signInAccount(t, cfg.AccountHome, "helium-confirm@example.com")
	cfg.ACPRecoveryTimeout = 3 * time.Second
	cfg.ToolCallRepairAttempts = 1
	cfg.ToolCallRepairMaxExtended = 1
	cfg.ACPRepairParameterTags = false

	bad := `<function_calls><invoke name="edit"><other>{"text":"draft"}</other></invoke></function_calls>`
	good := `<function_calls><invoke name="edit"><parameter name="change">{"text":"final"}</parameter></invoke></function_calls>`
	tail := bad + " oops " + strings.Replace(good, `<parameter name="change">`, `<change">`, 1)
	rawConfirm, _ := json.Marshal(tail)
	t.Setenv("ACP_TEST_REPLY_JSON", string(rawConfirm))

	tools := []json.RawMessage{json.RawMessage(typedEditTool)}
	expected, ok := parseToolCalls(good, tools)
	if !ok || len(expected) != 1 {
		t.Fatalf("expected parse failed")
	}

	var logs bytes.Buffer
	prevOut := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prevOut)

	plan := &acpPlan{tools: tools}
	opts := agyOptions{HasTools: true, recovery: &acpRecovery{timeout: cfg.ACPRecoveryTimeout}}
	_, _, err := recoverACPBatch(context.Background(), cfg, opts, plan, agyResult{
		Status:     "SUCCESS",
		Response:   tail,
		completion: acpCompletion{stop: "end_turn"},
	}, nil, expected)
	if err == nil {
		t.Fatalf("expected rejection when ACPRepairParameterTags is false")
	}
	// When the confirmation reply itself is clean ("TEXT"), the malformed
	// reference frame must not be re-decoded and logged as a rejection.
	dropAllConvs()
	cfg.AccountHome = t.TempDir()
	signInAccount(t, cfg.AccountHome, "helium-confirm-text@example.com")
	logs.Reset()
	t.Setenv("ACP_TEST_REPLY_JSON", `"TEXT"`)
	t.Setenv("ACP_REPAIR_JSON", `"TEXT"`)
	_, _, err = recoverACPBatch(context.Background(), cfg, opts, plan, agyResult{
		Status:     "SUCCESS",
		Response:   tail,
		completion: acpCompletion{stop: "end_turn"},
	}, nil, expected)
	if err == nil {
		t.Fatalf("expected declined confirmation rejection")
	}
	if strings.Contains(logs.String(), "rejected malformed client tool call") {
		t.Fatalf("unexpected redundant decode rejection log: %s", logs.String())
	}
}

func TestRecoverACPBatchStalledConfirmationStopsAtImmediateBudget(t *testing.T) {
	useTempModelCache(t)
	cfg, _, _, logPath := setupFakeACP(t)
	cfg.AccountHome = t.TempDir()
	signInAccount(t, cfg.AccountHome, "helium-stalled@example.com")
	cfg.ACPRecoveryTimeout = 3 * time.Second
	cfg.ToolCallRepairAttempts = 2
	cfg.ToolCallRepairMaxExtended = 1

	bad := `<function_calls><invoke name="edit"><parameter>{"text":"x"}</parameter></invoke></function_calls>`
	good := `<function_calls><invoke name="edit"><parameter name="change">{"text":"x"}</parameter></invoke></function_calls>`
	rawBad, _ := json.Marshal(bad)
	t.Setenv("ACP_TEST_REPLY_JSON", string(rawBad))
	t.Setenv("ACP_REPAIR_JSON", string(rawBad))

	tools := []json.RawMessage{json.RawMessage(typedEditTool)}
	expected, ok := parseToolCalls(good, tools)
	if !ok || len(expected) != 1 {
		t.Fatalf("expected parse failed")
	}
	plan := &acpPlan{tools: tools}
	opts := agyOptions{HasTools: true, recovery: &acpRecovery{timeout: cfg.ACPRecoveryTimeout}}
	_, _, err := recoverACPBatch(context.Background(), cfg, opts, plan, agyResult{
		Status:     "SUCCESS",
		Response:   "Checking.\n" + good,
		completion: acpCompletion{stop: "end_turn"},
	}, nil, expected)
	if err == nil {
		t.Fatalf("expected stalled confirmation rejection")
	}
	if got := promptCount(t, logPath); got != 2 {
		t.Fatalf("prompt count = %d, want 2 immediate attempts without extended round", got)
	}
}
