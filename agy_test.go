package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestAgyUsageCacheNormalizationOnJSONDecode(t *testing.T) {
	const prefix = `{"input_tokens":2297,"output_tokens":24,"cache_read_tokens":15227`

	tests := []struct {
		name      string
		total     string
		wantInput int
		wantTotal int
	}{
		{name: "total excludes cache", total: `,"total_tokens":2321`, wantInput: 17524, wantTotal: 17548},
		{name: "total includes cache", total: `,"total_tokens":17548`, wantInput: 17524, wantTotal: 17548},
		{name: "total absent", wantInput: 17524, wantTotal: 17548},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			wire := prefix + tt.total + `}`
			result, err := parseAgyJSONOutput([]byte(`{"status":"SUCCESS","usage":` + wire + `}`))
			if err != nil {
				t.Fatal(err)
			}
			usage := result.Usage
			if usage.InputTokens != tt.wantInput {
				t.Errorf("input_tokens = %d, want %d", usage.InputTokens, tt.wantInput)
			}
			if usage.CacheReadTokens != 15227 {
				t.Errorf("cache_read_tokens = %d, want 15227", usage.CacheReadTokens)
			}
			if usage.TotalTokens != tt.wantTotal {
				t.Errorf("total_tokens = %d, want %d", usage.TotalTokens, tt.wantTotal)
			}
			openAI := openAIUsage(usage)
			if openAI["prompt_tokens"] != tt.wantInput {
				t.Errorf("OpenAI prompt_tokens = %v, want %d", openAI["prompt_tokens"], tt.wantInput)
			}
			if openAI["total_tokens"] != tt.wantTotal {
				t.Errorf("OpenAI total_tokens = %v, want %d", openAI["total_tokens"], tt.wantTotal)
			}
		})
	}
}

func TestParseAgyModelLines(t *testing.T) {
	models, mapping := parseAgyModelLines(`
gemini-3.6-flash-high	Gemini 3.6 Flash (High)
gemini-3.6-flash-medium    Gemini 3.6 Flash (Medium)
gemini-4-hydrogen-xhigh	Gemini 4 Hydrogen (XHigh)
* Claude Sonnet 4.6 (Thinking)
`)
	if len(models) != 6 {
		t.Fatalf("len(models) = %d, want 6: %#v", len(models), models)
	}
	if mapping["agy/gemini-3.6-flash-high"] != "gemini-3.6-flash-high" {
		t.Fatalf("unexpected mapping: %#v", mapping)
	}
	if mapping["agy/gemini-3.6-flash"] != "gemini-3.6-flash" {
		t.Fatalf("base model mapping missing: %#v", mapping)
	}
	if mapping["agy/gemini-4-hydrogen-xhigh"] != "gemini-4-hydrogen-xhigh" || mapping["agy/gemini-4-hydrogen"] != "gemini-4-hydrogen" {
		t.Fatalf("gemini-4-hydrogen mapping missing: %#v", mapping)
	}
	if mapping["agy/claude-sonnet-4-6-thinking"] != "Claude Sonnet 4.6 (Thinking)" {
		t.Fatalf("legacy label mapping missing: %#v", mapping)
	}

	byID := map[string]modelInfo{}
	for _, m := range models {
		byID[m.ID] = m
		if m.Name != m.ID {
			t.Fatalf("model %q has Name=%q, want %q", m.ID, m.Name, m.ID)
		}
	}
	if byID["agy/gemini-3.6-flash-high"].DisplayName != "Gemini 3.6 Flash (High)" {
		t.Fatalf("unexpected DisplayName for gemini-3.6-flash-high: %q", byID["agy/gemini-3.6-flash-high"].DisplayName)
	}
	if byID["agy/gemini-3.6-flash"].DisplayName != "Gemini 3.6 Flash" {
		t.Fatalf("unexpected DisplayName for base gemini-3.6-flash: %q", byID["agy/gemini-3.6-flash"].DisplayName)
	}
	if byID["agy/gemini-4-hydrogen-xhigh"].DisplayName != "Gemini 4 Hydrogen (XHigh)" {
		t.Fatalf("unexpected DisplayName for gemini-4-hydrogen-xhigh: %q", byID["agy/gemini-4-hydrogen-xhigh"].DisplayName)
	}
	if byID["agy/gemini-4-hydrogen"].DisplayName != "Gemini 4 Hydrogen" {
		t.Fatalf("unexpected DisplayName for base gemini-4-hydrogen: %q", byID["agy/gemini-4-hydrogen"].DisplayName)
	}

	rawModels, _ := parseAgyModelLines(`
gemini-3.8-flash-high
gemini-4-hydrogen-max
gpt-oss-120b-medium
claude-sonnet-4-6
`)
	rawByID := map[string]modelInfo{}
	for _, m := range rawModels {
		rawByID[m.ID] = m
	}
	if rawByID["agy/gemini-3.8-flash"].DisplayName != "Gemini 3.8 Flash" {
		t.Fatalf("unexpected humanized DisplayName for raw base slug: %q", rawByID["agy/gemini-3.8-flash"].DisplayName)
	}
	if rawByID["agy/gemini-4-hydrogen"].DisplayName != "Gemini 4 Hydrogen" || rawByID["agy/gemini-4-hydrogen-max"].DisplayName != "Gemini 4 Hydrogen (Max)" {
		t.Fatalf("unexpected humanized DisplayName for raw max slug: %#v", rawByID)
	}
	if rawByID["agy/gpt-oss-120b"].DisplayName != "GPT-OSS 120B" {
		t.Fatalf("unexpected humanized DisplayName for raw base slug: %q", rawByID["agy/gpt-oss-120b"].DisplayName)
	}
	if rawByID["agy/claude-sonnet-4-6"].DisplayName != "Claude Sonnet 4.6" {
		t.Fatalf("unexpected humanized DisplayName for raw claude slug: %q", rawByID["agy/claude-sonnet-4-6"].DisplayName)
	}

	// Label-only output must keep clean baseSlug in nativeByID regardless of line or map order.
	for _, lines := range []string{
		"* Gemini 4 Hydrogen (XHigh)\n",
		"* Gemini 4 Hydrogen\n* Gemini 4 Hydrogen (XHigh)\n",
		"* Gemini 4 Hydrogen (XHigh)\n* Gemini 4 Hydrogen\n",
	} {
		_, labelMapping := parseAgyModelLines(lines)
		if got := labelMapping["agy/gemini-4-hydrogen"]; got != "gemini-4-hydrogen" {
			t.Fatalf("parseAgyModelLines(%q) mapping[\"agy/gemini-4-hydrogen\"] = %q, want %q", lines, got, "gemini-4-hydrogen")
		}
		for i := 0; i < 20; i++ {
			nativeByID := map[string]string{}
			mergeDiscoveredNativeMap(nativeByID, labelMapping)
			for _, key := range []string{"gemini-4-hydrogen", "agy/gemini-4-hydrogen", "antigravity/gemini-4-hydrogen"} {
				if got := nativeByID[key]; got != "gemini-4-hydrogen" {
					t.Fatalf("lines %q: nativeByID[%q] = %q, want %q", lines, key, got, "gemini-4-hydrogen")
				}
			}
		}
	}
}

func TestHumanizeModelName(t *testing.T) {
	tests := map[string]string{
		"gemini-3.8-flash-high":        "Gemini 3.8 Flash (High)",
		"gemini-3.8-flash":             "Gemini 3.8 Flash",
		"gemini-4-hydrogen-xhigh":      "Gemini 4 Hydrogen (XHigh)",
		"gemini-4-hydrogen-x-high":     "Gemini 4 Hydrogen (XHigh)",
		"gemini-4-hydrogen-extra-high": "Gemini 4 Hydrogen (XHigh)",
		"gemini-4-hydrogen-max":        "Gemini 4 Hydrogen (Max)",
		"gemini-4-hydrogen":            "Gemini 4 Hydrogen",
		"gpt-oss-120b-medium":          "GPT-OSS 120B (Medium)",
		"gpt-oss-120b":                 "GPT-OSS 120B",
		"claude-sonnet-4-6":            "Claude Sonnet 4.6",
		"claude-opus-4-6-thinking":     "Claude Opus 4.6 (Thinking)",
		"default":                      "Antigravity CLI (default model)",
	}
	for slug, want := range tests {
		got := humanizeModelName(slug)
		if got != want {
			t.Errorf("humanizeModelName(%q) = %q, want %q", slug, got, want)
		}
	}
}

func TestStandardBuiltinModelsHaveCleanNames(t *testing.T) {
	for _, m := range standardBuiltinModels() {
		if m.DisplayName == "" || looksLikeModelSlug(m.DisplayName) {
			t.Fatalf("builtin model %s has ugly slug DisplayName %q", m.ID, m.DisplayName)
		}
		if m.Name != m.ID {
			t.Fatalf("builtin model %s has Name %q, want %q", m.ID, m.Name, m.ID)
		}
	}
}

func TestAgyArgs(t *testing.T) {
	cfg := defaultConfig()
	cfg.DangerouslySkipPermissions = true
	cfg.Sandbox = true
	opts := agyOptions{
		NativeModel:     "gemini-3.8-flash",
		OutputFormat:    "stream-json",
		ConversationID:  "test-conv-123",
		ReasoningEffort: "high",
	}
	got := agyArgs(cfg, opts)
	want := []string{
		"--output-format", "stream-json",
		"--print-timeout", "30m",
		"--disable-slash-commands",
		"--dangerously-skip-permissions",
		"--sandbox",
		"--model", "gemini-3.8-flash",
		"--conversation", "test-conv-123",
		"--effort", "high",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("agyArgs() = %#v, want %#v", got, want)
	}
}

func TestAgyArgsResolvesConflict(t *testing.T) {
	cfg := defaultConfig()
	cases := []struct {
		model  string
		effort string
		want   []string
	}{
		{
			model:  "gemini-3.8-flash-high",
			effort: "low",
			want: []string{
				"--output-format", "json",
				"--print-timeout", "30m",
				"--disable-slash-commands",
				"--model", "gemini-3.8-flash",
				"--effort", "low",
			},
		},
		{
			model:  "gemini-4-hydrogen-xhigh",
			effort: "max",
			want: []string{
				"--output-format", "json",
				"--print-timeout", "30m",
				"--disable-slash-commands",
				"--model", "gemini-4-hydrogen",
				"--effort", "max",
			},
		},
		{
			model:  "gemini-4-hydrogen-max",
			effort: "xhigh",
			want: []string{
				"--output-format", "json",
				"--print-timeout", "30m",
				"--disable-slash-commands",
				"--model", "gemini-4-hydrogen",
				"--effort", "xhigh",
			},
		},
	}
	for _, tc := range cases {
		got := agyArgs(cfg, agyOptions{
			NativeModel:     tc.model,
			ReasoningEffort: tc.effort,
		})
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("agyArgs(%q, %q) = %#v, want %#v", tc.model, tc.effort, got, tc.want)
		}
	}
}

func TestAgyArgsClaudeOmitsEffort(t *testing.T) {
	cfg := defaultConfig()
	opts := agyOptions{
		NativeModel:     "claude-sonnet-4-6",
		ReasoningEffort: "high",
	}
	got := agyArgs(cfg, opts)
	want := []string{
		"--output-format", "json",
		"--print-timeout", "30m",
		"--disable-slash-commands",
		"--model", "claude-sonnet-4-6",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("agyArgs() = %#v, want %#v", got, want)
	}
}

func TestAgyArgsOrchestratorOmitsEffort(t *testing.T) {
	cfg := defaultConfig()
	for _, model := range []string{"gemini-pro-orchestrator", "gemini-pro-orchestrator-argon", "gemini-pro-orchestrator-neon"} {
		got := agyArgs(cfg, agyOptions{NativeModel: model, ReasoningEffort: "high"})
		want := []string{
			"--output-format", "json",
			"--print-timeout", "30m",
			"--disable-slash-commands",
			"--model", model,
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("agyArgs(%q) = %#v, want %#v", model, got, want)
		}
	}
}

func TestDefaultEffortSkipsOrchestrator(t *testing.T) {
	if supportsEffort("agy/gemini-pro-orchestrator") {
		t.Fatal("supportsEffort(agy/gemini-pro-orchestrator) = true, want false")
	}
	if !supportsEffort("agy/gemini-4-neon") {
		t.Fatal("supportsEffort(agy/gemini-4-neon) = false, want true")
	}
}

func TestResolveExecutionOptions(t *testing.T) {
	useTempModelCache(t)
	invalidateModels()
	t.Cleanup(invalidateModels)

	cfg := defaultConfig()
	cfg.DefaultReasoningEffort = "low"

	// 1. From payload JSON
	payload, _ := json.Marshal(map[string]any{
		"model":            "agy/default",
		"reasoning_effort": "medium",
		"conversation_id":  "conv-from-payload",
	})
	req := rpcExecutorRequest{
		Model:   "agy/default",
		Payload: payload,
	}
	opts := resolveExecutionOptions(req, cfg)
	if opts.ReasoningEffort != "medium" {
		t.Fatalf("expected effort 'medium', got %q", opts.ReasoningEffort)
	}
	if opts.ConversationID != "conv-from-payload" {
		t.Fatalf("expected conversation 'conv-from-payload', got %q", opts.ConversationID)
	}

	// 2. From model suffix: e.g. agy/default:high
	req2 := rpcExecutorRequest{
		Model:   "agy/default:high",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}
	opts2 := resolveExecutionOptions(req2, cfg)
	if opts2.ReasoningEffort != "high" {
		t.Fatalf("expected effort 'high' from model suffix, got %q", opts2.ReasoningEffort)
	}

	// 3. From headers
	headers := http.Header{}
	headers.Set("X-AGY-Conversation-ID", "conv-from-header")
	headers.Set("X-AGY-Effort", "low")
	req3 := rpcExecutorRequest{
		Model:   "agy/default",
		Headers: headers,
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}
	opts3 := resolveExecutionOptions(req3, cfg)
	if opts3.ConversationID != "conv-from-header" {
		t.Fatalf("expected conversation 'conv-from-header', got %q", opts3.ConversationID)
	}
	if opts3.ReasoningEffort != "low" {
		t.Fatalf("expected effort 'low', got %q", opts3.ReasoningEffort)
	}

	// 4. Built-in alias: antigravity/gemini-3.8-flash-high splits suffix into high effort and base model gemini-3.8-flash
	req4 := rpcExecutorRequest{
		Model:   "antigravity/gemini-3.8-flash-high",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}
	opts4 := resolveExecutionOptions(req4, cfg)
	if opts4.ReasoningEffort != "high" {
		t.Fatalf("expected implicit high effort from gemini-3.8-flash-high, got %q", opts4.ReasoningEffort)
	}
	if opts4.NativeModel != "gemini-3.8-flash" {
		t.Fatalf("expected native model gemini-3.8-flash, got %q", opts4.NativeModel)
	}

	// 5. Explicit model alias (gemini-3.8-flash-high) splits into base model and high effort, ignoring payload low effort
	req5 := rpcExecutorRequest{
		Model:   "agy/gemini-3.8-flash-high",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"low"}`),
	}
	opts5 := resolveExecutionOptions(req5, cfg)
	if opts5.ReasoningEffort != "high" {
		t.Fatalf("expected model alias to take priority for effort, got %q", opts5.ReasoningEffort)
	}
	if opts5.NativeModel != "gemini-3.8-flash" {
		t.Fatalf("expected native model gemini-3.8-flash, got %q", opts5.NativeModel)
	}

	// 6. Colon override on model with effort suffix: gemini-3.8-flash-high:low overrides effort to low and strips -high
	req6 := rpcExecutorRequest{
		Model:   "agy/gemini-3.8-flash-high:low",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}
	opts6 := resolveExecutionOptions(req6, cfg)
	if opts6.ReasoningEffort != "low" {
		t.Fatalf("expected colon override to set effort to 'low', got %q", opts6.ReasoningEffort)
	}
	if opts6.NativeModel != "gemini-3.8-flash" {
		t.Fatalf("expected native model gemini-3.8-flash after stripping conflicting suffix, got %q", opts6.NativeModel)
	}

	// 7. Base model gemini-3.8-flash with payload reasoning_effort
	req7 := rpcExecutorRequest{
		Model:   "agy/gemini-3.8-flash",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"low"}`),
	}
	opts7 := resolveExecutionOptions(req7, cfg)
	if opts7.ReasoningEffort != "low" {
		t.Fatalf("expected effort 'low' from payload, got %q", opts7.ReasoningEffort)
	}
	if opts7.NativeModel != "gemini-3.8-flash" {
		t.Fatalf("expected native model gemini-3.8-flash, got %q", opts7.NativeModel)
	}

	// 8. Base model without any effort provided falls back to model default (high)
	req8 := rpcExecutorRequest{
		Model:   "agy/gemini-3.8-flash",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
	}
	opts8 := resolveExecutionOptions(req8, defaultConfig())
	if opts8.ReasoningEffort != "high" {
		t.Fatalf("expected fallback effort 'high' for base gemini model, got %q", opts8.ReasoningEffort)
	}
	if opts8.NativeModel != "gemini-3.8-flash" {
		t.Fatalf("expected native model gemini-3.8-flash, got %q", opts8.NativeModel)
	}

	// 9. Claude model does not support effort and effort is cleared
	req9 := rpcExecutorRequest{
		Model:   "agy/claude-sonnet-4-6",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high"}`),
	}
	opts9 := resolveExecutionOptions(req9, cfg)
	if opts9.ReasoningEffort != "" {
		t.Fatalf("expected effort to be cleared for claude model, got %q", opts9.ReasoningEffort)
	}
	if opts9.NativeModel != "claude-sonnet-4-6" {
		t.Fatalf("expected native model claude-sonnet-4-6, got %q", opts9.NativeModel)
	}

	// 10. CLIProxyAPI thinking suffix that the host passed through: agy/gemini-3.8-flash(low)
	req10 := rpcExecutorRequest{
		Model:   "agy/gemini-3.8-flash(low)",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"high"}`),
	}
	opts10 := resolveExecutionOptions(req10, cfg)
	if opts10.ReasoningEffort != "low" || opts10.NativeModel != "gemini-3.8-flash" {
		t.Fatalf("expected low effort on gemini-3.8-flash from (low) suffix, got %q on %q", opts10.ReasoningEffort, opts10.NativeModel)
	}

	// 11. A numeric budget suffix is stripped from the model and falls back to other sources
	req11 := rpcExecutorRequest{
		Model:   "agy/gemini-3.8-flash(8192)",
		Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"medium"}`),
	}
	opts11 := resolveExecutionOptions(req11, cfg)
	if opts11.ReasoningEffort != "medium" || opts11.NativeModel != "gemini-3.8-flash" {
		t.Fatalf("expected payload effort on gemini-3.8-flash, got %q on %q", opts11.ReasoningEffort, opts11.NativeModel)
	}

	// 12. Extended effort levels (xhigh, max) across model suffix, colon override, paren suffix, payload, header, and alias normalization
	extendedCases := []struct {
		name       string
		req        rpcExecutorRequest
		wantModel  string
		wantEffort string
	}{
		{
			name: "dash xhigh suffix",
			req: rpcExecutorRequest{
				Model:   "agy/gemini-4-hydrogen-xhigh",
				Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
			},
			wantModel:  "gemini-4-hydrogen",
			wantEffort: "xhigh",
		},
		{
			name: "dash extra-high alias suffix",
			req: rpcExecutorRequest{
				Model:   "agy/gemini-4-hydrogen-extra-high",
				Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
			},
			wantModel:  "gemini-4-hydrogen",
			wantEffort: "xhigh",
		},
		{
			name: "dash max suffix",
			req: rpcExecutorRequest{
				Model:   "agy/gemini-4-hydrogen-max",
				Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
			},
			wantModel:  "gemini-4-hydrogen",
			wantEffort: "max",
		},
		{
			name: "colon xhigh on default",
			req: rpcExecutorRequest{
				Model:   "agy/default:xhigh",
				Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
			},
			wantModel:  "",
			wantEffort: "xhigh",
		},
		{
			name: "colon max overrides dash suffix",
			req: rpcExecutorRequest{
				Model:   "agy/gemini-4-hydrogen-xhigh:max",
				Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
			},
			wantModel:  "gemini-4-hydrogen",
			wantEffort: "max",
		},
		{
			name: "paren xhigh suffix",
			req: rpcExecutorRequest{
				Model:   "agy/gemini-4-hydrogen(xhigh)",
				Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"low"}`),
			},
			wantModel:  "gemini-4-hydrogen",
			wantEffort: "xhigh",
		},
		{
			name: "paren max suffix",
			req: rpcExecutorRequest{
				Model:   "agy/gemini-4-hydrogen(max)",
				Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
			},
			wantModel:  "gemini-4-hydrogen",
			wantEffort: "max",
		},
		{
			name: "payload xhigh",
			req: rpcExecutorRequest{
				Model:   "agy/gemini-4-hydrogen",
				Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"xhigh"}`),
			},
			wantModel:  "gemini-4-hydrogen",
			wantEffort: "xhigh",
		},
		{
			name: "header x-high alias",
			req: func() rpcExecutorRequest {
				h := http.Header{}
				h.Set("X-AGY-Effort", "x-high")
				return rpcExecutorRequest{
					Model:   "agy/gemini-4-hydrogen",
					Headers: h,
					Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
				}
			}(),
			wantModel:  "gemini-4-hydrogen",
			wantEffort: "xhigh",
		},
		{
			name: "header max",
			req: func() rpcExecutorRequest {
				h := http.Header{}
				h.Set("X-Reasoning-Effort", "max")
				return rpcExecutorRequest{
					Model:   "agy/gemini-4-hydrogen",
					Headers: h,
					Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
				}
			}(),
			wantModel:  "gemini-4-hydrogen",
			wantEffort: "max",
		},
		{
			name: "claude clears max effort",
			req: rpcExecutorRequest{
				Model:   "agy/claude-opus-4-6-thinking",
				Payload: []byte(`{"messages":[{"role":"user","content":"hi"}],"reasoning_effort":"max"}`),
			},
			wantModel:  "claude-opus-4-6-thinking",
			wantEffort: "",
		},
	}
	for _, tc := range extendedCases {
		got := resolveExecutionOptions(tc.req, cfg)
		if got.NativeModel != tc.wantModel || got.ReasoningEffort != tc.wantEffort {
			t.Errorf("%s: got (model=%q, effort=%q), want (%q, %q)", tc.name, got.NativeModel, got.ReasoningEffort, tc.wantModel, tc.wantEffort)
		}
	}
}

func TestErrorEnvelopeCarriesRetryAfter(t *testing.T) {
	raw := mustErrorEnvelope(&pluginError{Code: "agy_quota_exhausted", Message: "exhausted", HTTPStatus: http.StatusTooManyRequests, Retryable: true, RetryAfterSeconds: 90})
	var env struct {
		OK    bool `json:"ok"`
		Error struct {
			Code              string `json:"code"`
			HTTPStatus        int    `json:"http_status"`
			Retryable         bool   `json:"retryable"`
			RetryAfterSeconds int    `json:"retry_after_seconds"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	if env.OK || env.Error.Code != "agy_quota_exhausted" || env.Error.HTTPStatus != 429 || !env.Error.Retryable || env.Error.RetryAfterSeconds != 90 {
		t.Fatalf("unexpected envelope: %s", raw)
	}
}

func TestClassifyAgyErrorModelNotFoundUsesHostCode(t *testing.T) {
	pe := asPluginError(classifyAgyError(errors.New("invalid model selection: nope"), ""))
	if pe.Code != errorCodeModelNotFound || pe.HTTPStatus != http.StatusNotFound {
		t.Fatalf("expected %s/404, got %s/%d", errorCodeModelNotFound, pe.Code, pe.HTTPStatus)
	}
}

func TestClassifyAgyErrorUnsupportedEffortIsRequestScoped(t *testing.T) {
	cases := []string{
		`invalid model selection (--model "gemini-4-hydrogen" --effort "max"): gemini-4-hydrogen has no "max" effort (available: low, medium, high, xhigh)`,
		`invalid model selection (--model "gemini-3.8-flash" --effort "xhigh"): gemini-3.8-flash has no "xhigh" effort (available: low, medium, high)`,
		`invalid model selection (--model "gemini-4-hydrogen" --effort "invalid"): invalid --effort "invalid" (valid: low, medium, high, xhigh, max)`,
		`invalid model selection (--model "claude-sonnet-4-6" --effort "max"): --effort is not supported for model "claude-sonnet-4-6"`,
	}
	for _, msg := range cases {
		pe := asPluginError(classifyAgyError(errors.New(msg), ""))
		if pe.Code != errorCodeRequestScoped || pe.HTTPStatus != http.StatusBadRequest {
			t.Fatalf("classifyAgyError(%q) = %s/%d, want %s/400", msg, pe.Code, pe.HTTPStatus, errorCodeRequestScoped)
		}
	}
}

func TestClassifyAgyErrorUpstreamUnavailableIsRetryable(t *testing.T) {
	msgs := []string{
		"⚠ Our servers are experiencing high traffic right now, please try again in a minute. (UNAVAILABLE (code 503): No capacity available for model gemini-4-hydrogen-high on the server)",
		"UNAVAILABLE (code 503): No capacity available for model gemini-4-hydrogen-high on the server",
	}
	for _, msg := range msgs {
		pe := asPluginError(classifyAgyError(errors.New(msg), ""))
		if pe.Code != "agy_upstream_unavailable" || pe.HTTPStatus != http.StatusServiceUnavailable || !pe.Retryable {
			t.Fatalf("classifyAgyError(%q) = %s/%d retryable=%v, want agy_upstream_unavailable/503 retryable", msg, pe.Code, pe.HTTPStatus, pe.Retryable)
		}
	}
}

func TestClassifyAgyErrorStructuredUnavailableHonorsRetryable(t *testing.T) {
	cases := []struct {
		name          string
		stderr        string
		wantRetryable bool
		wantAfter     int
	}{
		{
			name:          "retryable payload keeps cooldown",
			stderr:        `AGY_ERROR: {"status":"UNAVAILABLE","error_code":503,"retryable":true,"short_error":"upstream unavailable"}`,
			wantRetryable: true,
			wantAfter:     120,
		},
		{
			name:          "non-retryable payload still fails over without cooldown",
			stderr:        `AGY_ERROR: {"status":"UNAVAILABLE","error_code":503,"retryable":false,"short_error":"backend maintenance in progress"}`,
			wantRetryable: true,
			wantAfter:     0,
		},
		{
			name:          "recognized capacity stays retryable when flag is absent",
			stderr:        `AGY_ERROR: {"status":"UNAVAILABLE","error_code":503,"short_error":"No capacity available for model gemini-4-hydrogen-high on the server"}`,
			wantRetryable: true,
			wantAfter:     120,
		},
	}
	for _, tc := range cases {
		pe := asPluginError(classifyAgyError(errors.New("agent failed"), tc.stderr))
		if pe.Code != "agy_upstream_unavailable" || pe.HTTPStatus != http.StatusServiceUnavailable || pe.Retryable != tc.wantRetryable || pe.RetryAfterSeconds != tc.wantAfter {
			t.Fatalf("%s: got %s/%d retryable=%v after=%d, want agy_upstream_unavailable/503 retryable=%v after=%d", tc.name, pe.Code, pe.HTTPStatus, pe.Retryable, pe.RetryAfterSeconds, tc.wantRetryable, tc.wantAfter)
		}
	}
}

func TestClassifyAgyErrorSpecificClassesBeatCapacityWording(t *testing.T) {
	cases := []struct {
		name     string
		msg      string
		wantCode string
		wantHTTP int
	}{
		{
			name:     "quota wins over capacity",
			msg:      "RESOURCE_EXHAUSTED: no capacity available for model gemini-4-hydrogen",
			wantCode: "agy_rate_limit",
			wantHTTP: http.StatusTooManyRequests,
		},
		{
			name:     "auth wins over capacity",
			msg:      "permission denied: no capacity available until you sign in again",
			wantCode: "agy_authentication_error",
			wantHTTP: http.StatusUnauthorized,
		},
		{
			name:     "model not found wins over capacity",
			msg:      "model gemini-nope not found: no capacity available on another server",
			wantCode: errorCodeModelNotFound,
			wantHTTP: http.StatusNotFound,
		},
	}
	for _, tc := range cases {
		pe := asPluginError(classifyAgyError(errors.New(tc.msg), ""))
		if pe.Code != tc.wantCode || pe.HTTPStatus != tc.wantHTTP {
			t.Fatalf("%s: got %s/%d, want %s/%d", tc.name, pe.Code, pe.HTTPStatus, tc.wantCode, tc.wantHTTP)
		}
	}
}

func TestClassifyAgyErrorLicenseBannerRequiresItsOwnOptIn(t *testing.T) {
	banner := "⚠ You do not have a valid license of this product. Please contact your administrator to request a license. Also, please try using the latest version and logging in again."
	orig := currentConfig()
	defer setConfig(orig)

	autoDisable := orig
	autoDisable.AutoDisableTOS = false
	autoDisable.AutoDisableInvalidLicense = true
	setConfig(autoDisable)
	pe := asPluginError(classifyAgyError(errors.New(banner), ""))
	if pe.Code != "agy_license_unavailable" || pe.HTTPStatus != http.StatusForbidden || pe.Retryable {
		t.Fatalf("auto-disable on: got %s/%d retryable=%v, want agy_license_unavailable/403 non-retryable", pe.Code, pe.HTTPStatus, pe.Retryable)
	}

	coolDown := orig
	coolDown.AutoDisableTOS = true
	coolDown.AutoDisableInvalidLicense = false
	setConfig(coolDown)
	pe = asPluginError(classifyAgyError(errors.New(banner), ""))
	if pe.Code != "agy_license_unavailable" || pe.HTTPStatus != http.StatusServiceUnavailable || !pe.Retryable || pe.RetryAfterSeconds != 30 {
		t.Fatalf("auto-disable off: got %s/%d retryable=%v after=%d, want agy_license_unavailable/503 retryable=true after=30", pe.Code, pe.HTTPStatus, pe.Retryable, pe.RetryAfterSeconds)
	}

	for _, text := range []string{"Could not request a license for the operation", "The user asked about a valid license of this product"} {
		if agyLicenseUnavailable(text) {
			t.Fatalf("ordinary text classified as license banner: %q", text)
		}
	}

	structured := `AGY_ERROR: {"status":"PERMISSION_DENIED","error_code":403,"short_error":"You do not have a valid license of this product."}`
	setConfig(autoDisable)
	pe = asPluginError(classifyAgyError(errors.New("agent failed"), structured))
	if pe.Code != "agy_license_unavailable" || pe.HTTPStatus != http.StatusForbidden {
		t.Fatalf("structured auto-disable on: got %s/%d, want agy_license_unavailable/403", pe.Code, pe.HTTPStatus)
	}
}

func TestClassifyAgyErrorEligibilityDoesNotDisable(t *testing.T) {
	msg := "Eligibility check failed: Your current account is not eligible for Antigravity. Verify your account to continue."
	orig := currentConfig()
	defer setConfig(orig)

	autoDisable := orig
	autoDisable.AutoDisableTOS = true
	setConfig(autoDisable)
	structured := `AGY_ERROR: {"status":"PERMISSION_DENIED","error_code":403,"short_error":"Eligibility check failed: account is not eligible for Antigravity."}`
	for _, err := range []error{classifyAgyError(errors.New(msg), ""), classifyAgyError(errors.New("agent failed"), structured)} {
		pe := asPluginError(err)
		if pe.Code != "agy_account_not_eligible" || pe.HTTPStatus != http.StatusForbidden || !pe.Retryable || pe.RetryAfterSeconds != 30 {
			t.Fatalf("eligibility error = %+v; want retryable 403 without auto-disable", pe)
		}
	}
}

func TestClassifyAgyErrorDisabledAccountBanner(t *testing.T) {
	cfg := currentConfig()
	t.Cleanup(func() { setConfig(cfg) })
	disabled := cfg
	disabled.AutoDisableTOS = false
	setConfig(disabled)

	const banner = "⚠ This service has been disabled in this account for violation of Terms of Service. Please submit an appeal."
	if !agyErrorBanner(banner) {
		t.Fatal("expected a leading account banner")
	}
	if got := asPluginError(classifyAgyError(nil, banner)); got.Code != "agy_permission_denied" || got.HTTPStatus != http.StatusForbidden {
		t.Fatalf("got %s/%d, want agy_permission_denied/403 without auto-disable", got.Code, got.HTTPStatus)
	}
	if agyErrorBanner("⚠ This service has been disabled in this account.") {
		t.Fatal("an abbreviated banner without the ToS wording must not be treated as an account failure")
	}
}

func TestClassifyAgyErrorStructuredToSBannerWithStreamError(t *testing.T) {
	cfg := currentConfig()
	t.Cleanup(func() { setConfig(cfg) })
	enabled := cfg
	enabled.AutoDisableTOS = true
	setConfig(enabled)
	const structured = `AGY_ERROR: {"status":"PERMISSION_DENIED","error_code":403,"reason":"TOS_VIOLATION","short_error":"⚠ This service has been disabled in this account for violating the Terms of Service. Please submit an appeal."}`
	got := asPluginError(classifyAgyError(errors.New("stream failed"), structured))
	if got.Code != tosViolationCode || got.HTTPStatus != http.StatusForbidden || got.Retryable {
		t.Fatalf("got %s/%d retryable=%v, want tos_violation/403 non-retryable", got.Code, got.HTTPStatus, got.Retryable)
	}
}

func TestClassifyAgyErrorStructuredQuotaCarriesReset(t *testing.T) {
	resetAt := time.Now().UTC().Add(93*time.Hour + 25*time.Minute).Truncate(time.Second)
	short := "Antigravity weekly limit for Gemini Models is exhausted; resets at " + resetAt.Format(time.RFC3339) + " (in 93h25m0s)"
	structured := `AGY_ERROR: {"status":"RESOURCE_EXHAUSTED","error_code":429,"short_error":"` + short + `"}`
	pe := asPluginError(classifyAgyError(errors.New("agent failed"), structured))
	if pe.Code != "agy_rate_limit" || pe.HTTPStatus != http.StatusTooManyRequests || !pe.Retryable {
		t.Fatalf("got %s/%d retryable=%v, want agy_rate_limit/429 retryable", pe.Code, pe.HTTPStatus, pe.Retryable)
	}
	want := int(time.Until(resetAt).Seconds())
	if want > quotaCooldownCapSeconds {
		want = quotaCooldownCapSeconds
	}
	if diff := pe.RetryAfterSeconds - want; diff < -5 || diff > 5 {
		t.Fatalf("retry after = %d, want ~%d", pe.RetryAfterSeconds, want)
	}
}

func TestCappedQuotaRetryAfter(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reset time.Duration
		want  int
	}{
		{"zero", 0, 0},
		{"negative", -time.Second, 0},
		{"tiny positive", 50 * time.Millisecond, 1},
		{"exact second", time.Second, 1},
		{"fractional rounds up", 1900 * time.Millisecond, 2},
		{"fractional over cap rounds up then caps", time.Duration(quotaCooldownCapSeconds)*time.Second + 500*time.Millisecond, quotaCooldownCapSeconds},
		{"weeks cap", 100 * time.Hour, quotaCooldownCapSeconds},
	} {
		if got := cappedQuotaRetryAfter(tc.reset); got != tc.want {
			t.Errorf("%s: cappedQuotaRetryAfter(%v) = %d, want %d", tc.name, tc.reset, got, tc.want)
		}
	}
}

func TestAgyQuotaResetAbsolute(t *testing.T) {
	resetAt := time.Now().Add(93*time.Hour + 25*time.Minute).UTC().Truncate(time.Second)
	msg := "Antigravity weekly limit for Gemini Models is exhausted; resets at " + resetAt.Format(time.RFC3339) + " (in 93h25m0s)"
	got := agyQuotaReset(msg)
	want := time.Until(resetAt)
	if got < want-2*time.Second || got > want+2*time.Second {
		t.Fatalf("agyQuotaReset(absolute) = %v, want ~%v", got, want)
	}
}

func TestClassifyAgyErrorQuotaBannerIsRateLimit(t *testing.T) {
	banner := "⚠ Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 98h43m51s."
	pe := asPluginError(classifyAgyError(errors.New(banner), ""))
	wantAfter := int((98*time.Hour + 43*time.Minute + 51*time.Second).Seconds())
	if wantAfter > quotaCooldownCapSeconds {
		wantAfter = quotaCooldownCapSeconds
	}
	if pe.Code != "agy_rate_limit" || pe.HTTPStatus != http.StatusTooManyRequests || !pe.Retryable || pe.RetryAfterSeconds != wantAfter {
		t.Fatalf("got %s/%d retryable=%v after=%d, want agy_rate_limit/429 retryable=true after=%d", pe.Code, pe.HTTPStatus, pe.Retryable, pe.RetryAfterSeconds, wantAfter)
	}
}

func TestAgyQuotaReset(t *testing.T) {
	cases := []struct {
		msg  string
		want time.Duration
	}{
		{"Resets in 98h43m51s.", 98*time.Hour + 43*time.Minute + 51*time.Second},
		{"resets in 30m", 30 * time.Minute},
		{"Resets in 98h 43m 51s", 98*time.Hour + 43*time.Minute + 51*time.Second},
		{"Your quota will reset after 4h43m57s.: RESOURCE_EXHAUSTED (code 429)", 4*time.Hour + 43*time.Minute + 57*time.Second},
		{"İ Your quota will reset after 4h43m57s.", 4*time.Hour + 43*time.Minute + 57*time.Second},
		{"İ Resets in 98h43m51s.", 98*time.Hour + 43*time.Minute + 51*time.Second},
		{"İİ Your quota will reset after 4h43m57s.", 4*time.Hour + 43*time.Minute + 57*time.Second},
		{"İİ Resets in 98h43m51s.", 98*time.Hour + 43*time.Minute + 51*time.Second},
		{"No reset information", 0},
		{"Resets soon", 0},
	}
	for _, tc := range cases {
		if got := agyQuotaReset(tc.msg); got != tc.want {
			t.Fatalf("agyQuotaReset(%q) = %v, want %v", tc.msg, got, tc.want)
		}
	}
}

func TestAgyErrorBanner(t *testing.T) {
	cases := []struct {
		msg  string
		want bool
	}{
		{"⚠ Our servers are experiencing high traffic right now, please try again in a minute. (UNAVAILABLE (code 503): No capacity available for model gemini-4-hydrogen-high on the server)", true},
		{"⚠ This service has been disabled in this account for violation of Terms of Service. Please submit an appeal to continue using this product.", true},
		{"⚠ This service has been disabled in this account for violating the Terms of Service. Please submit an appeal.", true},
		{"⚠ A violation of Terms of Service can lead to account suspension; please review the policy.", false},
		{"⚠ You do not have a valid license of this product. Please contact your administrator to request a license. Also, please try using the latest version and logging in again.", true},
		{"⚠ Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 98h43m51s.", true},
		{"⚠ Antigravity weekly limit for Gemini Models is exhausted; resets at 2026-12-08T14:15:22Z (in 93h25m0s)", true},
		{"⚠ Eligibility check failed: Your current account is not eligible for Antigravity. Verify your account to continue.", true},
		{"⚠ Individual quota reached is a dashboard metric you can monitor.", false},
		{"⚠ Heads up: the build finished successfully, see the log for details.", false},
		{"⚠ There is no capacity available in your Kubernetes cluster. Add a node.", false},
		{"⚠ UNAVAILABLE (code 503): No capacity available for model gemini-4-hydrogen-high on the server", true},
		{"OK (v1)", false},
		{"Here is the result: ⚠ warning, check the logs", false},
	}
	for _, tc := range cases {
		if got := agyErrorBanner(tc.msg); got != tc.want {
			t.Fatalf("agyErrorBanner(%q) = %v, want %v", tc.msg, got, tc.want)
		}
	}
}

func TestAgyTOSViolationErrorToggle(t *testing.T) {
	pe := asPluginError(agyTOSViolationError("violation of Terms of Service", true))
	if pe.Code != tosViolationCode || pe.HTTPStatus != http.StatusForbidden {
		t.Fatalf("auto-disable on = %s/%d, want tos_violation/403", pe.Code, pe.HTTPStatus)
	}
	pe = asPluginError(agyTOSViolationError("violation of Terms of Service", false))
	if pe.Code != "agy_permission_denied" || pe.HTTPStatus != http.StatusForbidden {
		t.Fatalf("auto-disable off = %s/%d, want agy_permission_denied/403", pe.Code, pe.HTTPStatus)
	}
}

func TestClassifyAgyErrorTOSViolationIsCredentialError(t *testing.T) {
	cases := []struct {
		err    error
		stderr string
	}{
		{errors.New("This service has been disabled in this account for violation of Terms of Service. Please submit an appeal to continue using this product."), ""},
		{errors.New("This service has been disabled in this account for violating the Terms of Service. Please submit an appeal."), ""},
		{errors.New("agent failed"), `AGY_ERROR: {"status":"PERMISSION_DENIED","error_code":403,"reason":"TOS_VIOLATION","short_error":"This service has been disabled in this account for violation of Terms of Service."}`},
	}
	for _, tc := range cases {
		pe := asPluginError(classifyAgyError(tc.err, tc.stderr))
		if pe.Code != "agy_permission_denied" || pe.HTTPStatus != http.StatusForbidden || pe.Retryable {
			t.Fatalf("classifyAgyError(%v, %q) = %s/%d retryable=%v, want permission denied without disabling by default", tc.err, tc.stderr, pe.Code, pe.HTTPStatus, pe.Retryable)
		}
	}
}

func TestParseAgyJSONOutputUsesTerminalLine(t *testing.T) {
	got, err := parseAgyJSONOutput([]byte("diagnostic\n{\"status\":\"SUCCESS\",\"response\":\"ok\"}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "SUCCESS" || got.Response != "ok" {
		t.Fatalf("unexpected result: %#v", got)
	}
}

func TestFinishPluginStreamPropagatesDoneEmitError(t *testing.T) {
	wantErr := errors.New("broken pipe")
	var gotCloseErr error
	var emitted [][]byte

	finishPluginStream("stream-1", false, func(_ string, payload []byte) error {
		emitted = append(emitted, append([]byte(nil), payload...))
		return wantErr
	}, func(_ string, err error) {
		gotCloseErr = err
	})
	if len(emitted) != 1 || string(emitted[0]) != "data: [DONE]\n\n" {
		t.Fatalf("emitted = %q, want data: [DONE]\\n\\n", emitted)
	}
	if !errors.Is(gotCloseErr, wantErr) {
		t.Fatalf("close err = %v, want %v", gotCloseErr, wantErr)
	}

	gotCloseErr = errors.New("unexpected")
	emitted = nil
	finishPluginStream("stream-2", true, func(_ string, payload []byte) error {
		emitted = append(emitted, payload)
		return wantErr
	}, func(_ string, err error) {
		gotCloseErr = err
	})
	if len(emitted) != 0 {
		t.Fatalf("raw stream must not emit [DONE], got %q", emitted)
	}
	if gotCloseErr != nil {
		t.Fatalf("raw stream close err = %v, want nil", gotCloseErr)
	}
}

// useTempModelCache isolates the on-disk catalog cache for a test. The cache root
// comes from os.UserCacheDir(), which honours different environment variables per
// platform, so the path is overridden directly instead.
func useTempModelCache(t *testing.T) {
	t.Helper()
	previous := modelCacheDirOverride
	modelCacheDirOverride = t.TempDir()
	t.Cleanup(func() { modelCacheDirOverride = previous })
}

func TestModelCatalogCacheRoundTrip(t *testing.T) {
	useTempModelCache(t)
	cfg := pluginConfig{BinaryPath: "agy"}
	models := []modelInfo{{ID: "agy/gemini-4-neon", Name: "Neon"}, {ID: "agy/default", Name: "Default"}}
	writeModelCatalogCache(cfg, models, map[string]string{"agy/gemini-4-neon": "gemini-4-neon"})

	gotModels, gotMapping := readModelCatalogCache(cfg)
	if len(gotModels) != 2 || gotModels[0].ID != "agy/gemini-4-neon" {
		t.Fatalf("cached models = %+v", gotModels)
	}
	if gotMapping["agy/gemini-4-neon"] != "gemini-4-neon" {
		t.Fatalf("cached mapping = %+v", gotMapping)
	}

	// A cache written for another binary must not apply.
	if other, _ := readModelCatalogCache(pluginConfig{BinaryPath: "other-agy"}); other != nil {
		t.Fatalf("cache leaked across binaries: %+v", other)
	}
}

func TestMergeCatalogModelsPrefersPrimary(t *testing.T) {
	primary := []modelInfo{{ID: "agy/default", Name: "fresh"}}
	extra := []modelInfo{{ID: "agy/default", Name: "stale"}, {ID: "agy/gemini-4-neon", Name: "cached"}}
	merged := mergeCatalogModels(primary, extra)
	if len(merged) != 2 || merged[0].Name != "fresh" {
		t.Fatalf("merged = %+v", merged)
	}
	mapping := mergeCatalogMapping(map[string]string{"agy/default": "fresh-native"}, map[string]string{"agy/default": "stale-native", "agy/other": "y"})
	if mapping["agy/default"] != "fresh-native" || mapping["agy/other"] != "y" {
		t.Fatalf("mapping = %+v", mapping)
	}
}

// A rate-limited account makes `agy models` fail; the catalog must keep the
// discovered models, otherwise every agy/* request 400s on an unknown model.
func TestDiscoverModelsFallsBackToCachedCatalog(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stub agy binary is a shell script")
	}
	useTempModelCache(t)
	dir := t.TempDir()
	bin := filepath.Join(dir, "agy")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := pluginConfig{BinaryPath: bin}
	writeModelCatalogCache(cfg, []modelInfo{{ID: "agy/gemini-4-neon", Name: "Neon"}},
		map[string]string{"agy/gemini-4-neon": "gemini-4-neon"})

	invalidateModels()
	defer invalidateModels()
	models := discoverModels(cfg)
	for _, model := range models {
		if model.ID == "agy/gemini-4-neon" {
			if model.Name != "agy/gemini-4-neon" {
				t.Fatalf("legacy cached model Name = %q, want agy/gemini-4-neon", model.Name)
			}
			return
		}
	}
	t.Fatalf("cached model missing after a failed discovery: %+v", models)
}

func TestModelCatalogCacheSkipsDiskWithoutUserCacheDir(t *testing.T) {
	previous := modelCacheDirOverride
	modelCacheDirOverride = ""
	t.Cleanup(func() { modelCacheDirOverride = previous })
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("HOME", "")
	if os.Getenv("LOCALAPPDATA") != "" {
		t.Setenv("LOCALAPPDATA", "")
	}
	if path, ok := modelCatalogCachePath(); ok {
		t.Fatalf("expected no cache path without a user cache dir, got %q", path)
	}
	writeModelCatalogCache(pluginConfig{BinaryPath: "agy"}, []modelInfo{{ID: "agy/default"}}, nil)
	if models, _ := readModelCatalogCache(pluginConfig{BinaryPath: "agy"}); models != nil {
		t.Fatalf("expected no disk cache read, got %+v", models)
	}
}

func TestWriteModelCatalogCacheKeepsOldFileOnInvalidPayload(t *testing.T) {
	useTempModelCache(t)
	cfg := pluginConfig{BinaryPath: "agy"}
	writeModelCatalogCache(cfg, []modelInfo{{ID: "agy/default", Name: "first"}}, nil)
	writeModelCatalogCache(cfg, []modelInfo{{ID: "agy/default", Name: "second"}}, nil)
	models, _ := readModelCatalogCache(cfg)
	if len(models) != 1 || models[0].Name != "second" {
		t.Fatalf("cache = %+v, want the replaced entry", models)
	}
	// No temporary files may be left behind.
	dir := filepath.Dir(mustCachePath(t))
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "models-") && strings.HasSuffix(entry.Name(), ".json") {
			t.Fatalf("temporary cache file left behind: %s", entry.Name())
		}
	}
}

func mustCachePath(t *testing.T) string {
	t.Helper()
	path, ok := modelCatalogCachePath()
	if !ok {
		t.Fatal("no cache path")
	}
	return path
}
