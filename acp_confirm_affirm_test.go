package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

const visionAnalyzeTool = `{"type":"function","function":{"name":"vision_analyze","parameters":{"properties":{"image_url":{"type":"string"},"question":{"type":"string"}},"required":["image_url","question"]}}}`

func writeConfirmFake(t *testing.T, cfg pluginConfig, first, confirmation, affirmation string) {
	t.Helper()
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
	raw := func(v string) string {
		b, _ := json.Marshal(v)
		return string(b)
	}
	t.Setenv("ACP_TEST_REPLY_JSON", raw(first))
	t.Setenv("ACP_REPAIR_JSON", raw(confirmation))
	t.Setenv("ACP_AFFIRM_JSON", raw(affirmation))
}

// Sanitized shape of the 2026-12-26 11:35 failure: the model restarts a
// malformed draft with four vision_analyze invokes using element-style
// argument tags. The trailing batch must be normalized and confirmed, not
// replanned into an already-requested read_file that stops with HTTP 422.
func TestACPSelfCorrectedElementTagBatch(t *testing.T) {
	const draftQuestion = "DRAFT QUESTION MUST NEVER BE DISPATCHED"
	questions := []string{"Describe image one carefully.", "What is wrong with image two?", "Compare image three dimensions.", "Suggest the fix for image four."}
	urls := []string{"https://example.test/image-1.png", "https://example.test/image-2.png", "https://example.test/image-3.png", "https://example.test/image-4.png"}

	tailElement := `<function_calls>`
	tailClean := `<function_calls>`
	for i := range questions {
		tailElement += `<invoke name="vision_analyze"><image_url>` + urls[i] + `</image_url><question>` + questions[i] + `</question></invoke>`
		tailClean += `<invoke name="vision_analyze"><parameter name="image_url">` + urls[i] + `</parameter><parameter name="question">` + questions[i] + `</parameter></invoke>`
	}
	tailElement += `</function_calls>`
	tailClean += `</function_calls>`
	head := `<function_calls>
<invoke name="vision_analyze">
<image_url>https://example.test/image-1.png</image_url>
<question>` + draftQuestion + `</question>
</invoke>
<invoke_analyze>
</invoke_analyze>
WHOA stop, I almost slipped a tag again — let's write strictly the 4 ` + "`vision_analyze`" + ` invokes cleanly with zero prose!
`
	altered := strings.Replace(tailClean, questions[1], "ALTERED QUESTION", 1)
	strictDraft := `<function_calls><invoke name="vision_analyze"><parameter name="image_url">` + urls[0] + `</parameter><parameter name="question">` + draftQuestion + `</parameter></invoke></function_calls>Oops.`

	for _, tc := range []struct {
		name, first, confirmation, affirmation string
		repairTags                             bool
		prompts, status                        int
	}{
		{"clean confirmation", head + tailElement, tailClean, "YES", true, 2, 200},
		{"element echo confirmation", head + tailElement, tailElement, "YES", true, 2, 200},
		{"altered confirmation", head + tailElement, altered, altered, true, 3, 422},
		{"local repair disabled", head + tailElement, tailClean, "YES", false, 2, 422},
		{"simulated transcript draft", strings.Replace(head, "WHOA stop", "--- message role=user ---\nWHOA stop", 1) + tailElement, tailClean, "YES", true, 1, 422},
		{"strict earlier batch", strictDraft + tailElement, tailClean, "YES", true, 2, 422},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempModelCache(t)
			cfg, _, _, path := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "vision@example.com")
			cfg.ACPDeferStreamStart = true
			cfg.ACPRecoveryTimeout = 5 * time.Second
			cfg.ACPRepairParameterTags = tc.repairTags
			writeConfirmFake(t, cfg, tc.first, tc.confirmation, tc.affirmation)

			emit, closeFn := chatStreamEmitChunk, chatStreamClose
			defer func() { chatStreamEmitChunk, chatStreamClose = emit, closeFn }()
			var out strings.Builder
			var terminal error
			chatStreamEmitChunk = func(_ string, b []byte) error {
				out.Write(b)
				return nil
			}
			chatStreamClose = func(_ string, e error) { terminal = e }
			req := rpcExecutorRequest{StreamID: "vision", Payload: []byte(`{"messages":[{"role":"user","content":"inspect images"}],"tools":[` + visionAnalyzeTool + `]}`)}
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
			s := out.String()
			if strings.Contains(s, draftQuestion) || strings.Contains(s, "WHOA stop") || strings.Contains(s, "invoke_analyze") || strings.Contains(s, "function_calls") {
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
							Calls []openAIToolCall `json:"tool_calls"`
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
				pe := asPluginError(terminal)
				if terminal == nil || pe == nil || pe.HTTPStatus != 422 || pe.Code != errorCodeRequestScoped || len(calls) != 0 {
					t.Fatalf("want request-scoped 422 without calls, got %v calls=%d", terminal, len(calls))
				}
				return
			}
			if terminal != nil {
				t.Fatal(terminal)
			}
			if len(calls) != len(questions) {
				t.Fatalf("calls=%d, want %d", len(calls), len(questions))
			}
			for i, c := range calls {
				var args struct {
					ImageURL string `json:"image_url"`
					Question string `json:"question"`
				}
				if c.Function.Name != "vision_analyze" || json.Unmarshal([]byte(c.Function.Arguments), &args) != nil || args.ImageURL != urls[i] || args.Question != questions[i] {
					t.Fatalf("call %d changed or reordered", i)
				}
			}
			if len(notes) >= 2 && !strings.Contains(notes[1], "Was the trailing block") {
				t.Fatal("missing confirmation prompt")
			}
		})
	}
}

const typedWriteFileTool = `{"type":"function","function":{"name":"write_file","parameters":{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}},"required":["path","content"]}}}`

// Sanitized shape of the 2026-12-26 20:49 failure: an unclosed outer wrapper
// with a dummy <invoke_calls></invoke_calls> draft, followed by a clean
// restarted <function_calls> batch. The clean trailing batch is the reference.
func TestACPRestartedWrapperWithDummyInvokeCalls(t *testing.T) {
	const path = "/root/.hermes/cache/scratch/model_build.py"
	const draft = "#!/usr/bin/env python3\nprint('draft')"
	const script = "#!/usr/bin/env python3\nprint('model')"
	draftCall := "<function_calls>\n<invoke name=\"write_file\">\n<parameter name=\"path\">" + path + "</parameter>\n<parameter name=\"content\">" + draft + "</parameter>\n</invoke>\n</function_calls>"
	first := "<function_calls>\n<invoke_calls>\n</invoke_calls>\n" + draftCall + "\n</function_calls>\nWait — I accidentally wrote `<invoke_calls>` instead of `<function_calls>`. Let me write the whole thing again from scratch! Here is the corrected call:\n```\n" + draftCall + "\n```\nNow let me write the complete final call: `<invoke_calls>`.<function_calls>\n<invoke name=\"write_file\">\n<parameter name=\"path\">" + path + "</parameter>\n<parameter name=\"content\">" + script + "</parameter>\n</invoke>\n</function_calls>"
	confirm := "<function_calls>\n<invoke name=\"write_file\">\n<parameter name=\"path\">" + path + "</parameter>\n<parameter name=\"content\">" + script + "</parameter>\n</invoke>\n</function_calls>"
	useTempModelCache(t)
	cfg, _, _, promptLog := setupFakeACP(t)
	cfg.AccountHome = t.TempDir()
	signInAccount(t, cfg.AccountHome, "restarted@example.com")
	cfg.ACPDeferStreamStart = true
	cfg.ACPRecoveryTimeout = 5 * time.Second
	writeConfirmFake(t, cfg, first, confirm, "YES")

	emit, closeFn := chatStreamEmitChunk, chatStreamClose
	defer func() { chatStreamEmitChunk, chatStreamClose = emit, closeFn }()
	var out strings.Builder
	var terminal error
	chatStreamEmitChunk = func(_ string, b []byte) error {
		out.Write(b)
		return nil
	}
	chatStreamClose = func(_ string, e error) { terminal = e }
	req := rpcExecutorRequest{StreamID: "restarted", Payload: []byte(`{"messages":[{"role":"user","content":"run"}],"tools":[` + typedWriteFileTool + `]}`)}
	executeStreamACP(req, cfg, agyOptions{HasTools: true})

	ids, notes := promptSessions(t, promptLog)
	if len(ids) != 2 {
		t.Fatalf("prompts=%d, want 2", len(ids))
	}
	if !strings.Contains(notes[1], "Was the trailing block") {
		t.Fatal("expected confirmation prompt for restarted trailing batch")
	}
	if terminal != nil {
		t.Fatal(terminal)
	}
	s := out.String()
	var calls []openAIToolCall
	var content strings.Builder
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
			content.WriteString(ch.Delta.Content)
			calls = append(calls, ch.Delta.Calls...)
		}
	}
	if len(calls) != 1 || calls[0].Function.Name != "write_file" {
		t.Fatalf("calls=%d, want one write_file", len(calls))
	}
	var args struct{ Path, Content string }
	if json.Unmarshal([]byte(calls[0].Function.Arguments), &args) != nil || args.Path != path || args.Content != script {
		t.Fatal("write_file arguments differ from the trailing clean batch")
	}
	if content.Len() != 0 || strings.Contains(s, "invoke_calls") || strings.Contains(s, "function_calls") {
		t.Fatal("draft or raw markup leaked")
	}
}

// A bare leading <invoke> block without the function_calls wrapper is a
// malformed leading tool attempt: with recovery it goes through the normal
// repair path instead of being rejected as a mixed reply or leaked as text.
func TestACPBareInvokeLeadingRepair(t *testing.T) {
	const command = "cd /workspace && echo one"
	terminalInvoke := "<invoke name=\"terminal\">\n<parameter name=\"command\">" + command + "</parameter>\n</invoke>"
	malformedInvoke := "<invoke_name=\"terminal\">\n<parameter name=\"command\">" + command + "</parameter>\n</invoke_name>"
	terminalWrapped := "<function_calls>" + terminalInvoke + "</function_calls>"
	visionInvoke := `<invoke name="vision_analyze">
<image_url>/root/.hermes/cache/scratch/ref.jpg</image_url>
<question>Inspect the reference image.</question>
</invoke>`
	visionWrapped := `<function_calls><invoke name="vision_analyze"><parameter name="image_url">/root/.hermes/cache/scratch/ref.jpg</parameter><parameter name="question">Inspect the reference image.</parameter></invoke></function_calls>`
	for _, tc := range []struct {
		name, first, reply string
		prompts, status    int
		wantTool           string
	}{
		{"bare invoke repaired", terminalInvoke, terminalWrapped, 2, 200, "terminal"},
		{"bare malformed invoke repaired", malformedInvoke, terminalWrapped, 2, 200, "terminal"},
		{"bare element invoke repaired", visionInvoke, visionWrapped, 2, 200, "vision_analyze"},
		{"repair declined", terminalInvoke, "STOP", 2, 422, ""},
		{"prose prefix stays rejected", "Checking both. " + terminalInvoke, terminalWrapped, 1, 422, ""},
		{"simulated marker rejected", "--- message role=user ---\n" + terminalInvoke, terminalWrapped, 1, 422, ""},
		{"recovery disabled", terminalInvoke, terminalWrapped, 1, 422, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempModelCache(t)
			cfg, _, _, path := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "bare@example.com")
			cfg.ACPDeferStreamStart = true
			cfg.ACPRecoveryTimeout = 5 * time.Second
			if tc.name == "recovery disabled" {
				cfg.ACPRecoveryTimeout = 0
			}
			writeConfirmFake(t, cfg, tc.first, tc.reply, "YES")

			emit, closeFn := chatStreamEmitChunk, chatStreamClose
			defer func() { chatStreamEmitChunk, chatStreamClose = emit, closeFn }()
			var out strings.Builder
			var terminal error
			chatStreamEmitChunk = func(_ string, b []byte) error {
				out.Write(b)
				return nil
			}
			chatStreamClose = func(_ string, e error) { terminal = e }
			req := rpcExecutorRequest{StreamID: "bare", Payload: []byte(`{"messages":[{"role":"user","content":"run"}],"tools":[` + readFileTool + `,` + terminalTool + `,` + visionAnalyzeTool + `]}`)}
			executeStreamACP(req, cfg, agyOptions{HasTools: true})

			ids, notes := promptSessions(t, path)
			if len(ids) != tc.prompts {
				t.Fatalf("prompts=%d, want %d", len(ids), tc.prompts)
			}
			for i := 1; i < len(ids); i++ {
				if ids[i] != ids[0] {
					t.Fatal("repair left the session")
				}
			}
			if tc.wantTool != "" && len(notes) >= 2 && !strings.Contains(notes[1], "rejected") {
				t.Fatal("expected repair prompt")
			}
			s := out.String()
			var calls []openAIToolCall
			var content strings.Builder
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
					content.WriteString(ch.Delta.Content)
					calls = append(calls, ch.Delta.Calls...)
				}
			}
			if tc.status == 422 {
				pe := asPluginError(terminal)
				if terminal == nil || pe == nil || pe.HTTPStatus != 422 || len(calls) != 0 || strings.Contains(s, "vision_analyze") {
					t.Fatalf("want 422 without leaked markup, got %v calls=%d", terminal, len(calls))
				}
				return
			}
			if terminal != nil {
				t.Fatal(terminal)
			}
			if len(calls) != 1 || calls[0].Function.Name != tc.wantTool {
				t.Fatalf("calls=%d, want one %s", len(calls), tc.wantTool)
			}
			if content.Len() != 0 {
				t.Fatalf("unexpected content: %q", content.String())
			}
			if strings.Contains(s, "function_calls") || strings.Contains(s, "<invoke") {
				t.Fatal("raw markup leaked as text")
			}
		})
	}
}

// Sanitized shape of the 2026-12-26 19:30 failure: a valid closed batch is
// followed by a bare <invoke> block outside any wrapper. Raw markup must not
// stream as text; it enters the repair path (or fails safely). Closed wrapper
// followed by ordinary prose or inline code examples stays text.
func TestACPStrayInvokeAfterWrapper(t *testing.T) {
	const command = "cd /workspace && echo one"
	batch := "<function_calls>\n<invoke name=\"terminal\">\n<parameter name=\"command\">" + command + "</parameter>\n</invoke>\n</function_calls>"
	stray := `<invoke name="vision_analyze">
<image_url>/root/.hermes/cache/scratch/ref.jpg</image_url>
<question>WAIT - don't call in parallel if it doesn't exist yet!</question>
</invoke>`
	for _, tc := range []struct {
		name, first, reply string
		prompts, status    int
		wantText           string
	}{
		{"stray invoke repaired", batch + "\n" + stray, batch, 2, 200, ""},
		{"repair declined", batch + "\n" + stray, "STOP", 2, 422, ""},
		{"plain prose stays text", batch + "\nThis is only a sample.", batch, 1, 200, "This is only a sample."},
		{"inline code mention stays text", batch + "\nUse `<invoke>` only inside a wrapper.", batch, 1, 200, "Use `<invoke>` only inside a wrapper."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempModelCache(t)
			cfg, _, _, path := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "stray@example.com")
			cfg.ACPDeferStreamStart = true
			cfg.ACPRecoveryTimeout = 5 * time.Second
			writeConfirmFake(t, cfg, tc.first, tc.reply, "YES")

			emit, closeFn := chatStreamEmitChunk, chatStreamClose
			defer func() { chatStreamEmitChunk, chatStreamClose = emit, closeFn }()
			var out strings.Builder
			var terminal error
			chatStreamEmitChunk = func(_ string, b []byte) error {
				out.Write(b)
				return nil
			}
			chatStreamClose = func(_ string, e error) { terminal = e }
			req := rpcExecutorRequest{StreamID: "stray", Payload: []byte(`{"messages":[{"role":"user","content":"run"}],"tools":[` + readFileTool + `,` + terminalTool + `,` + visionAnalyzeTool + `]}`)}
			executeStreamACP(req, cfg, agyOptions{HasTools: true})

			ids, notes := promptSessions(t, path)
			if len(ids) != tc.prompts {
				t.Fatalf("prompts=%d, want %d", len(ids), tc.prompts)
			}
			for i := 1; i < len(ids); i++ {
				if ids[i] != ids[0] {
					t.Fatal("repair left the session")
				}
			}
			if tc.prompts == 2 && tc.status == 200 && !strings.Contains(notes[1], "rejected") {
				t.Fatal("expected repair prompt")
			}
			s := out.String()
			var calls []openAIToolCall
			var content strings.Builder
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
					content.WriteString(ch.Delta.Content)
					calls = append(calls, ch.Delta.Calls...)
				}
			}
			if tc.status == 422 {
				pe := asPluginError(terminal)
				if terminal == nil || pe == nil || pe.HTTPStatus != 422 || len(calls) != 0 || strings.Contains(s, "vision_analyze") || strings.Contains(s, "DROPPED") {
					t.Fatalf("want 422 without leaked markup, got %v calls=%d", terminal, len(calls))
				}
				return
			}
			if terminal != nil {
				t.Fatal(terminal)
			}
			if tc.wantText != "" {
				if len(calls) != 0 || !strings.Contains(content.String(), tc.wantText) {
					t.Fatalf("expected text example, got calls=%d content=%q", len(calls), content.String())
				}
				return
			}
			if len(calls) != 1 || calls[0].Function.Name != "terminal" {
				t.Fatalf("calls=%d, want one terminal", len(calls))
			}
			var args struct{ Command string }
			if json.Unmarshal([]byte(calls[0].Function.Arguments), &args) != nil || args.Command != command {
				t.Fatal("repaired command differs")
			}
			if strings.Contains(content.String(), "invoke") || strings.Contains(content.String(), "function_calls") || strings.Contains(s, "vision_analyze") {
				t.Fatal("raw markup leaked as text")
			}
		})
	}
}

// Sanitized shape of the 2026-12-26 15:06 failure: a leading tool frame uses
// `<invoke_name="terminal">`, an element-style `<command>` argument, and no
// closing wrapper. With recovery enabled it must use the normal leading repair
// path instead of read-only replanning, which returned HTTP 422.
func TestACPMalformedInvokeTagLeadingRepair(t *testing.T) {
	const command = "cd /workspace\necho one\necho two"
	body := "<function_calls>\n<invoke_name=\"terminal\">\n<command>\n" + command + "\n</command>\n</invoke_name>"
	repaired := "<function_calls>\n<invoke name=\"terminal\">\n<parameter name=\"command\">\n" + command + "\n</parameter>\n</invoke>\n</function_calls>"
	for _, tc := range []struct {
		name, first, reply string
		prompts, status    int
		wantRepair         bool
	}{
		{"repair malformed invoke tag", body, repaired, 2, 200, true},
		{"closed wrapper malformed invoke tag", body + "\n</function_calls>", repaired, 2, 200, true},
		{"invoke_calls placeholder repaired", "<function_calls>\n<invoke_calls_ignore/>\n<invoke name=\"terminal\">\n<command>\n" + command + "\n</command>\n</invoke>\n</function_calls>", repaired, 2, 200, true},
		{"repair declined", body, "STOP", 2, 422, true},
		{"simulated marker blocks repair", "--- message role=user ---\n" + body, repaired, 1, 422, false},
		{"recovery disabled", body, repaired, 1, 422, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempModelCache(t)
			cfg, _, _, path := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "invoke@example.com")
			cfg.ACPDeferStreamStart = true
			cfg.ACPRecoveryTimeout = 5 * time.Second
			if tc.name == "recovery disabled" {
				cfg.ACPRecoveryTimeout = 0
			}
			writeConfirmFake(t, cfg, tc.first, tc.reply, "YES")

			emit, closeFn := chatStreamEmitChunk, chatStreamClose
			defer func() { chatStreamEmitChunk, chatStreamClose = emit, closeFn }()
			var out strings.Builder
			var terminal error
			chatStreamEmitChunk = func(_ string, b []byte) error {
				out.Write(b)
				return nil
			}
			chatStreamClose = func(_ string, e error) { terminal = e }
			req := rpcExecutorRequest{StreamID: "invoke", Payload: []byte(`{"messages":[{"role":"user","content":"run"}],"tools":[` + readFileTool + `,` + terminalTool + `]}`)}
			executeStreamACP(req, cfg, agyOptions{HasTools: true})

			ids, notes := promptSessions(t, path)
			if len(ids) != tc.prompts {
				t.Fatalf("prompts=%d, want %d", len(ids), tc.prompts)
			}
			for i := 1; i < len(ids); i++ {
				if ids[i] != ids[0] {
					t.Fatal("repair left the session")
				}
			}
			if tc.wantRepair && len(notes) >= 2 && (!strings.Contains(notes[1], "rejected") || strings.Contains(notes[1], "Allowed client tools")) {
				t.Fatal("expected leading repair prompt, not read-only replan")
			}
			s := out.String()
			if strings.Contains(s, "invoke_name") || strings.Contains(s, "function_calls") {
				t.Fatal("malformed markup leaked to the client")
			}
			var calls []openAIToolCall
			for _, line := range strings.Split(s, "\n") {
				if !strings.HasPrefix(line, "data: {") {
					continue
				}
				var frame struct {
					Choices []struct {
						Delta struct {
							Calls []openAIToolCall `json:"tool_calls"`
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
				pe := asPluginError(terminal)
				if terminal == nil || pe == nil || pe.HTTPStatus != 422 || len(calls) != 0 {
					t.Fatalf("want 422 without calls, got %v calls=%d", terminal, len(calls))
				}
				return
			}
			if terminal != nil {
				t.Fatal(terminal)
			}
			if len(calls) != 1 || calls[0].Function.Name != "terminal" {
				t.Fatalf("calls=%d, want one terminal", len(calls))
			}
			var args struct{ Command string }
			if json.Unmarshal([]byte(calls[0].Function.Arguments), &args) != nil || args.Command != command {
				t.Fatal("repaired command differs")
			}
		})
	}
}

// Sanitized shape of the 2026-12-26 11:58 failure: inline code in the prose
// mentions `<parameter name="command">` without a closing tag, then the
// model writes a clean trailing terminal batch. Prose examples must not look
// like an open parameter and block the self-corrected reference.
func TestACPSelfCorrectedInlineCodeHead(t *testing.T) {
	const command = "cat > /tmp/marbot-check.txt <<'EOF'\necho one\necho two\nEOF\ncat /tmp/marbot-check.txt"
	trailing := "<function_calls>\n<invoke name=\"terminal\">\n<parameter name=\"command\">" + command + "</parameter>\n</invoke>\n</function_calls>"
	prose := "<function_calls>\n<invoke_calls_noop>\n</invoke_calls_noop>\n</function_calls>\nWait no, don't do that! Let's write a clean `<function_calls>` with `<invoke name=\"terminal\">` and `<parameter name=\"command\">`."
	altered := strings.Replace(trailing, "\necho two", "", 1)
	if altered == trailing {
		t.Fatal("fixture failed to alter the command")
	}
	for _, tc := range []struct {
		name, confirmation, affirmation string
		prompts, status                 int
	}{
		{"clean confirmation", trailing, "YES", 2, 200},
		{"drifted confirmation affirmed", altered, "YES", 3, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempModelCache(t)
			cfg, _, _, path := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "inline@example.com")
			cfg.ACPDeferStreamStart = true
			cfg.ACPRecoveryTimeout = 5 * time.Second
			writeConfirmFake(t, cfg, prose+trailing, tc.confirmation, tc.affirmation)

			emit, closeFn := chatStreamEmitChunk, chatStreamClose
			defer func() { chatStreamEmitChunk, chatStreamClose = emit, closeFn }()
			var out strings.Builder
			var terminal error
			chatStreamEmitChunk = func(_ string, b []byte) error {
				out.Write(b)
				return nil
			}
			chatStreamClose = func(_ string, e error) { terminal = e }
			req := rpcExecutorRequest{StreamID: "inline", Payload: []byte(`{"messages":[{"role":"user","content":"run"}],"tools":[` + terminalTool + `]}`)}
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
			if tc.prompts == 3 && !strings.Contains(notes[2], "reply with only YES") {
				t.Fatal("missing affirmation prompt")
			}
			s := out.String()
			if terminal != nil {
				t.Fatal(terminal)
			}
			if strings.Contains(s, "invoke_calls_noop") || strings.Contains(s, "Wait no") || strings.Contains(s, "function_calls") {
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
							Calls []openAIToolCall `json:"tool_calls"`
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
			if len(calls) != 1 || calls[0].Function.Name != "terminal" {
				t.Fatalf("calls=%d, want one terminal", len(calls))
			}
			var args struct{ Command string }
			if json.Unmarshal([]byte(calls[0].Function.Arguments), &args) != nil || args.Command != command {
				t.Fatal("original command was not dispatched exactly")
			}
		})
	}
}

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
