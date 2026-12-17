package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestQuotaGuardAcrossAccounts(t *testing.T) {
	useTempModelCache(t)
	base, _, _, _ := setupFakeACP(t)
	cfg, err := parsePluginConfig([]byte("mode: acp\nacp_zero_cache_guard_tokens: 10\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.BinaryPath = base.BinaryPath
	cfg.Workdir = base.Workdir
	cfg.AccountHome = t.TempDir()
	signInAccount(t, cfg.AccountHome, "test@example.com")
	cfg.ACPCacheMetricsFile = ""
	opts := agyOptions{NativeModel: "gemini-4-hydrogen"}
	messages := []chatMessage{{Role: "user", Content: json.RawMessage(`"one"`)}}
	request := func(scope string) rpcExecutorRequest {
		raw, _ := json.Marshal(chatCompletionRequest{Messages: messages})
		return rpcExecutorRequest{Metadata: map[string]any{"caller_scope": scope}, Payload: raw}
	}
	script := strings.ReplaceAll(fakeACPAgy, `"cachedReadTokens":5`, `"cachedReadTokens":0`)
	if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	scope := t.TempDir()
	for i := 0; i < 3; i++ {
		result, _, e := executeNonStreamACP(request(scope), cfg, opts)
		if e != nil {
			t.Fatal(e)
		}
		raw, _ := json.Marshal(result.Response)
		messages = append(messages, chatMessage{Role: "assistant", Content: raw}, chatMessage{Role: "user", Content: json.RawMessage(`"next"`)})
	}
	cfg.AccountHome = t.TempDir()
	if p, e := planACP(request(scope), opts, cfg); e == nil || asPluginError(e).Code != errorCodeRequestScoped || asPluginError(e).HTTPStatus != 413 {
		if p != nil {
			p.release()
		}
		t.Fatal("continued an expensive zero-cache chain")
	}
	if p, e := planACP(request("other"), opts, cfg); e != nil {
		t.Fatal(e)
	} else {
		p.release()
	}
	messages = messages[:1]
	if p, e := planACP(request(scope), opts, cfg); e != nil {
		t.Fatal(e)
	} else {
		p.release()
	}
}

func TestQuotaGuardCapsFastReplays(t *testing.T) {
	cfg, err := parsePluginConfig([]byte("acp_max_replay_attempts: 3"))
	if err != nil {
		t.Fatal(err)
	}
	req := rpcExecutorRequest{Metadata: map[string]any{"request_id": t.Name(), "caller_scope": "test"}}
	p := &acpPlan{cfg: cfg, replayID: replayRequestKey(req, cfg)}
	defer p.recordReplay(false, true)
	for i := 0; i < 3; i++ {
		if err := p.admitReplay(time.Now()); err != nil {
			t.Fatal(err)
		}
		p.recordReplay(false, false)
	}
	if err := p.admitReplay(time.Now()); err == nil || asPluginError(err).Code != errorCodeRequestScoped {
		t.Fatal("unbounded fast retries")
	}
}

func TestQuotaGuardBoundaries(t *testing.T) {
	now := time.Now()
	msgs := []chatMessage{{Role: "user", Content: json.RawMessage(`"sample"`)}, {Role: "assistant", Content: json.RawMessage(`"done"`)}}
	for _, tc := range []struct {
		name, kind string
		usage      *acpCacheMetricsUsage
		blocked    bool
	}{
		{"unknown", "lookup_reuse", nil, false},
		{"omitted", "lookup_reuse", &acpCacheMetricsUsage{InputTokens: intPointer(400000)}, false},
		{"small", "lookup_reuse", &acpCacheMetricsUsage{InputTokens: intPointer(299999), CachedReadTokens: intPointer(0)}, false},
		{"hit", "lookup_reuse", &acpCacheMetricsUsage{InputTokens: intPointer(400000), CachedReadTokens: intPointer(1)}, false},
		{"replay", "full_replay", &acpCacheMetricsUsage{InputTokens: intPointer(400000), CachedReadTokens: intPointer(0)}, false},
		{"zero", "lookup_reuse", &acpCacheMetricsUsage{InputTokens: intPointer(300000), CachedReadTokens: intPointer(0)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := rpcExecutorRequest{Metadata: map[string]any{"caller_scope": t.TempDir()}}
			p := acpPlan{cfg: pluginConfig{ACPZeroCacheGuardTokens: 300000}, messages: msgs, cacheMetric: tc.kind}
			if err := p.checkCacheMisses(req, 1, now); err != nil {
				t.Fatal(err)
			}
			p.previousMisses = 1
			p.trackCacheMiss(msgs, tc.usage, now)
			next := acpPlan{cfg: p.cfg, messages: msgs}
			if err := next.checkCacheMisses(req, 1, now.Add(time.Minute)); (err != nil) != tc.blocked {
				t.Fatalf("unexpected block: %v", err)
			}
			if err := next.checkCacheMisses(req, 1, now.Add(15*time.Minute)); err != nil {
				t.Fatal("guard did not expire")
			}
		})
	}
}

func TestQuotaGuardMissSurvivesUncachedReplay(t *testing.T) {
	now := time.Now()
	scope := t.TempDir()
	cfg := pluginConfig{ACPZeroCacheGuardTokens: 300000}
	req := rpcExecutorRequest{Metadata: map[string]any{"caller_scope": scope}}
	msgs := []chatMessage{{Role: "user", Content: json.RawMessage(`"start"`)}, {Role: "assistant", Content: json.RawMessage(`"ok"`)}}
	miss := &acpCacheMetricsUsage{InputTokens: intPointer(400000), CachedReadTokens: intPointer(0)}
	for _, kind := range []string{"lookup_reuse", "full_replay", "lookup_reuse"} {
		plan := acpPlan{cfg: cfg, messages: msgs, cacheMetric: kind}
		if err := plan.checkCacheMisses(req, len(msgs)-1, now); err != nil {
			t.Fatal(err)
		}
		if kind == "lookup_reuse" && len(msgs) > 2 && plan.previousMisses != 1 {
			t.Fatal("uncached replay reset previous miss")
		}
		msgs = append(msgs, chatMessage{Role: "user", Content: json.RawMessage(`"next"`)}, chatMessage{Role: "assistant", Content: json.RawMessage(`"reply"`)})
		plan.trackCacheMiss(msgs, miss, now)
		if kind == "full_replay" {
			probe := acpPlan{cfg: cfg, messages: msgs}
			if e := probe.checkCacheMisses(req, len(msgs)-1, now); e != nil || probe.previousMisses != 1 {
				t.Fatal("replay should preserve but not increment miss count")
			}
		}
	}
}

func TestQuotaGuardDoesNotDowngradeTrip(t *testing.T) {
	now := time.Now()
	req := rpcExecutorRequest{Metadata: map[string]any{"caller_scope": t.TempDir()}}
	p := acpPlan{cfg: pluginConfig{ACPZeroCacheGuardTokens: 10}, messages: []chatMessage{{Role: "assistant", Content: json.RawMessage(`"ok"`)}}, cacheMetric: "lookup_reuse"}
	if err := p.checkCacheMisses(req, 0, now); err != nil {
		t.Fatal(err)
	}
	p.previousMisses = 1
	u := &acpCacheMetricsUsage{InputTokens: intPointer(11), CachedReadTokens: intPointer(0)}
	p.trackCacheMiss(p.messages, u, now)
	p.cacheMetric = "full_replay"
	p.trackCacheMiss(p.messages, u, now.Add(time.Second))
	if p.checkCacheMisses(req, 0, now.Add(time.Minute)) == nil {
		t.Fatal("late replay reduced a tripped guard")
	}
}

func TestReplayCallerIsolation(t *testing.T) {
	cfg := defaultConfig()
	cfg.ACPMaxReplayAttempts = 3
	planFor := func(caller string) *acpPlan {
		t.Helper()
		p, err := planACP(rpcExecutorRequest{Payload: []byte(`{"messages":[{"role":"user","content":"same input"}]}`), Metadata: map[string]any{"caller_scope": caller}}, agyOptions{}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.release)
		return p
	}
	a, b := planFor("first-caller"), planFor("second-caller")
	if a.scope == b.scope || strings.Contains(a.scope, "first-caller") {
		t.Fatal("expected separate hashed session scopes")
	}
	if a.scope != planFor("first-caller").scope {
		t.Fatal("unstable session scope")
	}
}
