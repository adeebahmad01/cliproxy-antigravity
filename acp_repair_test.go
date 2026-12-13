package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestACPRepairConfig(t *testing.T) {
	for _, v := range []string{"-1", "6", "x"} {
		if _, err := parsePluginConfig([]byte("tool_call_repair_attempts: " + v)); err == nil {
			t.Errorf("accepted %q", v)
		}
	}
	cfg, err := parsePluginConfig([]byte("tool_call_repair_attempts: 0"))
	if err != nil || cfg.ToolCallRepairAttempts != 0 {
		t.Fatalf("disable: %v, %d", err, cfg.ToolCallRepairAttempts)
	}
}

func TestACPToolRepair(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stream  bool
		reply   string
		prompts int
	}{
		{"stream", true, `<function_calls><invoke name="edit"><parameter name="change">{"text":"fixed"}</parameter></invoke></function_calls>`, 2},
		{"nonstream", false, `<function_calls><invoke name="edit"><parameter name="change">{"text":"fixed"}</parameter></invoke></function_calls>`, 2},
		{"exhausted", false, "not a correction", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempModelCache(t)
			bad, _ := json.Marshal(malformedEditCall)
			good, _ := json.Marshal(tc.reply)
			t.Setenv("ACP_TEST_REPLY_JSON", string(bad))
			t.Setenv("ACP_REPAIR_JSON", string(good))
			cfg, _, _, path := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "acp@example.com")
			req := rpcExecutorRequest{StreamID: "repair", Payload: []byte(`{"messages":[{"role":"user","content":"edit this"}],"tools":[` + typedEditTool + `]}`)}
			opts := agyOptions{HasTools: true}
			if tc.stream {
				prev, closeFn := chatStreamEmitChunk, chatStreamClose
				defer func() { chatStreamEmitChunk, chatStreamClose = prev, closeFn }()
				var out strings.Builder
				chatStreamEmitChunk = func(_ string, b []byte) error { out.Write(b); return nil }
				chatStreamClose = func(_ string, e error) {
					if e != nil {
						t.Error(e)
					}
				}
				executeStreamACP(req, cfg, opts)
				if strings.Count(out.String(), "fixed") != 1 || strings.Contains(out.String(), "line one") {
					t.Errorf("unexpected stream: %s", out.String())
				}
			} else {
				r, _, err := executeNonStreamACP(req, cfg, opts)
				if tc.prompts == 3 {
					if err == nil || asPluginError(err).Code != "invalid_tool_call" {
						t.Errorf("expected rejection: %v", err)
					}
				} else if err != nil || r.Response != tc.reply {
					t.Errorf("repair failed: %v", err)
				}
			}
			b, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(b)), "\n")
			if len(lines) != tc.prompts {
				t.Fatalf("got %d prompts, want %d", len(lines), tc.prompts)
			}
			var sid string
			for i, line := range lines {
				var v struct {
					Params struct {
						SessionID string `json:"sessionId"`
					}
				}
				if err := json.Unmarshal([]byte(line), &v); err != nil {
					t.Fatal(err)
				}
				if i == 0 {
					sid = v.Params.SessionID
					continue
				}
				if sid == "" || v.Params.SessionID != sid || strings.Contains(line, "line one") || !strings.Contains(line, "No tool was executed") {
					t.Fatal("unsafe repair or session changed")
				}
			}
		})
	}
}
