package main

import (
	"strings"
	"testing"
)

func TestStripClientMetadataAcrossPrintACPAndCountTokens(t *testing.T) {
	payload := []byte(`{
		"model": "agy/default",
		"messages": [
			{"role": "system", "content": "You are a Claude agent.\nx-anthropic-billing-header: cc_version=1\nAnthropic-Version: 2023-06-01\nBe accurate."},
			{"role": "developer", "content": [{"type": "text", "text": "anthropic-beta: prompt-caching-2024-07-31\nFollow repo conventions."}, {"type": "input_text", "text": "anthropic-version: 2099-01-01\nInput part."}, {"text": "x-anthropic-billing-header: untyped\nUntyped part."}]},
			{"role": "user", "content": "x-anthropic-billing-header: keep me\nExplain anthropic-beta: bar."}
		]
	}`)
	req := rpcExecutorRequest{Model: "agy/default", Payload: payload}

	plain, err := decodeExecutorChatRequest(req, false)
	if err != nil {
		t.Fatal(err)
	}
	plainPrompt, err := buildChatPrompt(plain, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plainPrompt, "cc_version=1") || !strings.Contains(plainPrompt, "prompt-caching") {
		t.Fatal("default behavior must leave system/developer lines untouched")
	}

	cfg := defaultConfig()
	cfg.StripClientMetadata = true
	setConfig(cfg)
	t.Cleanup(func() { setConfig(defaultConfig()) })

	run, err := prepareAgyExecutionWithOptions(req, false, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, removed := range []string{"cc_version=1", "2023-06-01", "prompt-caching", "2099-01-01", "untyped"} {
		if strings.Contains(run.prompt, removed) {
			t.Fatalf("print prompt kept %q: %q", removed, run.prompt)
		}
	}
	for _, kept := range []string{"You are a Claude agent.", "Be accurate.", "Follow repo conventions.", "Input part.", "Untyped part.", "x-anthropic-billing-header: keep me", "Explain anthropic-beta: bar."} {
		if !strings.Contains(run.prompt, kept) {
			t.Fatalf("print prompt lost %q: %q", kept, run.prompt)
		}
	}
	if got := promptForTokenCount(req, run); got != run.prompt {
		t.Fatalf("count_tokens prompt diverged from print prompt:\nwant: %q\ngot:  %q", run.prompt, got)
	}

	plan, err := planACP(req, agyOptions{}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer plan.release()
	for _, msg := range plan.chatReq.Messages {
		if strings.Contains(string(msg.Content), "cc_version=1") || strings.Contains(string(msg.Content), "prompt-caching") {
			t.Fatalf("ACP plan kept client metadata: %s", msg.Content)
		}
	}
}
