package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestRepeatedToolReplay(t *testing.T) {
	useTempStagingDir(t)
	body := strings.Repeat("const line = '彩';\n", 600)
	for _, tc := range []struct {
		name, setting    string
		limit            int
		changed, compact bool
	}{
		{"opt-in", "acp_reference_repeated_results: true", 20000, false, true},
		{"default", "", 20000, false, false},
		{"inline untouched", "acp_reference_repeated_results: true", 100000, false, false},
		{"edit preserved", "acp_reference_repeated_results: true", 20000, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := parsePluginConfig([]byte("mode: acp\nacp_hybrid_staging: true\n" + tc.setting))
			if err != nil {
				t.Fatal(err)
			}
			cfg.MaxPromptBytes = tc.limit
			var msgs []chatMessage
			for _, id := range []string{"first", "second"} {
				raw, _ := json.Marshal(body)
				if id == "second" && tc.changed {
					raw, _ = json.Marshal(body + "EDIT")
				}
				calls, _ := json.Marshal([]openAIToolCall{{ID: id, Type: "function", Function: openAIFunctionCallDesc{Name: "read_file", Arguments: `{"file":"a"}`}}})
				msgs = append(msgs, chatMessage{Role: "assistant", ToolCalls: calls}, chatMessage{Role: "tool", ToolCallID: id, Content: raw})
			}
			msgs = append(msgs, chatMessage{Role: "user", Content: json.RawMessage(`"compare both results"`)})
			p := &acpPlan{cfg: cfg, chatReq: chatCompletionRequest{Messages: msgs}, messages: msgs}
			defer p.release()
			blocks, err := p.ensureFull()
			if err != nil {
				t.Fatal(err)
			}
			text := blocks[0]["text"].(string)
			for _, path := range p.staged {
				b, e := os.ReadFile(path)
				if e != nil {
					t.Fatal(e)
				}
				text += string(b)
			}
			if tc.compact {
				if len(p.staged) != 0 || strings.Count(text, body) != 1 || !strings.Contains(text, "identical to the tool result in message 2") {
					t.Fatal("duplicate still requires replay or missing reference")
				}
			} else if strings.Count(text, body) != 2 {
				t.Fatal("changed or out-of-scope message removed")
			}
			if !strings.Contains(text, "tool_call_id=second") || !strings.Contains(text, "compare both results") || tc.changed && !strings.Contains(text, "EDIT") {
				t.Fatal("lost transcript data")
			}
		})
	}
}

func TestRepeatedToolReplayStillStaged(t *testing.T) {
	useTempStagingDir(t)
	cfg := defaultConfig()
	cfg.ACPHybridStaging = true
	cfg.ACPReferenceRepeatedResults = true
	cfg.MaxPromptBytes = 30000
	var msgs []chatMessage
	for _, value := range []string{"one", "one", "two", "one", "three", "four"} {
		body, _ := json.Marshal(strings.Repeat(value+"\n", 2200))
		msgs = append(msgs, chatMessage{Role: "assistant", Content: json.RawMessage(`"reading"`)}, chatMessage{Role: "tool", Content: body})
	}
	msgs = append(msgs, chatMessage{Role: "user", Content: json.RawMessage(`"final question"`)})
	p := &acpPlan{chatReq: chatCompletionRequest{Messages: msgs}, cfg: cfg, messages: msgs}
	defer p.release()
	blocks, err := p.ensureFull()
	if err != nil {
		t.Fatal(err)
	}
	if len(p.staged) != 1 {
		t.Fatal("missing staged tail")
	}
	tail, err := os.ReadFile(p.staged[0])
	if err != nil {
		t.Fatal(err)
	}
	inline := blocks[0]["text"].(string)
	if !strings.HasPrefix(string(tail), "--- message 9 role=assistant ---") || !strings.HasSuffix(string(tail), "final question\n") || strings.Count(inline, "identical to the tool result in message 2") != 2 || len(inline) > cfg.MaxPromptBytes {
		t.Fatal("compaction lost a message boundary")
	}
}
