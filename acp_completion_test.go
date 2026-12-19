package main

import "testing"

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
