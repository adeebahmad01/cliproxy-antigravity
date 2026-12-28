package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

const handoffTool = `{"type":"function","function":{"name":"edit","description":"edit","parameters":{"type":"object","properties":{"change":{"type":"object"}},"required":["change"]}}}`

const handoffMixed = "Working.\n" + `<function_calls><invoke name="edit"><change>{"text":"VALUE"}</change></invoke></function_calls>`
const handoffConfirmed = `<function_calls><invoke name="edit"><parameter name="change">{"text":"VALUE"}</parameter></invoke></function_calls>`

// handoffFake makes each session's mixed candidate and confirmation independent.
// It uses the real ACP JSON-RPC process and permission handler, but never accesses the network.
func handoffFake(t *testing.T, mode string) (pluginConfig, string) {
	t.Helper()
	cfg, _, _, promptLog := setupFakeACP(t)
	cfg.AccountHome = t.TempDir()
	signInAccount(t, cfg.AccountHome, "handoff@example.com")
	cfg.ACPDeferStreamStart = true
	cfg.ACPRecoveryTimeout = 5 * time.Second
	cfg.ToolCallRepairAttempts = 1
	cfg.ACPRepairParameterTags = true
	// Track first-turn identity by session. The altered parameter tag is deliberate:
	// it requests a confirmation without depending on any continuation prose format.
	mixedA, _ := json.Marshal(strings.ReplaceAll(handoffMixed, "VALUE", "alpha"))
	mixedB, _ := json.Marshal(strings.ReplaceAll(handoffMixed, "VALUE", "bravo"))
	goodA, _ := json.Marshal(strings.ReplaceAll(handoffConfirmed, "VALUE", "alpha"))
	goodB, _ := json.Marshal(strings.ReplaceAll(handoffConfirmed, "VALUE", "bravo"))
	t.Setenv("HANDOFF_MIXED_A", string(mixedA))
	t.Setenv("HANDOFF_MIXED_B", string(mixedB))
	t.Setenv("HANDOFF_GOOD_A", string(goodA))
	t.Setenv("HANDOFF_GOOD_B", string(goodB))
	t.Setenv("HANDOFF_MODE", mode)
	stateDir := t.TempDir()
	t.Setenv("HANDOFF_STATE_DIR", stateDir)
	script := strings.Replace(fakeACPAgy, `      if [ -n "$ACP_TEST_REPLY_JSON" ]; then`, `      state="$HANDOFF_STATE_DIR/$sid"
      if [ ! -f "$state" ]; then
        case "$line" in
          *alpha*) reply=$HANDOFF_MIXED_A; kind=A ;;
          *bravo*) reply=$HANDOFF_MIXED_B; kind=B ;;
          *) reply=$HANDOFF_MIXED_A; kind=A ;;
        esac
        printf '%s' "$kind" > "$state"
        turn=1
      else
        kind=$(cat "$state")
        turn=2
        case "$kind" in A) reply=$HANDOFF_GOOD_A ;; B) reply=$HANDOFF_GOOD_B ;; esac
      fi
      if [ "$HANDOFF_MODE" = "permission" ] && [ "$turn" = "2" ]; then
        printf '{"jsonrpc":"2.0","method":"session/request_permission","id":900,"params":{"sessionId":"%s","options":[{"optionId":"allow","kind":"allow_once"}]}}\n' "$sid"
        IFS= read -r permission_reply || exit 1
        printf '%s' "$permission_reply" > "$HANDOFF_STATE_DIR/permission"
        printf '{"jsonrpc":"2.0","id":%s,"result":{"stopReason":"cancelled"}}\n' "$id"
        continue
      fi
      ACP_TEST_REPLY_JSON=$reply
      if [ -n "$reply" ]; then`, 1)

	if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return cfg, promptLog
}

func handoffRequest(id, marker string) rpcExecutorRequest {
	return rpcExecutorRequest{StreamID: id, Payload: []byte(`{"messages":[{"role":"user","content":"` + marker + `"}],"tools":[` + handoffTool + `]}`)}
}

func TestACPHandoffConcurrentMixedRequestsStayIsolated(t *testing.T) {
	useTempModelCache(t)
	cfg, promptLog := handoffFake(t, "confirm")
	oldEmit, oldClose := chatStreamEmitChunk, chatStreamClose
	defer func() { chatStreamEmitChunk, chatStreamClose = oldEmit, oldClose }()
	var mu sync.Mutex
	outputs := map[string]string{}
	failures := map[string]error{}
	chatStreamEmitChunk = func(id string, raw []byte) error {
		mu.Lock()
		outputs[id] += string(raw)
		mu.Unlock()
		return nil
	}
	chatStreamClose = func(id string, err error) { mu.Lock(); failures[id] = err; mu.Unlock() }
	var wg sync.WaitGroup
	for _, item := range []struct{ id, marker string }{{"alpha", "alpha"}, {"bravo", "bravo"}} {
		wg.Add(1)
		go func(id, marker string) {
			defer wg.Done()
			executeStreamACP(handoffRequest(id, marker), cfg, agyOptions{HasTools: true})
		}(item.id, item.marker)
	}
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	for id, other := range map[string]string{"alpha": "bravo", "bravo": "alpha"} {
		if failures[id] != nil || !strings.Contains(outputs[id], `"tool_calls"`) || !strings.Contains(outputs[id], `\"text\":\"`+id+`\"`) || strings.Contains(outputs[id], `\"text\":\"`+other+`\"`) {
			t.Errorf("stream %s crossed requests or failed: err=%v output=%s", id, failures[id], outputs[id])
		}
	}
	ids, texts := promptSessions(t, promptLog)
	if len(ids) != 4 || len(failures) != 2 {
		t.Fatalf("expected four prompts and two stream closes, got %d and %d", len(ids), len(failures))
	}
	sessions := map[string]int{}
	for i, id := range ids {
		if id == "" {
			t.Fatal("missing session ID")
		}
		sessions[id]++
		if sessions[id] == 2 && !strings.Contains(texts[i], "No tool was executed") {
			t.Fatal("confirmation missing or replayed original prompt")
		}
	}
	if len(sessions) != 2 || sessions[ids[0]] != 2 {
		t.Fatalf("expected two isolated sessions, each with one confirmation: %v", sessions)
	}
}

func TestACPHandoffPermissionCancellationStopsRecovery(t *testing.T) {
	useTempModelCache(t)
	cfg, promptLog := handoffFake(t, "permission")
	oldEmit, oldClose := chatStreamEmitChunk, chatStreamClose
	defer func() { chatStreamEmitChunk, chatStreamClose = oldEmit, oldClose }()
	var out strings.Builder
	var terminal error
	chatStreamEmitChunk = func(_ string, raw []byte) error { out.Write(raw); return nil }
	chatStreamClose = func(_ string, err error) { terminal = err }
	executeStreamACP(handoffRequest("permission", "alpha"), cfg, agyOptions{HasTools: true})
	response, readErr := os.ReadFile(os.Getenv("HANDOFF_STATE_DIR") + "/permission")
	if readErr != nil || !strings.Contains(string(response), `"outcome":"cancelled"`) {
		t.Fatal("native permission was not explicitly denied")
	}
	if terminal == nil || strings.Contains(out.String(), `"tool_calls"`) || strings.Contains(out.String(), "function_calls") {
		t.Fatalf("permission cancellation should block recovery without exposing the rejected handoff: err=%v output=%s", terminal, out.String())
	}
	lines, err := os.ReadFile(promptLog)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(lines), "sessionId"); got != 2 {
		t.Fatalf("got %d prompts after permission cancellation, want initial+permission-bearing confirmation only", got)
	}
}

func TestACPHandoffDisconnectBeforeConfirmationDoesNotReprompt(t *testing.T) {
	useTempModelCache(t)
	cfg, promptLog := handoffFake(t, "confirm")
	oldEmit, oldClose := chatStreamEmitChunk, chatStreamClose
	defer func() { chatStreamEmitChunk, chatStreamClose = oldEmit, oldClose }()
	var mu sync.Mutex
	var out strings.Builder
	var terminal error
	chatStreamEmitChunk = func(_ string, raw []byte) error {
		mu.Lock()
		defer mu.Unlock()
		out.Write(raw)
		if len(raw) != 0 {
			return context.Canceled
		}
		return nil
	}
	chatStreamClose = func(_ string, err error) { mu.Lock(); terminal = err; mu.Unlock() }
	executeStreamACP(handoffRequest("disconnect", "alpha"), cfg, agyOptions{HasTools: true})
	lines, err := os.ReadFile(promptLog)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(lines), "sessionId"); got != 1 {
		t.Fatalf("got %d prompts after disconnect, want exactly the initial prompt", got)
	}
	if terminal != nil {
		t.Fatalf("disconnect unexpectedly closed stream with %v", terminal)
	}
}
