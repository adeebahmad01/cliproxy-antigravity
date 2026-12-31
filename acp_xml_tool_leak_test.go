package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func bridgeReadLeakTool() string {
	tool := strings.Replace(readFileTool, `"name":"read_file"`, `"name":"Read"`, 1)
	return strings.ReplaceAll(tool, `"path"`, `"file_path"`)
}

func bridgeReadLeakFrame() (string, string) {
	frame := `<function_calls>
<invoke name="Read">
<parameter name="file_path">/Users/mac/Projects/warung-rush/scripts/staff.gd</parameter>
</invoke>
</function_calls>`
	prefix := "Thinking\nRead scripts/musholla.gd\nRead scripts/mosque_ground.gd\n"
	return prefix, frame
}

func TestACPBridgeMetadataParser(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(bridgeReadLeakTool())}
	_, frame := bridgeReadLeakFrame()
	accepted := []string{
		frame,
		frame + `
</user_requested>`,
		frame + `
<ADDITIONAL_METADATA> ... </ADDITIONAL_METADATA>`,
		frame + `
</user_requested>
<ADDITIONAL_METADATA> ... </ADDITIONAL_METADATA>`,
	}
	for _, response := range accepted {
		calls, ok := parseToolCalls(response, tools)
		if !ok || len(calls) != 1 {
			t.Fatalf("accepted bridge frame parsed as ok=%t calls=%d: %q", ok, len(calls), response)
		}
		if calls[0].Function.Name != "Read" || calls[0].Function.Arguments != `{"file_path":"/Users/mac/Projects/warung-rush/scripts/staff.gd"}` {
			t.Fatalf("parsed call changed: %+v", calls[0])
		}
		decoded, isTool, err := decodeToolReply(response, tools)
		if err != nil || !isTool || len(decoded) != 1 {
			t.Fatalf("decoded bridge frame: calls=%d isTool=%t err=%v", len(decoded), isTool, err)
		}
	}

	for _, response := range []string{
		frame + "\ntrailing prose",
		frame + `
<invoke name="Read">`,
		frame + `
<function_calls></function_calls>`,
		frame + `
<ADDITIONAL_METADATA>incomplete`,
		frame + `
<ADDITIONAL_METADATA><invoke name="Read"></ADDITIONAL_METADATA>`,
	} {
		if calls, ok := parseToolCalls(response, tools); ok || len(calls) != 0 {
			t.Fatalf("unsafe bridge suffix accepted: calls=%d ok=%t response=%q", len(calls), ok, response)
		}
	}
}

func TestACPBridgeMetadataKeepsProtocolTextInParameter(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(bridgeReadLeakTool())}
	_, frame := bridgeReadLeakFrame()
	frame = strings.Replace(frame, "/staff.gd", `/staff<invoke name="not-a-call">.gd`, 1)
	frame += `
</user_requested>
<ADDITIONAL_METADATA> ... </ADDITIONAL_METADATA>`
	calls, ok := parseToolCalls(frame, tools)
	if !ok || len(calls) != 1 || !strings.Contains(calls[0].Function.Arguments, "not-a-call") {
		t.Fatalf("protocol-looking parameter text changed call: ok=%t calls=%+v", ok, calls)
	}
}

func TestACPBridgeMetadataStream(t *testing.T) {
	prefix, frame := bridgeReadLeakFrame()
	for _, tc := range []struct {
		name       string
		recovery   time.Duration
		confirm    string
		wantStatus int
		wantCall   bool
	}{
		{name: "confirmed", recovery: 5 * time.Second, confirm: frame, wantCall: true},
		{name: "confirmed with metadata", recovery: 5 * time.Second, confirm: frame + `
</user_requested>
<ADDITIONAL_METADATA> ... </ADDITIONAL_METADATA>`, wantCall: true},
		{name: "recovery disabled", confirm: frame, wantStatus: 422},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempModelCache(t)
			cfg, _, _, _ := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "bridge-metadata@example.com")
			cfg.ACPDeferStreamStart = true
			cfg.ACPRecoveryTimeout = tc.recovery
			first, _ := json.Marshal(prefix + frame + `
</user_requested>
<ADDITIONAL_METADATA> ... </ADDITIONAL_METADATA>`)
			confirmation, _ := json.Marshal(tc.confirm)
			t.Setenv("ACP_TEST_REPLY_JSON", string(first))
			t.Setenv("ACP_REPAIR_JSON", string(confirmation))

			var stream strings.Builder
			var terminal error
			previousEmit, previousClose := chatStreamEmitChunk, chatStreamClose
			t.Cleanup(func() { chatStreamEmitChunk, chatStreamClose = previousEmit, previousClose })
			chatStreamEmitChunk = func(_ string, raw []byte) error {
				stream.Write(raw)
				return nil
			}
			chatStreamClose = func(_ string, err error) { terminal = err }

			req := rpcExecutorRequest{
				StreamID: "bridge-metadata",
				Payload:  []byte(`{"messages":[{"role":"user","content":"inspect"}],"tools":[` + bridgeReadLeakTool() + `]}`),
			}
			executeStreamACP(req, cfg, agyOptions{HasTools: true})

			raw := stream.String()
			if strings.Contains(raw, "function_calls") || strings.Contains(raw, "<invoke") || strings.Contains(raw, "<parameter") {
				t.Fatalf("raw tool protocol leaked: %s", raw)
			}
			if tc.wantStatus != 0 {
				pe := asPluginError(terminal)
				if pe == nil || pe.HTTPStatus != tc.wantStatus || pe.Code != errorCodeRequestScoped {
					t.Fatalf("terminal error = %v, want request-scoped %d", terminal, tc.wantStatus)
				}
				return
			}
			if terminal != nil {
				t.Fatal(terminal)
			}

			var content strings.Builder
			var calls []openAIToolCall
			for _, line := range strings.Split(raw, "\n") {
				if !strings.HasPrefix(line, "data: {") {
					continue
				}
				var chunk struct {
					Choices []struct {
						Delta struct {
							Content string           `json:"content"`
							Calls   []openAIToolCall `json:"tool_calls"`
						}
					}
				}
				if err := json.Unmarshal([]byte(line[6:]), &chunk); err != nil {
					t.Fatal(err)
				}
				for _, choice := range chunk.Choices {
					content.WriteString(choice.Delta.Content)
					calls = append(calls, choice.Delta.Calls...)
				}
			}
			if content.String() != prefix || len(calls) != 1 || calls[0].Function.Name != "Read" {
				t.Fatalf("content/calls = %q/%+v, want prefix and one Read call", content.String(), calls)
			}
			if calls[0].Function.Arguments != `{"file_path":"/Users/mac/Projects/warung-rush/scripts/staff.gd"}` {
				t.Fatalf("Read arguments = %q", calls[0].Function.Arguments)
			}
		})
	}
}

func TestACPBridgeMetadataStreamRejectsUnsafeSuffixes(t *testing.T) {
	prefix, frame := bridgeReadLeakFrame()
	for _, tc := range []struct {
		name, suffix string
		leading      bool
	}{
		{name: "leading incomplete metadata", suffix: "\n<ADDITIONAL_METADATA>incomplete", leading: true},
		{name: "incomplete metadata", suffix: "\n<ADDITIONAL_METADATA>incomplete"},
		{name: "arbitrary trailing prose", suffix: "\ntrailing prose"},
		{name: "trailing invoke", suffix: `
<invoke name="Read">`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempModelCache(t)
			cfg, _, _, _ := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "bridge-unsafe@example.com")
			cfg.ACPDeferStreamStart = true
			responsePrefix := prefix
			if tc.leading {
				responsePrefix = ""
			}
			first, _ := json.Marshal(responsePrefix + frame + tc.suffix)
			t.Setenv("ACP_TEST_REPLY_JSON", string(first))

			var stream strings.Builder
			var terminal error
			previousEmit, previousClose := chatStreamEmitChunk, chatStreamClose
			t.Cleanup(func() { chatStreamEmitChunk, chatStreamClose = previousEmit, previousClose })
			chatStreamEmitChunk = func(_ string, raw []byte) error {
				stream.Write(raw)
				return nil
			}
			chatStreamClose = func(_ string, err error) { terminal = err }

			req := rpcExecutorRequest{
				StreamID: "bridge-unsafe",
				Payload:  []byte(`{"messages":[{"role":"user","content":"inspect"}],"tools":[` + bridgeReadLeakTool() + `]}`),
			}
			executeStreamACP(req, cfg, agyOptions{HasTools: true})
			pe := asPluginError(terminal)
			if pe == nil || pe.HTTPStatus != 422 || pe.Code != errorCodeRequestScoped {
				t.Fatalf("terminal error = %v, want request-scoped 422", terminal)
			}
			if strings.Contains(stream.String(), "function_calls") || strings.Contains(stream.String(), "<invoke") || strings.Contains(stream.String(), "<parameter") {
				t.Fatalf("unsafe protocol leaked: %s", stream.String())
			}
		})
	}
}

func TestACPBridgeMetadataNonStreamDoesNotLeak(t *testing.T) {
	prefix, frame := bridgeReadLeakFrame()
	useTempModelCache(t)
	cfg, _, _, _ := setupFakeACP(t)
	cfg.AccountHome = t.TempDir()
	signInAccount(t, cfg.AccountHome, "bridge-nonstream@example.com")
	first, _ := json.Marshal(prefix + frame + `
</user_requested>
<ADDITIONAL_METADATA> ... </ADDITIONAL_METADATA>`)
	t.Setenv("ACP_TEST_REPLY_JSON", string(first))
	req := rpcExecutorRequest{
		StreamID: "bridge-nonstream",
		Payload:  []byte(`{"messages":[{"role":"user","content":"inspect"}],"tools":[` + bridgeReadLeakTool() + `]}`),
	}
	result, _, err := executeNonStreamACP(req, cfg, agyOptions{HasTools: true})
	pe := asPluginError(err)
	if pe == nil || pe.HTTPStatus != 422 || pe.Code != errorCodeRequestScoped {
		t.Fatalf("non-stream error = %v, want request-scoped 422", err)
	}
	if strings.Contains(result.Response, "function_calls") || strings.Contains(result.Response, "<invoke") || strings.Contains(result.Response, "<parameter") {
		t.Fatalf("non-stream protocol leaked in result: %q", result.Response)
	}
}

func TestMismatchedParameterCloseRejectedFailClosed(t *testing.T) {
	const pairTool = `{"type":"function","function":{"name":"pair","parameters":{"properties":{"a":{"type":"string"},"b":{"type":"string"}},"required":["a"]}}}`
	tools := []json.RawMessage{json.RawMessage(readFileTool), json.RawMessage(pairTool)}
	cases := []struct {
		name  string
		frame string
	}{
		{
			name:  "string plus string mismatched close",
			frame: `<function_calls><invoke name="pair"><parameter name="a">first </end_line><parameter name="b">second</parameter></invoke></function_calls>`,
		},
		{
			name:  "string plus integer mismatched close",
			frame: `<function_calls><invoke name="read_file"><parameter name="path">a.go</end_line><parameter name="start_line">42</parameter></invoke></function_calls>`,
		},
		{
			name:  "own key close before declared element",
			frame: `<function_calls><invoke name="read_file"><parameter name="path">a.go</path><start_line>1</start_line><parameter name="end_line">5</parameter></invoke></function_calls>`,
		},
		{
			name:  "element mismatched close before canonical param",
			frame: `<function_calls><invoke name="read_file"><parameter name="path">a.go</parameter><start_line>1</end_line><parameter name="end_line">5</parameter></invoke></function_calls>`,
		},
		{
			name:  "mismatched close before bare parameter",
			frame: `<function_calls><invoke name="pair"><parameter name="a">first</end_line><parameter>second</parameter></invoke></function_calls>`,
		},
		{
			name:  "wrong case element tag",
			frame: `<function_calls><invoke name="read_file"><parameter name="path">a.go</parameter><Start_line>1</Start_line></invoke></function_calls>`,
		},
		{
			name:  "bare parameter tag",
			frame: `<function_calls><invoke name="read_file"><parameter>a.go</parameter></invoke></function_calls>`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var reason string
			calls, isTool, err := decodeToolReplyReason(tc.frame, tools, &reason)
			if err == nil || isTool || len(calls) != 0 {
				t.Fatalf("frame dispatched: isTool=%t calls=%+v err=%v", isTool, calls, err)
			}
			if reason != "invalid_parameter_tag" {
				t.Fatalf("reason = %q, want invalid_parameter_tag", reason)
			}
			if fixed, n := repairParameterTags(tc.frame, tools); n != 0 {
				t.Fatalf("repairParameterTags unexpectedly repaired n=%d fixed=%q", n, fixed)
			}
			if got := checkedInvokeBatch(tc.frame, tools, false); len(got) != 0 {
				t.Fatalf("checkedInvokeBatch accepted %+v", got)
			}
		})
	}
}

func TestMismatchedParameterCloseNonStreamAndStream(t *testing.T) {
	const frame = `<function_calls><invoke name="read_file"><parameter name="path">a.go</end_line><parameter name="start_line">42</parameter></invoke></function_calls>`
	for _, stream := range []bool{false, true} {
		name := "nonstream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			useTempModelCache(t)
			cfg, _, _, _ := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "mismatch@example.com")
			cfg.ACPRepairParameterTags = true
			cfg.ToolCallRepairAttempts = 0
			cfg.ACPDeferStreamStart = true
			rawReply, _ := json.Marshal(frame)
			t.Setenv("ACP_TEST_REPLY_JSON", string(rawReply))
			req := rpcExecutorRequest{
				StreamID: "mismatch-" + name,
				Payload:  []byte(`{"messages":[{"role":"user","content":"inspect"}],"tools":[` + readFileTool + `]}`),
			}
			if !stream {
				res, _, err := executeNonStreamACP(req, cfg, agyOptions{HasTools: true})
				pe := asPluginError(err)
				if pe == nil || pe.HTTPStatus != 422 {
					t.Fatalf("non-stream err = %v, want 422", err)
				}
				if strings.Contains(res.Response, "function_calls") || strings.Contains(res.Response, "<parameter") || strings.Contains(res.Response, "end_line") {
					t.Fatalf("non-stream leaked XML: %q", res.Response)
				}
				return
			}
			var out strings.Builder
			var terminal error
			prevEmit, prevClose := chatStreamEmitChunk, chatStreamClose
			t.Cleanup(func() { chatStreamEmitChunk, chatStreamClose = prevEmit, prevClose })
			chatStreamEmitChunk = func(_ string, chunk []byte) error { out.Write(chunk); return nil }
			chatStreamClose = func(_ string, err error) { terminal = err }
			executeStreamACP(req, cfg, agyOptions{HasTools: true})
			pe := asPluginError(terminal)
			if pe == nil || pe.HTTPStatus != 422 {
				t.Fatalf("stream err = %v, want 422", terminal)
			}
			if strings.Contains(out.String(), `"tool_calls"`) || strings.Contains(out.String(), "function_calls") || strings.Contains(out.String(), "<parameter") {
				t.Fatalf("stream leaked tool call or XML: %s", out.String())
			}
		})
	}
}

func TestACPAmbiguousBoundaryDoesNotLeak(t *testing.T) {
	cases := []struct {
		name  string
		reply string
	}{
		{
			name:  "colon prefix truncated invoke",
			reply: "Result:\n<invoke name=\"Read\"><parameter name=\"file_path\">a.go</parameter>",
		},
		{
			name:  "unclosed backtick before wrapper",
			reply: "Checking `module\n<function_calls><invoke name=\"Read\"><parameter name=\"file_path\">a.go</parameter></invoke></function_calls>",
		},
	}
	for _, tc := range cases {
		if got := acpToolBoundary(tc.reply); got != ambiguousACPBoundary {
			t.Fatalf("%s: acpToolBoundary = %d, want ambiguousACPBoundary (%d)", tc.name, got, ambiguousACPBoundary)
		}
		for _, stream := range []bool{false, true} {
			mode := "nonstream"
			if stream {
				mode = "stream"
			}
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				useTempModelCache(t)
				cfg, _, _, _ := setupFakeACP(t)
				cfg.AccountHome = t.TempDir()
				signInAccount(t, cfg.AccountHome, "ambig@example.com")
				cfg.ACPDeferStreamStart = true
				rawReply, _ := json.Marshal(tc.reply)
				t.Setenv("ACP_TEST_REPLY_JSON", string(rawReply))
				req := rpcExecutorRequest{
					StreamID: "ambig-" + mode,
					Payload:  []byte(`{"messages":[{"role":"user","content":"inspect"}],"tools":[` + bridgeReadLeakTool() + `]}`),
				}
				if !stream {
					res, _, err := executeNonStreamACP(req, cfg, agyOptions{HasTools: true})
					pe := asPluginError(err)
					if pe == nil || pe.HTTPStatus != 422 || pe.Code != errorCodeRequestScoped {
						t.Fatalf("non-stream err = %v, want request-scoped 422", err)
					}
					if strings.Contains(res.Response, "function_calls") || strings.Contains(res.Response, "<invoke") || strings.Contains(res.Response, "<parameter") {
						t.Fatalf("non-stream leaked XML: %q", res.Response)
					}
					return
				}
				var out strings.Builder
				var terminal error
				prevEmit, prevClose := chatStreamEmitChunk, chatStreamClose
				t.Cleanup(func() { chatStreamEmitChunk, chatStreamClose = prevEmit, prevClose })
				chatStreamEmitChunk = func(_ string, chunk []byte) error { out.Write(chunk); return nil }
				chatStreamClose = func(_ string, err error) { terminal = err }
				executeStreamACP(req, cfg, agyOptions{HasTools: true})
				pe := asPluginError(terminal)
				if pe == nil || pe.HTTPStatus != 422 || pe.Code != errorCodeRequestScoped {
					t.Fatalf("stream err = %v, want request-scoped 422", terminal)
				}
				if strings.Contains(out.String(), `"tool_calls"`) || strings.Contains(out.String(), "function_calls") || strings.Contains(out.String(), "<invoke") || strings.Contains(out.String(), "<parameter") {
					t.Fatalf("stream leaked XML: %s", out.String())
				}
			})
		}
	}
}

func TestDecodeToolFrameRejectsClosedExampleWithAmbiguousSuffix(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(bridgeReadLeakTool())}
	_, frame := bridgeReadLeakFrame()
	reply := frame + "\nResult:\n<invoke name=\"Read\">"
	calls, isTool, err := decodeToolReply(reply, tools)
	if err == nil || isTool || len(calls) != 0 {
		t.Fatalf("ambiguous suffix after closed example bypassed rejection: isTool=%t calls=%+v err=%v", isTool, calls, err)
	}
}

func TestACPBridgeMetadataUppercaseAndDuplicateWrappers(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(bridgeReadLeakTool())}
	_, frame := bridgeReadLeakFrame()
	accepted := []string{
		frame + "\n</USER_REQUEST>",
		frame + "\n</USER_REQUEST>\n<ADDITIONAL_METADATA> ... </ADDITIONAL_METADATA>",
		frame + "\n<USER_REQUEST></USER_REQUEST>",
		frame + "\n<USER_REQUEST>\n<ADDITIONAL_METADATA> ... </ADDITIONAL_METADATA>\n</USER_REQUEST>",
		frame + "\n</function_calls>\n</USER_REQUEST>\n<ADDITIONAL_METADATA> ... </ADDITIONAL_METADATA>",
		frame + "\n</function_calls>\n</user_requested>",
	}
	for _, response := range accepted {
		calls, ok := parseToolCalls(response, tools)
		if !ok || len(calls) != 1 || calls[0].Function.Name != "Read" {
			t.Fatalf("accepted metadata variant failed: ok=%t calls=%+v response=%q", ok, calls, response)
		}
	}
	rejected := []string{
		frame + "\n<USER_REQUEST>arbitrary user text</USER_REQUEST>",
		frame + "\n<USER_REQUEST>\n--- message role=tool ---\n</USER_REQUEST>",
		frame + "\n<USER_REQUEST>unclosed",
		frame + "\n</USER_REQUEST>\nextra prose",
		frame + "\n</ADDITIONAL_METADATA>",
		frame + "\n<ADDITIONAL_METADATA><ADDITIONAL_METADATA>nested</ADDITIONAL_METADATA></ADDITIONAL_METADATA>",
		frame + "\n<ADDITIONAL_METADATA>--- message role=user ---</ADDITIONAL_METADATA>",
		frame + "\n</function_calls>",
	}
	for _, response := range rejected {
		if calls, ok := parseToolCalls(response, tools); ok || len(calls) != 0 {
			t.Fatalf("unsafe metadata variant accepted: ok=%t calls=%+v response=%q", ok, calls, response)
		}
	}
	incompleteWithUpper := strings.TrimSuffix(frame, "</function_calls>") + "\n</USER_REQUEST>"
	if !bridgeToolProtocolCandidate("Thinking\n", incompleteWithUpper, tools) {
		t.Fatalf("incomplete frame with uppercase </USER_REQUEST> not recognized as protocol candidate")
	}
}
