package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestACPFollowupDuplicateResults(t *testing.T) {
	body := strings.Repeat("read only data\n", 500)
	for _, tc := range []struct {
		name                      string
		enabled, changed, compact bool
		role                      string
	}{
		{"duplicate", true, false, true, "tool"}, {"disabled", false, false, false, "tool"}, {"changed", true, true, false, "tool"}, {"user", true, false, false, "user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.ACPReferenceRepeatedResults = tc.enabled
			msgs := []chatMessage{{Role: "assistant", Content: json.RawMessage(`"go"`)}}
			for _, id := range []string{"a", "b"} {
				text := body
				if tc.changed && id == "b" {
					text += "edit"
				}
				raw, _ := json.Marshal(text)
				msgs = append(msgs, chatMessage{Role: tc.role, ToolCallID: id, Content: raw})
			}
			p := acpPlan{cfg: cfg, messages: msgs, tools: []json.RawMessage{json.RawMessage(`{}`)}}
			defer p.release()
			if err := p.planFollowUp(&acpConv{}, 0, ""); err != nil {
				t.Fatal(err)
			}
			text := p.follow[0]["text"].(string)
			if tc.compact {
				if strings.Count(text, body) != 1 || !strings.Contains(text, "tool_call_id=b") || !strings.Contains(text, "identical to tool result 1") {
					t.Fatal("expected single body and explicit reference")
				}
			} else if strings.Count(text, body) != 2 {
				t.Fatal("lost distinct content")
			}
			if len(msgs[2].Content) < len(body) {
				t.Fatal("changed client transcript")
			}
		})
	}
}
