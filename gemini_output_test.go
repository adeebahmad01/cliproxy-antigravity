package main

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

const testGroundingJSON = `{"groundingChunks":[{"web":{"title":"go.dev","uri":"https://vertexaisearch.cloud.google.com/grounding-api-redirect/AAA="}},{"web":{"title":"github.com","uri":"https://vertexaisearch.cloud.google.com/grounding-api-redirect/BBB=="}}],"webSearchQueries":["latest go"]}`

func testUsage() agyUsage {
	return agyUsage{InputTokens: 10, OutputTokens: 5, ThinkingTokens: 2, CacheReadTokens: 4, TotalTokens: 15}
}

const testUsageMetadataJSON = `{"cachedContentTokenCount":4,"candidatesTokenCount":5,"promptTokenCount":10,"thoughtsTokenCount":2,"totalTokenCount":15}`

func testGrounding(t *testing.T) map[string]any {
	t.Helper()
	var g map[string]any
	if err := json.Unmarshal([]byte(testGroundingJSON), &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestPluginDeclaresGeminiOutputOnly(t *testing.T) {
	caps := pluginRegistration().Capabilities
	if !reflect.DeepEqual(caps.ExecutorInputFormats, []string{"chat-completions", "openai-image"}) {
		t.Fatalf("input formats must stay chat-completions and openai-image, got %v", caps.ExecutorInputFormats)
	}
	if !reflect.DeepEqual(caps.ExecutorOutputFormats, []string{"chat-completions", "gemini", "openai-image"}) {
		t.Fatalf("output formats must include chat-completions, gemini, openai-image, got %v", caps.ExecutorOutputFormats)
	}
}

func TestGeminiOutputDetection(t *testing.T) {
	for format, want := range map[string]bool{"gemini": true, "GEMINI": true, "openai": false, "chat-completions": false, "gemini-cli": false, "": false} {
		if got := geminiOutput(rpcExecutorRequest{Format: format}); got != want {
			t.Fatalf("geminiOutput(%q) = %v, want %v", format, got, want)
		}
	}
}

func TestMakeGeminiResponseText(t *testing.T) {
	raw, err := makeGeminiResponse("agy/gemini-4-hydrogen", nil, agyResult{Response: "Go 1.27.4", Usage: testUsage()}, testGrounding(t))
	if err != nil {
		t.Fatal(err)
	}
	want := `{"candidates":[{"content":{"parts":[{"text":"Go 1.27.4"}],"role":"model"},"finishReason":"STOP","groundingMetadata":` + testGroundingJSON +
		`,"index":0}],"model":"agy/gemini-4-hydrogen","usageMetadata":` + testUsageMetadataJSON + `}`
	if string(raw) != want {
		t.Fatalf("gemini response =\n%s\nwant\n%s", raw, want)
	}
	plain, err := makeGeminiResponse("agy/gemini-4-hydrogen", nil, agyResult{Response: "hi", Usage: agyUsage{InputTokens: 3, OutputTokens: 1}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), "groundingMetadata") || !strings.Contains(string(plain), `"usageMetadata":{"candidatesTokenCount":1,"promptTokenCount":3,"totalTokenCount":4}`) {
		t.Fatalf("response without grounding must omit groundingMetadata and derive totalTokenCount, got %s", plain)
	}
}

func TestMakeGeminiResponseFunctionCall(t *testing.T) {
	result := agyResult{Response: "<function_calls>\n<invoke name=\"get_weather\">\n<parameter name=\"city\">Paris</parameter>\n</invoke>\n<invoke name=\"get_time\">\n</invoke>\n</function_calls>", Usage: testUsage()}
	tools := []json.RawMessage{
		json.RawMessage(`{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}`),
		json.RawMessage(`{"type":"function","function":{"name":"get_time","parameters":{"type":"object","properties":{}}}}`),
	}
	raw, err := makeGeminiResponse("agy/m", tools, result, nil)
	if err != nil {
		t.Fatal(err)
	}
	var resp struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					Text         *string `json:"text"`
					FunctionCall struct {
						ID   string         `json:"id"`
						Name string         `json:"name"`
						Args map[string]any `json:"args"`
					} `json:"functionCall"`
				} `json:"parts"`
			} `json:"content"`
			FinishReason string `json:"finishReason"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	parts := resp.Candidates[0].Content.Parts
	if len(parts) != 2 || resp.Candidates[0].FinishReason != "STOP" {
		t.Fatalf("tool call reply must become two functionCall parts with STOP, got %s", raw)
	}
	if parts[0].Text != nil || parts[0].FunctionCall.Name != "get_weather" || parts[0].FunctionCall.Args["city"] != "Paris" || parts[0].FunctionCall.ID == "" {
		t.Fatalf("first functionCall wrong: %s", raw)
	}
	if parts[1].FunctionCall.Name != "get_time" || parts[1].FunctionCall.Args == nil || len(parts[1].FunctionCall.Args) != 0 {
		t.Fatalf("a call without parameters must carry empty args: %s", raw)
	}
}

func TestMakeGeminiResponseRejectsEmptyReply(t *testing.T) {
	_, err := makeGeminiResponse("agy/m", nil, agyResult{Response: "  "}, nil)
	var pe *pluginError
	if !errors.As(err, &pe) || pe.Code != "empty_assistant_response" {
		t.Fatalf("an empty reply must fail like the chat-completions path, got %v", err)
	}
}

func captureStream(out *chatStream) *[]string {
	events := &[]string{}
	out.emitChunk = func(_ string, payload []byte) error {
		*events = append(*events, string(payload))
		return nil
	}
	out.closeStream = func(_ string, err error) {
		if err != nil {
			*events = append(*events, "CLOSE:"+err.Error())
			return
		}
		*events = append(*events, "CLOSE")
	}
	return events
}

func geminiStreamRequest() rpcExecutorRequest {
	return rpcExecutorRequest{
		Format:          "gemini",
		Model:           "agy/m",
		StreamID:        "s1",
		Metadata:        map[string]any{"request_path": "/v1beta/models/agy/m:streamGenerateContent"},
		OriginalRequest: []byte(`{"tools":[{"googleSearch":{}}]}`),
	}
}

func TestGeminiStreamTextWithGrounding(t *testing.T) {
	useTempStagingDir(t)
	spool, err := ensureSearchSpoolDir()
	if err != nil {
		t.Fatal(err)
	}
	turn := &searchTurn{spool: spool, started: time.Now().Add(-time.Minute), grounding: true}
	writeSpoolFixture(t, spool, "a", "conv-s", "latest go", goSearchResult, 2)
	out := newChatStream(geminiStreamRequest(), "")
	events := captureStream(out)
	out.reportSearch(turn)
	turn.setConversation("conv-s")
	stop := "stop"
	for _, step := range []struct {
		delta  map[string]any
		finish *string
		usage  map[string]any
	}{
		{map[string]any{"content": "Go "}, nil, nil},
		{map[string]any{"content": "1.27.4"}, nil, nil},
		{map[string]any{}, &stop, nil},
		{map[string]any{}, nil, openAIUsage(testUsage())},
	} {
		if err := out.emit(step.delta, step.finish, step.usage); err != nil {
			t.Fatal(err)
		}
	}
	out.finish()
	want := []string{
		`{"candidates":[{"content":{"parts":[],"role":"model"},"index":0}],"model":"agy/m"}`,
		`{"candidates":[{"content":{"parts":[{"text":"Go "}],"role":"model"},"index":0}],"model":"agy/m"}`,
		`{"candidates":[{"content":{"parts":[{"text":"1.27.4"}],"role":"model"},"index":0}],"model":"agy/m"}`,
		`{"candidates":[{"content":{"parts":[],"role":"model"},"finishReason":"STOP","groundingMetadata":` + testGroundingJSON + `,"index":0}],"model":"agy/m"}`,
		`{"candidates":[],"model":"agy/m","usageMetadata":` + testUsageMetadataJSON + `}`,
		"CLOSE",
	}
	if !reflect.DeepEqual(*events, want) {
		t.Fatalf("gemini stream =\n%s\nwant\n%s", strings.Join(*events, "\n"), strings.Join(want, "\n"))
	}
}

func TestGeminiStreamFunctionCallsLandOnFinishChunk(t *testing.T) {
	useTempStagingDir(t)
	req := geminiStreamRequest()
	req.OriginalRequest = []byte(`{"contents":[]}`)
	out := newChatStream(req, "")
	events := captureStream(out)
	calls := []openAIToolCall{{ID: "call_1", Type: "function", Function: openAIFunctionCallDesc{Name: "get_weather", Arguments: `{"city":"Paris"}`}}}
	if err := out.emit(map[string]any{"tool_calls": calls}, nil, nil); err != nil {
		t.Fatal(err)
	}
	finish := "tool_calls"
	if err := out.emit(map[string]any{}, &finish, nil); err != nil {
		t.Fatal(err)
	}
	out.finish()
	want := []string{
		`{"candidates":[{"content":{"parts":[],"role":"model"},"index":0}],"model":"agy/m"}`,
		`{"candidates":[{"content":{"parts":[{"functionCall":{"args":{"city":"Paris"},"id":"call_1","name":"get_weather"}}],"role":"model"},"finishReason":"STOP","index":0}],"model":"agy/m"}`,
		"CLOSE",
	}
	if !reflect.DeepEqual(*events, want) {
		t.Fatalf("gemini tool stream =\n%s\nwant\n%s", strings.Join(*events, "\n"), strings.Join(want, "\n"))
	}
}

func TestGeminiStreamKeepaliveIsAValidChunk(t *testing.T) {
	out := newChatStream(geminiStreamRequest(), "")
	events := captureStream(out)
	if err := out.emitKeepalive(make(chan struct{})); err != nil {
		t.Fatal(err)
	}
	if len(*events) != 2 || (*events)[1] != `{"candidates":[{"content":{"parts":[{"text":""}],"role":"model"},"index":0}],"model":"agy/m"}` {
		t.Fatalf("keepalive must be a Gemini chunk with an empty text part, got %v", *events)
	}
}

func TestOpenAIStreamKeepsSSEFraming(t *testing.T) {
	req := geminiStreamRequest()
	req.Format = "openai"
	out := newChatStream(req, "")
	events := captureStream(out)
	if err := out.emit(map[string]any{"content": "hi"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	out.finish()
	if len(*events) != 4 || !strings.HasPrefix((*events)[1], "data: {") || (*events)[2] != "data: [DONE]\n\n" {
		t.Fatalf("chat-completions output on a translated route must keep SSE framing and [DONE], got %q", *events)
	}
}

func TestGeminiStreamCarriesThoughtsAsThoughtParts(t *testing.T) {
	out := newChatStream(geminiStreamRequest(), "")
	events := captureStream(out)
	for _, delta := range []map[string]any{{"reasoning_content": "checking go.dev"}, {"reasoning_content": ""}, {"content": "Go 1.27.4"}} {
		if err := out.emit(delta, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		`{"candidates":[{"content":{"parts":[],"role":"model"},"index":0}],"model":"agy/m"}`,
		`{"candidates":[{"content":{"parts":[{"text":"checking go.dev","thought":true}],"role":"model"},"index":0}],"model":"agy/m"}`,
		`{"candidates":[{"content":{"parts":[{"text":"Go 1.27.4"}],"role":"model"},"index":0}],"model":"agy/m"}`,
	}
	if !reflect.DeepEqual(*events, want) {
		t.Fatalf("thoughts must stream as thought parts, as the host translator does:\n%s", strings.Join(*events, "\n"))
	}
}

func TestExecutorOutputCompletionFollowsFormat(t *testing.T) {
	result := agyResult{Response: "hi", Usage: agyUsage{InputTokens: 3, OutputTokens: 1}}
	gemini, err := outputFor(rpcExecutorRequest{Format: "gemini", Model: "agy/m"}).completion(rpcExecutorRequest{Format: "gemini", Model: "agy/m"}, result, nil)
	if err != nil || !strings.HasPrefix(string(gemini), `{"candidates":`) {
		t.Fatalf("gemini output must render a GenerateContentResponse, got %s (%v)", gemini, err)
	}
	chat, err := outputFor(rpcExecutorRequest{Format: "openai", Model: "agy/m"}).completion(rpcExecutorRequest{Format: "openai", Model: "agy/m"}, result, map[string]any{"webSearchQueries": []string{"q"}})
	if err != nil || !strings.Contains(string(chat), `"object":"chat.completion"`) || strings.Contains(string(chat), "groundingMetadata") {
		t.Fatalf("chat-completions output must stay a chat completion without grounding, got %s (%v)", chat, err)
	}
}
