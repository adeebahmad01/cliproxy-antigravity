package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestACPProgressGuard(t *testing.T) {
	for _, tc := range []struct{ scenario, expect string }{{"silent", "first response"}, {"partial", "inactivity"}, {"thought", "inactivity"}, {"progress", ""}, {"tool", ""}, {"off", ""}} {
		t.Run(tc.scenario, func(t *testing.T) {
			useTempModelCache(t)
			cfg, _, _, path := setupFakeACP(t)
			script := strings.Replace(fakeACPAgy, `      if [ -n "$ACP_CANCEL_REASON" ]; then`, `      update() {
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"%s","content":{"type":"text","text":"%s"}}}}\n' "$sid" "$1" "$2"
      }
      case "$STALL_SCENARIO" in
        silent) update usage_update ignored; update agent_thought_chunk ' '; sleep 0.35 ;;
        partial) update agent_message_chunk '<function_calls>'; sleep 0.35 ;;
        thought) update agent_thought_chunk planning; sleep 0.35 ;;
        progress) for i in 1 2 3 4 5; do update agent_message_chunk x; sleep 0.06; done ;;
        tool) for i in 1 2 3 4 5; do update tool_call pending; sleep 0.06; done ;;
        off) sleep 0.35 ;;
      esac
      if [ -n "$ACP_CANCEL_REASON" ]; then`, 1)
			if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("STALL_SCENARIO", tc.scenario)
			if tc.scenario != "off" {
				parsed, err := parsePluginConfig([]byte("acp_first_response_timeout: 180ms\nacp_inactivity_timeout: 180ms\n"))
				if err != nil {
					t.Fatal(err)
				}
				parsed.Mode = cfg.Mode
				parsed.BinaryPath = cfg.BinaryPath
				parsed.Workdir = cfg.Workdir
				cfg = parsed
			}
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "fake@example.com")
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			_, conv, err, retry := runACPOnce(ctx, cfg, agyOptions{}, []acpPromptBlock{{"type": "text", "text": "test"}}, func(acpUpdate) error { return nil }, nil, nil)
			if tc.expect == "" {
				if err != nil || conv == nil {
					t.Fatalf("active turn failed: %v", err)
				}
				conv.client.closeSession(conv.sessionID)
				return
			}
			if worker := livePooledACP(cfg); worker != nil {
				releaseACPReservation(worker)
				t.Error("timed out worker still available for reuse")
			}
			pe := asPluginError(err)
			if conv != nil || retry || pe.HTTPStatus != 504 || !pe.Retryable || !strings.Contains(pe.Message, tc.expect) {
				t.Fatalf("expected %s timeout, got %v", tc.expect, err)
			}
			b, err := os.ReadFile(path)
			if err != nil || strings.Count(string(b), "\n") != 1 {
				t.Fatal("timed out prompt replayed")
			}
		})
	}
}
func TestACPProgressGuardInvalidConfig(t *testing.T) {
	for _, k := range []string{"acp_first_response_timeout", "acp_inactivity_timeout"} {
		for _, v := range []string{"-1s", "invalid"} {
			if _, err := parsePluginConfig([]byte(k + ": " + v)); err == nil {
				t.Errorf("accepted %s %s", k, v)
			}
		}
	}
}

func TestACPSilentStartHoldsKeepalive(t *testing.T) {
	useTempModelCache(t)
	cfg, _, _, _ := setupFakeACP(t)
	cfg.AccountHome = t.TempDir()
	signInAccount(t, cfg.AccountHome, "test@example.com")
	cfg.ACPFirstResponseTimeout = 100 * time.Millisecond
	script := strings.Replace(fakeACPAgy, "    session/prompt)", "    session/prompt)\n      sleep 0.3", 1)
	if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	oldEmit, oldClose, interval := chatStreamEmitChunk, chatStreamClose, streamKeepaliveOverride
	t.Cleanup(func() { chatStreamEmitChunk, chatStreamClose, streamKeepaliveOverride = oldEmit, oldClose, interval })
	streamKeepaliveOverride = 5 * time.Millisecond
	var sent int
	var failure error
	chatStreamEmitChunk = func(_ string, raw []byte) error { sent += len(raw); return nil }
	chatStreamClose = func(_ string, e error) { failure = e }
	executeStreamACP(rpcExecutorRequest{StreamID: "silent", Payload: []byte(`{"messages":[{"role":"user","content":"hello"}]}`)}, cfg, agyOptions{})
	if sent != 0 || asPluginError(failure).HTTPStatus != 504 {
		t.Fatalf("sent %d bytes, error %v", sent, failure)
	}
}

func TestStalledResidentCleanup(t *testing.T) {
	for _, mode := range []string{"shutdown", "reload", "drain"} {
		t.Run(mode, func(t *testing.T) {
			cfg, _, _, _ := setupFakeACP(t)
			c, err := acquireACP(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { releaseACPReservation(c) }()
			c.retireAfterStall()
			if !c.alive() {
				t.Fatal("stall killed an active sibling")
			}
			replacement, err := acquireACP(cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer releaseACPReservation(replacement)
			if replacement == c {
				t.Fatal("reacquired draining worker")
			}
			switch mode {
			case "shutdown":
				retireAllACP()
			case "reload":
				cfg.Workdir = t.TempDir()
				setConfig(cfg)
			case "drain":
				original := c
				releaseACPReservation(c)
				c = nil
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					select {
					case <-original.dead:
						if !replacement.alive() {
							t.Fatal("replacement killed")
						}
						return
					default:
						time.Sleep(10 * time.Millisecond)
					}
				}
				t.Fatal("worker failed to drain")
			}
			if c.alive() {
				t.Fatal("busy draining worker escaped forced cleanup")
			}
		})
	}
}
