package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

const usageFixture = `{"conversation_id":"","status":"SUCCESS","response":"...","duration_seconds":0,"num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0},"command":{"name":"usage","data":{"description":"Within each group, models share a weekly limit and a 5-hour limit.","groups":[{"name":"Gemini Models","description":"Models within this group: Gemini 3.8 Flash, Gemini 4 Hydrogen (XHigh)","buckets":[{"id":"gemini-weekly","name":"Weekly Limit Remaining","description":"You have used some of your weekly limit.","window":"weekly","remaining_fraction":0.925955057144165,"reset_time":"2099-11-21T06:20:27Z"},{"id":"gemini-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":0.9974474906921387,"reset_time":"2099-11-15T19:16:01Z"}]},{"name":"Claude and GPT models","description":"Models within this group: Claude Sonnet 4.6, Claude Opus 4.6, GPT-OSS 120B","buckets":[{"id":"3p-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0,"reset_time":"2099-11-19T02:31:24Z"},{"id":"3p-5h","name":"Five Hour Limit Remaining","window":"5h","disabled":true,"remaining_fraction":1}]}]}}}`

func fixtureLimits(t *testing.T) agyLimits {
	t.Helper()
	limits, err := parseAgyUsageOutput([]byte(usageFixture))
	if err != nil {
		t.Fatalf("parseAgyUsageOutput: %v", err)
	}
	return limits
}

func stubLimits(t *testing.T, limits agyLimits, err error) *int {
	t.Helper()
	calls := 0
	prev := fetchLimitsFunc
	fetchLimitsFunc = func(pluginConfig) (agyLimits, error) {
		calls++
		return limits, err
	}
	invalidateLimits()
	t.Cleanup(func() {
		fetchLimitsFunc = prev
		invalidateLimits()
	})
	return &calls
}

func TestParseAgyUsageOutput(t *testing.T) {
	limits := fixtureLimits(t)
	if len(limits.Groups) != 2 || len(limits.Groups[1].Buckets) != 2 {
		t.Fatalf("unexpected groups: %#v", limits.Groups)
	}
	if _, err := parseAgyUsageOutput([]byte(`{"status":"ERROR","error":"boom"}`)); err == nil {
		t.Fatal("expected error for failed usage command")
	}
}

func TestGroupForModel(t *testing.T) {
	limits := fixtureLimits(t)
	tests := map[string]string{
		"gemini-3.8-flash-high":    "Gemini Models",
		"gemini-3.8-flash":         "Gemini Models",
		"gemini-4-hydrogen-xhigh":  "Gemini Models",
		"gemini-4-hydrogen-max":    "Gemini Models",
		"gemini-4-hydrogen":        "Gemini Models",
		"claude-sonnet-4-6":        "Claude and GPT models",
		"claude-opus-4-6-thinking": "Claude and GPT models",
		"gpt-oss-120b-medium":      "Claude and GPT models",
	}
	for model, want := range tests {
		group := limits.groupForModel(model)
		if group == nil || group.Name != want {
			t.Errorf("groupForModel(%q) = %v, want %q", model, group, want)
		}
	}
	if group := limits.groupForModel(""); group != nil {
		t.Errorf("default model should not map to a group, got %q", group.Name)
	}
	if group := limits.groupForModel("gemini-3.80-pro"); group != nil {
		t.Errorf("prefix match must respect slug boundaries, got %q", group.Name)
	}
}

func TestBucketExhausted(t *testing.T) {
	limits := fixtureLimits(t)
	now := time.Now()
	weekly, fiveHour := limits.Groups[1].Buckets[0], limits.Groups[1].Buckets[1]
	if !weekly.exhausted(now) {
		t.Fatal("0% weekly bucket should be exhausted")
	}
	if fiveHour.exhausted(now) {
		t.Fatal("disabled bucket must never count as exhausted")
	}
	if weekly.exhausted(time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatal("bucket past its reset time must not count as exhausted")
	}
}

func TestCheckModelLimitsEnforcement(t *testing.T) {
	stubLimits(t, fixtureLimits(t), nil)
	cfg := defaultConfig()
	if _, _, err := currentLimits(cfg); err != nil {
		t.Fatalf("currentLimits: %v", err)
	}

	if err := checkModelLimits(cfg, "claude-sonnet-4-6"); err != nil {
		t.Fatalf("enforcement is opt-in, got %v", err)
	}
	cfg.EnforceLimits = true
	err := checkModelLimits(cfg, "claude-sonnet-4-6")
	pe := asPluginError(err)
	if err == nil || pe.HTTPStatus != http.StatusTooManyRequests || !pe.Retryable || pe.Code != "agy_quota_exhausted" {
		t.Fatalf("expected retryable 429, got %#v", pe)
	}
	if pe.RetryAfterSeconds <= 0 {
		t.Fatalf("expected retry-after until the bucket resets, got %d", pe.RetryAfterSeconds)
	}
	if !strings.Contains(pe.Message, "Claude and GPT models") || !strings.Contains(pe.Message, "2099-11-19T02:31:24Z") || !strings.Contains(pe.Message, "weekly limit for") {
		t.Fatalf("message should name the group and reset time: %q", pe.Message)
	}
	if err := checkModelLimits(cfg, "gemini-3.8-flash"); err != nil {
		t.Fatalf("gemini group has quota left, got %v", err)
	}
}

func TestCheckModelLimitsDoesNotCoolWholeAccount(t *testing.T) {
	accountCooldowns.reset()
	t.Cleanup(accountCooldowns.reset)
	stubLimits(t, fixtureLimits(t), nil)

	cfg := defaultConfig()
	cfg.EnforceLimits = true
	cfg.AccountHome = t.TempDir()
	if _, _, err := currentLimits(cfg); err != nil {
		t.Fatalf("currentLimits: %v", err)
	}
	err := checkModelLimits(cfg, "claude-sonnet-4-6")
	if err == nil {
		t.Fatal("expected enforced limit rejection")
	}
	if remaining, _ := accountCooldowns.remaining(cfg.AccountHome); remaining != 0 {
		t.Fatalf("quota gate unexpectedly cooled the whole account: %v", remaining)
	}
	if err := checkModelLimits(cfg, "gemini-3.8-flash"); err != nil {
		t.Fatalf("unrelated quota group should remain available: %v", err)
	}
}

func TestLimitHeaders(t *testing.T) {
	stubLimits(t, fixtureLimits(t), nil)
	cfg := defaultConfig()
	_, _, _ = currentLimits(cfg)

	h := limitHeaders(cfg, "gemini-3.8-flash-low")
	if h.Get("X-AGY-Limit-Group") != "Gemini Models" {
		t.Fatalf("unexpected headers: %#v", h)
	}
	if h.Get("X-AGY-Limit-Weekly-Remaining") != "92.6%" || h.Get("X-AGY-Limit-5h-Remaining") != "99.7%" {
		t.Fatalf("unexpected remaining headers: %#v", h)
	}
	if h.Get("X-AGY-Limit-Weekly-Reset") != "2099-11-21T06:20:27Z" {
		t.Fatalf("unexpected reset header: %#v", h)
	}
	if got := limitHeaders(cfg, "claude-sonnet-4-6").Get("X-AGY-Limit-5h-Remaining"); got != "disabled" {
		t.Fatalf("disabled bucket header = %q", got)
	}

	cfg.LimitsTracking = false
	if h := limitHeaders(cfg, "gemini-3.8-flash"); h != nil {
		t.Fatalf("tracking disabled should emit no headers: %#v", h)
	}
}

func TestLimitsCacheRefresh(t *testing.T) {
	calls := stubLimits(t, fixtureLimits(t), nil)
	cfg := defaultConfig()
	_, _, _ = currentLimits(cfg)
	_, _, _ = currentLimits(cfg)
	if *calls != 1 {
		t.Fatalf("fresh cache should not refetch, calls = %d", *calls)
	}
	markAccountLimitsStale(cfg)
	_, _, _ = currentLimits(cfg)
	if *calls != 2 {
		t.Fatalf("stale cache should refetch, calls = %d", *calls)
	}
}

func TestHandleManagementLimits(t *testing.T) {
	stubLimits(t, fixtureLimits(t), nil)
	resp := handleManagement(managementRequest{Method: "GET", Path: "/v0/management/agy/limits"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d body=%s", resp.StatusCode, resp.Body)
	}
	var report limitsReport
	if err := json.Unmarshal(resp.Body, &report); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if report.Provider != "agy" || len(report.Groups) != 2 || report.FetchedAt == "" {
		t.Fatalf("unexpected report: %#v", report)
	}

	if resp := handleManagement(managementRequest{Method: "GET", Path: "/v0/management/agy/other"}); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown route status = %d", resp.StatusCode)
	}
}

func TestHandleManagementLimitsFetchError(t *testing.T) {
	stubLimits(t, agyLimits{}, errors.New("agy not logged in"))
	resp := handleManagement(managementRequest{Method: "GET", Path: "/agy/limits"})
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(resp.Body), "agy not logged in") {
		t.Fatalf("status = %d body=%s", resp.StatusCode, resp.Body)
	}
}

func TestQuotaFetchFromLimits(t *testing.T) {
	limits := fixtureLimits(t)
	out := quotaFetchFromLimits(&limits)
	if len(out.Groups) != 2 || out.Groups[1].DisplayName != "Claude and GPT models" {
		t.Fatalf("unexpected groups: %#v", out.Groups)
	}
	if b := out.Groups[1].Buckets[0]; b.Window != "weekly" || b.RemainingFraction != 0 {
		t.Fatalf("unexpected weekly bucket: %#v", b)
	}
	if b := out.Groups[1].Buckets[1]; b.RemainingFraction != 1 {
		t.Fatalf("disabled bucket should report full remaining: %#v", b)
	}
}

func TestClassifyAgyErrorStructured(t *testing.T) {
	stderr := "error: Individual quota reached. Resets in 84h11m49s.\n" +
		`AGY_ERROR: {"short_error":"RESOURCE_EXHAUSTED (code 429): Individual quota reached.","status":"RESOURCE_EXHAUSTED","error_code":429,"code_kind":"http","retryable":true}` + "\n"
	pe := asPluginError(classifyAgyError(errors.New("Individual quota reached. Resets in 84h11m49s."), stderr))
	if pe.Code != "agy_rate_limit" || pe.HTTPStatus != http.StatusTooManyRequests || !pe.Retryable {
		t.Fatalf("unexpected error: %#v", pe)
	}
	if strings.Contains(pe.Message, "AGY_ERROR") {
		t.Fatalf("structured line leaked into message: %q", pe.Message)
	}
	if strings.Count(pe.Message, "Individual quota reached") != 1 {
		t.Fatalf("duplicated message: %q", pe.Message)
	}

	timeout := `AGY_ERROR: {"short_error":"print timeout after 30s","status":"DEADLINE_EXCEEDED","retryable":false,"reason":"print_timeout"}`
	if pe := asPluginError(classifyAgyError(errors.New("print timeout after 30s"), timeout)); pe.HTTPStatus != http.StatusGatewayTimeout {
		t.Fatalf("timeout status = %d", pe.HTTPStatus)
	}
}

func TestClassifyAgyErrorUnknownModel(t *testing.T) {
	msg := `invalid model selection (--model "nope" --effort ""): model nope is not recognized as a known model or custom model in settings`
	if pe := asPluginError(classifyAgyError(errors.New(msg), "")); pe.HTTPStatus != http.StatusNotFound {
		t.Fatalf("unknown model status = %d (%s)", pe.HTTPStatus, pe.Code)
	}
}

func TestToolCallPrefixState(t *testing.T) {
	tests := map[string]toolPrefixState{
		"":                   toolPrefixPending,
		"  ":                 toolPrefixPending,
		"`":                  toolPrefixPending,
		"```tool":            toolPrefixPending,
		"```tool_calls":      toolPrefixPending,
		"```tool_calls\r":    toolPrefixPending,
		"```tool_calls\n<":   toolPrefixMatch,
		"```tool_calls\r\n<": toolPrefixMatch,
		"```tool_calls<":     toolPrefixNone,
		"\n<invoke":          toolPrefixNone,
		"<function_c":        toolPrefixPending,
		"<function_calls>":   toolPrefixMatch,
		"\n[{":               toolPrefixNone,
		"Hello":              toolPrefixNone,
		"```python\nprint)":  toolPrefixNone,
	}
	for text, want := range tests {
		if got := toolCallPrefixState(text); got != want {
			t.Errorf("toolCallPrefixState(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestParsePluginConfigLimits(t *testing.T) {
	cfg, err := parsePluginConfig([]byte("limits_tracking: false\nlimits-refresh-interval: 5m\nenforce_limits: true\n"))
	if err != nil {
		t.Fatalf("parsePluginConfig: %v", err)
	}
	if cfg.LimitsTracking || cfg.LimitsRefreshInterval != "5m" || !cfg.EnforceLimits {
		t.Fatalf("unexpected cfg: %#v", cfg)
	}
	if _, err := parsePluginConfig([]byte("limits_refresh_interval: 1s\n")); err == nil {
		t.Fatal("expected error for too-short refresh interval")
	}
	if def := defaultConfig(); !def.LimitsTracking || def.EnforceLimits {
		t.Fatalf("unexpected defaults: %#v", def)
	}
}

func TestSharedQuotaColdAndScopedRefresh(t *testing.T) {
	limits := fixtureLimits(t)
	calls := stubLimits(t, limits, nil)
	cfg := defaultConfig()
	cfg.EnforceLimits = true
	cfg.AccountHome = t.TempDir()
	other := cfg
	other.AccountHome = t.TempDir()
	_, _, _ = currentLimits(other)
	if err := checkModelLimits(cfg, "claude-opus-4-6-thinking"); err == nil {
		t.Error("cold gate missed confirmed exhaustion")
		return
	}
	if err := checkModelLimits(cfg, "gpt-oss-120b-high"); err == nil || *calls != 2 {
		t.Fatalf("shared bucket not reused: err=%v calls=%d", err, *calls)
	}
	classifyAgyErrorForAccount(cfg, errors.New("Individual quota reached. Resets in 8h."), "")
	_, _, _ = currentLimits(other)
	if *calls != 2 {
		t.Fatal("generation invalidated another account")
	}
	available := fixtureLimits(t)
	available.Groups[1].Buckets[0].ResetTime = "2000-01-01T00:00:00Z"
	fetchLimitsFunc = func(pluginConfig) (agyLimits, error) { return available, nil }
	if err := checkModelLimits(cfg, "claude-sonnet-4-6"); err != nil {
		t.Fatalf("stale exhaustion survived recovery: %v", err)
	}
	classifyAgyErrorForAccount(cfg, errors.New("too many requests"), "")
	if err := checkModelLimits(cfg, "claude-sonnet-4-6"); err != nil {
		t.Fatalf("generic rate limit became a group cooldown: %v", err)
	}
}

func TestSharedQuotaExactMembership(t *testing.T) {
	limits := fixtureLimits(t)
	limits.Groups[0].Description += ", Claude Sonnet 4.6 (High)"
	stubLimits(t, limits, nil)
	cfg := defaultConfig()
	cfg.EnforceLimits = true
	_, _, _ = currentLimits(cfg)
	for _, model := range []string{"claude-opus-4-6-preview-high", "claude-sonnet-4-6-low", "gemini-3.8-flash", ""} {
		if err := checkModelLimits(cfg, model); err != nil {
			t.Errorf("unconfirmed or unrelated %q blocked: %v", model, err)
		}
	}
	cfg.LimitsTracking = false
	if err := checkModelLimits(cfg, "gpt-oss-120b-high"); err != nil {
		t.Fatal(err)
	}
}

func TestSharedQuotaRefreshDuringGenerationError(t *testing.T) {
	limits := fixtureLimits(t)
	stubLimits(t, limits, nil)
	cfg := defaultConfig()
	cfg.EnforceLimits = true
	started, release := make(chan struct{}), make(chan struct{})
	calls := 0
	fetchLimitsFunc = func(pluginConfig) (agyLimits, error) {
		calls++
		if calls == 1 {
			close(started)
			<-release
			return agyLimits{}, nil
		}
		return limits, nil
	}
	cachedLimits(cfg)
	<-started
	classifyAgyErrorForAccount(cfg, errors.New("Individual quota reached. Resets in 1h."), "")
	close(release)
	if err := checkModelLimits(cfg, "gpt-oss-120b-medium"); err == nil {
		t.Fatal("refresh started before generation error swallowed invalidation")
	}
	if calls != 2 {
		t.Fatalf("got %d probes, want one before and one after error", calls)
	}
}

func TestSharedQuotaBoundedColdProbe(t *testing.T) {
	limits := fixtureLimits(t)
	stubLimits(t, limits, nil)
	cfg := defaultConfig()
	cfg.EnforceLimits = true
	release := make(chan struct{})
	fetchLimitsFunc = func(pluginConfig) (agyLimits, error) {
		<-release
		return limits, nil
	}
	result := make(chan error, 1)
	go func() { result <- checkModelLimits(cfg, "gpt-oss-120b-high") }()
	select {
	case err := <-result:
		if err != nil {
			t.Errorf("cold timeout: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("gate waited for hung usage command")
	}
	close(release)
	_, _, _ = currentLimits(cfg)
	if err := checkModelLimits(cfg, "gpt-oss-120b-low"); err == nil {
		t.Fatal("late result not cached")
	}
}

func TestSharedQuotaAgedCacheDoesNotWait(t *testing.T) {
	limits := fixtureLimits(t)
	stubLimits(t, limits, nil)
	cfg := defaultConfig()
	cfg.EnforceLimits = true
	_, _, _ = currentLimits(cfg)
	c := limitsCacheFor(cfg)
	c.Lock()
	c.fetchedAt = time.Now().Add(-2 * limitsRefreshInterval(cfg))
	c.Unlock()
	release := make(chan struct{})
	defer close(release)
	fetchLimitsFunc = func(pluginConfig) (agyLimits, error) {
		<-release
		return limits, nil
	}
	start := time.Now()
	err := checkModelLimits(cfg, "gpt-oss-120b-high")
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Errorf("aged cache waited %s for refresh", elapsed)
	}
	if err == nil {
		t.Error("aged cache ignored known exhaustion")
	}
}

func TestSharedQuotaInvalidBucket(t *testing.T) {
	negative := -1.0
	for _, b := range []agyLimitBucket{
		{RemainingFraction: &negative, ResetTime: "2099-01-01T00:00:00Z"},
		{RemainingFraction: new(float64)},
		{RemainingFraction: new(float64), ResetTime: "bad"},
		{RemainingFraction: new(float64), ResetTime: "2099-01-01T00:00:00Z", Disabled: true},
		{ResetTime: "2099-01-01T00:00:00Z"},
	} {
		if b.exhausted(time.Now()) {
			t.Errorf("unconfirmed exhaustion: %+v", b)
		}
	}
}

func TestSharedQuotaConcurrentStaleReaders(t *testing.T) {
	available := fixtureLimits(t)
	available.Groups[1].Buckets[0].Disabled = true
	stubLimits(t, available, nil)
	cfg := defaultConfig()
	cfg.EnforceLimits = true
	_, _, _ = currentLimits(cfg)
	limits := fixtureLimits(t)
	calls := 0
	fetchLimitsFunc = func(pluginConfig) (agyLimits, error) {
		calls++
		return limits, nil
	}
	noteAccountCooldownFromError(cfg.AccountHome, pError("agy_rate_limit", "quota", 429))
	results := make(chan error, 16)
	for range cap(results) {
		go func() { results <- checkModelLimits(cfg, "gpt-oss-120b-low") }()
	}
	for range cap(results) {
		if err := <-results; err == nil {
			t.Error("stale positive quota let generation through")
		}
	}
	if calls != 1 {
		t.Errorf("got %d refreshes, want 1", calls)
	}
}

func TestRateLimitInvalidatesBothProcessHomeSnapshots(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	other := t.TempDir()
	stubLimits(t, agyLimits{}, nil)
	calls := map[string]int{}
	fetchLimitsFunc = func(cfg pluginConfig) (agyLimits, error) {
		calls[cfg.AccountHome]++
		return agyLimits{Description: cfg.AccountHome}, nil
	}
	check := func(want int) {
		t.Helper()
		for _, key := range []string{"", home, other} {
			cfg := defaultConfig()
			cfg.AccountHome = key
			limits, _, err := currentLimits(cfg)
			if err != nil || limits == nil || limits.Description != key {
				t.Fatalf("wrong snapshot for %q: %+v, %v", key, limits, err)
			}
		}
		if calls[""] != want || calls[home] != want || calls[other] != 1 {
			t.Fatalf("want %d probes per process-home scope and 1 unrelated, got %v", want, calls)
		}
	}
	check(1)
	for i, source := range []string{"", home} {
		noteAccountCooldownFromError(source, pError("agy_rate_limit", "quota", 429))
		check(i + 2)
	}
}
