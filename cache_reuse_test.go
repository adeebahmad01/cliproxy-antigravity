package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestACPToolResultReusesSessionAfterToolListReorder(t *testing.T) {
	cfg, _, _, _ := setupFakeACP(t)
	t.Cleanup(dropAllConvs)
	opts := agyOptions{NativeModel: "gemini-4-hydrogen", HasTools: true}
	const read = `{"type":"function","function":{"name":"read","description":"read a file"}}`
	const search = `{"type":"function","function":{"name":"search"}}`
	const user = `{"role":"user","content":"inspect original file"}`
	plan := func(tools, history string) *acpPlan {
		t.Helper()
		req := rpcExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: []byte(`{"tools":[` + tools + `],"messages":[` + history + `]}`)}
		p, err := planACP(req, opts, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.release)
		return p
	}
	first := plan(read+","+search, user)
	conv := &acpConv{client: &acpClient{dead: make(chan struct{}), in: &syncBuf{}, pending: map[int64]chan acpReply{}}, sessionID: "test"}
	first.retainConv(conv, "", []openAIToolCall{{ID: "original", Type: "function", Function: openAIFunctionCallDesc{Name: "read", Arguments: `{}`}}}, true)
	const follow = user + `,{"role":"assistant","tool_calls":[{"id":"rewritten","type":"function","function":{"name":"read","arguments":"{}"}}]},{"role":"tool","tool_call_id":"rewritten","content":"file contents"}`
	for _, changed := range []string{read, search + "," + strings.Replace(read, "read a file", "read a directory", 1), search + "," + read + "," + read} {
		if plan(changed, follow).reuse != nil {
			t.Fatal("changed tool contract reused session")
		}
	}
	next := plan(search+","+read, follow)
	if next.reuse != conv {
		t.Fatal("reordered declarations caused a full replay")
	}
	text := next.follow[0]["text"].(string)
	if strings.Contains(text, "inspect original file") || !strings.Contains(text, "file contents") {
		t.Fatal("expected only tool result on reused session")
	}
}
func TestACPToolFingerprintPreservesSchema(t *testing.T) {
	key := func(schema string) string { return convKey("scope", []json.RawMessage{json.RawMessage(schema)}, nil) }
	if key(`{"maximum":9007199254740992}`) == key(`{"maximum":9007199254740993}`) {
		t.Fatal("distinct schema limits collided")
	}
}
