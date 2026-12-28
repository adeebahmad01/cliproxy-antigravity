package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

const reliabilityStepsTool = `{"type":"function","function":{"name":"steps","parameters":{"properties":{"steps":{"type":"array"},"note":{"type":"string"}},"required":["steps"]}}}`

func TestToolCallReliabilityCorpus(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(reliabilityStepsTool), json.RawMessage(typedEditTool)}
	for _, tc := range []struct {
		name, reply string
		want        string
	}{
		{
			"unquoted steps",
			`<function_calls><invoke name="steps"><parameter name=steps>["one","two"]</parameter></invoke></function_calls>`,
			`{"steps":["one","two"]}`,
		},
		{
			"single-quoted unclosed steps",
			`<function_calls><invoke name="steps"><parameter name='steps>["one"]</parameter></invoke></function_calls>`,
			`{"steps":["one"]}`,
		},
		{
			"extra type attribute steps",
			`<function_calls><invoke name="steps"><parameter name="steps" type="array">["one"]</parameter></invoke></function_calls>`,
			`{"steps":["one"]}`,
		},
		{
			"code-bearing edit value",
			`<function_calls><invoke name="edit"><change>{"text":"Array<string> typeof PolicyClass"}</change></invoke></function_calls>`,
			`{"change":{"text":"Array\u003cstring\u003e typeof PolicyClass"}}`,
		},
		{
			"undeclared element stays rejected",
			`<function_calls><invoke name="steps"><other>["one"]</other></invoke></function_calls>`,
			"",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixed, n := repairParameterTags(tc.reply, tools)
			reply := tc.reply
			if n > 0 {
				reply = fixed
			}
			calls, ok := parseToolCalls(reply, tools)
			if tc.want == "" {
				if ok || len(calls) != 0 {
					t.Fatalf("expected rejection, got ok=%v calls=%v", ok, calls)
				}
				return
			}
			if !ok || len(calls) != 1 || calls[0].Function.Arguments != tc.want {
				t.Fatalf("got ok=%v calls=%v, want %s", ok, calls, tc.want)
			}
			if !json.Valid([]byte(calls[0].Function.Arguments)) {
				t.Fatalf("invalid arguments: %s", calls[0].Function.Arguments)
			}
		})
	}
}

func TestRepairParameterTagsValueInvariants(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(reliabilityStepsTool)}
	const value = `["<string>","<PolicyClass>","<typeof>"]`
	for _, tc := range []struct {
		name, opening, closing string
		wantRepair             bool
	}{
		{"canonical", `<parameter name="steps">`, `</parameter>`, false},
		{"unquoted", `<parameter name=steps>`, `</parameter>`, true},
		{"single quoted unclosed", `<parameter name='steps>`, `</parameter>`, true},
		{"unterminated double quote", `<parameter name="steps>`, `</parameter>`, true},
		{"type attribute", `<parameter name="steps" type="array">`, `</parameter>`, true},
		{"element", `<steps>`, `</steps>`, true},
		{"element closed by parameter", `<steps>`, `</parameter>`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := `<function_calls><invoke name="steps">` + tc.opening + value + tc.closing + `</invoke></function_calls>`
			fixed, n := repairParameterTags(reply, tools)
			if tc.wantRepair && n == 0 {
				t.Fatal("expected local tag repair")
			}
			if n > 0 {
				reply = fixed
			}
			calls, ok := parseToolCalls(reply, tools)
			if !ok || len(calls) != 1 {
				t.Fatalf("parse failed: ok=%v calls=%v reply=%q", ok, calls, reply)
			}
			var args map[string]json.RawMessage
			if err := json.Unmarshal([]byte(calls[0].Function.Arguments), &args); err != nil {
				t.Fatalf("arguments JSON invalid: %v (%s)", err, calls[0].Function.Arguments)
			}
			if got, want := canonJSON(args["steps"]), canonJSON(json.RawMessage(value)); got != want {
				t.Fatalf("value changed: got %s want %s", got, want)
			}
		})
	}
}

func TestNativeActivityBlocksLocalRepair(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(typedEditTool)}
	cfg := defaultConfig()
	cfg.ACPRepairParameterTags = true
	cfg.ToolCallRepairAttempts = 2
	opts := agyOptions{recovery: &acpRecovery{timeout: time.Second}}
	result := agyResult{
		Response:   `<function_calls><invoke name="edit"><change>{"text":"new"}</change></invoke></function_calls>`,
		completion: acpCompletion{stop: "end_turn", calls: 1},
	}
	plan := &acpPlan{tools: tools}
	_, _, err := recoverACPBatch(context.Background(), cfg, opts, plan, result, nil, nil)
	if err == nil || asPluginError(err).Code != "invalid_tool_call" {
		t.Fatalf("native activity must block local repair, got err=%v", err)
	}
}

func TestSchemaRejectionReportsCallPosition(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(reliabilityStepsTool)}
	calls := []openAIToolCall{
		{Function: openAIFunctionCallDesc{Name: "steps", Arguments: `{"steps":[]}`}},
		{Function: openAIFunctionCallDesc{Name: "steps", Arguments: `{}`}},
	}
	reason, pos := acpSchemaRejectionAt(calls, tools)
	if reason != "missing_required_parameter" || pos != 2 {
		t.Fatalf("got reason=%q pos=%d, want missing_required_parameter at call 2", reason, pos)
	}
	if toolFailureSignature(reason, pos, true) == toolFailureSignature(reason, 1, true) {
		t.Fatal("schema signature must include call position")
	}
}

func TestReplanToolsIncludesHermesReadOnly(t *testing.T) {
	var tools []json.RawMessage
	for _, name := range []string{"read_file", "search_files", "web_search", "web_extract", "skills_list", "skill_view", "find_path", "grep", "list_directory", "diagnostics", "write_file", "patch", "terminal", "skill_manage"} {
		raw, _ := json.Marshal(map[string]any{"type": "function", "function": map[string]any{"name": name, "parameters": map[string]any{"properties": map[string]any{}}}})
		tools = append(tools, raw)
	}
	got := replanTools(tools)
	want := map[string]bool{"read_file": true, "search_files": true, "web_search": true, "web_extract": true, "skills_list": true, "skill_view": true, "find_path": true, "grep": true, "list_directory": true, "diagnostics": true}
	if len(got) != len(want) {
		t.Fatalf("replanTools = %v, want %v", got, want)
	}
	for _, name := range got {
		if !want[name] {
			t.Fatalf("unexpected safe replan tool %q in %v", name, got)
		}
	}
}

func FuzzRepairParameterTags(f *testing.F) {
	f.Add(`<parameter name="steps">`, `["one"]`, `</parameter>`)
	f.Add(`<parameter name=steps>`, `["one"]`, `</steps>`)
	f.Add(`<parameter name="steps" type="array">`, `["<string>"]`, `</parameter>`)
	f.Fuzz(func(t *testing.T, opening, value, closing string) {
		if len(opening)+len(value)+len(closing) > 4096 {
			return
		}
		input := opening + value + closing
		for _, marker := range []string{"<function_calls", "</function_calls", "<invoke", "</invoke"} {
			if strings.Contains(input, marker) {
				return
			}
		}
		reply := `<function_calls><invoke name="steps">` + input + `</invoke></function_calls>`
		tools := []json.RawMessage{json.RawMessage(reliabilityStepsTool)}
		fixed, n := repairParameterTags(reply, tools)
		if n == 0 {
			return
		}
		calls, ok := parseToolCalls(fixed, tools)
		if ok {
			if len(calls) != 1 || !json.Valid([]byte(calls[0].Function.Arguments)) {
				t.Fatalf("invalid repaired batch n=%d reply=%q", n, fixed)
			}
		} else if len(calls) != 0 {
			t.Fatalf("partial repaired batch n=%d reply=%q", n, fixed)
		}
		if strings.Contains(fixed, "<function_calls><invoke") == false {
			t.Fatalf("repaired batch lost wrapper: %q", fixed)
		}
	})
}
