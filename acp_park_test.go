package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// The fake agy answers with a malformed batch until a prompt carries one of the
// failure notes, then with a valid call. Sessions are told apart by ID.
func parkFakeACP(t *testing.T, goodAfterNote bool) (pluginConfig, string) {
	t.Helper()
	cfg, _, _, promptLog := setupFakeACP(t)
	t.Cleanup(dropAllConvs)
	script := fakeACPAgy
	if goodAfterNote {
		script = strings.Replace(script, `      printf '%s\n' "$line" >> "$ACP_PROMPT_LOG"
`, `      printf '%s\n' "$line" >> "$ACP_PROMPT_LOG"
      case "$line" in *"no tool call from it was executed"*) ACP_TEST_REPLY_JSON=$ACP_GOOD_JSON; ACP_REPAIR_JSON=$ACP_GOOD_JSON ;; esac
`, 1)
	}
	if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.ToolCallRepairAttempts = 1
	bad := `<function_calls><invoke name="edit"><parameter>{"text":"x"}</parameter></invoke></function_calls>`
	good := `<function_calls><invoke name="edit"><parameter name="change">{"text":"x"}</parameter></invoke></function_calls>`
	for name, v := range map[string]string{"ACP_TEST_REPLY_JSON": bad, "ACP_REPAIR_JSON": bad, "ACP_GOOD_JSON": good} {
		raw, _ := json.Marshal(v)
		t.Setenv(name, string(raw))
	}
	return cfg, promptLog
}

func runParkStream(t *testing.T, cfg pluginConfig, messages string) (string, error) {
	t.Helper()
	emit, closeFn := chatStreamEmitChunk, chatStreamClose
	defer func() { chatStreamEmitChunk, chatStreamClose = emit, closeFn }()
	var out strings.Builder
	var terminal error
	chatStreamEmitChunk = func(_ string, b []byte) error { out.Write(b); return nil }
	chatStreamClose = func(_ string, e error) { terminal = e }
	executeStreamACP(rpcExecutorRequest{StreamID: "park", Payload: []byte(`{"messages":[` + messages + `],"tools":[` + typedEditTool + `]}`)}, cfg, agyOptions{HasTools: true})
	return out.String(), terminal
}

// promptSessions returns the session ID and text of each prompt sent so far.
func promptSessions(t *testing.T, path string) (ids, texts []string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var p struct {
			Params struct {
				SessionID string `json:"sessionId"`
				Prompt    []struct{ Text string }
			}
		}
		if json.Unmarshal([]byte(line), &p) != nil {
			t.Fatalf("bad prompt line %q", line)
		}
		ids = append(ids, p.Params.SessionID)
		text := ""
		for _, b := range p.Params.Prompt {
			text += b.Text
		}
		texts = append(texts, text)
	}
	return ids, texts
}

const parkHistory = `{"role":"user","content":"start"},{"role":"assistant","content":"ready"},{"role":"user","content":"edit it"}`

func TestACPRetryAfterRejectedBatchReusesSession(t *testing.T) {
	cfg, promptLog := parkFakeACP(t, true)
	if _, err := runParkStream(t, cfg, parkHistory); err == nil {
		t.Fatal("malformed batch succeeded")
	}
	out, err := runParkStream(t, cfg, parkHistory)
	if err != nil {
		t.Fatalf("retry failed: %v", err)
	}
	if !strings.Contains(out, `"tool_calls"`) {
		t.Fatal("retry lost the tool call")
	}
	ids, texts := promptSessions(t, promptLog)
	// initial + repair, then a single follow-up on the same session
	if len(ids) != 3 || ids[2] != ids[0] {
		t.Fatalf("sessions = %v; want the failed session reused", ids)
	}
	if !strings.HasPrefix(texts[2], failedRetryNote) || !strings.Contains(texts[2], "edit it") || strings.Contains(texts[2], "start") {
		t.Fatalf("retry prompt = %q", texts[2])
	}
}

func TestACPContinueAfterStreamedTextReusesSession(t *testing.T) {
	cfg, promptLog := parkFakeACP(t, true)
	cfg.ACPDeferStreamStart = false
	cfg.ACPRecoveryTimeout = 5 * time.Second
	bad, _ := json.Marshal("Checking both.\n<function_calls><invoke name=\"edit\"><parameter>{}</parameter></invoke></function_calls>")
	t.Setenv("ACP_TEST_REPLY_JSON", string(bad))
	out, err := runParkStream(t, cfg, parkHistory)
	if err == nil || !strings.Contains(out, "Checking both.") {
		t.Fatalf("want streamed prose then failure; err=%v", err)
	}
	next := parkHistory + `,{"role":"assistant","content":"Checking both.\n"},{"role":"user","content":"Continue where you left off"}`
	if _, err := runParkStream(t, cfg, next); err != nil {
		t.Fatalf("continue failed: %v", err)
	}
	ids, texts := promptSessions(t, promptLog)
	last := len(ids) - 1
	if ids[last] != ids[0] {
		t.Fatalf("sessions = %v; want the failed session continued", ids)
	}
	if !strings.HasPrefix(texts[last], failedContinueNote) || !strings.Contains(texts[last], "Continue where you left off") || strings.Contains(texts[last], "edit it") {
		t.Fatalf("continue prompt = %q", texts[last])
	}
}

func TestACPRepeatedFailureStartsFreshSession(t *testing.T) {
	cfg, promptLog := parkFakeACP(t, false)
	for i := 0; i < 3; i++ {
		if _, err := runParkStream(t, cfg, parkHistory); err == nil {
			t.Fatal("malformed batch succeeded")
		}
	}
	ids, _ := promptSessions(t, promptLog)
	// Each attempt is a prompt plus one repair: the retry continues the parked
	// session, the failure after it starts fresh.
	if len(ids) != 6 || ids[2] != ids[0] || ids[3] != ids[0] || ids[4] == ids[0] {
		t.Fatalf("sessions = %v", ids)
	}
}

func TestACPParkSkipsUnreadStagedPrompt(t *testing.T) {
	cfg, _, _, _ := setupFakeACP(t)
	t.Cleanup(dropAllConvs)
	req := rpcExecutorRequest{Payload: []byte(`{"messages":[` + parkHistory + `],"tools":[` + typedEditTool + `]}`)}
	newConv := func() *acpConv {
		return &acpConv{client: &acpClient{dead: make(chan struct{}), in: &syncBuf{}, pending: map[int64]chan acpReply{}}, sessionID: "s"}
	}
	for _, read := range []bool{false, true} {
		dropAllConvs()
		plan, err := planACP(req, agyOptions{HasTools: true}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		plan.staged, plan.stagedRead = []string{"/tmp/staged"}, read
		plan.parkFailed(newConv(), "")
		retry, err := planACP(req, agyOptions{HasTools: true}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if (retry.reuse != nil) != read {
			t.Fatalf("staged read=%t reused=%t", read, retry.reuse != nil)
		}
	}
}

// Some clients record a failed turn as their own assistant notice before the
// next user message. The parked session still holds the failed turn, so the
// follow-up must continue it with the notice and the new message only.
func TestACPFollowUpAfterClientFailureNoticeReusesSession(t *testing.T) {
	cfg, promptLog := parkFakeACP(t, true)
	if _, err := runParkStream(t, cfg, parkHistory); err == nil {
		t.Fatal("malformed batch succeeded")
	}
	next := parkHistory + `,{"role":"assistant","content":"Your request was not processed."},{"role":"user","content":"try again"}`
	if _, err := runParkStream(t, cfg, next); err != nil {
		t.Fatalf("follow-up failed: %v", err)
	}
	ids, texts := promptSessions(t, promptLog)
	last := len(ids) - 1
	if ids[last] != ids[0] {
		t.Fatalf("sessions = %v; want the failed session continued", ids)
	}
	if !strings.HasPrefix(texts[last], failedNoticeNote) || !strings.Contains(texts[last], "Your request was not processed.") || !strings.Contains(texts[last], "try again") || strings.Contains(texts[last], "edit it") {
		t.Fatalf("follow-up prompt = %q", texts[last])
	}
}

// A notice that carries tool calls is not a client-side failure notice.
func TestACPFailureNoticeWithToolCallsDoesNotReuse(t *testing.T) {
	cfg, _, _, _ := setupFakeACP(t)
	t.Cleanup(dropAllConvs)
	req := rpcExecutorRequest{Payload: []byte(`{"messages":[` + parkHistory + `],"tools":[` + typedEditTool + `]}`)}
	plan, err := planACP(req, agyOptions{HasTools: true}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	plan.parkFailed(&acpConv{client: &acpClient{dead: make(chan struct{}), in: &syncBuf{}, pending: map[int64]chan acpReply{}}, sessionID: "s"}, "")
	for _, notice := range []string{
		`{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"edit","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"ok"}`,
		`{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"edit","arguments":"{}"}}]}`,
	} {
		follow := rpcExecutorRequest{Payload: []byte(`{"messages":[` + parkHistory + `,` + notice + `,{"role":"user","content":"next"}],"tools":[` + typedEditTool + `]}`)}
		got, err := planACP(follow, agyOptions{HasTools: true}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got.reuse != nil {
			t.Fatalf("reused parked session across %s", notice)
		}
	}
}
