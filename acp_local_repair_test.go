package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

const badJSX = `<function_calls><invoke name="edit"><parameter name="change">{"text":"A{" "}B{" "}C"}</parameter></invoke></function_calls>`
const goodJSX = `<function_calls><invoke name="edit"><parameter name="change">{"text":"A{\" \"}B{\" \"}C"}</parameter></invoke></function_calls>`

func TestACPLocalRepair(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "nonstream", true: "stream"}[stream], func(t *testing.T) {
			useTempModelCache(t)
			bad, _ := json.Marshal(badJSX)
			t.Setenv("ACP_TEST_REPLY_JSON", string(bad))
			t.Setenv("ACP_REPAIR_JSON", `"not a correction"`)
			cfg, _, _, path := setupFakeACP(t)
			parsed, err := parsePluginConfig([]byte("acp_repair_jsx_spaces: true"))
			if err != nil {
				t.Fatal(err)
			}
			parsed.AccountHome = t.TempDir()
			parsed.BinaryPath = cfg.BinaryPath
			parsed.Mode = cfg.Mode
			parsed.Workdir = cfg.Workdir
			cfg = parsed
			signInAccount(t, cfg.AccountHome, "acp@example.com")
			req := rpcExecutorRequest{StreamID: "repair", Payload: []byte(`{"messages":[{"role":"user","content":"edit"}],"tools":[` + typedEditTool + `]}`)}
			opts := agyOptions{HasTools: true}
			if stream {
				prev, closeFn := chatStreamEmitChunk, chatStreamClose
				defer func() { chatStreamEmitChunk, chatStreamClose = prev, closeFn }()
				var out strings.Builder
				chatStreamEmitChunk = func(_ string, b []byte) error { out.Write(b); return nil }
				chatStreamClose = func(_ string, e error) {
					if e != nil {
						t.Error(e)
					}
				}
				executeStreamACP(req, cfg, opts)
				if !strings.Contains(out.String(), `"arguments"`) || strings.Contains(out.String(), "<invoke") {
					t.Error("expected parsed call only")
				}
			} else {
				r, _, err := executeNonStreamACP(req, cfg, opts)
				if err != nil || r.Response != goodJSX {
					t.Errorf("expected exact correction, got error %v", err)
				}
			}
			raw, err := os.ReadFile(path)
			if err != nil || strings.Count(string(raw), "\n") != 1 {
				t.Error("expected exactly one generation")
			}
		})
	}
}

func TestJSXRepairBoundaries(t *testing.T) {
	tools := []json.RawMessage{json.RawMessage(typedEditTool)}
	for _, unsafe := range []string{goodJSX, malformedEditCall, strings.Replace(badJSX, "change", "unknown", 1), strings.Replace(badJSX, "</parameter>", "", 1), strings.Replace(badJSX, "</invoke>", `<parameter name="change">{}</parameter></invoke>`, 1), badJSX + " extra", strings.Replace(badJSX, "C\"}", "C\",}", 1)} {
		if _, n := repairJSXReply(unsafe, tools); n != 0 {
			t.Fatal("unsafe or unnecessary repair")
		}
	}
	array := []json.RawMessage{json.RawMessage(strings.Replace(typedEditTool, "object", "array", 1))}
	msg := `<function_calls><invoke name="edit"><parameter name="change">[{"text":"x{\" \"}y{" "}z"}]</parameter></invoke></function_calls>`
	fixed, n := repairJSXReply(msg, array)
	if n != 1 || fixed != strings.Replace(msg, `{" "}`, `{\" \"}`, 1) {
		t.Fatal("mixed escaping")
	}
	if _, n := repairJSXReply(msg, tools); n != 0 {
		t.Fatal("wrong container")
	}
}

func TestJSXRepairOptIn(t *testing.T) {
	if defaultConfig().ACPRepairJSXSpaces {
		t.Fatal("local rewriting enabled by default")
	}
	if _, err := parsePluginConfig([]byte("acp_repair_jsx_spaces: sometimes")); err == nil {
		t.Fatal("accepted invalid toggle")
	}
}
