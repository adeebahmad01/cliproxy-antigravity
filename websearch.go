package main

import (
	"encoding/json"
	"net/http"
	"strings"
)

// geminiSearchToolKeys are the Gemini built-in tool keys that ask for Google Search
// grounding, in both REST (camelCase) and SDK (snake_case) spellings.
var geminiSearchToolKeys = []string{"googleSearch", "google_search", "googleSearchRetrieval", "google_search_retrieval"}

func decodeExecutorChatRequest(req rpcExecutorRequest, stripMeta bool) (chatCompletionRequest, error) {
	chatReq, err := decodeChatRequest(req.Payload)
	if err != nil {
		return chatReq, err
	}
	if stripMeta {
		stripClientMetadata(chatReq.Messages)
	}
	chatReq.WebSearch = req.webSearch
	return chatReq, nil
}

// CLIProxyAPI drops built-in tools during translation, so check the original request.
func requestsWebSearch(raw []byte) (bool, error) {
	type searchFields struct {
		Tools      []map[string]json.RawMessage `json:"tools"`
		ToolChoice any                          `json:"tool_choice"`
	}
	var body struct {
		searchFields
		Request searchFields `json:"request"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return false, nil
	}
	disabled := toolsDisabled(body.ToolChoice) || toolsDisabled(body.Request.ToolChoice)
	enabled := false
	for _, tool := range append(body.Tools, body.Request.Tools...) {
		for _, key := range geminiSearchToolKeys {
			if value, ok := tool[key]; ok && string(value) != "null" {
				enabled = true
			}
		}
		var kind string
		if disabled || json.Unmarshal(tool["type"], &kind) != nil {
			continue
		}
		if kind != "web_search" && !strings.HasPrefix(kind, "web_search_") {
			continue
		}
		if field := unsupportedSearchLimit(tool); field != "" {
			return false, pError(errorCodeRequestScoped, "agy web search cannot enforce "+field, http.StatusBadRequest)
		}
		enabled = true
	}
	return enabled, nil
}

func toolsDisabled(choice any) bool {
	if obj, ok := choice.(map[string]any); ok {
		choice = obj["type"]
	}
	return choice == "none"
}

func unsupportedSearchLimit(tool map[string]json.RawMessage) string {
	for _, field := range []string{"allowed_domains", "blocked_domains", "max_uses"} {
		if value, ok := tool[field]; ok && string(value) != "null" {
			return field
		}
	}
	var filters map[string]json.RawMessage
	if raw, ok := tool["filters"]; ok && json.Unmarshal(raw, &filters) != nil {
		return "filters"
	}
	for _, field := range []string{"allowed_domains", "blocked_domains"} {
		if value, ok := filters[field]; ok && string(value) != "null" {
			return "filters." + field
		}
	}
	return ""
}
