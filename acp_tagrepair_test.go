package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const readFileTool = `{"type":"function","function":{"name":"read_file","parameters":{"properties":{"path":{"type":"string"},"start_line":{"type":"integer"},"end_line":{"type":"integer"}},"required":["path"]}}}`
const terminalTool = `{"type":"function","function":{"name":"terminal","parameters":{"properties":{"command":{"type":"string"},"timeout_ms":{"type":"integer"}}}}}`
const stepsTool = `{"type":"function","function":{"name":"steps","parameters":{"properties":{"steps":{"type":"array"}}}}}`

func TestRepairParameterTags(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(readFileTool), json.RawMessage(terminalTool), json.RawMessage(stepsTool), json.RawMessage(typedEditTool)}
	const read = `<invoke name="read_file">` + "\n" + `<parameter name="path">README.md</parameter>` + "\n"
	const second = `<invoke name="read_file">` + "\n" + `<parameter name="path">go.mod</parameter>` + "\n</invoke>\n"
	for _, tc := range []struct {
		name, reply string
		want        []string // arguments per call; nil means no local repair
	}{
		// Observed in production on 2026-12-20.
		{"element tags", "<function_calls>\n" + read + "<start_line>1</start_line>\n<end_line>200</end_line>\n</invoke>\n" + second + "</function_calls>",
			[]string{`{"end_line":200,"path":"README.md","start_line":1}`, `{"path":"go.mod"}`}},
		{"unterminated name quote", "<function_calls>\n" + read + "<start_line>1</start_line>\n" + `<parameter name="end_line>200</parameter>` + "\n</invoke>\n</function_calls>",
			[]string{`{"end_line":200,"path":"README.md","start_line":1}`}},
		{"shorthand tag", "<function_calls>\n<invoke name=\"terminal\">\n<parameter name=\"command\">pnpm build</parameter>\n<timeout_ms\">180000</parameter>\n</invoke>\n</function_calls>",
			[]string{`{"command":"pnpm build","timeout_ms":180000}`}},
		{"duplicate closing wrapper", "<function_calls>\n" + second + "</function_calls>\n</function_calls>",
			[]string{`{"path":"go.mod"}`}},
		{"element closed by parameter", "<function_calls>\n" + read + "<start_line>1</parameter>\n</invoke>\n</function_calls>",
			[]string{`{"path":"README.md","start_line":1}`}},
		{"unquoted name", "<function_calls>\n<invoke name=\"terminal\">\n<parameter name=command>pnpm build</parameter>\n</invoke>\n</function_calls>",
			[]string{`{"command":"pnpm build"}`}},
		{"single quoted unclosed name", "<function_calls>\n<invoke name=\"terminal\">\n<parameter name='command>pnpm build</parameter>\n</invoke>\n</function_calls>",
			[]string{`{"command":"pnpm build"}`}},
		{"extra type attribute", "<function_calls>\n<invoke name=\"terminal\">\n<parameter name=\"command\" type=\"string\">pnpm build</parameter>\n</invoke>\n</function_calls>",
			[]string{`{"command":"pnpm build"}`}},
		{"steps element", "<function_calls>\n<invoke name=\"steps\">\n<steps>[\"one\"]</steps>\n</invoke>\n</function_calls>",
			[]string{`{"steps":["one"]}`}},
		{"code-bearing value", "<function_calls>\n<invoke name=\"edit\">\n<change>{\"code\":\"Array<string> PolicyClass typeof\"}</change>\n</invoke>\n</function_calls>",
			[]string{`{"change":{"code":"Array\u003cstring\u003e PolicyClass typeof"}}`}},
		// Never guessed.
		{"undeclared element", "<function_calls>\n" + read + "<offset>1</offset>\n</invoke>\n</function_calls>", nil},
		{"key of another tool", "<function_calls>\n" + read + "<timeout_ms>1</timeout_ms>\n</invoke>\n</function_calls>", nil},
		{"element without close", "<function_calls>\n" + read + "<start_line>1\n</invoke>\n</function_calls>", nil},
		{"protocol marker in value", "<function_calls>\n" + read + "<start_line>1<invoke name=\"read_file\"></start_line>\n</invoke>\n</function_calls>", nil},
		{"missing invoke close", "<function_calls>\n" + read + "<start_line>1</start_line>\n</function_calls>", nil},
		{"already valid", "<function_calls>\n" + second + "</function_calls>", nil},
		{"prose before block", "Checking.\n<function_calls>\n" + read + "<start_line>1</start_line>\n</invoke>\n</function_calls>", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixed, n := repairParameterTags(tc.reply, tools)
			if tc.want == nil {
				if n != 0 {
					t.Fatalf("repaired %d tag(s): %q", n, fixed)
				}
				return
			}
			calls, ok := parseToolCalls(fixed, tools)
			if n == 0 || !ok || len(calls) != len(tc.want) {
				t.Fatalf("n=%d ok=%t calls=%d fixed=%q", n, ok, len(calls), fixed)
			}
			for i, c := range calls {
				if canonJSON(json.RawMessage(c.Function.Arguments)) != tc.want[i] {
					t.Fatalf("call %d args = %s, want %s", i, c.Function.Arguments, tc.want[i])
				}
			}
		})
	}
}

// A value that merely mentions element tags is copied, never reinterpreted.
func TestRepairParameterTagsLeavesValuesAlone(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(terminalTool)}
	reply := "<function_calls>\n<invoke name=\"terminal\">\n<parameter name=\"command\">echo '<timeout_ms>5</timeout_ms>'</parameter>\n<timeout_ms>10</timeout_ms>\n</invoke>\n</function_calls>"
	fixed, n := repairParameterTags(reply, tools)
	calls, ok := parseToolCalls(fixed, tools)
	if n != 1 || !ok || len(calls) != 1 {
		t.Fatalf("n=%d ok=%t fixed=%q", n, ok, fixed)
	}
	var args struct {
		Command   string
		TimeoutMS int `json:"timeout_ms"`
	}
	if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil || args.Command != "echo '<timeout_ms>5</timeout_ms>'" || args.TimeoutMS != 10 {
		t.Fatalf("args = %s", calls[0].Function.Arguments)
	}
}

func TestHandoffFindings(t *testing.T) {
	for _, request := range []string{"I need your permission to continue.", "Please approve this action.", "I can proceed once you give me the go-ahead.", "Can you send me the missing file?", "Boleh saya lanjutkan?", "Mohon izin untuk melanjutkan.", "Tolong kirim file itu.", "¿Me das permiso para continuar?", "请确认。", "هل أتابع؟", "Can I continue? Waiting."} {
		raw, _ := json.Marshal(map[string]any{"status": "complete", "findings": []string{"Verified three mismatches. " + request, "No edits made."}})
		if got := renderHandoff(string(raw)); got != "Blocked: Verified three mismatches.\nNo edits made." {
			t.Errorf("request %q: %q", request, got)
		}
	}
	for _, fact := range []string{"The parser rejects the literal string “Please confirm”.", "The flag is `Please approve this action.`", "The command requires permission to run.", "Permission was denied. No edits made.", "The prompt says \"Can I retry?\".", "Verified the endpoint https://example.com/items?id=7 returns 404.", "The code uses user?.name in app.ts.", "Verified the endpoint https://example.com/items returns 404."} {
		raw, _ := json.Marshal(map[string]any{"status": "complete", "findings": []string{fact}})
		if got := renderHandoff(string(raw)); got != fact {
			t.Errorf("lost finding %q: %q", fact, got)
		}
	}
	raw, _ := json.Marshal(map[string]any{"status": "complete", "findings": []string{"发现三处差异。是否继续?请回复。"}})
	if got := renderHandoff(string(raw)); got != "Blocked: 发现三处差异。" {
		t.Errorf("unspaced multilingual question was not blocked: %q", got)
	}
}

func TestACPMixedTagRecovery(t *testing.T) {
	const element = `<function_calls><invoke name="edit"><change>{"text":"x"}</change></invoke></function_calls>`
	const clean = `<function_calls><invoke name="edit"><parameter name="change">{"text":"x"}</parameter></invoke></function_calls>`
	const noKey = `<function_calls><invoke name="edit"><parameter>{"text":"x"}</parameter></invoke></function_calls>`
	for _, tc := range []struct {
		name, original, reply string
		wantCalls, wantText   bool
	}{
		{"canonical confirmation", element, clean, true, false},
		{"echoed element", element, element, true, false},
		{"changed", element, strings.Replace(clean, `"x"`, `"y"`, 1), false, false},
		{"unverifiable", noKey, clean, false, false},
		{"handoff", noKey, `{"status":"blocked","findings":["The file was not available. No edits made."]}`, false, true},
		{"indirect", noKey, "I can proceed once you give me the go-ahead.", false, true},
		{"missing input", noKey, "Can you send me the missing file?", false, true},
		{"Indonesian", noKey, "Boleh saya lanjutkan?", false, true},
		{"Spanish", noKey, "¿Me das permiso para continuar?", false, true},
		{"partial", noKey, `{"status":"blocked","findings":["Three mismatches verified.","Belum ada perubahan."],"request":"Please approve this action."}`, false, true},
		{"quoted", noKey, `{"status":"blocked","findings":["The parser rejects the literal string “Please confirm”."]}`, false, true},
		{"permission request", noKey, "Please allow retrying individual terminal commands.", false, true},
		{"approval", noKey, "Please approve this action.", false, true},
		{"permission", noKey, "I need your permission to continue.", false, true},
		{"question", noKey, "Could you let me run the command?", false, true},
		{"permission documented", noKey, `{"status":"blocked","findings":["Permission was denied. No edits made."]}`, false, true},
		{"embedded question", noKey, `{"status":"blocked","findings":["Verified three issues.","Boleh saya lanjutkan?"]}`, false, true},
		{"escaped markup", noKey, `{"status":"complete","findings":["\u003cinvoke name=x>"]}`, false, false},
		{"empty complete", noKey, `{"status":"complete","findings":[]}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempModelCache(t)
			cfg, path := parkFakeACP(t, false)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "test@example.com")
			cfg.ACPRepairParameterTags = true
			cfg.ACPRecoveryTimeout = 5 * time.Second
			first, _ := json.Marshal("Checking.\n" + tc.original)
			reply, _ := json.Marshal(tc.reply)
			t.Setenv("ACP_TEST_REPLY_JSON", string(first))
			t.Setenv("ACP_REPAIR_JSON", string(reply))
			out, err := runParkStream(t, cfg, parkHistory)
			ids, notes := promptSessions(t, path)
			wantPrompts := 2
			if tc.name == "changed" {
				wantPrompts = 3
			}
			for i := range ids {
				if len(ids) != wantPrompts || ids[i] != ids[0] {
					t.Fatalf("expected %d same-session prompt(s), got %d", wantPrompts, len(ids))
				}
			}
			if strings.Contains(notes[1], "ask for the smallest missing input") || !strings.Contains(notes[1], "not a permission denial") {
				t.Error("recovery instructions invite a permission round trip")
			}
			if strings.Contains(out, "<invoke") || strings.Contains(out, "function_calls") || strings.Contains(out, "Please allow") || strings.Count(out, "Checking.") != 1 {
				t.Fatal("leaked internal response or repeated progress")
			}
			if tc.name == "embedded question" && (!strings.Contains(out, "Verified three issues.") || strings.Contains(out, "Boleh")) {
				t.Error("lost findings or forwarded question")
			}
			if tc.name == "permission documented" && !strings.Contains(out, "Permission was denied.") {
				t.Error("lost real denial")
			}
			if tc.name == "partial" && (!strings.Contains(out, "Three mismatches verified.") || !strings.Contains(out, "Belum ada perubahan.") || strings.Contains(out, "Please approve")) {
				t.Error("failed to preserve just the findings")
			}
			if tc.name == "quoted" && !strings.Contains(out, "The parser rejects the literal string “Please confirm”.") {
				t.Error("lost quoted finding")
			}
			if tc.wantText && strings.Contains(out, tc.reply) && !strings.HasPrefix(tc.reply, "Blocked:") {
				t.Fatal("interactive handoff was forwarded")
			}
			if (err == nil) != (tc.wantCalls || tc.wantText) || (strings.Count(out, `"name":"edit"`) == 1) != tc.wantCalls || strings.Contains(out, "Blocked:") != tc.wantText {
				t.Fatalf("wrong recovery outcome: %v, tool=%t", err, strings.Contains(out, `"tool_calls"`))
			}
		})
	}
}

func TestACPLocalTagRepairBeforeLargeBatchReplan(t *testing.T) {
	cfg, promptLog := parkFakeACP(t, false)
	cfg.ACPRepairParameterTags = true
	cfg.ACPRecoveryTimeout = 5 * time.Second
	const good = `<invoke name="edit"><parameter name="change">{"text":"v"}</parameter></invoke>`
	large := "<function_calls>" + strings.Replace(good, `<parameter name="change">`, `<change>`, 1)
	for i := 1; i < 9; i++ {
		large += good
	}
	large += "</function_calls>"
	raw, _ := json.Marshal(large)
	t.Setenv("ACP_TEST_REPLY_JSON", string(raw))
	emit, closeFn := chatStreamEmitChunk, chatStreamClose
	defer func() { chatStreamEmitChunk, chatStreamClose = emit, closeFn }()
	var stream strings.Builder
	chatStreamEmitChunk = func(_ string, b []byte) error { stream.Write(b); return nil }
	var terminal error
	chatStreamClose = func(_ string, err error) { terminal = err }
	executeStreamACP(rpcExecutorRequest{StreamID: "large", Payload: []byte(`{"messages":[` + parkHistory + `],"tools":[` + typedEditTool + `,` + readFileTool + `]}`)}, cfg, agyOptions{HasTools: true})
	if terminal != nil {
		t.Fatalf("large batch local repair failed: %v", terminal)
	}
	if !strings.Contains(stream.String(), `"tool_calls"`) || strings.Count(stream.String(), `"name":"edit"`) != 9 {
		t.Fatalf("missing repaired large batch: %s", stream.String())
	}
	if ids, _ := promptSessions(t, promptLog); len(ids) != 1 {
		t.Fatalf("prompts = %d; want local repair before replan", len(ids))
	}
}

func TestACPLocalTagRepairSkipsModelRepair(t *testing.T) {
	cfg, promptLog := parkFakeACP(t, false)
	cfg.ACPRepairParameterTags = true
	bad, _ := json.Marshal("<function_calls>\n<invoke name=\"edit\">\n<change>{\"text\":\"x\"}</change>\n</invoke>\n</function_calls>\n</function_calls>")
	t.Setenv("ACP_TEST_REPLY_JSON", string(bad))
	out, err := runParkStream(t, cfg, parkHistory)
	if err != nil {
		t.Fatalf("local repair failed: %v", err)
	}
	if !strings.Contains(out, `"tool_calls"`) || !strings.Contains(out, `\"text\":\"x\"`) {
		t.Fatalf("missing repaired call: %s", out)
	}
	if ids, _ := promptSessions(t, promptLog); len(ids) != 1 {
		t.Fatalf("prompts = %d; want no model repair turn", len(ids))
	}
	// Without the option the model is asked to repair, as before.
	cfg.ACPRepairParameterTags = false
	dropAllConvs()
	if _, err := runParkStream(t, cfg, parkHistory); err == nil {
		t.Fatal("malformed batch accepted without the option")
	}
}
