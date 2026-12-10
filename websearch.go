package main

import (
	"encoding/json"
	"strings"
)

// geminiSearchToolKeys are the Gemini built-in tool keys that ask for Google Search
// grounding, in both REST (camelCase) and SDK (snake_case) spellings.
var geminiSearchToolKeys = []string{"googleSearch", "google_search", "googleSearchRetrieval", "google_search_retrieval"}

// decodeExecutorChatRequest decodes the chat-completions payload and records whether the
// client asked for web search. CLIProxyAPI drops built-in search tools when it translates
// a request to chat-completions, so the flag is read from the untranslated request.
// With stripMeta (strip_client_metadata), transport header lines are dropped from system
// and developer messages here, so print, acp and count_tokens all see the same messages.
func decodeExecutorChatRequest(req rpcExecutorRequest, stripMeta bool) (chatCompletionRequest, error) {
	chatReq, err := decodeChatRequest(req.Payload)
	if err != nil {
		return chatReq, err
	}
	if stripMeta {
		stripClientMetadata(chatReq.Messages)
	}
	chatReq.WebSearch = requestsWebSearch(req.OriginalRequest)
	return chatReq, nil
}

// requestsWebSearch reports whether a request body declares a built-in web search tool:
// Gemini Google Search, directly or inside the {"request": {...}} envelope that Gemini CLI
// clients send, or an OpenAI Responses or Anthropic Messages web_search tool.
func requestsWebSearch(raw []byte) bool {
	var body struct {
		Tools   json.RawMessage `json:"tools"`
		Request *struct {
			Tools json.RawMessage `json:"tools"`
		} `json:"request"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return false
	}
	if declaresWebSearch(body.Tools) {
		return true
	}
	return body.Request != nil && declaresWebSearch(body.Request.Tools)
}

func declaresWebSearch(rawTools json.RawMessage) bool {
	var tools []map[string]json.RawMessage
	if json.Unmarshal(rawTools, &tools) != nil {
		return false
	}
	for _, tool := range tools {
		for _, key := range geminiSearchToolKeys {
			if value, ok := tool[key]; ok && string(value) != "null" {
				return true
			}
		}
		if isWebSearchToolType(tool["type"]) {
			return true
		}
	}
	return false
}

// isWebSearchToolType matches OpenAI Responses (web_search, web_search_preview and their
// dated variants) and Anthropic Messages (web_search_20250305 and later) search tools.
func isWebSearchToolType(rawType json.RawMessage) bool {
	var toolType string
	if json.Unmarshal(rawType, &toolType) != nil {
		return false
	}
	return toolType == "web_search" || strings.HasPrefix(toolType, "web_search_")
}
