package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestACPStreamGrace(t *testing.T) {
	for _, tc := range []struct {
		name, grace, reply string
		early, fail        bool
	}{
		{"deferred", "0s", "answer", false, false},
		{"early thought", "35ms", "answer", true, false},
		{"validated tool", "35ms", goodJSX, true, false},
		{"early failure", "5s", "⚠ No capacity available for model test on the server", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempModelCache(t)
			cfg, _, _, _ := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "fake@example.com")
			parsed, err := parsePluginConfig([]byte("mode: acp\nacp_defer_stream_start: true\nacp_stream_grace_period: " + tc.grace + "\n"))
			if err != nil {
				t.Fatal(err)
			}
			parsed.BinaryPath = cfg.BinaryPath
			parsed.Workdir = cfg.Workdir
			parsed.AccountHome = cfg.AccountHome
			marker := t.TempDir() + "/ready"
			t.Setenv("READY", marker)
			script := strings.Replace(fakeACPAgy, "sleep 0.06", "sleep 0.25; touch \"\x24READY\"", 1)
			if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			reply, _ := json.Marshal(tc.reply)
			t.Setenv("ACP_TEST_DELAY_AFTER_THOUGHT", "1")
			t.Setenv("ACP_TEST_REPLY_JSON", string(reply))
			prev, closeFn := chatStreamEmitChunk, chatStreamClose
			t.Cleanup(func() { chatStreamEmitChunk, chatStreamClose = prev, closeFn })
			var data strings.Builder
			early := false
			var closeErr error
			chatStreamEmitChunk = func(_ string, raw []byte) error {
				data.Write(raw)
				if _, e := os.Stat(marker); os.IsNotExist(e) {
					if strings.Contains(string(raw), "planning") {
						early = true
					}
					if strings.Contains(string(raw), "tool_calls") {
						t.Error("tool emitted before validation")
					}
				}
				return nil
			}
			chatStreamClose = func(_ string, e error) { closeErr = e }
			req := rpcExecutorRequest{StreamID: "grace", Payload: []byte(`{"messages":[{"role":"user","content":"sample"}],"tools":[` + typedEditTool + `]}`)}
			executeStreamACP(req, parsed, agyOptions{HasTools: true})
			if early != tc.early {
				t.Errorf("early thought=%v want %v", early, tc.early)
			}
			if tc.fail {
				if closeErr == nil || data.Len() != 0 {
					t.Fatal("lost silent failover")
				}
				return
			}
			if closeErr != nil || strings.Count(data.String(), "planning") != 1 || strings.Contains(data.String(), "<invoke") {
				t.Errorf("stream error or invalid thought count: %v", closeErr)
			}
			if tc.reply == goodJSX && !strings.Contains(data.String(), `"arguments"`) {
				t.Fatal("missing tool call")
			}
		})
	}
}
func TestGraceRejectsNegative(t *testing.T) {
	if _, err := parsePluginConfig([]byte("acp_stream_grace_period: -1s")); err == nil {
		t.Fatal("accepted negative duration")
	}
}
