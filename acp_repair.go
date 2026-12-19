package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"
)

func (u *agyUsage) addTurn(next agyUsage) {
	u.InputTokens += next.InputTokens
	u.OutputTokens += next.OutputTokens
	u.ThinkingTokens += next.ThinkingTokens
	u.CacheReadTokens += next.CacheReadTokens
	u.TotalTokens += next.TotalTokens
}

// Never replay the transcript or open a fresh session. Buffer the continuation
// until we know whether it is text, a client tool call, or another failure.
func repairACPEmpty(ctx context.Context, cfg pluginConfig, opts agyOptions, result agyResult, conv *acpConv) (agyResult, *acpConv, error) {
	const note = "The previous turn ended without a reply to the client. Continue from the current state and provide the requested answer using the original response format. Do not repeat completed actions."
	for attempt := 1; attempt <= cfg.EmptyResponseRepairAttempts; attempt++ {
		if strings.TrimSpace(result.Response) != "" || !result.completion.canContinue() {
			break
		}
		if err := ctx.Err(); err != nil {
			closeConvs([]*acpConv{conv})
			if err == context.Canceled {
				return result, nil, errACPClientGone
			}
			return result, nil, classifyAgyError(err, "")
		}
		next, session, err, _ := runACPOnce(ctx, cfg, opts, []acpPromptBlock{{"type": "text", "text": note}}, func(acpUpdate) error { return nil }, nil, conv)
		next.Usage.addTurn(result.Usage)
		log.Printf("cliproxy-antigravity: ACP empty response continuation attempt=%d failed=%t empty=%t", attempt, err != nil, strings.TrimSpace(next.Response) == "")
		if err != nil {
			return next, session, err
		}
		result, conv = next, session
	}
	return result, conv, nil
}

// Keep rejected output inside its ACP session. Buffer correction turns entirely:
// neither malformed markup nor a prose apology can replace a client tool call.
func repairACPToolCall(ctx context.Context, cfg pluginConfig, opts agyOptions, tools []json.RawMessage, result agyResult, conv *acpConv) (agyResult, *acpConv, error) {
	var reason string
	_, _, rejected := decodeToolReplyReason(result.Response, tools, &reason)
	if rejected == nil {
		return result, conv, nil
	}
	if cfg.ACPRepairJSXSpaces && reason == "invalid_parameter_value" && ctx.Err() == nil {
		start := time.Now()
		if fixed, count := repairJSXReply(result.Response, tools); count > 0 {
			result.Response = fixed
			log.Printf("cliproxy-antigravity: local JSX repair parameters=%d elapsed_us=%d", count, time.Since(start).Microseconds())
			return result, conv, nil
		}
	}
	usage := result.Usage
	for attempt := 1; attempt <= cfg.ToolCallRepairAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			closeConvs([]*acpConv{conv})
			return result, nil, classifyAgyError(err, "")
		}
		note := fmt.Sprintf("Your previous client tool call was rejected (%s). No tool was executed. Return only the corrected call(s) for the same intended action, using the original function_calls wrapper and complete invoke and parameter tags. Use only declared tools and parameters, each parameter once, with values matching the declared types. Do not add actions or explanations.", reason)
		blocks := []acpPromptBlock{{"type": "text", "text": note}}
		start := time.Now()
		next, session, err, _ := runACPOnce(ctx, cfg, opts, blocks, func(acpUpdate) error { return nil }, nil, conv)
		if cfg.ACPCacheMetricsFile != "" {
			log.Printf("cliproxy-antigravity: ACP model repair attempt=%d elapsed_ms=%d failed=%t prompt_tokens=%d cached_tokens=%d output_tokens=%d", attempt, time.Since(start).Milliseconds(), err != nil, next.Usage.InputTokens, next.Usage.CacheReadTokens, next.Usage.OutputTokens)
		}
		if err != nil {
			return next, session, err
		}
		conv = session
		usage.addTurn(next.Usage)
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

type parameterFix struct {
	start, end int
	value      string
}

// Only escape an exact JSX space expression inside an existing JSON string.
// Never guess missing delimiters, change scalar types, or touch valid JSON.
func escapeJSXSpace(value string) (string, bool) {
	const raw = `{" "}`
	if !strings.Contains(value, raw) {
		return "", false
	}
	var b strings.Builder
	inside := false
	last := 0
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '\\':
			if inside {
				i++
			}
		case '"':
			inside = !inside
		case '{':
			if inside && strings.HasPrefix(value[i:], raw) {
				b.WriteString(value[last:i])
				b.WriteString(`{\" \"}`)
				i += len(raw) - 1
				last = i + 1
			}
		}
	}
	if last == 0 {
		return "", false
	}
	b.WriteString(value[last:])
	fixed := b.String()
	return fixed, json.Valid([]byte(fixed))
}

func repairJSXReply(response string, tools []json.RawMessage) (string, int) {
	text := strings.TrimSpace(response)
	for _, wrapper := range toolCallWrappers {
		body, ok := strings.CutPrefix(text, wrapper.open)
		if !ok {
			continue
		}
		body, ok = strings.CutSuffix(body, wrapper.close)
		if !ok {
			break
		}
		body = strings.TrimSpace(body)
		var fixes []parameterFix
		if calls, _ := parseInvokes(body, tools, toolNamesFromSpecs(tools), &fixes); len(calls) == 0 || len(fixes) == 0 {
			break
		}
		var b strings.Builder
		b.WriteString(wrapper.open)
		pos := 0
		for _, fix := range fixes {
			b.WriteString(body[pos:fix.start])
			b.WriteString(fix.value)
			pos = fix.end
		}
		b.WriteString(body[pos:])
		b.WriteString(wrapper.close)
		if _, valid := parseToolCalls(b.String(), tools); valid {
			return b.String(), len(fixes)
		}
	}
	return "", 0
}
