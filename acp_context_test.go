package main

import "testing"

func TestACPRepairContext(t *testing.T) {
	first := agyUsage{InputTokens: 310654, CacheReadTokens: 300812, OutputTokens: 9230, TotalTokens: 319884}
	second := agyUsage{InputTokens: 320061, CacheReadTokens: 310655, OutputTokens: 6531, TotalTokens: 326592}
	last := agyUsage{InputTokens: 326798, CacheReadTokens: 319885, OutputTokens: 7724, TotalTokens: 334522}
	second.addTurn(first)
	last.addTurn(second)
	if last.InputTokens != 957513 || last.CacheReadTokens != 931352 || last.OutputTokens != 23485 {
		t.Fatalf("lost cumulative usage: %+v", last)
	}
	out := openAIUsage(last)
	if out["prompt_tokens"] != 326798 || out["completion_tokens"] != 7724 || out["total_tokens"] != 334522 || out["prompt_tokens_details"].(map[string]any)["cached_tokens"] != 319885 {
		t.Fatalf("inflated context: %v", out)
	}
}
