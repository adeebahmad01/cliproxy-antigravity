package main

import (
	"encoding/json"
	"testing"
)

// A model-repaired tool call is echoed back by the client on the next turn.
// Its stored fingerprint must match that echo so the session (and its cache) is reused.
func TestACPToolCallAfterModelRepairReusesSession(t *testing.T) {
	useTempModelCache(t)
	cfg, _, _, _ := setupFakeACP(t)
	cfg.AccountHome = t.TempDir()
	signInAccount(t, cfg.AccountHome, "repair-reuse@example.com")
	cfg.ToolCallRepairAttempts = 2
	cfg.ACPRepairParameterTags = false
	opts := agyOptions{NativeModel: "gemini-4-hydrogen", ReasoningEffort: "xhigh", HasTools: true}

	const malformed = `<function_calls><invoke name="edit"><parameter name="change">{"text":"new`
	const good = `<function_calls><invoke name="edit"><parameter name="change">{"text":"new"}</parameter></invoke></function_calls>`
	badJSON, _ := json.Marshal(malformed)
	goodJSON, _ := json.Marshal(good)
	t.Setenv("ACP_TEST_REPLY_JSON", string(badJSON))
	t.Setenv("ACP_REPAIR_JSON", string(goodJSON))

	req1 := rpcExecutorRequest{Payload: []byte(`{"messages":[{"role":"user","content":"edit"}],"tools":[` + typedEditTool + `]}`)}
	res, _, err := executeNonStreamACP(req1, cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	calls, isTool, err := decodeToolReply(res.Response, []json.RawMessage{json.RawMessage(typedEditTool)})
	if err != nil || !isTool || len(calls) != 1 {
		t.Fatalf("repaired response not decoded: calls=%v isTool=%v err=%v resp=%q", calls, isTool, err, res.Response)
	}
	callsJSON, _ := json.Marshal(calls)
	req2 := rpcExecutorRequest{Payload: []byte(`{"messages":[{"role":"user","content":"edit"},{"role":"assistant","content":null,"tool_calls":` + string(callsJSON) + `},{"role":"tool","tool_call_id":"call_1","content":"ok"}],"tools":[` + typedEditTool + `]}`)}
	p, err := planACP(req2, opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer p.release()
	if p.reuse == nil {
		t.Fatalf("repaired tool call missed reuse: cache=%s", p.cacheMetric)
	}
}
