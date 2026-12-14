package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// Opt in explicitly: uses the normal signed-in CLI and incurs model usage.
func TestLiveACPCancellation(t *testing.T) {
	if os.Getenv("RUN_ACP_CANCEL_TEST") != "1" {
		t.Skip("requires signed-in agy")
	}
	cfg := defaultConfig()
	cfg.BinaryPath = os.Getenv("ACP_TEST_BINARY")
	cfg.AccountHome = os.Getenv("ACP_TEST_HOME")
	if cfg.BinaryPath == "" || cfg.AccountHome == "" {
		t.Fatal("set ACP_TEST_BINARY and ACP_TEST_HOME")
	}
	cfg.Mode = modeACP
	cfg.Workdir = t.TempDir()
	defer closeAllACP()
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	opts := agyOptions{NativeModel: "gemini-4-neon-xhigh"}
	prompt := func(s string) []acpPromptBlock { return []acpPromptBlock{{"type": "text", "text": s}} }
	turn := func(c *acpConv, s string) (agyResult, *acpConv) {
		r, next, e, _ := runACPOnce(ctx, cfg, opts, prompt(s), func(acpUpdate) error { return nil }, nil, c)
		if e != nil {
			t.Fatal(e)
		}
		t.Logf("input=%d cached=%d", r.Usage.InputTokens, r.Usage.CacheReadTokens)
		return r, next
	}
	_, conv := turn(nil, "Do not use tools. Remember marker IVORY42. Reply OK.")
	c, id := conv.client, conv.sessionID
	defer c.closeSession(id)
	sink := c.register(id)
	done := make(chan acpPromptOutcome, 1)
	go func() {
		raw, e := c.call(ctx, "session/prompt", map[string]any{"sessionId": id, "prompt": prompt("Do not use tools. Remember marker MINT83. Write 300 lines about clouds.")})
		done <- acpPromptOutcome{raw: raw, err: e}
	}()
	select {
	case <-sink.notify:
	case <-time.After(2 * time.Second):
	case <-done:
		t.Fatal("finished before cancel")
	}
	start := time.Now()
	c.notify("session/cancel", map[string]any{"sessionId": id})
	select {
	case out := <-done:
		var res struct{ StopReason string }
		if out.err != nil || json.Unmarshal(out.raw, &res) != nil || res.StopReason != "cancelled" {
			t.Fatalf("terminal reason=%q err=%v", res.StopReason, out.err)
		}
		t.Log("ack", time.Since(start))
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	c.unregister(id)
	r, _ := turn(conv, "No tools. List only the markers I provided in previous prompts.")
	t.Log("original marker", strings.Contains(r.Response, "IVORY42"), "interrupted marker", strings.Contains(r.Response, "MINT83"))
}
