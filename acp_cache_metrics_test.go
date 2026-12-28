package main

import (
	"encoding/json"
	"os"
	"runtime"
	"strings"
	"testing"
)

func TestACPCacheMetricsDisabledByDefaultAndConfigurable(t *testing.T) {
	if got := defaultConfig().ACPCacheMetricsFile; got != "" {
		t.Fatalf("default ACPCacheMetricsFile = %q, want disabled", got)
	}
	cfg, err := parsePluginConfig([]byte("acp_cache_metrics_file: ~/cache.jsonl\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(cfg.ACPCacheMetricsFile, "cache.jsonl") {
		t.Fatalf("expanded path = %q", cfg.ACPCacheMetricsFile)
	}
	if _, err := parsePluginConfig([]byte("acp_cache_metrics_file: \"" + t.TempDir() + "/metrics.jsonl\"\n")); err != nil {
		t.Fatal(err)
	}
}

func intPointer(v int) *int { return &v }

func TestAppendACPCacheMetricRecordsSafeTurnUsage(t *testing.T) {
	path := t.TempDir() + "/metrics.jsonl"
	appendACPCacheMetric(path, "lookup_reuse", &acpCacheMetricsUsage{InputTokens: intPointer(7), CachedReadTokens: intPointer(5)}, nil, replayDiagnostic{})
	appendACPCacheMetric(path, "retry_full_replay", nil, nil, replayDiagnostic{})
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d lines: %s", len(lines), data)
	}
	var reused map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &reused); err != nil {
		t.Fatal(err)
	}
	if reused["cache"] != "lookup_reuse" || reused["usage_available"] != true || reused["prompt_tokens"] != float64(12) || reused["cached_tokens"] != float64(5) {
		t.Fatalf("unexpected reuse metric: %#v", reused)
	}
	var replay map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &replay); err != nil {
		t.Fatal(err)
	}
	if replay["cache"] != "retry_full_replay" || replay["usage_available"] != false {
		t.Fatalf("unexpected missing-usage metric: %#v", replay)
	}
	if _, exists := replay["prompt_tokens"]; exists {
		t.Fatalf("missing usage represented as zero: %#v", replay)
	}
	for _, forbidden := range []string{"message", "secret", "session", "path", "identifier"} {
		if strings.Contains(strings.ToLower(string(data)), forbidden) {
			t.Fatalf("metric contains forbidden text %q: %s", forbidden, data)
		}
	}
}

func TestAppendACPCacheMetricTreatsEmptyUsageAsUnavailable(t *testing.T) {
	path := t.TempDir() + "/metrics.jsonl"
	appendACPCacheMetric(path, "full_replay", &acpCacheMetricsUsage{}, nil, replayDiagnostic{})
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var metric map[string]any
	if err := json.Unmarshal(data, &metric); err != nil {
		t.Fatal(err)
	}
	if metric["usage_available"] != false {
		t.Fatalf("empty usage reported as available: %#v", metric)
	}
}

func TestAppendACPCacheMetricTreatsNullTokenCountsAsUnavailable(t *testing.T) {
	path := t.TempDir() + "/metrics.jsonl"
	appendACPCacheMetric(path, "fresh", &acpCacheMetricsUsage{InputTokens: intPointer(0)}, nil, replayDiagnostic{})
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var metric map[string]any
	if err := json.Unmarshal(data, &metric); err != nil {
		t.Fatal(err)
	}
	if metric["usage_available"] != false {
		t.Fatalf("null cached token count treated as zero: %#v", metric)
	}
}

func TestAppendACPCacheMetricPreservesReportedZeroUsage(t *testing.T) {
	path := t.TempDir() + "/metrics.jsonl"
	appendACPCacheMetric(path, "full_replay", &acpCacheMetricsUsage{InputTokens: intPointer(0), CachedReadTokens: intPointer(0)}, nil, replayDiagnostic{})
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var metric map[string]any
	if err := json.Unmarshal(data, &metric); err != nil {
		t.Fatal(err)
	}
	if metric["usage_available"] != true || metric["prompt_tokens"] != float64(0) || metric["cached_tokens"] != float64(0) {
		t.Fatalf("reported zero usage not preserved: %#v", metric)
	}
}

func TestACPSuccessfulTurnsWriteCacheMetrics(t *testing.T) {
	useTempModelCache(t)
	cfg, _, _, _ := setupFakeACP(t)
	path := t.TempDir() + "/metrics.jsonl"
	cfg.ACPCacheMetricsFile = path
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "metrics@example.com")
	req := rpcExecutorRequest{
		Model: "gemini-4-hydrogen:xhigh", AuthMetadata: map[string]any{"type": providerID, "home": acctHome},
		Payload: []byte(`{"model":"gemini-4-hydrogen:xhigh","messages":[{"role":"user","content":"first"}]}`),
	}
	cfg.AccountHome = acctHome
	firstResult, _, err := executeNonStreamACP(req, cfg, agyOptions{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "xhigh"})
	if err != nil {
		t.Fatal(err)
	}
	var first map[string]any
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(strings.Split(strings.TrimSpace(string(data)), "\n")[0]), &first); err != nil {
		t.Fatal(err)
	}
	if first["cache"] != "fresh" || first["prompt_tokens"] != float64(15) || first["cached_tokens"] != float64(5) {
		t.Fatalf("first turn metrics = %#v", first)
	}
	assistant, _ := json.Marshal(firstResult.Response)
	req.Payload = []byte(`{"model":"gemini-4-hydrogen:xhigh","messages":[{"role":"user","content":"first"},{"role":"assistant","content":` + string(assistant) + `},{"role":"user","content":"follow"}]}`)
	if _, _, err := executeNonStreamACP(req, cfg, agyOptions{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "xhigh"}); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	var second map[string]any
	if len(lines) != 2 {
		t.Fatalf("got metrics %q", data)
	}
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatal(err)
	}
	if _, ok := first["idle_ms"]; ok {
		t.Fatal("fresh request must not report a previous turn")
	}
	if gap, ok := second["idle_ms"].(float64); !ok || gap < 0 || second["followup_bytes"] != float64(6) || second["previous_prompt_tokens"] != float64(15) || second["previous_cached_tokens"] != float64(5) {
		t.Errorf("missing previous-turn measurements: %v", second)
	}
	if second["cache"] != "lookup_reuse" {
		t.Fatalf("second turn metrics = %#v", second)
	}
}

func TestACPRetryFullReplayIsRecorded(t *testing.T) {
	useTempModelCache(t)
	t.Setenv("ACP_TEST_FAIL_REUSED_PROMPT", "1")
	cfg, _, _, _ := setupFakeACP(t)
	path := t.TempDir() + "/metrics.jsonl"
	cfg.ACPCacheMetricsFile = path
	acctHome := t.TempDir()
	signInAccount(t, acctHome, "retry-metrics@example.com")
	cfg.AccountHome = acctHome
	opts := agyOptions{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "xhigh"}
	firstReq := rpcExecutorRequest{Payload: []byte(`{"messages":[{"role":"user","content":"first"}]}`)}
	first, _, err := executeNonStreamACP(firstReq, cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	assistant, _ := json.Marshal(first.Response)
	req := rpcExecutorRequest{Payload: []byte(`{"messages":[{"role":"user","content":"first"},{"role":"assistant","content":` + string(assistant) + `},{"role":"user","content":"follow"}]}`)}
	if _, _, err := executeNonStreamACP(req, cfg, opts); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d records: %s", len(lines), data)
	}
	var metric map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &metric); err != nil {
		t.Fatal(err)
	}
	if metric["cache"] != "retry_full_replay" {
		t.Fatalf("retry metric = %#v", metric)
	}
	if metric["replay_reason"] != "session_evicted" {
		t.Fatalf("retry replay reason = %#v", metric["replay_reason"])
	}
}

func TestMetricsRejectPublicFileAndSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission bits")
	}
	path := t.TempDir() + "/metrics"
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	appendACPCacheMetric(path, "fresh", nil, nil, replayDiagnostic{})
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, path+".link"); err != nil {
		t.Fatal(err)
	}
	appendACPCacheMetric(path+".link", "fresh", nil, nil, replayDiagnostic{})
	if b, err := os.ReadFile(path); err != nil || len(b) != 0 {
		t.Fatalf("unsafe metrics write: %v", err)
	}
}
