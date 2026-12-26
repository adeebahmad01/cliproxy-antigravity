package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestACPRecoveryBudget(t *testing.T) {
	for _, d := range []time.Duration{0, 5 * time.Second, 180 * time.Second} {
		r := &acpRecovery{timeout: d}
		defer r.close()
		parent, cancel := context.WithCancel(context.Background())
		defer cancel()
		if r.ctx != nil {
			t.Fatal("early budget")
		}
		before := time.Now()
		ctx := r.begin(parent)
		after := time.Now()
		if d == 0 {
			if ctx != parent {
				t.Fatal("zero changed context")
			}
			continue
		}
		deadline, ok := ctx.Deadline()
		if !ok || deadline.Before(before.Add(d)) || deadline.After(after.Add(d)) || ctx != r.begin(parent) {
			t.Fatal("wrong deadline or reset")
		}
		cancel()
		if waitACPRecovery(ctx, time.Second) == nil {
			t.Fatal("missed cancellation")
		}
	}
	parent, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	r := &acpRecovery{timeout: time.Minute}
	defer r.close()
	a, _ := parent.Deadline()
	b, _ := r.begin(parent).Deadline()
	if !a.Equal(b) {
		t.Fatal("extended request")
	}
}

func TestACPSilentRecovery(t *testing.T) {
	const capacity = "⚠ Our servers are experiencing high traffic right now, please try again in a minute. (UNAVAILABLE (code 503): No capacity available for model test on the server)"
	const quota = "⚠ Individual quota reached. Please upgrade your subscription to increase your limits. Resets in 30m."
	const good = tagStart + `<parameter name="change">` + tagEnd
	const duplicateArg = tagStart + `<parameter name="change">{}</parameter><parameter name="change">` + tagEnd
	for _, tc := range []struct {
		name, first, next string
		timeout           time.Duration
		prompts           int
		code              string
	}{
		{"off", idleBanner, good, 0, 1, "agy_upstream_stream_timeout"},
		{"recover", idleBanner, good, 5 * time.Second, 2, ""},
		{"disconnect", idleBanner, good, 5 * time.Second, 1, ""},
		{"late", malformedEditCall, good, 10 * time.Millisecond, 2, "agy_timeout"},
		{"slowclose", idleBanner, good, 300 * time.Millisecond, 1, "agy_upstream_stream_timeout"},
		{"exhaust", idleBanner, idleBanner, 5 * time.Second, 2, "agy_upstream_stream_timeout"},
		{"capacity", capacity, good, time.Second, 1, "agy_upstream_unavailable"},
		{"quota", quota, good, time.Second, 1, "agy_rate_limit"},
		{"short", idleBanner, good, time.Millisecond, 1, "agy_upstream_stream_timeout"},
		{"repair", malformedEditCall, good, 5 * time.Second, 2, ""},
		{"repeated", malformedEditCall, malformedEditCall, 350 * time.Millisecond, 3, "invalid_tool_call"},
		{"duplicateArg", duplicateArg, good, 5 * time.Second, 4, ""},
		{"duplicateArgOff", duplicateArg, good, 0, 3, "invalid_tool_call"},
		{"extended", tagStart + `<parameter name=change>` + tagEnd, good, 5 * time.Second, 4, ""},
		{"duplicate", tagStart + `<parameter name=change>` + tagEnd, strings.Replace(good, `</function_calls>`, `<invoke name="edit"><parameter name="change">`+tagEnd, 1), 5 * time.Second, 4, "invalid_tool_call"},
		{"disabled", tagStart + `<parameter name=change>` + tagEnd, good, 0, 3, "invalid_tool_call"},
		{"expired", tagStart + `<parameter name=change>` + tagEnd, good, 350 * time.Millisecond, 3, "invalid_tool_call"},
		{"stopExtended", tagStart + `<parameter name=change>` + tagEnd, good, 5 * time.Second, 3, ""},
		{"unsafe", malformedEditCall, "ordinary text", 5 * time.Second, 2, "invalid_tool_call"},
		{"stop", malformedEditCall, "STOP", 5 * time.Second, 2, "invalid_tool_call"},
		{"transition", strings.Replace(good, "</invoke>", "</invoke><invoke broken>", 1), good, 5 * time.Second, 4, ""},
		{"unknownTool", strings.Replace(good, `name="edit"`, `name="unknown"`, 1), good, 5 * time.Second, 4, ""},
		{"emptyCorrection", malformedEditCall, good, 5 * time.Second, 4, ""},
		{"nativeRepair", malformedEditCall, good, 5 * time.Second, 1, "invalid_tool_call"},
		{"missingRequired", `<function_calls><invoke name="edit"></invoke></function_calls>`, good, 5 * time.Second, 2, ""},
		{"transcript", echoCall + echoSuffix, good, 5 * time.Second, 1, "invalid_tool_call"},
		{"malformedTranscript", malformedEditCall + echoSuffix, good, 5 * time.Second, 1, "invalid_tool_call"},
		{"committed", idleBanner, good, 5 * time.Second, 1, "agy_upstream_stream_timeout"},
		{"native", idleBanner, good, 5 * time.Second, 1, "agy_upstream_stream_timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempModelCache(t)
			cfg, _, _, path := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "test@example.com")
			cfg.ACPDeferStreamStart = true
			cfg.ACPRecoveryTimeout = tc.timeout
			if tc.name == "native" || tc.name == "nativeRepair" {
				t.Setenv("ACP_EMPTY_EVENT", "tool_call")
			}
			if tc.name == "committed" {
				cfg.ACPStreamGracePeriod = time.Millisecond
				t.Setenv("ACP_TEST_DELAY_AFTER_THOUGHT", "1")
			}
			if tc.name == "late" {
				t.Setenv("ACP_TEST_DELAY_AFTER_THOUGHT", "1")
			}
			if tc.name == "slowclose" {
				if err := os.WriteFile(cfg.BinaryPath, []byte(strings.Replace(fakeACPAgy, "session/close)", "session/close)\n      sleep 0.15", 1)), 0755); err != nil {
					t.Fatal(err)
				}
			}
			switch tc.name {
			case "transition", "emptyCorrection":
				invalid, _ := json.Marshal(tagStart + `<parameter name=change>` + tagEnd)
				missing, _ := json.Marshal(tagStart + `<parameter name="wrong">` + tagEnd)
				if tc.name == "emptyCorrection" {
					missing = []byte(`""`)
				}
				t.Setenv("INVALID_TAG", string(invalid))
				t.Setenv("MISSING", string(missing))
				script := strings.Replace(fakeACPAgy, `ACP_TEST_REPLY_JSON=$ACP_REPAIR_JSON`, `case "$line" in *Reconstruct*original*request*) ACP_TEST_REPLY_JSON=$ACP_REPAIR_JSON ;; *invalid_invoke*) ACP_TEST_REPLY_JSON=$INVALID_TAG ;; *) ACP_TEST_REPLY_JSON=$MISSING ;; esac`, 1)
				if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0755); err != nil {
					t.Fatal(err)
				}
			case "duplicateArg", "duplicateArgOff", "unknownTool":
				bad, _ := json.Marshal(tagStart + `<parameter name=change>` + tagEnd)
				t.Setenv("BAD_TAG", string(bad))
				script := strings.Replace(fakeACPAgy, `ACP_TEST_REPLY_JSON=$ACP_REPAIR_JSON`, `case "$line" in *Reconstruct*original*request*) ACP_TEST_REPLY_JSON=$ACP_REPAIR_JSON ;; *) ACP_TEST_REPLY_JSON=$BAD_TAG ;; esac`, 1)
				if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0755); err != nil {
					t.Fatal(err)
				}
			case "extended", "disabled", "expired", "stopExtended", "duplicate":
				script := strings.Replace(fakeACPAgy, `ACP_TEST_REPLY_JSON=$ACP_REPAIR_JSON`, `case "$line" in *Reconstruct*original*request*) ACP_TEST_REPLY_JSON=$ACP_REPAIR_JSON ;; esac`, 1)
				if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0755); err != nil {
					t.Fatal(err)
				}
			}
			first, _ := json.Marshal(tc.first)
			next, _ := json.Marshal(tc.next)
			t.Setenv("ACP_TEST_REPLY_JSON", string(first))
			t.Setenv("ACP_REPAIR_JSON", string(next))
			emit, closeFn := chatStreamEmitChunk, chatStreamClose
			defer func() { chatStreamEmitChunk, chatStreamClose = emit, closeFn }()
			var out strings.Builder
			var terminal error
			closed := 0
			probes := 0
			started := time.Now()
			chatStreamEmitChunk = func(_ string, b []byte) error {
				if len(b) == 0 {
					probes++
				}
				if (tc.name == "disconnect" || tc.name == "stopExtended" && probes >= 3) && len(b) == 0 {
					return context.Canceled
				}
				out.Write(b)
				return nil
			}
			chatStreamClose = func(_ string, e error) { terminal = e; closed++ }
			tool := strings.Replace(typedEditTool, `"properties":`, `"required":["change"],"properties":`, 1)
			executeStreamACP(rpcExecutorRequest{StreamID: "recover", Payload: []byte(`{"messages":[{"role":"user","content":"edit"}],"tools":[` + tool + `]}`)}, cfg, agyOptions{HasTools: true})
			log, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "stopExtended" {
				if probes < 3 || strings.Count(string(log), "\n") != tc.prompts || out.Len() != 0 || terminal != nil {
					t.Fatal("did not stop during extended repair")
				}
				return
			}
			if tc.name == "expired" && time.Since(started) < tc.timeout {
				t.Error("stopped before recovery deadline")
			}
			if tc.name == "disconnect" {
				if strings.Count(string(log), "\n") != 1 || out.Len() != 0 {
					t.Fatal("retried after disconnect")
				}
				return
			}
			if n := strings.Count(string(log), "\n"); n != tc.prompts || closed != 1 {
				t.Errorf("prompts %d, closes %d", n, closed)
			}
			if (tc.name == "extended" || tc.name == "duplicateArg") && (strings.Count(out.String(), `"name":"edit"`) != 1 || strings.Count(out.String(), "keep") != 1) {
				t.Error("wrong action count or arguments")
			}
			if tc.name == "repeated" && !strings.Contains(string(log), "JSON strings") {
				t.Error("repeated correction did not adapt")
			}
			if tc.code != "" {
				want := tc.code
				if tc.timeout > 0 && want == "invalid_tool_call" {
					want = "request_scoped"
					if asPluginError(terminal).HTTPStatus != 422 || strings.Contains(asPluginError(terminal).Message, "invalid client tool call") {
						t.Error("internal parser failure reached client")
					}
				}
				if asPluginError(terminal).Code != want || (out.Len() != 0) != (tc.name == "committed") {
					t.Errorf("error %v, bytes %d", terminal, out.Len())
				}
			} else if terminal != nil || strings.Count(out.String(), `"tool_calls":[`) != 1 || strings.Contains(out.String(), "function_calls") || strings.Contains(out.String(), "idle timeout") {
				t.Errorf("unexpected stream %v %s", terminal, out.String())
			}
		})
	}
}

func TestRecoveryPolicyTransitions(t *testing.T) {
	r := &acpRecovery{timeout: time.Minute}
	result := agyResult{Response: "rejected", completion: acpCompletion{stop: "end_turn"}}
	for _, reason := range []string{"invalid_invoke", "invalid_parameter_tag", "undeclared_parameter", "unknown_tool", "invalid_unclosed_parameter_value", "duplicate_parameter", "unclosed_wrapper", "invalid_parameter_value", "missing_parameter_close", "empty_block", "future_parser_error"} {
		if !r.permitCorrection(result, reason, true, 3, 2, false) {
			t.Errorf("premature stop for %s", reason)
		}
	}
	if r.permitCorrection(result, "simulated_tool_turn", true, 1, 2, false) || r.permitCorrection(result, "future_parser_error", false, 3, 2, false) || r.permitCorrection(result, "unknown_tool", true, 1, 0, false) {
		t.Fatal("unsafe retry")
	}
}

func TestRecoveryAllowsFreshInspectionAfterNativeActivity(t *testing.T) {
	r := &acpRecovery{timeout: time.Minute}
	result := agyResult{
		Response:   `<function_calls><invoke name="read_file"><parameter>broken</parameter></invoke></function_calls>`,
		completion: acpCompletion{stop: "end_turn", calls: 156},
	}
	if !lateInspectionEligible(result, true) {
		t.Fatal("late malformed response should be eligible for a fresh inspection")
	}
	if r.permitCorrection(result, "invalid_parameter_tag", true, 1, 2, false) {
		t.Fatal("native activity must not authorize replaying the rejected batch")
	}
	if lateInspectionEligible(agyResult{completion: acpCompletion{stop: "end_turn", calls: 156, permissions: 1}}, true) {
		t.Fatal("permission activity must block recovery")
	}
}

func FuzzRecoveryFragmentation(f *testing.F) {
	f.Add(`name="change"`, uint8(1))
	f.Add(`name=change`, uint8(13))
	f.Add(`name="unknown"`, uint8(31))
	f.Fuzz(func(t *testing.T, attrs string, size uint8) {
		if len(attrs) > 1024 {
			return
		}
		const prefix = "Checking.\n"
		block := tagStart + "<parameter " + attrs + ">" + tagEnd
		text := prefix + block
		sent := 0
		for n := 1; n < len(text)+int(size)+2; n += int(size) + 1 {
			sent = mixedTextEnd(text[:min(n, len(text))], sent)
			if sent > len(prefix) {
				t.Fatal("leaked wrapper")
			}
		}
		tools := []json.RawMessage{json.RawMessage(typedEditTool)}
		calls, ok, err := decodeToolReply(block, tools)
		if err != nil && (ok || len(calls) != 0) {
			t.Fatal("partial rejection")
		}
		if ok && (len(calls) == 0 || !json.Valid([]byte(calls[0].Function.Arguments))) {
			t.Fatal("invalid arguments")
		}
	})
}

func TestACPRecoveryTimeout(t *testing.T) {
	for value, want := range map[string]time.Duration{"": 0, "0": 0, `"0s"`: 0, `"180s"`: 180 * time.Second, `"5m"`: 5 * time.Minute} {
		raw := ""
		if value != "" {
			raw = "acp_recovery_timeout: " + value
		}
		cfg, err := parsePluginConfig([]byte(raw))
		if err != nil || cfg.ACPRecoveryTimeout != want {
			t.Errorf("%q: got %v, %v", value, cfg.ACPRecoveryTimeout, err)
		}
	}
	for _, value := range []string{"-1s", "forever"} {
		if _, err := parsePluginConfig([]byte("acp_recovery_timeout: " + value)); err == nil {
			t.Errorf("accepted %s", value)
		}
	}
}
