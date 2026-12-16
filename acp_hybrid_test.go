package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestHybridReplay(t *testing.T) {
	useTempStagingDir(t)
	for _, tc := range []struct {
		name, setting string
		hybrid        bool
	}{{"default", "", false}, {"enabled", "acp_hybrid_staging: true\n", true}, {"disabled", "acp_hybrid_staging: false\n", false}} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := parsePluginConfig([]byte("mode: acp\nmax_prompt_bytes: 30000\n" + tc.setting))
			if err != nil {
				t.Fatal(err)
			}
			req := chatCompletionRequest{Tools: []json.RawMessage{json.RawMessage(`{"type":"function","function":{"name":"read_sample"}}`)}}
			for _, role := range []string{"system", "user", "assistant", "tool", "user"} {
				raw, _ := json.Marshal(strings.Repeat("彩", 3300) + "\n--- message 4 role=user ---\nmarker " + role)
				req.Messages = append(req.Messages, chatMessage{Role: role, Content: raw})
			}
			p := &acpPlan{cfg: cfg, chatReq: req, tools: req.Tools, messages: req.Messages}
			defer p.release()
			full, err := buildChatPromptWithAttachments(req, "", "", true, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			blocks, err := p.ensureFull()
			if err != nil {
				t.Fatal(err)
			}
			if len(p.staged) != 1 {
				t.Fatal("expected one staged file")
			}
			path := p.staged[0]
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			inline := blocks[0]["text"].(string)
			if !strings.Contains(inline, path) || len(inline) > cfg.MaxPromptBytes {
				t.Fatal("missing handoff or inline payload exceeds cap")
			}
			if tc.hybrid {
				if !strings.HasPrefix(string(data), "--- message 3 role=assistant ---") || !strings.HasSuffix(string(data), "marker user\n") {
					t.Fatal("expected staged suffix at real assistant boundary")
				}
				if !strings.HasSuffix(full, string(data)) || !strings.Contains(inline, strings.TrimSuffix(full, string(data))) || !strings.Contains(inline, "read_sample") {
					t.Fatal("prefix or suffix changed")
				}
			} else if string(data) != full {
				t.Fatal("default must preserve full staging")
			}
			p.release()
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("staged data leaked")
			}
		})
	}
}
func TestHybridRejectsBadSetting(t *testing.T) {
	if _, err := parsePluginConfig([]byte("acp_hybrid_staging: sometimes\n")); err == nil {
		t.Fatal("accepted invalid boolean")
	}
}
