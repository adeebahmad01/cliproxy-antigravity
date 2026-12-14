package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestACPAudioAttachmentGetsMediaReadPolicy(t *testing.T) {
	workdir := t.TempDir()
	// Mono PCM, 8 kHz, 16 bits, two silent samples.
	wav := []byte("RIFF\x28\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x80\x3e\x00\x00\x02\x00\x10\x00data\x04\x00\x00\x00\x00\x00\x00\x00")
	content, err := json.Marshal([]map[string]any{
		{"type": "text", "text": "Transcribe."},
		{"type": "input_audio", "input_audio": map[string]any{"data": base64.StdEncoding.EncodeToString(wav), "format": "wav"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := chatCompletionRequest{Messages: []chatMessage{{Role: "user", Content: content}}}
	t.Run("reused", func(t *testing.T) {
		cfg := defaultConfig()
		cfg.Workdir = workdir
		plan := &acpPlan{cfg: cfg, messages: []chatMessage{{Role: "assistant", Content: json.RawMessage(`"Ready"`)}, req.Messages[0]}}
		defer plan.releaseMedia()
		if err := plan.planFollowUp(&acpConv{}, 0, "Follow-up note\n"); err != nil {
			t.Fatal(err)
		}
		paths := mediaPathsFromBlocks(plan.follow)
		if len(paths) != 1 {
			t.Fatalf("got %d links", len(paths))
		}
		prompt, _ := plan.follow[0]["text"].(string)
		if !strings.Contains(prompt, bridgeReadPolicyMedia) || strings.Contains(prompt, bridgeReadPolicy) || !strings.Contains(prompt, "Follow-up note") || !strings.Contains(prompt, "Staged attachments:") || !strings.Contains(prompt, paths[0]) {
			t.Fatal("missing scoped media policy, link or note on follow-up")
		}
		got, err := os.ReadFile(paths[0])
		if err != nil || !bytes.Equal(got, wav) {
			t.Fatalf("staged WAV mismatch: %v", err)
		}
	})
	var attachments []acpPromptBlock
	prompt, err := buildChatPromptWithAttachments(req, "", workdir, false, &attachments, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer releaseAndClearAttachments(&attachments)
	paths := mediaPathsFromBlocks(attachments)
	if len(paths) != 1 {
		t.Fatalf("expected one staged audio link, got %v", attachments)
	}
	if strings.Contains(prompt, bridgeReadPolicy) {
		t.Fatalf("audio turn must not get the no-file-access policy:\n%s", prompt)
	}
	if !strings.Contains(prompt, bridgeReadPolicyMedia) || !strings.Contains(prompt, "Staged attachments:") || !strings.Contains(prompt, paths[0]) {
		t.Fatalf("audio turn must allow reading exactly the staged file:\n%s", prompt)
	}
}

func TestACPTextOnlyKeepsNoFileAccessPolicy(t *testing.T) {
	content, _ := json.Marshal("Hello")
	req := chatCompletionRequest{Messages: []chatMessage{{Role: "user", Content: content}}}
	var attachments []acpPromptBlock
	prompt, err := buildChatPromptWithAttachments(req, "", t.TempDir(), false, &attachments, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, bridgeReadPolicy) || strings.Contains(prompt, "Staged attachments:") {
		t.Fatalf("text turn must keep the strict policy:\n%s", prompt)
	}
}
