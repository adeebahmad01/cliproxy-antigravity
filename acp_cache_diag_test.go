package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func diagMessage(role, text string) chatMessage {
	raw, _ := json.Marshal(text)
	return chatMessage{Role: role, Content: raw}
}

func diagRequest(msgs []chatMessage, tools []json.RawMessage) rpcExecutorRequest {
	body, _ := json.Marshal(chatCompletionRequest{Model: "agy/gemini-4-hydrogen", Messages: msgs, Tools: tools})
	return rpcExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: body}
}

func diagLiveConv() *acpConv {
	return &acpConv{client: &acpClient{dead: make(chan struct{}), in: &syncBuf{}, pending: map[int64]chan acpReply{}}, sessionID: "sess-diag"}
}

func diagPlan(t *testing.T, cfg pluginConfig, opts agyOptions, tools []json.RawMessage, msgs []chatMessage) *acpPlan {
	t.Helper()
	p, err := planACP(diagRequest(msgs, tools), opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.release)
	return p
}

func diagReset(t *testing.T) {
	t.Helper()
	dropAllConvs()
	closedConvs.Lock()
	closedConvs.m = map[string]closedConv{}
	closedConvs.Unlock()
	t.Cleanup(func() {
		dropAllConvs()
		closedConvs.Lock()
		closedConvs.m = map[string]closedConv{}
		closedConvs.Unlock()
	})
}

func diagRetain(t *testing.T, cfg pluginConfig, opts agyOptions, tools []json.RawMessage, prefix []chatMessage, reply string) *acpConv {
	t.Helper()
	p := diagPlan(t, cfg, opts, tools, prefix)
	conv := diagLiveConv()
	p.retainConv(conv, reply, nil, false)
	return conv
}

func TestErrorReplayReasonWorkerExit(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"worker sentinel", errACPWorkerExited, "worker_lost"},
		{"wrapped worker sentinel", fmt.Errorf("wrapped: %w", errACPWorkerExited), "worker_lost"},
		{"reused resident exited", fmt.Errorf("resident agy of the reused session exited"), "worker_lost"},
		{"session gone", fmt.Errorf("session not found"), "session_evicted"},
		{"other error", fmt.Errorf("boom"), "error_reset"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := errorReplayReason(tc.err); got != tc.want {
				t.Fatalf("errorReplayReason(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

func TestACPFullReplayReasonsAndDivergence(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(readFileTool)}
	cfgA := defaultConfig()
	cfgA.AccountHome = t.TempDir()
	cfgA.Workdir = t.TempDir()
	cfgB := cfgA
	cfgB.AccountHome = t.TempDir()
	opts := agyOptions{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "high", HasTools: true}
	system := diagMessage("system", "you are a careful agent")
	user1 := diagMessage("user", "read sample.go")
	assistant1 := diagMessage("assistant", "a1")
	user2 := diagMessage("user", "now summarize")

	t.Run("system changed", func(t *testing.T) {
		diagReset(t)
		diagRetain(t, cfgA, opts, tools, []chatMessage{system, user1}, "a1")
		changed := diagMessage("system", "you are a different agent")
		p := diagPlan(t, cfgA, opts, tools, []chatMessage{changed, user1, assistant1, user2})
		if p.reuse != nil || p.cacheMetric != "full_replay" {
			t.Fatalf("expected full replay, reuse=%v cache=%s", p.reuse, p.cacheMetric)
		}
		if p.replay.Reason != "prefix_mismatch" || p.replay.Divergence != "system" || p.replay.DivergenceIndex != 0 || p.replay.DivergenceHash == "" {
			t.Fatalf("replay diagnostics = %+v", p.replay)
		}
	})

	t.Run("tools changed", func(t *testing.T) {
		diagReset(t)
		diagRetain(t, cfgA, opts, tools, []chatMessage{system, user1}, "a1")
		p := diagPlan(t, cfgA, opts, []json.RawMessage{json.RawMessage(typedEditTool)}, []chatMessage{system, user1, assistant1, user2})
		if p.reuse != nil || p.replay.Reason != "prefix_mismatch" || p.replay.Divergence != "tools" || p.replay.DivergenceHash == "" {
			t.Fatalf("replay diagnostics = %+v reuse=%v", p.replay, p.reuse)
		}
	})

	t.Run("message changed", func(t *testing.T) {
		diagReset(t)
		diagRetain(t, cfgA, opts, tools, []chatMessage{system, user1}, "a1")
		edited := diagMessage("user", "read other.go")
		p := diagPlan(t, cfgA, opts, tools, []chatMessage{system, edited, assistant1, user2})
		if p.reuse != nil || p.replay.Reason != "prefix_mismatch" || p.replay.Divergence != "messages" || p.replay.DivergenceIndex != 1 || p.replay.DivergenceHash == "" {
			t.Fatalf("replay diagnostics = %+v reuse=%v", p.replay, p.reuse)
		}
	})

	t.Run("compaction detected", func(t *testing.T) {
		diagReset(t)
		assistant2 := diagMessage("assistant", "a2")
		diagRetain(t, cfgA, opts, tools, []chatMessage{system, user1, assistant1, user2}, "a2")
		p := diagPlan(t, cfgA, opts, tools, []chatMessage{system, user1, assistant1, diagMessage("user", "new topic")})
		if p.reuse != nil || p.replay.Reason != "compaction_detected" || p.replay.Divergence != "messages" || p.replay.DivergenceIndex != 3 {
			_ = assistant2
			t.Fatalf("replay diagnostics = %+v reuse=%v", p.replay, p.reuse)
		}
	})

	t.Run("new conversation is not compaction", func(t *testing.T) {
		diagReset(t)
		diagRetain(t, cfgA, opts, tools, []chatMessage{system, user1, assistant1, user2}, "a2")
		assistantB := diagMessage("assistant", "b1")
		p := diagPlan(t, cfgA, opts, tools, []chatMessage{system, diagMessage("user", "fresh topic"), assistantB, diagMessage("user", "continue")})
		if p.reuse != nil || p.replay.Reason != "prefix_mismatch" || p.replay.Divergence != "messages" || p.replay.DivergenceIndex != 1 {
			t.Fatalf("replay diagnostics = %+v reuse=%v", p.replay, p.reuse)
		}
	})

	t.Run("compact middle block", func(t *testing.T) {
		diagReset(t)
		assistant2 := diagMessage("assistant", "a2")
		user3 := diagMessage("user", "third request")
		diagRetain(t, cfgA, opts, tools, []chatMessage{system, user1, assistant1, user2, assistant2, user3}, "a3")
		incoming := []chatMessage{system, user1, assistant1, diagMessage("user", "summary"), diagMessage("assistant", "s1"), diagMessage("user", "latest")}
		p := diagPlan(t, cfgA, opts, tools, incoming)
		if p.reuse != nil || p.replay.Reason != "compaction_detected" || p.replay.Divergence != "messages" || p.replay.DivergenceIndex != 3 {
			t.Fatalf("replay diagnostics = %+v reuse=%v", p.replay, p.reuse)
		}
	})

	t.Run("account switched", func(t *testing.T) {
		diagReset(t)
		diagRetain(t, cfgA, opts, tools, []chatMessage{system, user1}, "a1")
		p := diagPlan(t, cfgB, opts, tools, []chatMessage{system, user1, assistant1, user2})
		if p.reuse != nil || p.replay.Reason != "account_switched" {
			t.Fatalf("replay diagnostics = %+v reuse=%v", p.replay, p.reuse)
		}
	})

	t.Run("tools changed among retained conversations", func(t *testing.T) {
		diagReset(t)
		diagRetain(t, cfgA, opts, tools, []chatMessage{system, user1}, "a1")
		long := []chatMessage{diagMessage("system", "different agent")}
		for i := 0; i < 20; i++ {
			role := "user"
			if i%2 == 1 {
				role = "assistant"
			}
			long = append(long, diagMessage(role, fmt.Sprintf("unrelated %d", i)))
		}
		fp := fingerprintTranscript(convScope(cfgA, opts), cfgA.AccountHome, cfgA.Workdir, opts, tools, long)
		putConv("long-unrelated", &acpConv{client: diagLiveConv().client, sessionID: "sess-long", fingerprint: fp})
		edited := []json.RawMessage{json.RawMessage(typedEditTool)}
		p := diagPlan(t, cfgA, opts, edited, []chatMessage{system, user1, assistant1, user2})
		if p.reuse != nil || p.replay.Reason != "prefix_mismatch" || p.replay.Divergence != "tools" || p.replay.DivergenceHash == "" {
			t.Fatalf("replay diagnostics = %+v reuse=%v", p.replay, p.reuse)
		}
	})

	t.Run("account switched despite unrelated local session", func(t *testing.T) {
		diagReset(t)
		diagRetain(t, cfgA, opts, tools, []chatMessage{system, user1}, "a1")
		local := []chatMessage{diagMessage("system", "different local agent")}
		for i := 0; i < 20; i++ {
			role := "user"
			if i%2 == 1 {
				role = "assistant"
			}
			local = append(local, diagMessage(role, fmt.Sprintf("local %d", i)))
		}
		fp := fingerprintTranscript(convScope(cfgB, opts), cfgB.AccountHome, cfgB.Workdir, opts, tools, local)
		putConv("local-unrelated", &acpConv{client: diagLiveConv().client, sessionID: "sess-local", fingerprint: fp})
		p := diagPlan(t, cfgB, opts, tools, []chatMessage{system, user1, assistant1, user2})
		if p.reuse != nil || p.replay.Reason != "account_switched" || p.replay.Divergence != "" {
			t.Fatalf("replay diagnostics = %+v reuse=%v", p.replay, p.reuse)
		}
	})

	t.Run("session evicted", func(t *testing.T) {
		diagReset(t)
		conv := diagRetain(t, cfgA, opts, tools, []chatMessage{system, user1}, "a1")
		conv.idleTTL = time.Hour
		conv.lastUsed = time.Now().Add(-2 * time.Hour)
		p := diagPlan(t, cfgA, opts, tools, []chatMessage{system, user1, assistant1, user2})
		if p.reuse != nil || p.replay.Reason != "session_evicted" {
			t.Fatalf("replay diagnostics = %+v reuse=%v", p.replay, p.reuse)
		}
	})

	t.Run("error reset", func(t *testing.T) {
		diagReset(t)
		conv := diagRetain(t, cfgA, opts, tools, []chatMessage{system, user1}, "a1")
		msgs := []chatMessage{system, user1, assistant1, user2}
		p := diagPlan(t, cfgA, opts, tools, msgs)
		if p.reuse != conv {
			t.Fatalf("expected reuse, cache=%s", p.cacheMetric)
		}
		conv.parked = true // force the once-per-lineage close path
		p.parkFailed(conv, "")
		lost := diagPlan(t, cfgA, opts, tools, msgs)
		if lost.reuse != nil || lost.replay.Reason != "error_reset" {
			t.Fatalf("replay diagnostics = %+v reuse=%v", lost.replay, lost.reuse)
		}
	})

	t.Run("no session", func(t *testing.T) {
		diagReset(t)
		p := diagPlan(t, cfgA, opts, tools, []chatMessage{system, user1, assistant1, user2})
		if p.reuse != nil || p.replay.Reason != "no_session" {
			t.Fatalf("replay diagnostics = %+v reuse=%v", p.replay, p.reuse)
		}
	})

	t.Run("lookup miss fallback", func(t *testing.T) {
		diagReset(t)
		storedHistory := []chatMessage{system, diagMessage("user", "other work"), diagMessage("assistant", "done")}
		putConv(convKey(convScope(cfgA, opts), tools, storedHistory), &acpConv{client: diagLiveConv().client, sessionID: "legacy"})
		p := diagPlan(t, cfgA, opts, tools, []chatMessage{system, user1, assistant1, user2})
		if p.reuse != nil || p.replay.Reason != "lookup_miss" {
			t.Fatalf("replay diagnostics = %+v reuse=%v", p.replay, p.reuse)
		}
	})
}

func TestACPCacheHitPopulatesPlanFingerprint(t *testing.T) {
	diagReset(t)
	cfg := defaultConfig()
	cfg.AccountHome = t.TempDir()
	cfg.Workdir = t.TempDir()
	tools := []json.RawMessage{json.RawMessage(readFileTool)}
	opts := agyOptions{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "high", HasTools: true}
	system := diagMessage("system", "you are a careful agent")
	user1 := diagMessage("user", "read sample.go")
	assistant1 := diagMessage("assistant", "a1")
	user2 := diagMessage("user", "now summarize")
	diagRetain(t, cfg, opts, tools, []chatMessage{system, user1}, "a1")
	p := diagPlan(t, cfg, opts, tools, []chatMessage{system, user1, assistant1, user2})
	if p.reuse == nil {
		t.Fatal("expected session reuse")
	}
	if p.fingerprint.empty() {
		t.Fatal("cache hit left plan fingerprint empty")
	}
}

func TestACPReplayLookupMissForIdenticalInFlightFingerprint(t *testing.T) {
	diagReset(t)
	cfg := defaultConfig()
	cfg.AccountHome = t.TempDir()
	cfg.Workdir = t.TempDir()
	tools := []json.RawMessage{json.RawMessage(readFileTool)}
	opts := agyOptions{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "high", HasTools: true}
	system := diagMessage("system", "you are a careful agent")
	user1 := diagMessage("user", "read sample.go")
	assistant1 := diagMessage("assistant", "a1")
	user2 := diagMessage("user", "now summarize")
	msgs := []chatMessage{system, user1, assistant1, user2}
	last := lastAssistantIndex(msgs)
	fp := fingerprintTranscript(convScope(cfg, opts), cfg.AccountHome, cfg.Workdir, opts, tools, msgs[:last+1])
	conv := diagLiveConv()
	conv.fingerprint = fp
	acpConvs.Lock()
	acpConvs.inFlight[conv] = convKey(convScope(cfg, opts), tools, msgs[:last+1])
	acpConvs.Unlock()
	diag := classifyReplayMiss(&acpPlan{fingerprint: fp})
	if diag.Reason != "lookup_miss" || diag.Divergence != "" || diag.DivergenceHash != "" {
		t.Fatalf("diagnostic = %+v", diag)
	}
}

func TestACPFullReplayMetricsCarryReasonWithoutContent(t *testing.T) {
	useTempModelCache(t)
	cfg, _, _, _ := setupFakeACP(t)
	path := t.TempDir() + "/metrics.jsonl"
	cfg.ACPCacheMetricsFile = path
	cfg.AccountHome = t.TempDir()
	signInAccount(t, cfg.AccountHome, "diag-metrics@example.com")
	opts := agyOptions{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "high"}
	req1 := rpcExecutorRequest{Payload: []byte(`{"messages":[{"role":"system","content":"alpha system"},{"role":"user","content":"first question"}]}`)}
	first, _, err := executeNonStreamACP(req1, cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	reply, _ := json.Marshal(first.Response)
	req2 := rpcExecutorRequest{Payload: []byte(`{"messages":[{"role":"system","content":"beta system"},{"role":"user","content":"first question"},{"role":"assistant","content":` + string(reply) + `},{"role":"user","content":"follow"}]}`)}
	if _, _, err := executeNonStreamACP(req2, cfg, opts); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 {
		t.Fatalf("got %d metric lines: %s", len(lines), data)
	}
	var metric map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &metric); err != nil {
		t.Fatal(err)
	}
	if metric["cache"] != "full_replay" || metric["replay_reason"] != "prefix_mismatch" || metric["divergence"] != "system" || metric["divergence_index"] != float64(0) || metric["divergence_hash"] == nil {
		t.Fatalf("full replay diagnostics = %#v", metric)
	}
	if strings.Contains(string(data), "alpha") || strings.Contains(string(data), "beta") || strings.Contains(string(data), "question") {
		t.Fatalf("metrics leaked request content: %s", data)
	}
}

func TestAppendACPCacheMetricReplayFields(t *testing.T) {
	path := t.TempDir() + "/metrics.jsonl"
	appendACPCacheMetric(path, "full_replay", &acpCacheMetricsUsage{InputTokens: intPointer(100), CachedReadTokens: intPointer(20)}, nil, replayDiagnostic{
		Reason:          "prefix_mismatch",
		Divergence:      "messages",
		DivergenceIndex: 3,
		DivergenceHash:  "abcdef123456",
	})
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var metric map[string]any
	if err := json.Unmarshal(data, &metric); err != nil {
		t.Fatal(err)
	}
	if metric["cache"] != "full_replay" || metric["replay_reason"] != "prefix_mismatch" || metric["divergence"] != "messages" || metric["divergence_index"] != float64(3) || metric["divergence_hash"] != "abcdef123456" {
		t.Fatalf("unexpected diagnostic fields: %#v", metric)
	}
	if !strings.Contains(string(data), `"worker_evictions":`) {
		t.Fatalf("missing worker_evictions counter: %s", data)
	}
}
