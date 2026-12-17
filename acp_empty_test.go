package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestEmptyRecoveryLifecycle(t *testing.T) {
	for _, name := range []string{"cancel", "deadline", "emitted", "recover"} {
		t.Run(name, func(t *testing.T) {
			useTempModelCache(t)
			cfg, _, _, path := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "acp@example.com")
			t.Setenv("ACP_TEST_REPLY_JSON", `""`)
			t.Setenv("ACP_REPAIR_JSON", `"recovered"`)
			opts := agyOptions{}
			plan, err := planACP(rpcExecutorRequest{Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`)}, opts, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer plan.release()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var worker *acpClient
			plan.canRepair = func() bool {
				worker = livePooledACP(cfg)
				if worker == nil || worker.busy.Add(-1) == 0 {
					t.Fatal("missing reservation")
				}
				if name == "cancel" {
					cancel()
				}
				return name != "emitted"
			}
			if name == "deadline" {
				r, c, e, _ := runACPOnce(ctx, cfg, opts, []acpPromptBlock{{"type": "text", "text": "hello"}}, func(acpUpdate) error { return nil }, nil, nil)
				if e != nil {
					t.Fatal(e)
				}
				expired, stop := context.WithDeadline(ctx, time.Now().Add(-time.Second))
				defer stop()
				_, _, e = repairACPEmpty(expired, cfg, opts, r, c)
				if e == nil || asPluginError(e).HTTPStatus != 504 {
					t.Fatal(e)
				}
			} else {
				r, c, e := runACP(ctx, cfg, opts, plan, nil, nil, nil)
				if c != nil {
					closeConvs([]*acpConv{c})
				}
				if name == "cancel" {
					if e != errACPClientGone {
						t.Fatal(e)
					}
				} else if e != nil || (r.Response == "recovered") != (name == "recover") {
					t.Fatal(e, r.Response)
				}
				if worker == nil || worker.busy.Load() != 0 {
					t.Fatal("reservation leaked")
				}
			}
			b, e := os.ReadFile(path)
			if e != nil {
				t.Fatal(e)
			}
			want := 1
			if name == "recover" {
				want = 2
			}
			if strings.Count(string(b), "\n") != want {
				t.Fatal("unexpected prompt count")
			}
		})
	}
}

func TestACPEmptyConfig(t *testing.T) {
	for _, v := range []string{"-1", "6", "x"} {
		if _, err := parsePluginConfig([]byte("empty_response_repair_attempts: " + v)); err == nil {
			t.Errorf("accepted %s", v)
		}
	}
	c, e := parsePluginConfig([]byte("empty_response_repair_attempts: 0"))
	if e != nil || c.EmptyResponseRepairAttempts != 0 || defaultConfig().EmptyResponseRepairAttempts != 1 {
		t.Fatal("invalid defaults/disable", e)
	}
}
func TestACPEmptyContinuation(t *testing.T) {
	const tool = `<function_calls><invoke name="edit"><parameter name="change">{"text":"fixed"}</parameter></invoke></function_calls>`
	for _, tc := range []struct {
		name, first, next, event string
		stream                   bool
		attempts, prompts        int
	}{
		{"thinking", "", "recovered", "agent_thought_chunk", true, 1, 2},
		{"plain", "", "recovered", "", false, 1, 2},
		{"whitespace", "  ", "recovered", "", true, 1, 2},
		{"call", "", tool, "", true, 1, 2},
		{"native", "", "unsafe", "tool_call_update", false, 1, 1},
		{"disabled", "", "unsafe", "", false, 0, 1},
		{"exhausted", "", "", "", false, 2, 3},
		{"staged", "", "unsafe", "", false, 1, 1},
		{"normal", "done", "unsafe", "", false, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempModelCache(t)
			cfg, _, _, path := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "acp@example.com")
			cfg.EmptyResponseRepairAttempts = tc.attempts
			if tc.name == "staged" {
				cfg.MaxPromptBytes = 1
			}
			first, _ := json.Marshal(tc.first)
			next, _ := json.Marshal(tc.next)
			t.Setenv("ACP_TEST_REPLY_JSON", string(first))
			t.Setenv("ACP_REPAIR_JSON", string(next))
			t.Setenv("ACP_EMPTY_EVENT", tc.event)
			t.Setenv("ACP_EMPTY_USAGE", "1")
			req := rpcExecutorRequest{StreamID: "empty", Payload: []byte(`{"messages":[{"role":"user","content":"original instructions"}]}`)}
			opts := agyOptions{}
			if tc.name == "call" {
				opts.HasTools = true
				req.Payload = []byte(`{"messages":[{"role":"user","content":"edit"}],"tools":[` + typedEditTool + `]}`)
			}
			if tc.stream {
				old, closeOld := chatStreamEmitChunk, chatStreamClose
				defer func() { chatStreamEmitChunk, chatStreamClose = old, closeOld }()
				var out strings.Builder
				chatStreamEmitChunk = func(_ string, b []byte) error { out.Write(b); return nil }
				chatStreamClose = func(_ string, e error) {
					if e != nil {
						t.Error(e)
					}
				}
				executeStreamACP(req, cfg, opts)
				want := "recovered"
				if opts.HasTools {
					want = "fixed"
				}
				if strings.Count(out.String(), want) != 1 {
					t.Errorf("stream %s", out.String())
				}
			} else {
				r, _, e := executeNonStreamACP(req, cfg, opts)
				want := tc.first
				if tc.prompts > 1 {
					want = tc.next
				}
				if e != nil || r.Response != want || r.Usage.OutputTokens != 4*tc.prompts {
					t.Errorf("response=%q usage=%+v err=%v", r.Response, r.Usage, e)
				}
			}
			b, e := os.ReadFile(path)
			if e != nil {
				t.Fatal(e)
			}
			lines := strings.Split(strings.TrimSpace(string(b)), "\n")
			if len(lines) != tc.prompts {
				t.Fatalf("prompts %d want %d", len(lines), tc.prompts)
			}
			var sid string
			for i, l := range lines {
				var v struct{ Params struct{ SessionID string } }
				if json.Unmarshal([]byte(l), &v) != nil || v.Params.SessionID == "" {
					t.Fatal("bad prompt")
				}
				if i > 0 && (sid != v.Params.SessionID || strings.Contains(l, "original instructions")) {
					t.Fatal("session changed or transcript replayed")
				}
				sid = v.Params.SessionID
			}
		})
	}
}
