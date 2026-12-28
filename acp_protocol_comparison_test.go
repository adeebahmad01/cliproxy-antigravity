package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// Offline characterization, not a production decoder. Each case uses the same
// three synthetic actions. The invalid boundary matches the observed log shape,
// not a captured user response. No tool is executed.
func TestProtocolReplay(t *testing.T) {
	const xmlCall = `<invoke name="edit"><parameter name="change">{"text":"VALUE"}</parameter></invoke>`
	const jsonCall = `{"name":"edit","arguments":{"change":{"text":"VALUE"}}}`
	var xmlCalls, jsonCalls []string
	for _, v := range []string{"one", "two", "three"} {
		xmlCalls = append(xmlCalls, strings.Replace(xmlCall, "VALUE", v, 1))
		jsonCalls = append(jsonCalls, strings.Replace(jsonCall, "VALUE", v, 1))
	}
	xmlGood := "<function_calls>" + strings.Join(xmlCalls, "") + "</function_calls>"
	jsonGood := `{"calls":[` + strings.Join(jsonCalls, ",") + `]}`
	xmlBad := strings.Replace(xmlGood, xmlCalls[1], strings.TrimSuffix(xmlCalls[1], "</invoke>"), 1)
	jsonBad := strings.Replace(jsonGood, jsonCalls[1], strings.TrimSuffix(jsonCalls[1], "}"), 1)
	tools := []json.RawMessage{json.RawMessage(typedEditTool)}
	if _, reason := parseToolCallsWithReason(xmlBad, tools, []string{"edit"}); reason != "invalid_parameter_tag" {
		t.Fatalf("wrong fault: %s", reason)
	}
	thirdTag := func(tag string) string {
		return strings.Replace(xmlGood, xmlCalls[2], strings.Replace(xmlCalls[2], `<parameter name="change">`, tag, 1), 1)
	}
	short := func(call string) string { return strings.Replace(call, `<parameter name="change">`, `<change">`, 1) }
	// A restarted wrapper whose final close never arrives.
	shortWrappers := "<function_calls>\n" + short(xmlCalls[0]) + "\n" + short(xmlCalls[1]) + "\n</function_calls>\n<function_calls>\n" + short(xmlCalls[2])
	shortConfirm := "<function_calls>\n" + short(xmlCalls[0]) + "\n" + short(xmlCalls[1]) + "\n" + short(xmlCalls[2]) + "\n</function_calls>"
	// Observed in production: a nested wrapper, an apology, then a clean batch.
	selfCorrected := "<function_calls>\n<invoke_calls>\n" + strings.Join(xmlCalls, "\n") + "\n</invoke_calls>Wait - oops! Let me write clean markup." + xmlGood
	for _, tc := range []struct {
		name, prefix, xml, json string
		prompts, status         int
		decision                string
	}{
		{"valid", "", xmlGood, jsonGood, 1, 200, "valid"},
		{"staged read", "Checking.\n", xmlGood, jsonGood, 2, 200, "confirm"},
		{"staged unrelated", "Checking.\n", xmlGood, jsonGood, 1, 422, "confirm"},
		{"staged write", "Checking.\n", xmlGood, jsonGood, 1, 422, "confirm"},
		{"staged incomplete", "Checking.\n", xmlGood, jsonGood, 1, 422, "confirm"},
		{"staged changed", "Checking.\n", xmlGood, jsonGood, 1, 422, "confirm"},
		{"valid after progress", "Checking.\n", xmlGood, jsonGood, 2, 200, "confirm"},
		{"broken boundary", "", xmlBad, jsonBad, 2, 200, "repair"},
		{"broken boundary after progress", "Checking.\n", xmlBad, jsonBad, 2, 200, "repair"},
		{"boundary with whitespace", "Checking.\n", strings.Replace(xmlBad, `</parameter><invoke`, "</parameter>\r\n  <invoke", 1), jsonBad, 2, 200, "repair"},
		{"trailing newline", "Checking.\n", strings.Replace(xmlBad, "</function_calls>", "\n</function_calls>", 1), jsonBad, 2, 200, "repair"},
		{"malformed parameter opening", "Checking.\n", strings.Replace(xmlGood, `<parameter name="change">`, `<parameter name=change>`, 1), jsonBad, 2, 200, "repair"},
		{"malformed parameter altered", "Checking.\n", strings.Replace(xmlGood, `<parameter name="change">`, `<parameter name=change>`, 1), jsonBad, 3, 422, "repair"},
		{"short third tag", "Checking.\n", thirdTag(`<change>`), jsonBad, 2, 200, "repair"},
		{"missing tag name", "Checking.\n", thirdTag(`<name="change">`), jsonBad, 2, 200, "repair"},
		{"short changed", "Checking.\n", thirdTag(`<change>`), jsonBad, 3, 422, "repair"},
		{"short unknown", "Checking.\n", thirdTag(`<other>`), jsonBad, 2, 422, "repair"},
		{"multiple short", "Checking.\n", strings.ReplaceAll(xmlGood, `<parameter name="change">`, `<change>`), jsonBad, 2, 200, "repair"},
		{"retry malformed confirmation", "Checking.\n", thirdTag(`<change>`), jsonBad, 3, 200, "repair"},
		// Observed in production: the confirmation repeats the reference's
		// damaged parameter tags verbatim on every retry.
		{"echoed short confirmation", "Checking.\n", thirdTag(`<change">`), jsonBad, 2, 200, "repair"},
		{"echoed short altered", "Checking.\n", thirdTag(`<change">`), jsonBad, 3, 422, "repair"},
		{"echoed short repeated wrappers", "", shortWrappers, jsonBad, 2, 200, "repair"},
		{"malformed confirmation", "Checking.\n", xmlBad, jsonBad, 2, 422, "repair"},
		{"changed correction", "Checking.\n", xmlBad, jsonBad, 3, 422, "repair"},
		{"disabled recovery", "Checking.\n", xmlBad, jsonBad, 1, 200, "repair"},
		{"two missing closes", "Checking.\n", strings.Replace(xmlBad, "</invoke>", "", 1), jsonBad, 2, 422, "repair"},
		{"continuation answer", "Checking.\n", strings.Replace(xmlGood, `<parameter name="change">`, `<parameter>`, 1), jsonBad, 2, 200, "repair"},
		{"continuation markup", "Checking.\n", strings.Replace(xmlGood, `<parameter name="change">`, `<parameter>`, 1), jsonBad, 2, 422, "repair"},
		{"continuation error echo", "Checking.\n", strings.Replace(xmlGood, `<parameter name="change">`, `<parameter>`, 1), jsonBad, 2, 422, "repair"},
		{"continuation disabled", "Checking.\n", strings.Replace(xmlGood, `<parameter name="change">`, `<parameter>`, 1), jsonBad, 1, 200, "repair"},
		{"continuation declined", "Checking.\n", strings.Replace(xmlGood, `<parameter name="change">`, `<parameter>`, 1), jsonBad, 2, 422, "repair"},
		{"unknown argument after progress", "Checking.\n", strings.Replace(xmlGood, `"change"`, `"unknown"`, 1), strings.Replace(jsonGood, `"change"`, `"unknown"`, 1), 2, 422, "repair"},
		{"truncated after progress", "Checking.\n", xmlGood[:len(xmlGood)-22], jsonGood[:len(jsonGood)-4], 1, 422, "repair"},
		{"example", "Example:\n", xmlBad, jsonBad, 1, 200, "literal"},
		{"self-corrected batch", "", selfCorrected, jsonBad, 2, 200, "repair"},
		{"self-corrected after progress", "Checking.\n", selfCorrected, jsonBad, 2, 200, "repair"},
		{"self-corrected altered", "Checking.\n", selfCorrected, jsonBad, 3, 422, "repair"},
		{"continuation names a setting", "Checking.\n", strings.Replace(xmlGood, `<parameter name="change">`, `<parameter>`, 1), jsonBad, 2, 200, "repair"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempModelCache(t)
			cfg, _, _, path := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "test@example.com")
			cfg.ACPRecoveryTimeout = 180 * time.Second
			cfg.ACPDeferStreamStart = true
			if strings.HasPrefix(tc.name, "staged ") {
				useTempStagingDir(t)
				cfg.MaxPromptBytes = 1
				cfg.MaxPromptAction = promptActionStage
				events := `      if [ -z "$first_reply_sent" ]; then
        path=$(printf '%s' "$line" | sed -n 's/.*stored in the file \([^ ]*\) .*/\1/p')
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"tool_call","toolCallId":"read1","kind":"read","name":"read_file","rawInput":{"Path":"%s"},"status":"pending"}}}\n' "$sid" "$path"
        printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"tool_call_update","toolCallId":"read1","status":"completed"}}}\n' "$sid"
      fi
`
				switch tc.name {
				case "staged unrelated":
					events = strings.Replace(events, `"$path"`, `"/unrelated"`, 1)
				case "staged write":
					events = strings.Replace(events, `"kind":"read"`, `"kind":"edit"`, 1)
				case "staged incomplete":
					events = strings.Replace(events, `"completed"`, `"in_progress"`, 1)
				case "staged changed":
					events = strings.Replace(events, `"status":"completed"`, `"kind":"execute","status":"completed"`, 1)
				}
				if err := os.WriteFile(cfg.BinaryPath, []byte(strings.Replace(fakeACPAgy, "      first_reply_sent=1", events+"      first_reply_sent=1", 1)), 0755); err != nil {
					t.Fatal(err)
				}
			}
			first, _ := json.Marshal(tc.prefix + tc.xml)
			next, _ := json.Marshal(xmlGood)
			switch tc.name {
			case "short changed":
				next, _ = json.Marshal(strings.Replace(xmlGood, "three", "different", 1))
			case "retry malformed confirmation":
				// An echo of the reference's tags is accepted; a nameless tag is not.
				bad, _ := json.Marshal(thirdTag(`<parameter>`))
				t.Setenv("BAD_CONFIRM", string(bad))
				script := strings.Replace(fakeACPAgy, `ACP_TEST_REPLY_JSON=$ACP_REPAIR_JSON`, `if [ -z "$once" ]; then once=1; ACP_TEST_REPLY_JSON=$BAD_CONFIRM; else ACP_TEST_REPLY_JSON=$ACP_REPAIR_JSON; fi`, 1)
				if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0755); err != nil {
					t.Fatal(err)
				}
			case "echoed short confirmation":
				next, _ = json.Marshal(thirdTag(`<change">`))
			case "echoed short altered":
				next, _ = json.Marshal(strings.Replace(thirdTag(`<change">`), "three", "different", 1))
			case "echoed short repeated wrappers":
				next, _ = json.Marshal(shortConfirm)
			case "continuation answer":
				next, _ = json.Marshal("{\"status\":\"complete\",\"findings\":[\"The existing records show `three`\"]}")
			case "continuation names a setting":
				next, _ = json.Marshal("{\"status\":\"complete\",\"findings\":[\"Set `parallel_tool_calls: false` first\"]}")
			case "self-corrected altered":
				next, _ = json.Marshal(strings.Replace(xmlGood, "two", "different", 1))
			case "continuation markup":
				next, _ = json.Marshal("New plan.\n" + xmlGood)
			case "continuation error echo":
				next, _ = json.Marshal(invalidToolCallError().Error())
			case "continuation disabled":
				cfg.ACPRecoveryTimeout = 0
			case "continuation declined":
				next, _ = json.Marshal("STOP")
			}
			if tc.name == "malformed confirmation" {
				next, _ = json.Marshal(strings.Replace(xmlGood, "</parameter>", "", 1))
			}
			if tc.name == "changed correction" || tc.name == "malformed parameter altered" {
				next, _ = json.Marshal(strings.Replace(xmlGood, "two", "different", 1))
			}
			if tc.name == "disabled recovery" {
				cfg.ACPRecoveryTimeout = 0
			}
			t.Setenv("ACP_TEST_REPLY_JSON", string(first))
			t.Setenv("ACP_REPAIR_JSON", string(next))
			emit, closeFn := chatStreamEmitChunk, chatStreamClose
			defer func() { chatStreamEmitChunk, chatStreamClose = emit, closeFn }()
			var out strings.Builder
			var terminal error
			closed := 0
			chatStreamEmitChunk = func(_ string, b []byte) error { out.Write(b); return nil }
			chatStreamClose = func(_ string, e error) { terminal = e; closed++ }
			executeStreamACP(rpcExecutorRequest{StreamID: "offline", Payload: []byte(`{"messages":[{"role":"user","content":"synthetic"}],"tools":[` + typedEditTool + `]}`)}, cfg, agyOptions{HasTools: true})
			log, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var session string
			for _, line := range strings.Split(strings.TrimSpace(string(log)), "\n") {
				var prompt struct {
					Params struct {
						SessionID string `json:"sessionId"`
					}
				}
				if json.Unmarshal([]byte(line), &prompt) != nil || prompt.Params.SessionID == "" || session != "" && session != prompt.Params.SessionID {
					t.Fatal("missing or changed ACP session")
				}
				session = prompt.Params.SessionID
			}
			n := strings.Count(string(log), "\n")
			status := 200
			if terminal != nil {
				status = asPluginError(terminal).HTTPStatus
			}
			if status == 422 && cfg.ACPRecoveryTimeout > 0 && (asPluginError(terminal).Code == "invalid_tool_call" || strings.Contains(terminal.Error(), "invalid client tool call")) {
				t.Error("internal parser failure reached client")
			}
			if n != tc.prompts || status != tc.status || closed != 1 {
				t.Fatalf("prompts=%d status=%d closes=%d; want %d/%d/1", n, status, closed, tc.prompts, tc.status)
			}
			var content string
			var calls []openAIToolCall
			for _, line := range strings.Split(out.String(), "\n") {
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
					calls = append(calls, ch.Delta.Calls...)
				}
			}
			if want, ok := map[string]string{"continuation answer": "The existing records show `three`", "continuation names a setting": "Set `parallel_tool_calls: false` first"}[tc.name]; ok {
				if content != tc.prefix+want || len(calls) != 0 || !strings.Contains(out.String(), `"finish_reason":"stop"`) {
					t.Fatal("lost continuation or leaked rejected output")
				}
				return
			}
			disabledRecovery := tc.name == "disabled recovery" || tc.name == "continuation disabled"
			if disabledRecovery {
				if terminal != nil || len(calls) != 0 || content != tc.prefix+tc.xml || !strings.Contains(out.String(), `"finish_reason":"stop"`) {
					t.Fatal("disabled recovery should keep the mixed reply as literal text")
				}
			} else if tc.decision == "literal" {
				if len(calls) != 0 || content != tc.prefix+tc.xml {
					t.Fatal("example changed")
				}
			} else {
				if content != tc.prefix {
					t.Fatal("leaked markup or lost prefix")
				}
				if status == 422 && len(calls) != 0 {
					t.Fatal("partial calls on failure")
				}
				if status == 200 {
					if len(calls) != 3 {
						t.Fatal("wrong batch size")
					}
					for i, v := range []string{"one", "two", "three"} {
						if calls[i].Function.Name != "edit" || calls[i].Function.Arguments != `{"change":{"text":"`+v+`"}}` {
							t.Fatal("wrong action or order")
						}
					}
				}
			}
			// Evaluate first-pass validation separately from the routing decision.
			// The candidate classifiers are given the known frame boundary; neither
			// may dispatch tools or infer an action from malformed bytes.
			_, valid := parseToolCalls(tc.xml, tools)
			var wire struct {
				Calls []struct {
					Name      string
					Arguments struct{ Change *struct{ Text string } }
				}
			}
			jsonValid := json.Unmarshal([]byte(tc.json), &wire) == nil && len(wire.Calls) == 3
			for _, c := range wire.Calls {
				jsonValid = jsonValid && c.Name == "edit" && c.Arguments.Change != nil
			}
			xmlDecision, jsonDecision := offlineDecision(tc.prefix, valid), offlineDecision(tc.prefix, jsonValid)
			if xmlDecision != tc.decision || jsonDecision != tc.decision {
				t.Fatalf("XML=%s JSON=%s", xmlDecision, jsonDecision)
			}
			t.Logf("current: prompts=%d status=%d calls=%d; candidate XML=%s JSON=%s", n, status, len(calls), xmlDecision, jsonDecision)
		})
	}
}

// Compare proposed corrections against an independent ground truth. A
// syntactically valid replacement alone does not establish equivalent intent.
func TestProtocolCorrectionEvidence(t *testing.T) {
	const first = `<invoke name="edit"><parameter name="change">{"text":"one"}</parameter></invoke>`
	second := strings.Replace(first, "one", "two", 1)
	third := strings.Replace(first, "one", "three", 1)
	batch := func(body string) string { return "<function_calls>" + body + "</function_calls>" }
	good := batch(first + second + third)
	broken := batch(first + strings.TrimSuffix(second, "</invoke>") + third)
	tools := []json.RawMessage{json.RawMessage(typedEditTool)}
	for _, tc := range []struct {
		name, source, correction string
		match                    bool
	}{
		{"boundary only", broken, good, true},
		{"boundary after progress", "Checking.\n" + broken, good, true},
		{"changed value", broken, strings.Replace(good, "two", "new", 1), false},
		{"added action", broken, batch(first + second + third + first), false},
		{"missing action", broken, batch(first + third), false},
		{"reordered", broken, batch(second + first + third), false},
		{"renamed argument", strings.Replace(broken, `name="change"`, `name="other"`, 1), good, false},
		{"truncated", broken[:len(broken)-25], good, false},
		{"transcript", broken + echoSuffix, good, false},
		{"quoted", "Example:\n" + broken, good, false},
		{"code", "```xml\n" + broken + "\n```", good, false},
		{"duplicate", batch(first + strings.TrimSuffix(first, "</invoke>") + third), batch(first + first + third), false},
		{"still malformed", broken, broken, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := offlineBoundaryEvidence(tc.source, tc.correction, tools); got != tc.match {
				t.Fatalf("boundary evidence=%t want %t", got, tc.match)
			}
		})
	}
}

// Test-only oracle for one missing end tag. Work backwards from a strictly
// valid correction: removing ONE structural close must reproduce the original
// bytes exactly. No inferred parameter values, new actions or execution.
func offlineBoundaryEvidence(source, correction string, tools []json.RawMessage) bool {
	i := acpToolBoundary(source)
	if i < 0 || strings.Contains(source[:i], "--- message") || strings.Contains(source[:i], "<USER_REQUEST>") {
		return false
	}
	frame := source[i:]
	if !strings.HasPrefix(correction, "<function_calls>") || !strings.HasSuffix(correction, "</function_calls>") || len(correction) != len(frame)+len("</invoke>") {
		return false
	}
	calls, ok := parseToolCalls(correction, tools)
	if !ok || duplicateRepairCalls(calls) || acpSchemaRejection(calls, tools) != "" {
		return false
	}
	// Walk the original correction rather than searching inside argument text.
	rest := strings.TrimPrefix(correction, "<function_calls>")
	matched := false
	for n := range calls {
		rest = strings.TrimSpace(rest)
		m := invokePattern.FindStringSubmatch(rest)
		if m == nil || m[1] != calls[n].Function.Name {
			return false
		}
		rest = strings.TrimSpace(rest[len(m[0]):])
		for {
			p := parameterPattern.FindString(rest)
			if p == "" {
				break
			}
			value, tail, closed := strings.Cut(rest[len(p):], "</parameter>")
			if !closed || strings.Contains(value, "<invoke") || strings.Contains(value, "</invoke>") {
				return false
			}
			rest = strings.TrimSpace(tail)
		}
		pos := len(correction) - len(rest)
		var closed bool
		rest, closed = strings.CutPrefix(rest, "</invoke>")
		if !closed {
			return false
		}
		if n+1 < len(calls) && strings.HasPrefix(frame, correction[:pos]) && frame[pos:] == rest {
			matched = true
		}
	}
	return matched && strings.TrimSpace(rest) == "</function_calls>"
}

// A policy model only. Repair means requesting clarification, NOT accepting
// its result. Matching a correction safely is a separate, unresolved problem.
func offlineDecision(prefix string, valid bool) string {
	if strings.HasSuffix(strings.TrimSpace(prefix), ":") {
		return "literal"
	}
	if !valid {
		return "repair"
	}
	if prefix != "" {
		return "confirm"
	}
	return "valid"
}
