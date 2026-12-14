package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func TestACPRepairLifecycle(t *testing.T) {
	for _, expired := range []bool{true, false} {
		name := "reservation"
		if expired {
			name = "deadline"
		}
		t.Run(name, func(t *testing.T) {
			useTempModelCache(t)
			bad, _ := json.Marshal(malformedEditCall)
			t.Setenv("ACP_TEST_REPLY_JSON", string(bad))
			cfg, _, _, _ := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "acp@example.com")
			opts := agyOptions{HasTools: true}
			req := rpcExecutorRequest{Payload: []byte(`{"messages":[{"role":"user","content":"edit"}],"tools":[` + typedEditTool + `]}`)}
			plan, err := planACP(req, opts, cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer plan.release()
			if expired {
				_, conv, e, _ := runACPOnce(context.Background(), cfg, opts, []acpPromptBlock{{"type": "text", "text": "edit"}}, func(acpUpdate) error { return nil }, nil, nil)
				if e != nil {
					t.Fatal(e)
				}
				ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				defer cancel()
				_, _, e = repairACPToolCall(ctx, cfg, opts, plan.tools, agyResult{Response: malformedEditCall}, conv)
				pe := asPluginError(e)
				if pe.Code != "agy_timeout" || pe.HTTPStatus != 504 || !pe.Retryable {
					t.Fatalf("unexpected timeout: %+v", *pe)
				}
				return
			}
			var worker *acpClient
			plan.canRepair = func() bool {
				worker = livePooledACP(cfg)
				if worker == nil {
					t.Fatal("missing worker")
				}
				if worker.busy.Add(-1) == 0 {
					t.Error("worker idle at repair boundary")
				}
				return true
			}
			_, _, err = runACP(context.Background(), cfg, opts, plan, nil, nil, nil)
			if err == nil || asPluginError(err).Code != "invalid_tool_call" {
				t.Fatalf("expected exhausted repair: %v", err)
			}
			if worker == nil || worker.busy.Load() != 0 {
				t.Fatal("worker reservation leaked")
			}
		})
	}
}
