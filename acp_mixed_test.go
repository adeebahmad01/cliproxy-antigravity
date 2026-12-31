package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func TestACPUnrelatedMarkup(t *testing.T) {
	for _, text := range []string{"Type <parameter> here.", "The <function_calls> tag is reserved.", "Use <invoke> as the element name.", "A <button>label</button>."} {
		if acpToolBoundary(text) != -1 {
			t.Errorf("ordinary documentation classified as a tool: %q", text)
		}
	}
}

func TestACPMarkerInArgument(t *testing.T) {
	for _, value := range []string{`<function_calls>`, `{"text":"<function_calls>"}`} {
		if needsACPClassification(`<function_calls><invoke name="edit"><parameter name="change">` + value + `</parameter></invoke></function_calls>`) {
			t.Fatal("marker in argument triggered confirmation")
		}
	}
}

func TestACPReasoningReleasesPendingTextAtChannelEnd(t *testing.T) {
	useTempModelCache(t)
	cfg, _, _, _ := setupFakeACP(t)
	cfg.AccountHome = t.TempDir()
	signInAccount(t, cfg.AccountHome, "acp@example.com")
	script := strings.Replace(fakeACPAgy, `"text":"**Thinking** it over"`, "\"text\":\"Inspect `module` `\"", 1)
	if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	prevEmit, prevClose := chatStreamEmitChunk, chatStreamClose
	t.Cleanup(func() { chatStreamEmitChunk, chatStreamClose = prevEmit, prevClose })
	var reasoning strings.Builder
	chatStreamEmitChunk = func(_ string, chunk []byte) error {
		for _, line := range strings.Split(string(chunk), "\n") {
			if !strings.HasPrefix(line, "data: {") {
				continue
			}
			var frame struct {
				Choices []struct {
					Delta struct {
						Reasoning string `json:"reasoning_content"`
					}
				}
			}
			if json.Unmarshal([]byte(line[6:]), &frame) == nil {
				for _, choice := range frame.Choices {
					reasoning.WriteString(choice.Delta.Reasoning)
				}
			}
		}
		return nil
	}
	var closeErr error
	chatStreamClose = func(_ string, err error) { closeErr = err }
	req := rpcExecutorRequest{
		StreamID: "pending-reasoning",
		Model:    "agy/gemini-4-hydrogen",
		Payload:  []byte(`{"model":"agy/gemini-4-hydrogen","stream":true,"messages":[{"role":"user","content":"hello"}],"tools":[` + readFileTool + `]}`),
	}
	executeStreamACP(req, cfg, agyOptions{NativeModel: "gemini-4-hydrogen", HasTools: true})
	if closeErr != nil {
		t.Fatalf("stream closed with error: %v", closeErr)
	}
	if reasoning.String() != "Inspect `module` `" {
		t.Fatalf("reasoning = %q; want %q", reasoning.String(), "Inspect `module` `")
	}
}

func TestACPProtocolEverySplit(t *testing.T) {
	for _, marker := range []string{"<function_calls>", "<invoke name=", "<parameter name=", "```tool_calls\n"} {
		for _, prefix := range []string{"", "Working. ", "Working.\r\n  ", "`module`\n"} {
			text := prefix + marker + "hidden"
			for split := 0; split <= len(text); split++ {
				sent := mixedTextEnd(text[:split], 0)
				if sent > len(prefix) || mixedTextEnd(text, sent) != len(prefix) || acpToolBoundary(text) != len(prefix) {
					t.Fatalf("split %d: %q", split, text)
				}
				var guard acpReasoningGuard
				if got := guard.visible(text[:split]) + guard.visible(text[split:]); got != prefix {
					t.Fatalf("reasoning split %d: %q", split, got)
				}
			}
		}
	}
}

func TestACPMixedProseRemainsTextWhenRecoveryDisabled(t *testing.T) {
	const batch = `<function_calls><invoke name="edit"><parameter name="change">{"text":"example"}</parameter></invoke></function_calls>`
	for _, tc := range []struct {
		name string
		text string
	}{
		{"inline invoke mention", `To call it, use <invoke name="edit"> in your reply.`},
		{"non-invocation tag", "<invoked>finished</invoked>"},
		{"closed example with trailing prose", "Here is an example\n" + batch + "\nThat is all."},
		{"closed example without trailing prose", "Here is an example\n" + batch},
	} {
		for _, repair := range []struct {
			name     string
			attempts int
		}{
			{"repairs enabled", 2},
			{"repairs disabled", 0},
		} {
			for _, stream := range []bool{true, false} {
				mode := "nonstream"
				if stream {
					mode = "stream"
				}
				t.Run(tc.name+"/"+repair.name+"/"+mode, func(t *testing.T) {
					useTempModelCache(t)
					cfg, _, _, promptLog := setupFakeACP(t)
					cfg.AccountHome = t.TempDir()
					signInAccount(t, cfg.AccountHome, "prose@example.com")
					cfg.ToolCallRepairAttempts = repair.attempts
					if cfg.ACPRecoveryTimeout != 0 {
						t.Fatalf("recovery must be disabled by default, got %v", cfg.ACPRecoveryTimeout)
					}
					reply, _ := json.Marshal(tc.text)
					t.Setenv("ACP_TEST_REPLY_JSON", string(reply))
					req := rpcExecutorRequest{
						StreamID: "default-prose",
						Model:    "agy/gemini-4-hydrogen",
						Payload:  []byte(`{"model":"agy/gemini-4-hydrogen","stream":true,"messages":[{"role":"user","content":"how do I call tools?"}],"tools":[` + typedEditTool + `]}`),
					}
					opts := agyOptions{NativeModel: "gemini-4-hydrogen", HasTools: true}
					if !stream {
						result, _, err := executeNonStreamACP(req, cfg, opts)
						if err != nil {
							t.Fatalf("non-stream reply failed: %v", err)
						}
						if result.Response != tc.text {
							t.Fatalf("response = %q, want %q", result.Response, tc.text)
						}
					} else {
						emit, closeFn := chatStreamEmitChunk, chatStreamClose
						t.Cleanup(func() { chatStreamEmitChunk, chatStreamClose = emit, closeFn })
						var out strings.Builder
						var terminal error
						chatStreamEmitChunk = func(_ string, raw []byte) error { out.Write(raw); return nil }
						chatStreamClose = func(_ string, err error) { terminal = err }
						executeStreamACP(req, cfg, opts)
						if terminal != nil {
							t.Fatalf("stream failed: %v", terminal)
						}
						var content strings.Builder
						calls := 0
						for _, line := range strings.Split(out.String(), "\n") {
							if !strings.HasPrefix(line, "data: {") {
								continue
							}
							var frame struct {
								Choices []struct {
									Delta struct {
										Content string           `json:"content"`
										Calls   []openAIToolCall `json:"tool_calls"`
									}
								}
							}
							if json.Unmarshal([]byte(line[6:]), &frame) != nil {
								continue
							}
							for _, choice := range frame.Choices {
								content.WriteString(choice.Delta.Content)
								calls += len(choice.Delta.Calls)
							}
						}
						if calls != 0 {
							t.Fatalf("got %d tool calls from prose", calls)
						}
						if content.String() != tc.text {
							t.Fatalf("content = %q, want %q", content.String(), tc.text)
						}
					}
					logRaw, err := os.ReadFile(promptLog)
					if err != nil {
						t.Fatalf("read prompt log: %v", err)
					}
					if n := strings.Count(strings.TrimSpace(string(logRaw)), "\n") + 1; n != 1 {
						t.Fatalf("expected 1 prompt without confirmation, got %d", n)
					}
				})
			}
		}
	}
}

func TestACPMixedStream(t *testing.T) {
	const invoke = `<invoke name="edit"><parameter name="change">{"text":"fixed"}</parameter></invoke>`
	const batch = `<function_calls>` + invoke + `<invoke name="edit"><parameter name="change">{"text":"second"}</parameter></invoke></function_calls>`
	for _, tc := range []struct {
		name, prefix, suffix, correction string
		prompts                          int
		calls                            bool
	}{
		{"broken tag", "Checking both.\n", strings.Replace(batch, `<parameter name="change">`, `<change">`, 1), batch, 2, true},
		{"missing name", "Checking both.\n", strings.Replace(batch, `<parameter name="change">`, `<parameter>`, 1), batch, 2, false},
		{"altered repair", "Checking both.\n", strings.Replace(batch, `<parameter name="change">`, `<change">`, 1), strings.Replace(batch, "fixed", "different", 1), 3, false},
		{"confirmed", "Checking both.\n", batch, batch, 2, true},
		{"retry confirmation", "Checking both.\n", batch, batch, 3, true},
		{"changed", "Checking both.\n", batch, strings.Replace(batch, "fixed", "other", 1), 3, false},
		{"example", "Example:\n", batch, batch, 1, false},
		{"quoted", "Here.\n```xml\n", batch + "\n```", batch, 1, false},
		{"bare invoke", "Checking both. ", invoke, batch, 1, false},
		{"truncated marker", "Checking both. ", "<funct", batch, 1, false},
		{"fenced protocol", "Checking both.\n", "```tool_calls\n" + strings.TrimSuffix(strings.TrimPrefix(batch, "<function_calls>"), "</function_calls>") + "\n```", batch, 2, true},
		{"missing final wrapper", "Checking both.\n", strings.TrimSuffix(batch, "</function_calls>"), batch, 2, true},
		{"colon repeated", "Checking both:\n", strings.Replace(batch, "</invoke>", "</invoke>\n<function_calls>\n", 1), batch, 2, true},
		{"repeated", "Checking both.\n", strings.Replace(batch, "</invoke>", "</invoke>\n<function_calls>\n", 1), batch, 2, true},
		{"adjacent", "Checking both.\r\n  ", strings.Replace(batch, "</invoke>", "</invoke>\n</function_calls>\n<function_calls>\n", 1), batch, 2, true},
		{"nested", "Checking both. ", "<function_calls>" + batch + "</function_calls>", batch, 2, true},
		{"truncated invoke", "Checking both.\n", strings.TrimSuffix(batch, "</invoke></function_calls>"), batch, 1, false},
		{"trailing transcript", "Checking both.\n", batch + echoSuffix, batch, 1, false},
		{"disabled", "Checking both.\n", batch, batch, 1, false},
		{"empty continuation", "Checking both.\n", batch, batch, 3, true},
		{"bad second call", "Checking both.\n", strings.Replace(batch, `</invoke><invoke`, `</invoke><function_calls><invoke broken`, 1), batch, 2, false},
		{"declined", "Checking both.\n", batch, "TEXT", 2, false},
		{"leading nested", "", "<function_calls>" + batch + "</function_calls>", batch, 2, true},
		{"fenced truncated", "", "```tool_calls\n<inv", batch, 1, false},
		{"example then action", "Example:\n<function_calls>example</function_calls>\nChecking both.\n", batch, batch, 2, true},
		{"unclosed code", "Checking both. `module\n", batch, batch, 1, false},
		{"prefix failure", "Checking both.\n", batch, batch, 3, false},
		{"leading truncated", "", "<function_calls><inv", batch, 1, false},
		{"reasoning marker", "Checking both.\n", batch, batch, 2, true},
		{"inline documentation", "Use `", batch + "` for this example.", batch, 1, false},
		{"closed code before action", "Checking both. `module`\n", batch, batch, 2, true},
		{"literal then action", "Checking both. `<function_calls>`\n", batch, batch, 2, true},
		{"reordered", "Checking both.\n", batch, strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(batch, "second", "tmp"), "fixed", "second"), "tmp", "fixed"), 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempModelCache(t)
			cfg, _, _, path := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "test@example.com")
			cfg.ACPDeferStreamStart = true
			cfg.ACPRecoveryTimeout = 5 * time.Second
			if tc.name == "leading truncated" {
				cfg.ACPRecoveryTimeout = 0
			}
			if tc.name == "disabled" {
				cfg.ToolCallRepairAttempts = 0
			}
			first, _ := json.Marshal(tc.prefix + tc.suffix[:5])
			rest, _ := json.Marshal(tc.suffix[5:])
			next, _ := json.Marshal(tc.correction)
			t.Setenv("ACP_TEST_REPLY_JSON", string(rest))
			t.Setenv("ACP_REPAIR_JSON", string(next))
			script := strings.Replace(fakeACPAgy, "      first_reply_sent=1", `      if [ -z "$first_reply_sent" ]; then
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%s}}}}\n' "$sid" '`+string(first)+`'
      fi
      first_reply_sent=1`, 1)
			if tc.name == "reasoning marker" {
				t.Setenv("ACP_TEST_DELAY_AFTER_THOUGHT", "1")
				script = strings.Replace(script, `"text":"planning"`, `"text":"planning<function_calls><invoke name=SECRET"`, 1)
			}
			if tc.name == "empty continuation" || tc.name == "prefix failure" {
				script = strings.Replace(fakeACPAgy, `ACP_TEST_REPLY_JSON=$ACP_REPAIR_JSON`, `if [ -z "$once" ]; then once=1; ACP_TEST_REPLY_JSON=$MIXED; else ACP_TEST_REPLY_JSON=$ACP_REPAIR_JSON; fi`, 1)
				mixed, _ := json.Marshal(tc.prefix + tc.suffix)
				t.Setenv("MIXED", string(mixed))
				t.Setenv("ACP_TEST_REPLY_JSON", `""`)
			}
			if tc.name == "retry confirmation" {
				bad, _ := json.Marshal(strings.Replace(batch, `name="change"`, `name="wrong"`, 1))
				t.Setenv("BAD", string(bad))
				script = strings.Replace(script, `ACP_TEST_REPLY_JSON=$ACP_REPAIR_JSON`, `if [ -z "$once" ]; then once=1; ACP_TEST_REPLY_JSON=$BAD; else ACP_TEST_REPLY_JSON=$ACP_REPAIR_JSON; fi`, 1)
			}
			if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			emit, closeFn := chatStreamEmitChunk, chatStreamClose
			defer func() { chatStreamEmitChunk, chatStreamClose = emit, closeFn }()
			var out strings.Builder
			chatStreamEmitChunk = func(_ string, b []byte) error {
				if tc.name == "prefix failure" && strings.Contains(string(b), "Checking both.") {
					return os.ErrClosed
				}
				out.Write(b)
				return nil
			}
			var failure error
			closes := 0
			chatStreamClose = func(_ string, e error) { closes++; failure = e }
			req := rpcExecutorRequest{StreamID: "mixed", Payload: []byte(`{"messages":[{"role":"user","content":"edit"}],"tools":[` + typedEditTool + `]}`)}
			executeStreamACP(req, cfg, agyOptions{HasTools: true})
			s := out.String()
			log, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Count(string(log), "\n"); got != tc.prompts {
				t.Errorf("expected %d prompts, got %d", tc.prompts, got)
			}
			if tc.name == "prefix failure" {
				if closes != 1 || failure != os.ErrClosed || strings.Contains(s, "tool_calls") {
					t.Fatal("stream did not close on failure")
				}
				return
			}
			if !tc.calls && tc.name != "example" && tc.name != "quoted" && tc.name != "inline documentation" {
				if asPluginError(failure).HTTPStatus != 422 || strings.Contains(s, "invoke") || strings.Contains(s, "tool_calls") || strings.Contains(s, "fixed") || strings.Contains(s, "function_calls") {
					t.Fatalf("unsafe batch leaked or was accepted: err=%v stream=%q", failure, s)
				}
				return
			}
			if failure != nil {
				t.Fatal(failure)
			}
			if tc.calls {
				var content string
				var args []string
				for _, line := range strings.Split(s, "\n") {
					if !strings.HasPrefix(line, "data: {") {
						continue
					}
					var frame struct {
						Choices []struct {
							Delta struct {
								Content string
								Calls   []openAIToolCall `json:"tool_calls"`
							}
						}
					}
					if err := json.Unmarshal([]byte(line[6:]), &frame); err != nil {
						t.Fatal(err)
					}
					for _, ch := range frame.Choices {
						content += ch.Delta.Content
						for _, c := range ch.Delta.Calls {
							args = append(args, c.Function.Arguments)
						}
					}
				}
				if content != tc.prefix || len(args) != 2 || args[0] != `{"change":{"text":"fixed"}}` || args[1] != `{"change":{"text":"second"}}` {
					t.Errorf("wrong content or call order: %q %v", content, args)
				}
				if strings.Contains(s, "SECRET") || strings.Count(s, `"name":"edit"`) != 2 || !strings.Contains(s, `"finish_reason":"tool_calls"`) {
					t.Fatalf("unexpected stream %s", s)
				}
			} else if strings.Contains(s, `"tool_calls"`) || !strings.Contains(s, "invoke") {
				t.Fatalf("expected literal text: %s", s)
			}
		})
	}
}

func TestCheckedBatchAllowsLiteralProtocolTextAndResolvesAliases(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(typedEditTool)}
	literal := `<function_calls><invoke name="edit"><parameter name="change">{"text":"Use <invoke> for a call."}</parameter></invoke></function_calls>`
	if got := checkedInvokeBatch(literal, tools, false); len(got) != 1 {
		t.Fatalf("literal protocol text rejected: %v", got)
	}
	literalParameter := `<function_calls><invoke name="edit"><parameter name="change">{"text":"Use <parameter name=\"x\"> here."}</parameter></invoke></function_calls>`
	if got := checkedInvokeBatch(literalParameter, tools, false); len(got) != 1 {
		t.Fatalf("literal parameter text rejected: %v", got)
	}
	missingClose := `<function_calls><invoke name="edit"><parameter name="change">{"text":"a"}<parameter name="change">{"text":"b"}</parameter></invoke></function_calls>`
	if got := checkedInvokeBatch(missingClose, tools, false); len(got) != 0 {
		t.Fatalf("missing parameter close accepted: %v", got)
	}
	alias := `<function_calls><invoke name="tools:edit"><parameter name="change">{"text":"x"}</parameter></invoke></function_calls>`
	if got := checkedInvokeBatch(alias, tools, false); len(got) != 1 {
		t.Fatalf("tool alias rejected: %v", got)
	}
}

func TestNormalizeSelfCorrectedTrailingBatch(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(typedEditTool)}
	bad := `<function_calls><invoke name="edit"><other>{"text":"draft"}</other></invoke></function_calls>`
	good := `<function_calls><invoke name="edit"><parameter name="change">{"text":"final"}</parameter></invoke></function_calls>`
	frame := bad + " I corrected the format. " + strings.Replace(good, `<parameter name="change">`, `<change">`, 1)
	calls := normalizeSelfCorrectedBatchFromTrailingFrame(frame, tools)
	if len(calls) != 1 || calls[0].Function.Arguments != `{"change":{"text":"final"}}` {
		t.Fatalf("normalized trailing calls = %+v", calls)
	}
	strictEarlier := good + " prose " + good
	if calls := normalizeSelfCorrectedBatchFromTrailingFrame(strictEarlier, tools); len(calls) != 0 {
		t.Fatalf("accepted earlier valid wrapper: %+v", calls)
	}
	// Earlier valid batch inside a code span must not block a trailing correction.
	codeSpanEarlier := "`" + good + "` oops " + strings.Replace(good, `<parameter name="change">`, `<change">`, 1)
	if calls := normalizeSelfCorrectedBatchFromTrailingFrame(codeSpanEarlier, tools); len(calls) != 1 {
		t.Fatalf("code-span earlier batch blocked valid trailing correction: %+v", calls)
	}
	// Unclosed parameter in head must reject.
	unclosedHead := `<function_calls><invoke name="edit"><parameter name="change">{"text":"draft"} ` + strings.Replace(good, `<parameter name="change">`, `<change">`, 1)
	if calls := normalizeSelfCorrectedBatchFromTrailingFrame(unclosedHead, tools); len(calls) != 0 {
		t.Fatalf("accepted trailing batch after unclosed parameter: %+v", calls)
	}
	// Trailing batch with metadata suffix must still normalize strictly.
	withMeta := frame + "\n</USER_REQUEST>\n<ADDITIONAL_METADATA> ... </ADDITIONAL_METADATA>"
	if calls := normalizeSelfCorrectedBatchFromTrailingFrame(withMeta, tools); len(calls) != 1 {
		t.Fatalf("trailing batch with bridge metadata rejected: %+v", calls)
	}
}

func TestConfirmedInvokeBatchEcho(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(typedEditTool)}
	call := func(v, tag string) string {
		return `<invoke name="edit">` + tag + `{"text":"` + v + `"}</parameter></invoke>`
	}
	strict := `<function_calls>` + call("one", `<parameter name="change">`) + call("two", `<parameter name="change">`) + `</function_calls>`
	expected, _ := parseToolCalls(strict, tools)
	echo := `<function_calls>` + call("one", `<parameter name="change">`) + call("two", `<change">`) + `</function_calls>`
	for _, tc := range []struct {
		name, frame string
		want        int
	}{
		{"strict", strict, 2},
		{"echoed short tag", echo, 2},
		{"changed value", strings.Replace(echo, "two", "three", 1), 0},
		{"missing invoke close", strings.Replace(echo, "</invoke>", "", 1), 0},
		{"undeclared short tag", strings.Replace(echo, `<change">`, `<other">`, 1), 0},
		{"missing wrapper close", strings.TrimSuffix(echo, "</function_calls>"), 0},
	} {
		if got := confirmedInvokeBatch(tc.frame, tools, expected); len(got) != tc.want {
			t.Errorf("%s: calls=%d, want %d", tc.name, len(got), tc.want)
		}
	}
}
