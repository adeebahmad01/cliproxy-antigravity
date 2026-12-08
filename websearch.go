package main

import "encoding/json"

// geminiSearchToolKeys are the Gemini built-in tool keys that ask for Google Search
// grounding, in both REST (camelCase) and SDK (snake_case) spellings.
var geminiSearchToolKeys = []string{"googleSearch", "google_search", "googleSearchRetrieval", "google_search_retrieval"}

// decodeExecutorChatRequest decodes the chat-completions payload and records whether the
// client asked for Google Search. CLIProxyAPI drops Gemini built-in tools when it translates
// a Gemini request to chat-completions, so the flag is read from the untranslated request.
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
	chatReq.WebSearch = requestsGoogleSearch(req.OriginalRequest)
	return chatReq, nil
}

// requestsGoogleSearch reports whether a Gemini request body declares a Google Search tool,
// directly or inside the {"request": {...}} envelope that Gemini CLI clients send.
func requestsGoogleSearch(raw []byte) bool {
	var body struct {
		Tools   json.RawMessage `json:"tools"`
		Request *struct {
			Tools json.RawMessage `json:"tools"`
		} `json:"request"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return false
	}
	if declaresGoogleSearch(body.Tools) {
		return true
	}
	return body.Request != nil && declaresGoogleSearch(body.Request.Tools)
}

func declaresGoogleSearch(rawTools json.RawMessage) bool {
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
	}
	return false
}
