package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestACPVideoOptIn(t *testing.T) {
	if _, err := parsePluginConfig([]byte("acp_video_enabled: sometimes\n")); err == nil {
		t.Fatal("expected invalid boolean to fail")
	}
	for _, tc := range []struct {
		name, config, conversation string
		want                       bool
	}{
		{"default", "mode: acp", "", false},
		{"disabled", "mode: acp\nacp_video_enabled: false", "", false},
		{"enabled", "mode: acp\nacp_video_enabled: true", "", true},
		{"print", "mode: print\nacp_video_enabled: true", "", false},
		{"resume", "mode: acp\nacp_video_enabled: true", "native-id", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := parsePluginConfig([]byte(tc.config + "\n"))
			if err != nil {
				t.Fatal(err)
			}
			if useACP(cfg, agyOptions{HasVideo: true, ConversationID: tc.conversation}) != tc.want {
				t.Fatal("unexpected video routing")
			}
		})
	}
}

func TestACPVideoResourceLinks(t *testing.T) {
	for _, block := range []string{`{"type":"video_url","video_url":{"url":"data:video/mp4;base64,AAAAHGZ0eXBpc29t"}}`, `{"type":"input_video","input_video":{"data":"AAAAHGZ0eXBpc29t"}}`} {
		cfg, err := parsePluginConfig([]byte("mode: acp\nacp_video_enabled: true\n"))
		if err != nil {
			t.Fatal(err)
		}
		cfg.Workdir = t.TempDir()
		payload := []byte(`{"messages":[{"role":"user","content":[` + block + `]}]}`)
		opts, _ := parseExecutionOptions(rpcExecutorRequest{Payload: payload}, cfg)
		if !opts.HasVideo || !useACP(cfg, opts) {
			t.Fatal("expected ACP video")
		}
		req, err := decodeChatRequest(payload)
		if err != nil {
			t.Fatal(err)
		}
		plan := &acpPlan{cfg: cfg, opts: opts, chatReq: req}
		blocks, refs, err := buildACPBlocks(plan)
		defer releaseMediaRefs(refs)
		if err != nil {
			t.Fatal(err)
		}
		plan.messages = append([]chatMessage{{Role: "assistant", Content: json.RawMessage(`"Ready"`)}}, req.Messages...)
		defer plan.releaseMedia()
		if err := plan.planFollowUp(&acpConv{}, 0, ""); err != nil {
			t.Fatal(err)
		}
		for _, turn := range [][]acpPromptBlock{blocks, plan.follow} {
			paths := mediaPathsFromBlocks(turn)
			if len(paths) != 1 || turn[1]["mimeType"] != "video/mp4" {
				t.Fatal("missing staged video link")
			}
			text, _ := turn[0]["text"].(string)
			if !strings.Contains(text, bridgeReadPolicyMedia) || !strings.Contains(text, "ContentLayers") {
				t.Fatal("missing scoped video read instructions")
			}
		}
	}
}
