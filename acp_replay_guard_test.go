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
			p.cfg = cfg
			p.hasFull = true
			p.full = []acpPromptBlock{{"type": "text", "text": "sample"}}
			_, conv, err := runACP(context.Background(), cfg, agyOptions{}, p, nil, nil, nil)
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
	now := time.Now()
	if err := first.admitReplay(now); err != nil {
		t.Fatal(err)
	}
	req.AuthID = "replacement"
	second, err := planACP(req, agyOptions{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer second.release()
	err = second.admitReplay(now.Add(120 * time.Millisecond))
	if err == nil || asPluginError(err).Code != errorCodeRequestScoped {
		t.Error("expired request was replayed")
	}
	for _, meta := range []map[string]any{{"request_id": "another"}, {"request_id": "test-budget", "caller_scope": "b"}, nil} {
		req.Metadata = meta
		p, e := planACP(req, agyOptions{}, cfg)
		if e != nil {
			t.Fatal(e)
		}
		if err := p.admitReplay(now.Add(time.Minute)); err != nil {
			t.Fatal(err)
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

func TestReplayGuardCountsEmptyAndInternalRetries(t *testing.T) {
	for _, mode := range []string{"empty", "worker exit"} {
		t.Run(mode, func(t *testing.T) {
			useTempStagingDir(t)
			useTempModelCache(t)
			cfg, _, _, path := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "test@example.com")
			cfg.MaxPromptBytes = 20000
			cfg.ACPMaxReplayAttempts = 1
			if mode == "empty" {
				t.Setenv("ACP_TEST_REPLY_JSON", `""`)
			} else {
				script := strings.Replace(fakeACPAgy, ` >> "$ACP_PROMPT_LOG"`, ` >> "$ACP_PROMPT_LOG"`+"\n      exit 1", 1)
				if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0755); err != nil {
					t.Fatal(err)
				}
			}
			payload, _ := json.Marshal(map[string]any{"messages": []map[string]string{{"role": "user", "content": strings.Repeat("z", 26000)}, {"role": "assistant", "content": "ok"}, {"role": "user", "content": "next"}}})
			req := rpcExecutorRequest{Payload: payload, Metadata: map[string]any{"request_id": t.TempDir(), "caller_scope": "test"}}
			_, _, err := executeNonStreamACP(req, cfg, agyOptions{})
			if mode == "empty" {
				_, _, err = executeNonStreamACP(req, cfg, agyOptions{})
			}
			if asPluginError(err).Code != errorCodeRequestScoped {
				t.Errorf("unexpected retry error %v", err)
			}
			data, err := os.ReadFile(path)
			if err != nil || strings.Count(string(data), "\n") != 1 {
				t.Fatal("exceeded one admitted prompt")
			}
		})
	}
}

func TestReplayProtectionConfig(t *testing.T) {
	cfg := defaultConfig()
	if cfg.ACPReplayRetryBudget != 0 || cfg.ACPMaxReplayAttempts != 0 || cfg.ACPMaxSlowReplays != 0 || cfg.ACPZeroCacheGuardTokens != 0 || cfg.ACPCongestedTimeout != 0 {
		t.Fatal("protections must be opt-in")
	}
	for _, line := range []string{"acp_replay_retry_budget: 61m", "acp_max_replay_attempts: 41", "acp_max_slow_replays: 21", "acp_congested_timeout: -1s", "acp_zero_cache_guard_tokens: -1"} {
		if _, err := parsePluginConfig([]byte(line)); err == nil {
			t.Errorf("accepted %s", line)
		}
	}
	cfg.ACPMaxReplayAttempts = 1
	for _, metadata := range []map[string]any{{"request_id": "r"}, {"caller_scope": "a"}, nil} {
		if replayRequestKey(rpcExecutorRequest{Metadata: metadata}, cfg) != (replayKey{}) {
			t.Error("budget without stable metadata")
		}
	}
}
