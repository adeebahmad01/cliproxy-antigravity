package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func TestReplanCandidateTurnMarkers(t *testing.T) {
	const open = "<function_calls>"
	const closeTag = "</function_calls>"
	for _, tc := range []struct {
		name  string
		frame string
		want  bool
	}{
		{"marker in parameter value", open + `<invoke name="edit"><parameter name="change">{"text":"<USER_REQUEST>\n--- message role=user ---"}</parameter></invoke>` + closeTag, true},
		{"marker after consumed close", open + `<invoke name="edit"><parameter name="change">const x = "</parameter>"; <USER_REQUEST></parameter></invoke>` + closeTag, false},
		{"marker after closed parameter", open + `<invoke name="edit"><parameter name="change">{"text":"draft"}</parameter><USER_REQUEST>\n--- message role=user ---\n</USER_REQUEST><parameter name="unused">x</parameter></invoke>` + closeTag, false},
		{"marker after frame", open + `<invoke name="read_file"><parameter name="path">a.go</parameter></invoke>` + closeTag + echoSuffix, false},
		{"marker inside wrapper after invoke", open + `<invoke name="read_file"><parameter name="path">a.go</parameter></invoke>` + echoSuffix + closeTag, false},
		{"marker not shielded by damaged tag name", open + `<invoke name="edit"><parameter_name>x</parameter_name><USER_REQUEST>next</USER_REQUEST></invoke>` + closeTag, false},
		{"marker in unclosed parameter", open + `<invoke name="edit"><parameter name="change"><USER_REQUEST>next</USER_REQUEST></invoke>` + closeTag, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isReplanCandidate(tc.frame); got != tc.want {
				t.Fatalf("isReplanCandidate = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestMixedReplan(t *testing.T) {
	const webSearchTool = `{"type":"function","function":{"name":"web_search","parameters":{"properties":{"query":{"type":"string"},"limit":{"type":"integer"}},"required":["query"]}}}`
	const read = `<invoke name="read_file"><parameter name="path">sample.go</parameter></invoke>`
	const bad = `<invoke name="read_file"><parameter>bad.go</parameter></invoke>`
	const write = `<invoke name="edit"><parameter name="change">{"text":"new"}</parameter></invoke>`
	const open = "<function_calls>"
	const closeTag = "</function_calls>"
	const broken = open + read + bad + closeTag
	const outside = open + read + closeTag + bad
	const single = open + read + closeTag
	const search = open + `<invoke name="web_search"><limit>5</limit><parameter name="query">latest</parameter></invoke>` + closeTag
	const searchReply = open + `<invoke name="web_search"><parameter name="query">latest</parameter><parameter name="limit">5</parameter></invoke>` + closeTag
	const malformed = open + `<invoke_name>edit</invoke_name><parameter name="change">bad.go</parameter><invoke_calls><invoke></invoke></invoke_calls>` + closeTag
	const missing = open + `<invoke name="read_file"></invoke>` + closeTag
	const callOne = open + `<invoke name="edit"><parameter name="change">{"text":"new"}</parameter><content>bad</content></invoke>` + closeTag
	const callOneUnclosed = open + `<invoke name="edit"><parameter name="change">{"text":"new"}</parameter><content>bad</content></invoke>`
	// Editing a file that defines protocol markup puts transcript-looking tags
	// inside the argument value, including a literal closing parameter tag.
	const markerEdit = open + `<invoke name="edit"><parameter name="change">{"text":"<USER_REQUEST>\n--- message role=user ---\n</parameter>\n<ADDITIONAL_METADATA>ok"}</parameter></invoke>` + closeTag
	const fence = "```tool_calls\n" + bad + "\n```"
	pair := open + read + strings.Replace(read, "sample.go", "other.go", 1) + closeTag
	progress := "Retrying now.\n" + malformed
	batch := open
	for i := 1; i <= 7; i++ {
		batch += strings.Replace(write, "new", fmt.Sprintf("discard%d", i), 1)
	}
	unclosed := batch + `<invoke name="edit"><parameter name="change">{</invoke>` + closeTag
	large := open
	for i := 1; i <= 12; i++ {
		large += strings.Replace(write, "new", fmt.Sprintf("large%d", i), 1)
	}
	large += `<invoke name="edit"><parameter name="change">{</invoke>` + closeTag
	badTag := batch + strings.Replace(write, "</invoke>", "<content>bad</content></invoke>", 1) + closeTag
	nested := batch + `<invoke name="edit">` + write + closeTag
	intermediate := map[string][]string{
		"large write batch":      {large},
		"leading repeated":       {unclosed, badTag, badTag, badTag, nested},
		"leading repeated stop":  {unclosed, badTag, badTag, badTag, nested},
		"leading eighth":         {unclosed, badTag},
		"leading unsafe":         {unclosed, badTag},
		"leading stop":           {unclosed, badTag},
		"leading transcript":     {unclosed, badTag + echoSuffix},
		"progress retry":         {progress},
		"missing required retry": {missing},
		"wrong type retry":       {strings.Replace(single, "</invoke>", `<parameter name="start_line">true</parameter></invoke>`, 1)},
		"fenced progress retry":  {"Retrying now.\r\n" + strings.ReplaceAll(fence, "\n", "\r\n")},
		"valid wrapped progress": {"Retrying now.\n" + strings.Replace(single, "sample.go", "other.go", 1)},
		"multiple reads retry":   {pair},
		"fenced retry":           {fence},
		"consecutive faults":     {progress, missing, pair, fence},
		"unsafe after retry":     {missing, open + read + write + closeTag},
		"duplicate after retry":  {fence, open + read + read + closeTag},
		"quoted retry":           {"Example:\n" + malformed},
		"fenced transcript":      {fence + echoSuffix},
		"progress transcript":    {"--- message role=tool ---\n" + malformed},
		"already sent in pair":   {pair},
	}
	for _, tc := range []struct {
		name, source, reply string
		prompts             int
		success             bool
	}{
		{"leading repeated", unclosed, single, 7, true},
		{"leading repeated stop", unclosed, "STOP", 7, false},
		{"leading eighth", unclosed, single, 4, true},
		{"leading unsafe", unclosed, open + write + closeTag, 4, false},
		{"leading stop", unclosed, "STOP", 4, false},
		{"leading transcript", unclosed, single, 3, false},
		{"large write batch", large, single, 2, true},
		{"repeated schema", missing, single, 4, true},
		{"repeated call one", callOne, single, 4, true},
		{"repeated call one after wrapper", callOneUnclosed, single, 4, true},
		{"late native activity", broken, single, 2, true},
		{"late native web search", search, searchReply, 2, true},
		{"late native permission", broken, single, 1, false},
		{"second parameter", broken, single, 2, true},
		{"damaged inner tags", malformed, single, 2, true},
		{"unfamiliar inner tags", open + `<unknown>bad.go</unknown>` + closeTag, single, 2, true},
		{"no closing wrapper", open + `<invoke_name>bad.go`, single, 2, true},
		{"damaged replan", broken, single, 3, true},
		{"damaged replan transcript", broken, single, 2, false},
		{"damaged quoted example", open + `<unknown>bad.go</unknown>` + closeTag + " is an example.", single, 1, false},
		{"damaged then write", malformed, open + write + closeTag, 2, false},
		{"damaged transcript", malformed + echoSuffix, single, 1, false},
		{"marker in argument", markerEdit, single, 2, true},
		{"empty wrapper", open + closeTag, single, 1, false},
		{"prose wrapper", open + "bad.go" + closeTag, single, 1, false},
		{"outside wrapper", outside, single, 2, true},
		{"new inspection", broken, strings.Replace(single, "sample.go", "other.go", 1), 2, true},
		{"malformed then clean", broken, single, 3, true},
		{"duplicate", broken, open + read + read + closeTag, 2, false},
		{"unexpected write", broken, open + write + closeTag, 2, false},
		{"progress retry", broken, single, 3, true},
		{"missing required retry", broken, single, 3, true},
		{"wrong type retry", broken, single, 3, true},
		{"fenced progress retry", broken, single, 3, true},
		{"valid wrapped progress", broken, single, 3, true},
		{"multiple reads retry", broken, single, 3, true},
		{"fenced retry", broken, single, 3, true},
		{"consecutive faults", broken, single, 6, true},
		{"unsafe after retry", broken, single, 3, false},
		{"duplicate after retry", broken, single, 3, false},
		{"quoted retry", broken, single, 2, false},
		{"fenced transcript", broken, single, 2, false},
		{"progress transcript", broken, single, 2, false},
		{"already sent in pair", broken, single, 2, false},
		{"invalid required until deadline", broken, missing, 3, false},
		{"transcript", outside + echoSuffix, single, 1, false},
		{"permission", broken, single, 1, false},
		{"large permission", large, single, 1, false},
		{"disabled", broken, single, 1, false},
		{"cancel", broken, single, 1, false},
		{"already sent", broken, single, 2, false},
		{"already sent variant", broken, single, 2, false},
		{"unsupported native", broken, single, 1, false},
		{"unsupported during replan", broken, single, 2, false},
		{"stop", broken, "STOP", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTempModelCache(t)
			cfg, _, _, path := setupFakeACP(t)
			cfg.AccountHome = t.TempDir()
			signInAccount(t, cfg.AccountHome, "test@example.com")
			cfg.ACPRecoveryTimeout = 3 * time.Second
			cfg.ACPDeferStreamStart = true
			if tc.name == "invalid required until deadline" {
				cfg.ACPRecoveryTimeout = 500 * time.Millisecond
			}
			if tc.name == "consecutive faults" || strings.HasPrefix(tc.name, "leading repeated") {
				cfg.ACPRecoveryTimeout = 15 * time.Second
				// Preserve explicit multi-step recovery cases while the bounded
				// default avoids waiting on unchanged failures indefinitely.
				cfg.ToolCallRepairMaxExtended = 4
			}
			if tc.name == "large write batch" || tc.name == "large permission" || tc.name == "repeated call one" || tc.name == "repeated call one after wrapper" || tc.name == "repeated schema" {
				script := strings.Replace(fakeACPAgy, `if [ -n "$ACP_REPAIR_JSON" ] && [ -n "$first_reply_sent" ]; then`, `if false; then`, 1)
				script = strings.Replace(script, `      first_reply_sent=1`, `      first_reply_sent=1
      case "$line" in *one*next*action*) ACP_TEST_REPLY_JSON=$ACP_REPAIR_JSON ;; *) ACP_TEST_REPLY_JSON=$ACP_FRAME_0 ;; esac`, 1)
				frame := large
				if tc.name == "repeated call one" || tc.name == "repeated call one after wrapper" {
					frame = callOne
				}
				if tc.name == "repeated schema" {
					frame = missing
				}
				raw, _ := json.Marshal(frame)
				t.Setenv("ACP_FRAME_0", string(raw))
				if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0755); err != nil {
					t.Fatal(err)
				}
			} else if retries := intermediate[tc.name]; len(retries) > 0 {
				var cases strings.Builder
				cases.WriteString("case \"$round\" in\n")
				for i, frame := range retries {
					raw, _ := json.Marshal(frame)
					t.Setenv(fmt.Sprintf("ACP_FRAME_%d", i), string(raw))
					fmt.Fprintf(&cases, "%d) ACP_TEST_REPLY_JSON=$ACP_FRAME_%d ;;\n", i+1, i)
				}
				cases.WriteString("*) ACP_TEST_REPLY_JSON=$ACP_REPAIR_JSON ;;\nesac")
				script := strings.Replace(fakeACPAgy, `ACP_TEST_REPLY_JSON=$ACP_REPAIR_JSON`, `round=$((round + 1))`+"\n"+cases.String(), 1)
				if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0755); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "permission" || tc.name == "late native permission" || tc.name == "large permission" {
				t.Setenv("ACP_EMPTY_EVENT", "session/request_permission")
			}
			if tc.name == "late native activity" || tc.name == "late native web search" {
				t.Setenv("ACP_EMPTY_EVENT", "tool_call")
				script := strings.Replace(fakeACPAgy, `      if [ -n "$ACP_EMPTY_EVENT" ]; then`, `      if [ -n "$ACP_EMPTY_EVENT" ] && [ -z "$first_reply_sent" ]; then`, 1)
				if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0755); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "disabled" {
				cfg.ACPRecoveryTimeout = 0
			}
			if strings.HasPrefix(tc.name, "unsupported") {
				guard := "-z"
				if tc.name == "unsupported during replan" {
					guard = "-n"
				}
				event := `      if [ ` + guard + ` "$first_reply_sent" ]; then
        printf '{"jsonrpc":"2.0","method":"fs/read_text_file","id":901,"params":{"sessionId":"%s"}}\n' "$sid"
        IFS= read -r denied || exit 1
      fi
`
				if err := os.WriteFile(cfg.BinaryPath, []byte(strings.Replace(fakeACPAgy, "      first_reply_sent=1", event+"      first_reply_sent=1", 1)), 0755); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "malformed then clean" || strings.HasPrefix(tc.name, "damaged replan") {
				script := strings.Replace(fakeACPAgy, `ACP_TEST_REPLY_JSON=$ACP_REPAIR_JSON`, `if [ -z "$once" ]; then once=1; ACP_TEST_REPLY_JSON=$BAD; else ACP_TEST_REPLY_JSON=$ACP_REPAIR_JSON; fi`, 1)
				raw, _ := json.Marshal(open + bad + closeTag)
				if tc.name == "damaged replan" {
					raw, _ = json.Marshal(malformed)
				}
				if tc.name == "damaged replan transcript" {
					raw, _ = json.Marshal(open + bad + echoSuffix + closeTag)
				}
				t.Setenv("BAD", string(raw))
				if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0755); err != nil {
					t.Fatal(err)
				}
			}
			prefix := "Checking.\n"
			leading := strings.HasPrefix(tc.name, "leading ") || strings.HasPrefix(tc.name, "late native") || tc.name == "large write batch" || tc.name == "large permission" || tc.name == "repeated call one" || tc.name == "repeated call one after wrapper" || tc.name == "repeated schema"
			lateNative := strings.HasPrefix(tc.name, "late native") || tc.name == "large write batch"
			if leading {
				prefix = ""
			}
			first, _ := json.Marshal(prefix + tc.source)
			reply, _ := json.Marshal(tc.reply)
			t.Setenv("ACP_TEST_REPLY_JSON", string(first))
			t.Setenv("ACP_REPAIR_JSON", string(reply))
			t.Setenv("ACP_EMPTY_USAGE", "1")
			history := `{"role":"user","content":"inspect"}`
			if strings.HasPrefix(tc.name, "already sent") {
				history += `,{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"read_file","arguments":{"path":"sample.go"}}}]},{"role":"tool","tool_call_id":"a","content":"done"}`
			}
			if tc.name == "already sent variant" {
				history = strings.Replace(history, `"assistant"`, `" Assistant "`, 1)
			}
			req := rpcExecutorRequest{StreamID: "replan", Payload: []byte(`{"messages":[` + history + `],"stream_options":{"include_usage":true},"tools":[` + readFileTool + `,` + typedEditTool + `,` + webSearchTool + `]}`)}
			emit, done := chatStreamEmitChunk, chatStreamClose
			defer func() { chatStreamEmitChunk, chatStreamClose = emit, done }()
			var output strings.Builder
			var terminal error
			chatStreamEmitChunk = func(_ string, b []byte) error {
				if tc.name == "cancel" && len(b) == 0 {
					return os.ErrClosed
				}
				output.Write(b)
				return nil
			}
			chatStreamClose = func(_ string, err error) { terminal = err }
			executeStreamACP(req, cfg, agyOptions{HasTools: true})
			ids, notes := promptSessions(t, path)
			s := output.String()
			if len(ids) != tc.prompts {
				t.Fatalf("prompts %d want %d", len(ids), tc.prompts)
			}
			for i := 1; i < len(ids); i++ {
				if ids[i] != ids[0] || strings.Contains(notes[i], "one next action") != (lateNative || !leading || i >= 3) {
					t.Fatal("lost session or no replan")
				}
			}
			if tc.name == "late native web search" && !strings.Contains(notes[1], "web_search") {
				t.Fatal("replan prompt missing Hermes read-only tool")
			}
			if (tc.name == "missing required retry" || tc.name == "wrong type retry") && !strings.Contains(notes[2], "required arguments") {
				t.Fatal("schema-specific correction missing")
			}
			if tc.name == "disabled" {
				if terminal != nil || strings.Contains(s, `"tool_calls"`) || !strings.Contains(s, `"finish_reason":"stop"`) || !strings.Contains(s, "bad.go") || !strings.Contains(s, "function_calls") {
					t.Fatalf("disabled recovery should keep mixed reply as text; terminal=%v stream=%s", terminal, s)
				}
				return
			}
			if strings.Contains(s, "bad.go") || strings.Contains(s, "Retrying now.") || strings.Contains(s, "other.go") && tc.name != "new inspection" || strings.Contains(s, "function_calls") || strings.Count(s, "Checking.") != strings.Count(prefix, "Checking.") || strings.Contains(s, "discard") || strings.Contains(s, `"name":"edit"`) || strings.Contains(s, "ADDITIONAL_METADATA") || tc.name == "large write batch" && strings.Contains(s, "large") {
				t.Fatal("rejected content escaped")
			}
			if tc.success {
				if !strings.Contains(s, `"prompt_tokens":10,`) {
					t.Error("missing recovery usage")
				}
				wantTool := `"name":"read_file"`
				if tc.name == "late native web search" {
					wantTool = `"name":"web_search"`
				}
				if terminal != nil || strings.Count(s, wantTool) != 1 || !strings.Contains(s, `"finish_reason":"tool_calls"`) {
					t.Fatalf("no continuation: %v", terminal)
				}
			} else if strings.Contains(s, `"tool_calls"`) || tc.name != "cancel" && terminal == nil {
				t.Fatal("unsafe continuation")
			}
		})
	}
}
