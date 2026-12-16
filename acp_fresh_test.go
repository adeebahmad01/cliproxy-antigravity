package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestFreshDeadlineOnlyForSmallText(t *testing.T) {
	cfg, err := parsePluginConfig([]byte("acp_first_response_timeout: 45s\nacp_small_prompt_timeout: 20s\n"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name         string
		size         int
		reuse, media bool
		want         time.Duration
	}{
		{"fresh", 120000, false, false, 20 * time.Second}, {"large", 120001, false, false, 45 * time.Second}, {"reuse", 100, true, false, 45 * time.Second}, {"media", 12, false, true, 45 * time.Second}, {"staged", 190000, false, false, 45 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &acpPlan{cacheMetric: "fresh"}
			if tc.reuse {
				p.cacheMetric = "lookup_reuse"
			}
			if tc.size > 180000 {
				p.stagedBytes = tc.size
			}
			blocks := []acpPromptBlock{{"type": "text", "text": strings.Repeat("x", min(tc.size, 160000))}}
			if tc.media {
				blocks = append(blocks, acpPromptBlock{"type": "image"})
			}

			if got := p.firstDeadline(cfg, blocks); got != tc.want {
				t.Errorf("deadline %s want %s", got, tc.want)
			}
		})
	}
}
func BenchmarkLargeACPLookup(b *testing.B) {
	cfg := defaultConfig()
	cfg.MaxPromptBytes = 0
	content := strings.Repeat("const x = 1;\n", 500)
	msgs := []chatMessage{}
	for i := 0; i < 110; i++ {
		raw, _ := json.Marshal(content)
		msgs = append(msgs, chatMessage{Role: "user", Content: raw})
	}
	msgs = append(msgs, chatMessage{Role: "assistant", Content: json.RawMessage(`"done"`)}, chatMessage{Role: "user", Content: json.RawMessage(`"next"`)})
	raw, _ := json.Marshal(chatCompletionRequest{Messages: msgs})
	req := rpcExecutorRequest{Payload: raw}
	opts := agyOptions{}
	key := convKey(convScope(cfg, opts), nil, msgs[:len(msgs)-1])
	conv := &acpConv{client: &acpClient{dead: make(chan struct{})}}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		putConv(key, conv)
		p, err := planACP(req, opts, cfg)
		if err != nil || p.reuse == nil {
			b.Fatal("expected reuse")
		}
		p.release()
	}
}
