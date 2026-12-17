package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestStagedReplayIdle(t *testing.T) {
	for _, test := range []struct {
		mode        string
		wantSuccess bool
	}{{"full_replay", true}, {"lookup_reuse", false}, {"fresh", false}} {
		t.Run(test.mode, func(t *testing.T) {
			cfg, _, _, _ := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "fake@example.com")
			cfg.ACPInactivityTimeout = 100 * time.Millisecond
			cfg.ACPCongestedTimeout = 600 * time.Millisecond
			t.Setenv("ACP_TEST_DELAY_AFTER_THOUGHT", "1")
			script := strings.Replace(fakeACPAgy, "sleep 0.06", "sleep 0.3", 1)
			if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			p := &acpPlan{cacheMetric: test.mode, stagedBytes: 200000}
			_, conv, err, _ := runACPWithRetention(context.Background(), cfg, agyOptions{}, []acpPromptBlock{{"type": "text", "text": "sample"}}, func(acpUpdate) error { return nil }, nil, nil, p)
			if conv != nil {
				conv.client.closeSession(conv.sessionID)
			}
			if test.wantSuccess && err != nil {
				t.Fatalf("staged replay cancelled: %v", err)
			}
			if !test.wantSuccess && asPluginError(err).HTTPStatus != 504 {
				t.Fatal("non-replay idle timeout changed")
			}
		})
	}
}
func TestReplayGuard(t *testing.T) {
	useTempStagingDir(t)
	cfg, err := parsePluginConfig([]byte("mode: acp\nmax_prompt_bytes: 20000\nacp_replay_retry_budget: 120ms\nacp_max_slow_replays: 2\n"))
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := json.Marshal(map[string]any{"messages": []map[string]string{{"role": "user", "content": strings.Repeat("z", 26000)}, {"role": "assistant", "content": "ok"}, {"role": "user", "content": "next"}}})
	req := rpcExecutorRequest{Payload: payload, Metadata: map[string]any{"request_id": "test-budget", "caller_scope": "a"}}
	first, err := planACP(req, agyOptions{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	first.release()
	defer first.recordReplay(false, true)
	time.Sleep(160 * time.Millisecond)
	req.AuthID = "replacement"
	second, err := planACP(req, agyOptions{}, cfg)
	if second != nil {
		second.release()
	}
	if err == nil || asPluginError(err).Code != errorCodeRequestScoped {
		t.Error("expired request was replayed")
	}
	for _, meta := range []map[string]any{{"request_id": "another"}, {"request_id": "test-budget", "caller_scope": "b"}, nil} {
		req.Metadata = meta
		p, e := planACP(req, agyOptions{}, cfg)
		if e != nil {
			t.Fatal(e)
		}
		p.recordReplay(false, true)
		p.release()
	}
}

func TestReplayGuardCountsOnlyStalls(t *testing.T) {
	cfg, err := parsePluginConfig([]byte("acp_max_slow_replays: 2\nacp_replay_retry_budget: 4m"))
	if err != nil {
		t.Fatal(err)
	}
	req := rpcExecutorRequest{Metadata: map[string]any{"request_id": t.Name(), "caller_scope": "test"}}
	p := &acpPlan{cfg: cfg, replayID: replayRequestKey(req, cfg)}
	defer p.recordReplay(false, true)
	now := time.Now()
	if err := p.admitReplay(now); err != nil {
		t.Fatal(err)
	}
	p.recordReplay(false, false)
	p.recordReplay(true, false)
	if err := p.admitReplay(now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	p.recordReplay(true, false)
	if err := p.admitReplay(now.Add(2 * time.Minute)); err == nil {
		t.Fatal("allowed third stalled replay")
	}
	p.recordReplay(false, true)
	if err := p.admitReplay(now.Add(3 * time.Minute)); err != nil {
		t.Fatal("completed request retained")
	}
}
