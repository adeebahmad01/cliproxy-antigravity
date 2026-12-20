package main

import (
	"encoding/json"
	"strings"
	"testing"
)

const readFileTool = `{"type":"function","function":{"name":"read_file","parameters":{"properties":{"path":{"type":"string"},"start_line":{"type":"integer"},"end_line":{"type":"integer"}},"required":["path"]}}}`
const terminalTool = `{"type":"function","function":{"name":"terminal","parameters":{"properties":{"command":{"type":"string"},"timeout_ms":{"type":"integer"}}}}}`

func TestRepairParameterTags(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(readFileTool), json.RawMessage(terminalTool)}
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
