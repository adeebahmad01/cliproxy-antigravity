package main

import "testing"

func TestStagedReadEvidence(t *testing.T) {
	for _, tc := range []struct {
		input  string
		unsafe bool
	}{
		{`{"Path":"/prompt","StartLine":1,"EndLine":5}`, false},
		{`{"filePath":"/other"}`, true},
		{`{"Path":"/prompt","file_path":"/other"}`, true},
		{`{"Path":"/prompt","target":"/other"}`, true},
		{`{"command":"x"}`, true},
		{`{"path":"/prompt","offset":1,"limit":2}`, false},
	} {
		r := acpStagedReads{path: "/prompt", pending: map[string]bool{}}
		event := readEvent([]byte(`{"update":{"toolCallId":"r","kind":"read","locations":[{"path":"/prompt"}],"rawInput":` + tc.input + `,"status":"completed"}}`))
		r.observe(acpUpdate{Kind: "tool_call", tool: event})
		if r.unsafe != tc.unsafe {
			t.Errorf("input %s: unsafe=%v", tc.input, r.unsafe)
		}
	}
}

func TestEmptyCompletionEligibility(t *testing.T) {
	for _, tt := range []struct {
		reason, kind string
		want         bool
	}{
		{"end_turn", "agent_thought_chunk", true}, {"end_turn", "tool_call", false}, {"end_turn", "tool_call_update", false}, {"end_turn", "session/request_permission", false}, {"max_tokens", "", false}, {"", "", false}, {"refusal", "", false}, {"cancelled", "", false},
	} {
		c := acpCompletion{stop: tt.reason}
		c.observe(acpUpdate{Kind: tt.kind, Text: "private"})
		if c.canContinue() != tt.want {
			t.Errorf("%+v", tt)
		}
		if tt.want && c.thoughtBytes != 7 {
			t.Fatal("missing thought count")
		}
	}
}
