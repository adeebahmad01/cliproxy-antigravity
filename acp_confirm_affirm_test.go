package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// Sanitized shape of the 2026-12-26 10:05 failure: a model self-corrects a
// malformed draft into a clean trailing terminal batch, then drops three lines
// from the long command when asked to confirm. The altered command must never
// run. One explicit YES may confirm the exact original trailing batch instead.
func TestACPConfirmationValueMismatch(t *testing.T) {
	lines := []string{"set -euo pipefail", "cd /workspace"}
	for i := 0; i < 60; i++ {
		line := fmt.Sprintf("echo step-%02d", i)
		if i >= 30 && i < 33 {
			line = fmt.Sprintf("echo DROPPED-%02d", i)
		}
		lines = append(lines, line)
	}
	original := strings.Join(lines, "\n")
	drifted := strings.Join(append(append([]string{}, lines[:32]...), lines[35:]...), "\n")
	if drifted == original || strings.Contains(drifted, "DROPPED-30") || !strings.Contains(original, "DROPPED-30") {
		t.Fatal("fixture lost the drifted lines")
	}

	const bogus = `<function_calls><invoke_calls_noop/></function_calls>Wait—never emit a bogus tag. Let's call the tool cleanly.`
	terminalCall := func(command string) string {
		return `<function_calls><invoke name="terminal"><parameter name="command">` + command + `</parameter></invoke></function_calls>`
	}
	editCall := func(value string) string {
		return `<function_calls><invoke name="edit"><parameter name="change">{"text":"` + value + `"}</parameter></invoke></function_calls>`
	}
	terminalFirst := bogus + terminalCall(original)
	terminalAltered := terminalCall(drifted)
	terminalExact := terminalCall(original)
	editFirst := bogus + editCall("original")
	editAltered := editCall("changed")
	declare := func(v string) string {
		raw, _ := json.Marshal(v)
		return string(raw)
	}

	for _, tc := range []struct {
		name, tool, first, confirmation, affirmation string
		recovery                                     time.Duration
		prompts, status                              int
		wantTool                                     string
	}{
		{"affirm original terminal batch", terminalTool, terminalFirst, terminalAltered, "YES", 5 * time.Second, 3, 200, "terminal"},
		{"declined affirmation", terminalTool, terminalFirst, terminalAltered, "TEXT", 5 * time.Second, 3, 422, ""},
		{"uncertain affirmation", terminalTool, terminalFirst, terminalAltered, "maybe", 5 * time.Second, 3, 422, ""},
		{"repeated altered reply", terminalTool, terminalFirst, terminalAltered, terminalAltered, 5 * time.Second, 3, 422, ""},
		{"exact echo after mismatch", terminalTool, terminalFirst, terminalAltered, terminalExact, 5 * time.Second, 3, 200, "terminal"},
		{"altered edit never runs", typedEditTool, editFirst, editAltered, "YES", 5 * time.Second, 3, 200, "edit"},
		{"exact confirmation unchanged", terminalTool, terminalFirst, terminalExact, "YES", 5 * time.Second, 2, 200, "terminal"},
		{"recovery disabled keeps rejection", terminalTool, terminalFirst, terminalAltered, "YES", 0, 1, 422, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempModelCache(t)
			cfg, _, _, path := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "confirm@example.com")
			cfg.ACPDeferStreamStart = true
			cfg.ACPRecoveryTimeout = tc.recovery
			script := strings.Replace(fakeACPAgy, `      if [ -n "$ACP_REPAIR_JSON" ] && [ -n "$first_reply_sent" ]; then
        ACP_TEST_REPLY_JSON=$ACP_REPAIR_JSON
      fi`, `      if [ -n "$ACP_REPAIR_JSON" ] && [ -n "$first_reply_sent" ]; then
        case "$line" in
          *"reply with only YES"*) ACP_TEST_REPLY_JSON=$ACP_AFFIRM_JSON ;;
          *) ACP_TEST_REPLY_JSON=$ACP_REPAIR_JSON ;;
        esac
      fi`, 1)
			if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("ACP_TEST_REPLY_JSON", declare(tc.first))
			t.Setenv("ACP_REPAIR_JSON", declare(tc.confirmation))
			t.Setenv("ACP_AFFIRM_JSON", declare(tc.affirmation))

			emit, closeFn := chatStreamEmitChunk, chatStreamClose
			defer func() { chatStreamEmitChunk, chatStreamClose = emit, closeFn }()
			var out strings.Builder
			var terminal error
			chatStreamEmitChunk = func(_ string, b []byte) error {
				out.Write(b)
				return nil
			}
			chatStreamClose = func(_ string, e error) { terminal = e }
			req := rpcExecutorRequest{StreamID: "confirm", Payload: []byte(`{"messages":[{"role":"user","content":"run"}],"tools":[` + tc.tool + `]}`)}
			executeStreamACP(req, cfg, agyOptions{HasTools: true})

			ids, notes := promptSessions(t, path)
			if len(ids) != tc.prompts {
				t.Fatalf("prompts=%d, want %d", len(ids), tc.prompts)
			}
			for i := 1; i < len(ids); i++ {
				if ids[i] != ids[0] {
					t.Fatal("confirmation left the session")
				}
			}
			if len(ids) >= 3 && (!strings.Contains(notes[2], "reply with only YES") || strings.Contains(notes[2], "DROPPED-30")) {
				t.Fatal("affirmation prompt missing or leaked a value")
			}
			s := out.String()
			if strings.Contains(s, "invoke_calls_noop") || strings.Contains(s, "never emit") || strings.Contains(s, "function_calls") {
				t.Fatal("draft or markup leaked to the client")
			}
			var calls []openAIToolCall
			for _, line := range strings.Split(s, "\n") {
				if !strings.HasPrefix(line, "data: {") {
					continue
				}
				var frame struct {
					Choices []struct {
						Delta struct {
							Content string           `json:"content"`
							Calls   []openAIToolCall `json:"tool_calls"`
						}
					}
				}
				if err := json.Unmarshal([]byte(line[6:]), &frame); err != nil {
					t.Fatal(err)
				}
				for _, ch := range frame.Choices {
					calls = append(calls, ch.Delta.Calls...)
				}
			}
			if tc.status == 422 {
				wantCode := errorCodeRequestScoped
				if tc.recovery == 0 {
					wantCode = "invalid_tool_call"
				}
				pe := asPluginError(terminal)
				if terminal == nil || pe == nil || pe.HTTPStatus != 422 || pe.Code != wantCode || len(calls) != 0 {
					t.Fatalf("want %s 422 without calls, got %v calls=%d", wantCode, terminal, len(calls))
				}
				return
			}
			if terminal != nil {
				t.Fatal(terminal)
			}
			if len(calls) != 1 || calls[0].Function.Name != tc.wantTool {
				t.Fatalf("calls=%d want one %s", len(calls), tc.wantTool)
			}
			args := calls[0].Function.Arguments
			switch tc.wantTool {
			case "terminal":
				var got struct{ Command string }
				if err := json.Unmarshal([]byte(args), &got); err != nil || got.Command != original {
					t.Fatal("altered or truncated command was dispatched")
				}
			case "edit":
				var got struct{ Change struct{ Text string } }
				if err := json.Unmarshal([]byte(args), &got); err != nil || got.Change.Text != "original" || strings.Contains(args, "changed") {
					t.Fatal("altered edit was dispatched")
				}
			}
		})
	}
}
