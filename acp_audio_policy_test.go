package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func audioPolicyFixture(t *testing.T) (chatCompletionRequest, []byte) {
	t.Helper()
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
	return req, wav
}

func TestACPAudioAttachmentGetsMediaReadPolicy(t *testing.T) {
	workdir := t.TempDir()
	req, wav := audioPolicyFixture(t)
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

func TestACPOversizedHandoffPolicy(t *testing.T) {
	for _, tc := range []struct {
		name          string
		reused, audio bool
	}{
		{"initial/audio", false, true}, {"reused/audio", true, true},
		{"initial/text", false, false}, {"reused/text", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.Workdir = t.TempDir()
			cfg.MaxPromptBytes = 1
			cfg.MaxPromptAction = promptActionStage
			req, _ := audioPolicyFixture(t)
			if !tc.audio {
				req.Messages[0].Content = json.RawMessage(`"Hello"`)
			}
			p := &acpPlan{cfg: cfg, chatReq: req}
			defer p.release()
			var blocks []acpPromptBlock
			var err error
			if tc.reused {
				p.messages = append([]chatMessage{{Role: "assistant", Content: json.RawMessage(`"Ready"`)}}, req.Messages...)
				err = p.planFollowUp(&acpConv{}, 0, "")
				blocks = p.follow
			} else {
				blocks, err = p.ensureFull()
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(p.staged) != 1 || len(blocks) == 0 {
				t.Fatal("expected one staged prompt and a handoff")
			}
			text, _ := blocks[0]["text"].(string)
			if !strings.Contains(text, p.staged[0]) {
				t.Fatal("missing request path")
			}
			paths := mediaPathsFromBlocks(blocks)
			const heading = "Allowed attachment paths (and no others):"
			if tc.audio {
				if len(paths) != 1 || !strings.Contains(text, heading) || !strings.Contains(text, paths[0]) || !strings.Contains(text, "read only the attachments listed") || strings.Contains(text, "the one exception") || strings.Contains(text, "beyond reading that file") || strings.Contains(text, "Do not read any other file.") {
					t.Fatalf("missing or contradictory attachment scope: %s", text)
				}
			} else if len(paths) != 0 || strings.Contains(text, heading) || !strings.Contains(text, "Do not read any other file.") || !strings.Contains(text, "beyond reading that file") {
				t.Fatalf("expected request-only scope: %s", text)
			}
		})
	}
}
