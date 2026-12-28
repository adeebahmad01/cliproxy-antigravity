package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

const tagStart = `<function_calls><invoke name="edit">`
const tagEnd = `{"text":"keep"}</parameter></invoke></function_calls>`

func TestParameterTagFormatting(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(typedEditTool)}
	for _, tag := range []string{`<parameter name = "change" >`, `<parameter name='change'>`, "<parameter\nname=\"change\">"} {
		calls, ok := parseToolCalls(tagStart+tag+tagEnd, tools)
		if !ok || len(calls) != 1 || calls[0].Function.Arguments != `{"change":{"text":"keep"}}` {
			t.Errorf("failed to preserve argument for %s", tag)
		}
	}
	for _, tag := range []string{`<parameter name='change">`, `<parameter name=change>`, `<parameter name='unknown'>`, `<parameter name='change' extra='1'>`, `<parameter name="change">{}</parameter><parameter name='change'>`, `<parameter name="change">{}<parameter name='change'>`} {
		if calls, ok := parseToolCalls(tagStart+tag+tagEnd, tools); ok || len(calls) > 0 {
			t.Errorf("accepted ambiguous tag %s", tag)
		}
	}
}

func TestACPParameterRetry(t *testing.T) {
	useTempModelCache(t)
	bad, _ := json.Marshal(tagStart + `<parameter name=change>` + tagEnd)
	t.Setenv("ACP_TEST_REPLY_JSON", string(bad))
	cfg, _, _, path := setupFakeACP(t)
	cfg.AccountHome = t.TempDir()
	signInAccount(t, cfg.AccountHome, "test@example.com")
	req := rpcExecutorRequest{StreamID: "param", Payload: []byte(`{"messages":[{"role":"user","content":"edit"}],"tools":[` + typedEditTool + `]}`)}
	emit, closeFn := chatStreamEmitChunk, chatStreamClose
	defer func() { chatStreamEmitChunk, chatStreamClose = emit, closeFn }()
	var terminal error
	chatStreamEmitChunk = func(_ string, b []byte) error { t.Errorf("unexpected partial stream: %d bytes", len(b)); return nil }
	chatStreamClose = func(_ string, e error) { terminal = e }
	executeStreamACP(req, cfg, agyOptions{HasTools: true})
	if pe := asPluginError(terminal); pe.Code != "invalid_tool_call" || pe.HTTPStatus != 422 || pe.Retryable {
		t.Errorf("unexpected final error: %+v", *pe)
	}
	log, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(log)), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected initial prompt and two repairs; got %d", len(lines))
	}
	for i, line := range lines[1:] {
		var v struct {
			Params struct{ Prompt []struct{ Text string } }
		}
		if err := json.Unmarshal([]byte(line), &v); err != nil {
			t.Fatal(err)
		}
		note := v.Params.Prompt[0].Text
		if !strings.Contains(note, `<parameter name="`) || strings.Contains(note, "keep") || (strings.Contains(note, "one tag per line") != (i == 1)) {
			t.Errorf("unexpected repair %d: %s", i+1, note)
		}
	}
}
