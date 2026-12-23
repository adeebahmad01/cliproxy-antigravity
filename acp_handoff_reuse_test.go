package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// Run against either revision with the same fake worker. Compare counts and
// session continuity; wall times are diagnostic, not live model latency.
func TestHandoffWarmPath(t *testing.T) {
	useTempModelCache(t)
	cfg, _, _, path := setupFakeACP(t)
	cfg.AccountHome = t.TempDir()
	signInAccount(t, cfg.AccountHome, "test@example.com")
	cfg.ACPRecoveryTimeout = 5 * time.Second
	cfg.ACPRepairParameterTags = true
	cfg.ACPCacheMetricsFile = t.TempDir() + "/metrics.jsonl"
	cfg.ACPDeferStreamStart = true
	const question = "Can you send me the missing file?"
	raw, _ := json.Marshal(question)
	t.Setenv("ACP_TEST_REPLY_JSON", string(raw))
	emit, closeFn := chatStreamEmitChunk, chatStreamClose
	defer func() { chatStreamEmitChunk, chatStreamClose = emit, closeFn }()
	var first time.Duration
	var start time.Time
	var output strings.Builder
	chatStreamEmitChunk = func(_ string, chunk []byte) error {
		if first == 0 && strings.Contains(string(chunk), question) {
			first = time.Since(start)
		}
		output.Write(chunk)
		return nil
	}
	chatStreamClose = func(_ string, err error) {
		if err != nil {
			t.Error(err)
		}
	}
	history := `{"role":"user","content":"initial"}`
	for i := 0; i < 2; i++ {
		output.Reset()
		first = 0
		start = time.Now()
		executeStreamACP(rpcExecutorRequest{StreamID: "baseline", Payload: []byte(`{"messages":[` + history + `],"tools":[` + typedEditTool + `]}`)}, cfg, agyOptions{HasTools: true})
		if first == 0 || strings.Count(output.String(), question) != 1 || strings.Contains(output.String(), "Blocked:") {
			t.Fatal("ordinary question filtered or delayed indefinitely")
		}
		t.Logf("turn=%d first_content_ms=%.2f", i+1, float64(first)/float64(time.Millisecond))
		history += `,{"role":"assistant","content":` + string(raw) + `},{"role":"user","content":"follow"}`
	}
	ids, texts := promptSessions(t, path)
	if len(ids) != 2 || ids[0] != ids[1] || strings.Contains(texts[1], "initial") || !strings.Contains(texts[1], "follow") {
		t.Fatal("extra inference or missed incremental reuse")
	}
	data, err := os.ReadFile(cfg.ACPCacheMetricsFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[1], `"lookup_reuse"`) {
		t.Fatal("expected one fresh and one warm turn")
	}
}
