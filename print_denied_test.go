package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Issue #106: a staged print turn that agy cancels after soft-denying a native
// Bash call must name the denied tool, not blame the staged file read.
func TestStagedEmptyResponseReportsDeniedNativeTool(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub is a shell script")
	}
	useTempStagingDir(t)
	bin := filepath.Join(t.TempDir(), "agy")
	script := "#!/bin/sh\ncat >/dev/null 2>&1\nprintf '%s\\n' '{\"status\":\"SUCCESS\",\"response\":\"\",\"denied_actions\":[{\"action\":\"command\",\"display_name\":\"Bash\"}]}'\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	setConfig(pluginConfig{BinaryPath: bin, MaxPromptBytes: 4096, MaxPromptAction: promptActionStage})
	t.Cleanup(func() { setConfig(defaultConfig()) })

	_, err := executeNonStream(stagedRequest(t, 8000))
	var pe *pluginError
	if !errors.As(err, &pe) || pe.Code != "empty_assistant_response" || !pe.Retryable {
		t.Fatalf("expected retryable empty_assistant_response, got %#v", err)
	}
	if !strings.Contains(pe.Message, "Bash (command)") || !strings.Contains(pe.Message, "deny_native_tools") {
		t.Fatalf("expected the denied native tool in the message, got %q", pe.Message)
	}
	if strings.Contains(pe.Message, "staged temp file") {
		t.Fatalf("must not blame the staged file read, got %q", pe.Message)
	}
}

func TestStreamEmptyResponseReportsDeniedNativeTool(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub is a shell script")
	}
	bin := filepath.Join(t.TempDir(), "agy")
	script := "#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' '{\"event\":\"result\",\"result\":{\"status\":\"SUCCESS\",\"response\":\"\",\"denied_actions\":[{\"action\":\"command\",\"display_name\":\"Bash\"}]}}'\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	prevEmit, prevClose := chatStreamEmitChunk, chatStreamClose
	t.Cleanup(func() { chatStreamEmitChunk, chatStreamClose = prevEmit, prevClose })
	chatStreamEmitChunk = func(string, []byte) error { return nil }
	var closeErr error
	chatStreamClose = func(_ string, err error) { closeErr = err }
	executeStream(rpcExecutorRequest{StreamID: "s-denied", Model: "agy/default", Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`)}, agyExecution{
		cfg:         pluginConfig{BinaryPath: bin, PrintTimeout: "3s"},
		opts:        agyOptions{OutputFormat: "stream-json"},
		prompt:      "hi",
		stagedBytes: 9000,
	})
	pe := asPluginError(closeErr)
	if pe == nil || pe.Code != "empty_assistant_response" || !strings.Contains(pe.Message, "Bash (command)") || strings.Contains(pe.Message, "staged temp file") {
		t.Fatalf("expected denied-tool diagnosis, got %#v", closeErr)
	}
}

func TestEmptyPrintResponseErrorVariants(t *testing.T) {
	cases := []struct {
		name   string
		staged int
		denied []agyDeniedAction
		want   string
		reject string
	}{
		{name: "no denial, not staged", want: "executed its own tools"},
		{name: "no denial, staged", staged: 10, want: "may have blocked reading the staged temp file"},
		{name: "read denied, staged", staged: 10, denied: []agyDeniedAction{{Action: "read_file", DisplayName: "Read"}}, want: "denied reading the staged temp file"},
		{name: "read and command denied", staged: 10, denied: []agyDeniedAction{{Action: "read_file", DisplayName: "Read"}, {Action: "command"}}, want: "native tool call command", reject: "staged temp file"},
		{name: "unstaged denial", denied: []agyDeniedAction{{Action: "write_file", DisplayName: "Write"}}, want: "Write (write_file)", reject: "staging"},
	}
	for _, tc := range cases {
		pe := asPluginError(emptyPrintResponseError(tc.staged, tc.denied))
		if pe == nil || pe.Code != "empty_assistant_response" || !strings.Contains(pe.Message, tc.want) || (tc.reject != "" && strings.Contains(pe.Message, tc.reject)) {
			t.Fatalf("%s: got %#v", tc.name, pe)
		}
	}
}

func TestAgyArgsDenyNativeTools(t *testing.T) {
	cfg := defaultConfig()
	cfg.DenyNativeTools = true
	args := strings.Join(agyArgs(cfg, agyOptions{}), " ")
	if !strings.Contains(args, `--settings {"permissions":{"deny":["command(*)","write_file(*)","mcp(*)","execute_url(*)"]}}`) {
		t.Fatalf("expected deny settings, got %s", args)
	}
	if args := strings.Join(agyArgs(cfg, agyOptions{WebSearch: true}), " "); strings.Contains(args, "execute_url") || !strings.Contains(args, "command(*)") {
		t.Fatalf("web search turns must keep URL access, got %s", args)
	}
	cfg.DangerouslySkipPermissions = true
	if args := strings.Join(agyArgs(cfg, agyOptions{}), " "); strings.Contains(args, "--settings") {
		t.Fatalf("skipped permissions need no deny list, got %s", args)
	}
	cfg = defaultConfig()
	if args := strings.Join(agyArgs(cfg, agyOptions{}), " "); strings.Contains(args, "--settings") {
		t.Fatalf("deny list must be opt-in, got %s", args)
	}
}

func TestParseDenyNativeTools(t *testing.T) {
	cfg, err := parsePluginConfig([]byte("deny_native_tools: true\n"))
	if err != nil || !cfg.DenyNativeTools {
		t.Fatalf("got %v %v", cfg.DenyNativeTools, err)
	}
	if _, err := parsePluginConfig([]byte("deny_native_tools: maybe\n")); err == nil {
		t.Fatal("expected an error for a non-boolean value")
	}
}
