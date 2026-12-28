package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSelfCorrectedBatch(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(typedEditTool)}
	call := func(v string) string {
		return `<invoke name="edit"><parameter name="change">{"text":"` + v + `"}</parameter></invoke>`
	}
	good := "<function_calls>\n" + call("one") + "\n" + call("two") + "\n</function_calls>"
	for _, tc := range []struct {
		name, block string
		want        int
	}{
		// Observed: a nested wrapper, an apology, then a clean batch.
		{"nested wrapper", "<function_calls>\n<invoke_calls>\n" + call("one") + "\n<invoke_calls>\n" + call("two") + "\n</invoke_calls>Wait - oops! Let me write it cleanly." + good, 2},
		{"repeated close", "<function_calls>\n<invoke_calls>\n" + call("one") + "\n</function_calls>\n</function_calls>Oops." + good, 2},
		{"placeholder draft", "<function_calls>\n<invoke_calls_placeholder/>\n</function_calls>\nWait no." + good, 2},
		{"clean batch is broken too", "<function_calls>\n<invoke_calls_placeholder/>\n</function_calls>\nWait no.<function_calls>\n<invoke_code>x</invoke_code>\n</function_calls>", 0},
		{"valid draft is not a correction", good + "\nAlso:\n" + good, 0},
		{"text after clean batch", "<function_calls><invoke_calls>" + call("one") + "</function_calls>Oops." + good + "\nDone.", 0},
		{"single batch", good, 0},
		{"inside a parameter value", `<function_calls><invoke name="edit"><parameter name="change">example ` + good, 0},
		{"transcript in draft", "<function_calls><invoke_calls>\n--- message role=user ---\n</function_calls>" + good, 0},
		{"undeclared tool", "<function_calls><invoke_calls></function_calls>Oops." + strings.ReplaceAll(good, `name="edit"`, `name="other"`), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := selfCorrectedBatch(tc.block, tools); len(got) != tc.want {
				t.Fatalf("calls = %d; want %d", len(got), tc.want)
			}
		})
	}
}

func TestContinuationAnswerAllowsProtocolWordsInProse(t *testing.T) {
	for answer, want := range map[string]bool{
		"Set `parallel_tool_calls: false` in the client settings.":  true,
		"The API returns a `tool_calls` array and a finish_reason.": true,
		"Use <function_calls> to call tools.":                       false,
		"```tool_calls\n<invoke name=\"edit\"></invoke>\n```":       false,
		"invalid client tool call":                                  false,
		"STOP":                                                      false,
		"<invoke name=\"edit\"><parameter name=\"x\">1</parameter>": false,
	} {
		if got := isContinuationAnswer(answer); got != want {
			t.Errorf("isContinuationAnswer(%q) = %t; want %t", answer, got, want)
		}
	}
}

func TestProtocolTagShape(t *testing.T) {
	got := protocolTagShape("<function_calls>\n<invoke_calls>\n<invoke name=\"a\"><parameter name=\"q\">secret <b>value</b></parameter></invoke>\n</invoke_calls></function_calls>")
	if got != "function_calls,invoke_calls,invoke,parameter" {
		t.Fatalf("shape = %q", got)
	}
	if strings.Contains(got, "secret") {
		t.Fatal("shape leaked a value")
	}
	// A literal closing tag inside a value is data; the value continues to its
	// structural close and its elements stay out of the shape.
	got = protocolTagShape("<function_calls><invoke name=\"edit\"><parameter name=\"change\">\"</parameter> <USER_REQUEST>\"</parameter></invoke></function_calls>")
	if got != "function_calls,invoke,parameter" {
		t.Fatalf("shape with closing tag in value = %q", got)
	}
	got = protocolTagShape("<function_calls><invoke name=\"read_file\"><parameter name=\"path\"><PRIVATE_PROJECT>")
	if got != "function_calls,invoke,parameter" || strings.Contains(got, "PRIVATE") {
		t.Fatalf("shape with unclosed parameter value = %q", got)
	}
	got = protocolTagShape(`<function_calls><invoke name="edit"><content><PRIVATE_PROJECT>secret</PRIVATE_PROJECT></parameter></invoke></function_calls>`)
	if strings.Contains(got, "PRIVATE") || strings.Contains(got, "content") || got != "function_calls,invoke,other,parameter" {
		t.Fatalf("shape with malformed argument elements = %q", got)
	}
}
