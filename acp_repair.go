package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
)

// Keep rejected output inside its ACP session. Buffer correction turns entirely:
// neither malformed markup nor a prose apology can replace a client tool call.
func repairACPToolCall(ctx context.Context, cfg pluginConfig, opts agyOptions, tools []json.RawMessage, result agyResult, conv *acpConv) (agyResult, *acpConv, error) {
	var reason string
	_, _, rejected := decodeToolReplyReason(result.Response, tools, &reason)
	if rejected == nil {
		return result, conv, nil
	}
	usage := result.Usage
	for attempt := 1; attempt <= cfg.ToolCallRepairAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			closeConvs([]*acpConv{conv})
			return result, nil, classifyAgyError(err, "")
		}
		note := fmt.Sprintf("Your previous client tool call was rejected (%s). No tool was executed. Return only the corrected call(s) for the same intended action, using the original function_calls wrapper and complete invoke and parameter tags. Use only declared tools and parameters, each parameter once, with values matching the declared types. Do not add actions or explanations.", reason)
		blocks := []acpPromptBlock{{"type": "text", "text": note}}
		next, session, err, _ := runACPOnce(ctx, cfg, opts, blocks, func(acpUpdate) error { return nil }, nil, conv)
		if err != nil {
			return next, session, err
		}
		conv = session
		usage.InputTokens += next.Usage.InputTokens
		usage.OutputTokens += next.Usage.OutputTokens
		usage.ThinkingTokens += next.Usage.ThinkingTokens
		usage.CacheReadTokens += next.Usage.CacheReadTokens
		usage.TotalTokens += next.Usage.TotalTokens
		reason = "expected_tool_call"
		if _, valid, _ := decodeToolReplyReason(next.Response, tools, &reason); valid {
			log.Printf("cliproxy-antigravity: repaired client tool call after %d attempt(s)", attempt)
			next.Usage = usage
			return next, conv, nil
		}
	}
	log.Printf("cliproxy-antigravity: client tool repair exhausted after %d attempt(s)", cfg.ToolCallRepairAttempts)
	closeConvs([]*acpConv{conv})
	return agyResult{ConversationID: result.ConversationID, Usage: usage}, nil, rejected
}
