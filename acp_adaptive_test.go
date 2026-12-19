package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestAdaptiveReplayBudget(t *testing.T) {
	cfg, err := parsePluginConfig([]byte("acp_first_response_timeout: 90s\nacp_small_prompt_timeout: 25s\nacp_congested_timeout: 120s\n"))
	if err != nil {
		t.Fatal(err)
	}
	blocks := []acpPromptBlock{{"type": "text", "text": "hello"}}
	p := &acpPlan{cacheMetric: "full_replay", stagedBytes: 500000}
	if got := p.firstDeadline(cfg, blocks); got != 120*time.Second {
		t.Fatalf("expensive replay: %s", got)
	}
	p.stagedBytes = 0
	if got := p.firstDeadline(cfg, blocks); got != 90*time.Second {
		t.Fatalf("ordinary replay: %s", got)
	}
}

func TestHybridLargeTailKeepsPrefix(t *testing.T) {
	useTempStagingDir(t)
	cfg := defaultConfig()
	cfg.MaxPromptBytes = 30000
	p := &acpPlan{cfg: cfg}
	defer p.release()
	text := strings.Repeat("a", 14000) + strings.Repeat("b", 11000) + strings.Repeat("a\n", 30000)
	inline, ok := p.hybridHandoff(text, []int{14000, 25000})
	if !ok || len(inline) > cfg.MaxPromptBytes {
		t.Fatal("full staging instead of earlier safe boundary")
	}
	if len(p.staged) != 1 {
		t.Fatal("expected one private suffix")
	}
	raw, err := os.ReadFile(p.staged[0])
	if err != nil || string(raw) != text[14000:] || !strings.Contains(inline, text[:14000]) {
		t.Fatal("incorrect split")
	}
}

func TestSlowStartWindow(t *testing.T) {
	cfg, err := parsePluginConfig([]byte("acp_first_response_timeout: 90s\nacp_small_prompt_timeout: 25s\nacp_congested_timeout: 120s\n"))
	if err != nil {
		t.Fatal(err)
	}
	blocks := []acpPromptBlock{{"type": "text", "text": "hello"}}
	p := &acpPlan{cacheMetric: "fresh", opts: agyOptions{NativeModel: "test-slow"}}
	now := time.Now()
	if got := p.firstDeadline(cfg, blocks); got != 25*time.Second {
		t.Fatal(got)
	}
	noteSlowStart("test-slow", now)
	defer noteSlowStart("test-slow", now.Add(-time.Hour))
	if got := p.firstDeadline(cfg, blocks); got != 90*time.Second {
		t.Errorf("still timing out fresh requests early: %s", got)
	}
	p.opts.NativeModel = "other"
	if got := p.firstDeadline(cfg, blocks); got != 25*time.Second {
		t.Error("leaked across models")
	}
	p.opts.NativeModel = "test-slow"
	noteSlowStart("test-slow", now.Add(-time.Hour))
	if got := p.firstDeadline(cfg, blocks); got != 25*time.Second {
		t.Error("did not recover")
	}
	p.cacheMetric = "lookup_reuse"
	p.reuse = &acpConv{lastUsage: &acpCacheMetricsUsage{InputTokens: intPointer(16000), CachedReadTokens: intPointer(290000)}}
	if got := p.firstDeadline(cfg, blocks); got != 120*time.Second {
		t.Errorf("expensive warm turn: %s", got)
	}
	cfg.ACPFirstResponseTimeout = 0
	if got := p.firstDeadline(cfg, blocks); got != 0 {
		t.Error("re-enabled disabled timeout")
	}
}
