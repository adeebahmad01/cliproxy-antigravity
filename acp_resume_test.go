package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func resumeFakeACP(t *testing.T) (pluginConfig, string, string, string) {
	t.Helper()
	cfg, _, _, promptLog := setupFakeACP(t)
	dir := filepath.Dir(promptLog)
	resumeLog := filepath.Join(dir, "resume.log")
	t.Setenv("ACP_RESUME_LOG", resumeLog)
	script := strings.Replace(fakeACPAgy, "    session/close)\n", `    session/resume)
      rsid=$(printf '%s' "$line" | sed -n 's/.*"sessionId":"\([^"]*\)".*/\1/p')
      printf '%s\n' "$rsid" >> "$ACP_RESUME_LOG"
      if [ "$ACP_RESUME_WRONG_ID" = "1" ]; then
        printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"unrelated-session"}}\n' "$id"
      elif [ "$ACP_RESUME_MALFORMED" = "array" ]; then
        printf '{"jsonrpc":"2.0","id":%s,"result":[]}\n' "$id"
      elif [ "$ACP_RESUME_MALFORMED" = "number" ]; then
        printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":123}}\n' "$id"
      elif [ "$ACP_RESUME_FAIL" = "1" ]; then
        printf '{"jsonrpc":"2.0","id":%s,"error":{"code":-32002,"message":"Resource not found"}}\n' "$id"
      elif [ -n "$ACP_RESUME_DELAY" ]; then
        sleep "$ACP_RESUME_DELAY"
        printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"%s"}}\n' "$id" "$rsid"
      else
        printf '{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"%s"}}\n' "$id" "$rsid"
      fi
      ;;
    session/close)
`, 1)
	if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(dir, "state", "sessions.json")
	cfg.ACPSessionIndexFile = index
	setConfig(cfg)
	t.Cleanup(func() { setConvIndex(""); dropAllConvs() })
	return cfg, promptLog, resumeLog, index
}

func runResumeTurn(t *testing.T, cfg pluginConfig, messages string) string {
	t.Helper()
	res, _, err := executeNonStreamACP(rpcExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: []byte(`{"messages":[` + messages + `]}`)}, cfg, agyOptions{NativeModel: "gemini-4-hydrogen"})
	if err != nil {
		t.Fatal(err)
	}
	return res.Response
}

// simulateRestart forgets every in-memory session and worker, as a new plugin
// process would, then loads the index the old process left.
func simulateRestart(t *testing.T, index string) {
	t.Helper()
	closeAllACP()
	setConvIndex("")
	dropAllConvs()
	setConvIndex(index)
}

func lastPrompt(t *testing.T, path string) (string, string) {
	t.Helper()
	ids, texts := promptSessions(t, path)
	return ids[len(ids)-1], texts[len(texts)-1]
}

const resumeFirst = `{"role":"user","content":"remember the word kiwi"}`

func TestACPSessionResumesAfterRestart(t *testing.T) {
	cfg, promptLog, resumeLog, index := resumeFakeACP(t)
	reply := runResumeTurn(t, cfg, resumeFirst)
	firstID, _ := lastPrompt(t, promptLog)
	info, err := os.Stat(index)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("index not private: %v %v", err, info)
	}
	raw, _ := os.ReadFile(index)
	if strings.Contains(string(raw), "kiwi") {
		t.Fatal("index leaked request content")
	}
	simulateRestart(t, index)
	follow, _ := json.Marshal(reply)
	runResumeTurn(t, cfg, resumeFirst+`,{"role":"assistant","content":`+string(follow)+`},{"role":"user","content":"which word?"}`)
	id, text := lastPrompt(t, promptLog)
	resumed, _ := os.ReadFile(resumeLog)
	if strings.TrimSpace(string(resumed)) != firstID || id != firstID {
		t.Fatalf("resumed=%q prompt session=%q; want %q", resumed, id, firstID)
	}
	if strings.Contains(text, "kiwi") || !strings.Contains(text, "which word?") {
		t.Fatalf("resumed session got a replay: %q", text)
	}
}

func TestACPSessionIndexKeepsInFlightSession(t *testing.T) {
	cfg, promptLog, resumeLog, index := resumeFakeACP(t)
	reply := runResumeTurn(t, cfg, resumeFirst)
	firstID, _ := lastPrompt(t, promptLog)
	follow, _ := json.Marshal(reply)
	messages := resumeFirst + `,{"role":"assistant","content":` + string(follow) + `},{"role":"user","content":"which word?"}`
	next := func() *acpPlan {
		t.Helper()
		p, err := planACP(rpcExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: []byte(`{"messages":[` + messages + `]}`)}, agyOptions{NativeModel: "gemini-4-hydrogen"}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.release)
		return p
	}
	// Planning the next turn removes the session from memory while it is in flight.
	p := next()
	if p.reuse == nil {
		t.Fatal("expected reuse before restart")
	}
	raw, _ := os.ReadFile(index)
	var records []acpSessionRecord
	if err := json.Unmarshal(raw, &records); err != nil || len(records) == 0 {
		t.Fatalf("in-flight turn removed the retained session from the index: %s", raw)
	}
	// A plugin restart during the turn must still resume that session.
	simulateRestart(t, index)
	text := runResumeTurn(t, cfg, messages)
	if strings.Contains(text, "kiwi") {
		t.Fatal("restarted turn replayed the full transcript")
	}
	id, prompt := lastPrompt(t, promptLog)
	if resumedIDs, _ := os.ReadFile(resumeLog); strings.TrimSpace(string(resumedIDs)) != firstID || id != firstID || strings.Contains(prompt, "kiwi") {
		t.Fatalf("resumed=%q prompt session=%q text=%q; want session %q", resumedIDs, id, prompt, firstID)
	}
}

func TestACPSessionResumesAfterWorkerLoss(t *testing.T) {
	cfg, promptLog, resumeLog, _ := resumeFakeACP(t)
	reply := runResumeTurn(t, cfg, resumeFirst)
	firstID, _ := lastPrompt(t, promptLog)
	closeAllACP() // a config reload or eviction replaces the worker
	follow, _ := json.Marshal(reply)
	runResumeTurn(t, cfg, resumeFirst+`,{"role":"assistant","content":`+string(follow)+`},{"role":"user","content":"which word?"}`)
	id, text := lastPrompt(t, promptLog)
	if resumed, _ := os.ReadFile(resumeLog); strings.TrimSpace(string(resumed)) != firstID || id != firstID || strings.Contains(text, "kiwi") {
		t.Fatalf("resumed=%q prompt session=%q text=%q", resumed, id, text)
	}
}

func TestACPSessionResumeMismatchKeepsUnrelatedSessionSink(t *testing.T) {
	cfg, _, _, index := resumeFakeACP(t)
	reply := runResumeTurn(t, cfg, resumeFirst)
	simulateRestart(t, index)
	t.Setenv("ACP_RESUME_WRONG_ID", "1")
	c, err := acquireACP(cfg)
	if err != nil {
		t.Fatalf("acquireACP: %v", err)
	}
	t.Cleanup(func() { c.busy.Add(-1) })
	sink := c.register("unrelated-session")
	follow, _ := json.Marshal(reply)
	runResumeTurn(t, cfg, resumeFirst+`,{"role":"assistant","content":`+string(follow)+`},{"role":"user","content":"which word?"}`)
	c.mu.Lock()
	got := c.sessions["unrelated-session"]
	c.mu.Unlock()
	if got != sink {
		t.Fatal("resume-ID mismatch closed or replaced an unrelated session sink")
	}
}

func TestACPSessionResumeMalformedResponseReplays(t *testing.T) {
	for _, malformed := range []string{"array", "number"} {
		t.Run(malformed, func(t *testing.T) {
			cfg, promptLog, _, index := resumeFakeACP(t)
			reply := runResumeTurn(t, cfg, resumeFirst)
			simulateRestart(t, index)
			t.Setenv("ACP_RESUME_MALFORMED", malformed)
			follow, _ := json.Marshal(reply)
			runResumeTurn(t, cfg, resumeFirst+`,{"role":"assistant","content":`+string(follow)+`},{"role":"user","content":"which word?"}`)
			if _, text := lastPrompt(t, promptLog); !strings.Contains(text, "remember the word kiwi") {
				t.Fatalf("malformed resume response did not fall back to replay: %q", text)
			}
		})
	}
}

func TestACPSessionResumeDeadlinePreservesTimeout(t *testing.T) {
	cfg, _, _, index := resumeFakeACP(t)
	reply := runResumeTurn(t, cfg, resumeFirst)
	simulateRestart(t, index)
	t.Setenv("ACP_RESUME_DELAY", "0.5")
	follow, _ := json.Marshal(reply)
	messages := resumeFirst + `,{"role":"assistant","content":` + string(follow) + `},{"role":"user","content":"which word?"}`
	req := rpcExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: []byte(`{"messages":[` + messages + `]}`)}
	opts := agyOptions{NativeModel: "gemini-4-hydrogen"}
	plan, err := planACP(req, opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.release()
	if plan.reuse == nil {
		t.Fatal("expected reuse plan")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, _, err = runACP(ctx, cfg, opts, plan, nil, nil, nil)
	if err == nil {
		t.Fatal("expected resume timeout")
	}
	pe := asPluginError(err)
	if pe == nil || pe.Code != "agy_timeout" || pe.HTTPStatus != http.StatusGatewayTimeout || !pe.Retryable {
		t.Fatalf("resume timeout classified as %+v, want retryable agy_timeout/504", pe)
	}
}

func TestACPSessionResumeFailureReplays(t *testing.T) {
	cfg, promptLog, _, index := resumeFakeACP(t)
	t.Setenv("ACP_RESUME_FAIL", "1")
	reply := runResumeTurn(t, cfg, resumeFirst)
	firstID, _ := lastPrompt(t, promptLog)
	simulateRestart(t, index)
	follow, _ := json.Marshal(reply)
	runResumeTurn(t, cfg, resumeFirst+`,{"role":"assistant","content":`+string(follow)+`},{"role":"user","content":"which word?"}`)
	// A new fake process numbers sessions from 1 again, so check the content.
	if _, text := lastPrompt(t, promptLog); !strings.Contains(text, "remember the word kiwi") || !strings.Contains(text, "which word?") {
		t.Fatalf("want a full replay after a failed resume; got %q", text)
	}
	_ = firstID
}

func TestACPSessionIndexDisabledDropsDeadSessions(t *testing.T) {
	cfg, promptLog, resumeLog, _ := resumeFakeACP(t)
	cfg.ACPSessionIndexFile = ""
	setConfig(cfg)
	reply := runResumeTurn(t, cfg, resumeFirst)
	firstID, _ := lastPrompt(t, promptLog)
	closeAllACP()
	follow, _ := json.Marshal(reply)
	runResumeTurn(t, cfg, resumeFirst+`,{"role":"assistant","content":`+string(follow)+`},{"role":"user","content":"which word?"}`)
	resumed, _ := os.ReadFile(resumeLog)
	if _, text := lastPrompt(t, promptLog); len(resumed) > 0 || !strings.Contains(text, "kiwi") {
		t.Fatalf("disabled index resumed: %q", resumed)
	}
	_ = firstID
}

func TestACPSessionIndexActiveCheckpointIgnoresIdleTTLOnRestart(t *testing.T) {
	setConvIndex("")
	dropAllConvs()
	t.Cleanup(func() {
		setConvIndex("")
		dropAllConvs()
	})
	index := filepath.Join(t.TempDir(), "sessions.json")
	now := time.Now()
	records := []map[string]any{
		{"key": "active-key", "session_id": "active-sess", "last_used": now.Add(-11 * time.Second), "ttl": 10 * time.Second, "active": true},
		{"key": "idle-key", "session_id": "idle-sess", "last_used": now.Add(-11 * time.Second), "ttl": 10 * time.Second},
		{"key": "stale-key", "session_id": "stale-sess", "last_used": now.Add(-maxACPSessionTTL - time.Minute), "ttl": 10 * time.Second, "active": true},
	}
	raw, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFile(index, raw); err != nil {
		t.Fatal(err)
	}
	setConvIndex(index)
	acpConvs.Lock()
	active := acpConvs.m["active-key"]
	_, idleLoaded := acpConvs.m["idle-key"]
	_, staleLoaded := acpConvs.m["stale-key"]
	acpConvs.Unlock()
	if active == nil {
		t.Fatal("active checkpoint was dropped by idle TTL on restart")
	}
	if idleLoaded {
		t.Fatal("expired idle record was loaded")
	}
	if staleLoaded {
		t.Fatal("stale active checkpoint exceeded the bounded restart policy")
	}
	if active.expired(time.Now().Add(2 * time.Second)) {
		t.Fatal("active checkpoint kept its pre-turn last_used instead of restarting idle TTL")
	}
	persisted, err := os.ReadFile(index)
	if err != nil {
		t.Fatalf("read persisted index: %v", err)
	}
	var restored []map[string]any
	if err := json.Unmarshal(persisted, &restored); err != nil {
		t.Fatalf("parse persisted index: %v", err)
	}
	found := false
	for _, r := range restored {
		if r["key"] != "active-key" {
			continue
		}
		found = true
		if active, _ := r["active"].(bool); active {
			t.Fatalf("restored checkpoint stayed active after load: %s", persisted)
		}
	}
	if !found {
		t.Fatalf("restored checkpoint missing from persisted index: %s", persisted)
	}
}

func TestACPSessionIndexMarksInFlightCheckpointActive(t *testing.T) {
	_, _, _, index := resumeFakeACP(t)
	setConvIndex("")
	dropAllConvs()
	setConvIndex(index)
	conv := &acpConv{sessionID: "inflight-sess", idleTTL: time.Hour, lastUsed: time.Now()}
	acpConvs.Lock()
	acpConvs.m["key"] = conv
	acpConvs.Unlock()
	if got := takeConv("key"); got != conv {
		t.Fatalf("takeConv = %v, want %v", got, conv)
	}
	raw, err := os.ReadFile(index)
	if err != nil {
		t.Fatalf("read index: %v", err)
	}
	var records []map[string]any
	if err := json.Unmarshal(raw, &records); err != nil {
		t.Fatalf("parse index: %v", err)
	}
	found := false
	for _, r := range records {
		if r["key"] != "key" {
			continue
		}
		found = true
		active, _ := r["active"].(bool)
		if !active {
			t.Fatalf("in-flight record not marked active: %s", raw)
		}
	}
	if !found {
		t.Fatalf("in-flight record missing: %s", raw)
	}
}

func TestACPSessionIndexTrimRecordsEvictionReason(t *testing.T) {
	setConvIndex("")
	dropAllConvs()
	closedConvs.Lock()
	closedConvs.m = map[string]closedConv{}
	closedConvs.Unlock()
	t.Cleanup(func() {
		setConvIndex("")
		dropAllConvs()
		setConvCacheSize(defaultACPSessionCacheSize)
		closedConvs.Lock()
		closedConvs.m = map[string]closedConv{}
		closedConvs.Unlock()
	})
	setConvCacheSize(1)
	index := filepath.Join(t.TempDir(), "sessions.json")
	fpOld := transcriptFingerprint{ScopeHash: "old", ToolsHash: "tools", SystemHash: "system", Messages: []string{"m1"}}
	fpNew := transcriptFingerprint{ScopeHash: "new", ToolsHash: "tools", SystemHash: "system", Messages: []string{"m2"}}
	records := []acpSessionRecord{
		{Key: "old-key", SessionID: "old-sess", LastUsed: time.Now().Add(-2 * time.Minute), TTL: time.Hour, Fingerprint: &fpOld},
		{Key: "new-key", SessionID: "new-sess", LastUsed: time.Now(), TTL: time.Hour, Fingerprint: &fpNew},
	}
	raw, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFile(index, raw); err != nil {
		t.Fatal(err)
	}
	setConvIndex(index)
	if reason, ok := closedReasonForFingerprint(fpOld); !ok || reason != "session_evicted" {
		t.Fatalf("trimmed record reason = %q ok=%v, want session_evicted", reason, ok)
	}
}

func TestACPSessionIndexSkipsInFlightRecords(t *testing.T) {
	resumeFakeACP(t)
	setConvIndex("")
	dropAllConvs()
	index := filepath.Join(t.TempDir(), "sessions.json")
	records := []acpSessionRecord{
		{Key: "inflight-key", SessionID: "inflight-sess", LastUsed: time.Now(), TTL: time.Hour},
		{Key: "other-key", SessionID: "inflight-sess", LastUsed: time.Now(), TTL: time.Hour},
		{Key: "loaded-key", SessionID: "idle-sess", LastUsed: time.Now(), TTL: time.Hour},
	}
	raw, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFile(index, raw); err != nil {
		t.Fatal(err)
	}
	acpConvs.Lock()
	acpConvs.inFlight[&acpConv{sessionID: "inflight-sess"}] = "inflight-key"
	acpConvs.Unlock()
	setConvIndex(index)
	acpConvs.Lock()
	_, gotKey := acpConvs.m["inflight-key"]
	_, gotSession := acpConvs.m["other-key"]
	_, gotIdle := acpConvs.m["loaded-key"]
	acpConvs.Unlock()
	if gotKey || gotSession {
		t.Fatal("loaded in-flight session record")
	}
	if !gotIdle {
		t.Fatal("did not load idle session record")
	}
}

func TestACPDisabledResumeForgetsInFlightSession(t *testing.T) {
	setConvIndex("")
	dropAllConvs()
	t.Cleanup(dropAllConvs)
	reuse := &acpConv{sessionID: "stale"}
	acpConvs.Lock()
	acpConvs.inFlight[reuse] = "stale-key"
	acpConvs.Unlock()
	_, _, _, retryable := runACPWithRetention(context.Background(), defaultConfig(), agyOptions{}, nil, func(acpUpdate) error { return nil }, nil, reuse, nil)
	if !retryable {
		t.Fatal("expected retryable error")
	}
	acpConvs.Lock()
	stale := len(acpConvs.inFlight)
	acpConvs.Unlock()
	if stale != 0 {
		t.Fatalf("in-flight entries = %d; want 0", stale)
	}
}

func TestACPSessionIndexSkipsDuplicateIdleSessionID(t *testing.T) {
	resumeFakeACP(t)
	setConvIndex("")
	dropAllConvs()
	index := filepath.Join(t.TempDir(), "sessions.json")
	records := []acpSessionRecord{
		{Key: "old-key", SessionID: "shared-sess", LastUsed: time.Now(), TTL: time.Hour},
		{Key: "fresh-key", SessionID: "new-sess", LastUsed: time.Now(), TTL: time.Hour},
	}
	raw, err := json.Marshal(records)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFile(index, raw); err != nil {
		t.Fatal(err)
	}
	acpConvs.Lock()
	acpConvs.m["current-key"] = &acpConv{sessionID: "shared-sess", lastUsed: time.Now(), idleTTL: time.Hour}
	acpConvs.Unlock()
	setConvIndex(index)
	acpConvs.Lock()
	_, gotOld := acpConvs.m["old-key"]
	_, gotCurrent := acpConvs.m["current-key"]
	_, gotFresh := acpConvs.m["fresh-key"]
	acpConvs.Unlock()
	if gotOld {
		t.Fatal("imported record with duplicate idle session id")
	}
	if !gotCurrent || !gotFresh {
		t.Fatal("lost existing or unrelated session record")
	}
}

func TestACPShutdownWaitsForRecentTurn(t *testing.T) {
	prev := acpSettleWindow
	acpSettleWindow = 300 * time.Millisecond
	t.Cleanup(func() { acpSettleWindow = prev })
	c := &acpClient{dead: make(chan struct{}), in: &syncBuf{}, pending: map[int64]chan acpReply{}}
	c.lastDone.Store(time.Now().UnixNano())
	start := time.Now()
	c.shutdownSettled(errors.New("test"))
	if waited := time.Since(start); waited < 250*time.Millisecond || c.alive() {
		t.Fatalf("waited %v alive=%t; want the settle window before shutdown", waited, c.alive())
	}
	idle := &acpClient{dead: make(chan struct{}), in: &syncBuf{}, pending: map[int64]chan acpReply{}}
	idle.lastDone.Store(time.Now().Add(-time.Second).UnixNano())
	start = time.Now()
	idle.shutdownSettled(errors.New("test"))
	if waited := time.Since(start); waited > 100*time.Millisecond || idle.alive() {
		t.Fatalf("idle worker waited %v", waited)
	}
}

func TestACPShutdownRechecksCompletionTimestamp(t *testing.T) {
	prev := acpSettleWindow
	acpSettleWindow = 200 * time.Millisecond
	t.Cleanup(func() { acpSettleWindow = prev })
	c := &acpClient{dead: make(chan struct{}), in: &syncBuf{}, pending: map[int64]chan acpReply{}}
	c.lastDone.Store(time.Now().UnixNano())
	start := time.Now()
	go func() {
		time.Sleep(100 * time.Millisecond)
		c.lastDone.Store(time.Now().UnixNano())
	}()
	c.shutdownSettled(errors.New("test"))
	waited := time.Since(start)
	if waited < 270*time.Millisecond || waited > 2*acpSettleWindow+150*time.Millisecond || c.alive() {
		t.Fatalf("waited %v alive=%t; want the newer turn to receive its settle window with a bounded total wait", waited, c.alive())
	}
}

func TestACPShutdownBoundsRepeatedCompletions(t *testing.T) {
	prev := acpSettleWindow
	acpSettleWindow = 120 * time.Millisecond
	t.Cleanup(func() { acpSettleWindow = prev })
	c := &acpClient{dead: make(chan struct{}), in: &syncBuf{}, pending: map[int64]chan acpReply{}}
	c.lastDone.Store(time.Now().UnixNano())
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				c.lastDone.Store(time.Now().UnixNano())
			}
		}
	}()
	start := time.Now()
	c.shutdownSettled(errors.New("test"))
	waited := time.Since(start)
	if waited < acpSettleWindow || waited > 2*acpSettleWindow+200*time.Millisecond || c.alive() {
		t.Fatalf("waited %v alive=%t; want repeated completions to stay bounded", waited, c.alive())
	}
}
