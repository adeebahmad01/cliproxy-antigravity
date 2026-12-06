package main

import (
	"encoding/json"
	"strings"
)

// geminiOutput reports whether CLIProxyAPI asked this call for Gemini output: it does so for
// Gemini clients because the plugin declares that output format.
func geminiOutput(req rpcExecutorRequest) bool {
	return strings.EqualFold(strings.TrimSpace(req.Format), "gemini")
}

// makeExecutorCompletion renders a finished non-streaming turn in the output format of the call.
func makeExecutorCompletion(req rpcExecutorRequest, result agyResult, conversationID string) ([]byte, error) {
	declared := declaredToolNames(req.Payload)
	if !geminiOutput(req) {
		return makeChatCompletion(req.Model, declared, result)
	}
	return makeGeminiResponse(req.Model, declared, result, responseGrounding(req, conversationID))
}

// makeGeminiResponse builds the same GenerateContentResponse that CLIProxyAPI's chat-completions
// to Gemini translator would, plus groundingMetadata when the turn searched the web.
func makeGeminiResponse(requestedModel string, declared []string, result agyResult, grounding map[string]any) ([]byte, error) {
	toolCalls, isToolCall := extractToolCalls(result.Response, len(declared) > 0)
	toolCalls = normalizeToolCalls(toolCalls, declared)
	if !isToolCall && strings.TrimSpace(result.Response) == "" {
		return nil, emptyResponseError()
	}
	parts := []any{map[string]any{"text": result.Response}}
	if isToolCall {
		parts = geminiFunctionCallParts(toolCalls)
	}
	return json.Marshal(map[string]any{
		"candidates":    []any{geminiCandidate(parts, "STOP", grounding)},
		"model":         displayModel(requestedModel),
		"usageMetadata": geminiUsageMetadata(openAIUsage(result.Usage)),
	})
}

func geminiCandidate(parts []any, finishReason string, grounding map[string]any) map[string]any {
	if parts == nil {
		parts = []any{}
	}
	candidate := map[string]any{
		"content": map[string]any{"parts": parts, "role": "model"},
		"index":   0,
	}
	if finishReason != "" {
		candidate["finishReason"] = finishReason
	}
	if grounding != nil {
		candidate["groundingMetadata"] = grounding
	}
	return candidate
}

func geminiFunctionCallParts(calls []openAIToolCall) []any {
	parts := make([]any, 0, len(calls))
	for _, call := range calls {
		fc := map[string]any{"name": call.Function.Name, "args": geminiArgs(call.Function.Arguments)}
		if call.ID != "" {
			fc["id"] = call.ID
		}
		parts = append(parts, map[string]any{"functionCall": fc})
	}
	return parts
}

func geminiArgs(arguments string) json.RawMessage {
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(arguments), &obj) != nil || obj == nil {
		return json.RawMessage("{}")
	}
	return json.RawMessage(arguments)
}

func geminiFinishReason(openAIReason string) string {
	switch openAIReason {
	case "length":
		return "MAX_TOKENS"
	case "content_filter":
		return "SAFETY"
	default:
		return "STOP"
	}
}

// geminiUsageMetadata converts the usage object built by openAIUsage.
func geminiUsageMetadata(usage map[string]any) map[string]any {
	meta := map[string]any{
		"promptTokenCount":     usage["prompt_tokens"],
		"candidatesTokenCount": usage["completion_tokens"],
		"totalTokenCount":      usage["total_tokens"],
	}
	if details, ok := usage["completion_tokens_details"].(map[string]any); ok {
		meta["thoughtsTokenCount"] = details["reasoning_tokens"]
	}
	if details, ok := usage["prompt_tokens_details"].(map[string]any); ok {
		meta["cachedContentTokenCount"] = details["cached_tokens"]
	}
	return meta
}

// geminiStreamChunk encodes one chatStream event as a Gemini stream chunk. Tool calls are held
// until the finish event, which carries them with the finish reason, as the host translator does.
func (s *chatStream) geminiStreamChunk(delta map[string]any, finishReason *string, usage map[string]any) ([]byte, bool) {
	var body map[string]any
	switch {
	case usage != nil:
		body = map[string]any{"candidates": []any{}, "model": s.model, "usageMetadata": geminiUsageMetadata(usage)}
	case finishReason != nil:
		parts := geminiFunctionCallParts(s.pendingToolCalls)
		s.pendingToolCalls = nil
		grounding := responseGrounding(s.req, s.groundingConversation)
		body = map[string]any{"candidates": []any{geminiCandidate(parts, geminiFinishReason(*finishReason), grounding)}, "model": s.model}
	case delta["tool_calls"] != nil:
		calls, _ := delta["tool_calls"].([]openAIToolCall)
		s.pendingToolCalls = append(s.pendingToolCalls, calls...)
		return nil, false
	case delta["role"] != nil:
		body = map[string]any{"candidates": []any{geminiCandidate(nil, "", nil)}, "model": s.model}
	default:
		text, ok := delta["content"].(string)
		if !ok {
			return nil, false
		}
		body = map[string]any{"candidates": []any{geminiCandidate([]any{map[string]any{"text": text}}, "", nil)}, "model": s.model}
	}
	raw, err := json.Marshal(body)
	return raw, err == nil
}
