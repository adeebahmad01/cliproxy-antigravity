package main

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

const legacyNoReadPreamble = "You are answering a request forwarded through an OpenAI-compatible chat-completions bridge to the official Antigravity CLI.\n" +
	"Follow the system and developer instructions in the conversation below, then answer the latest user request. Return only the assistant response.\n" +
	"You have no filesystem, shell, network, or editor tools for this request: do not read files, run commands, or inspect the environment. Answer from the conversation text alone, and never leave the reply empty.\n\n"

func TestRequestsWebSearch(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"camelCase googleSearch", `{"contents":[],"tools":[{"googleSearch":{}}]}`, true},
		{"snake_case google_search", `{"contents":[],"tools":[{"google_search":{}}]}`, true},
		{"legacy googleSearchRetrieval", `{"tools":[{"googleSearchRetrieval":{"dynamicRetrievalConfig":{"mode":"MODE_DYNAMIC"}}}]}`, true},
		{"legacy google_search_retrieval", `{"tools":[{"google_search_retrieval":{}}]}`, true},
		{"beside function declarations", `{"tools":[{"functionDeclarations":[{"name":"f"}]},{"googleSearch":{}}]}`, true},
		{"gemini-cli request envelope", `{"model":"m","request":{"contents":[],"tools":[{"googleSearch":{}}]}}`, true},
		{"function declarations only", `{"tools":[{"functionDeclarations":[{"name":"googleSearch"}]}]}`, false},
		{"openai function named googleSearch", `{"messages":[],"tools":[{"type":"function","function":{"name":"googleSearch"}}]}`, false},
		{"openai responses web_search", `{"input":[],"tools":[{"type":"function","name":"f"},{"type":"web_search"}]}`, true},
		{"openai responses web_search_preview", `{"input":[],"tools":[{"type":"web_search_preview","search_context_size":"low"}]}`, true},
		{"anthropic web_search", `{"messages":[],"tools":[{"type":"web_search_20250305","name":"web_search"}]}`, true},
		{"search disabled", `{"tools":[{"type":"web_search"}],"tool_choice":"none"}`, false},
		{"disabled in envelope", `{"request":{"tools":[{"type":"web_search_preview"}],"tool_choice":"none"}}`, false},
		{"disabled outside envelope", `{"tool_choice":"none","request":{"tools":[{"type":"web_search"}]}}`, false},
		{"disabled search needs no limits", `{"tool_choice":"none","tools":[{"type":"web_search_20250305","max_uses":1}]}`, false},
		{"Anthropic opt-out", `{"tool_choice":{"type":"none"},"tools":[{"type":"web_search_20250305","max_uses":1}]}`, false},
		{"Anthropic opt-out in envelope", `{"request":{"tool_choice":{"type":"none"},"tools":[{"type":"web_search_20250305"}]}}`, false},
		{"Anthropic automatic search", `{"tool_choice":{"type":"auto"},"tools":[{"type":"web_search_20250305"}]}`, true},
		{"empty domain filters", `{"tools":[{"type":"web_search","filters":{}}]}`, true},
		{"automatic search", `{"tool_choice":"auto","tools":[{"type":"web_search"}]}`, true},
		{"required search", `{"tool_choice":"required","tools":[{"type":"web_search"}]}`, true},
		{"Gemini search unchanged", `{"tool_choice":"none","tools":[{"googleSearch":{}}]}`, true},
		{"openai function named web_search", `{"input":[],"tools":[{"type":"function","name":"web_search"}]}`, false},
		{"other built-in type", `{"input":[],"tools":[{"type":"web_searcher"}]}`, false},
		{"type not a string", `{"input":[],"tools":[{"type":["web_search"]}]}`, false},
		{"googleSearch null", `{"tools":[{"googleSearch":null}]}`, false},
		{"no tools", `{"contents":[]}`, false},
		{"tools null", `{"tools":null}`, false},
		{"tools not an array", `{"tools":{"googleSearch":{}}}`, false},
		{"empty", ``, false},
		{"invalid json", `{"tools":[`, false},
		{"top-level array", `[{"googleSearch":{}}]`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := requestsWebSearch([]byte(tc.raw)); err != nil || got != tc.want {
				t.Fatalf("requestsWebSearch(%s) = %v, %v, want %v, nil", tc.raw, got, err, tc.want)
			}
		})
	}
}

func TestExecutorRejectsUnsupportedSearchLimits(t *testing.T) {
	for field, original := range map[string]string{
		"allowed_domains":         `{"tools":[{"type":"web_search_20250305","allowed_domains":["example.org"]}]}`,
		"blocked_domains":         `{"request":{"tools":[{"type":"web_search_20250305","blocked_domains":["example.org"]}]}}`,
		"max_uses":                `{"tools":[{"type":"web_search"},{"type":"web_search_20250305","max_uses":5}]}`,
		"filters":                 `{"tools":[{"type":"web_search","filters":["example.org"]}]}`,
		"filters.allowed_domains": `{"tools":[{"type":"web_search","filters":{"allowed_domains":["example.org"]}}]}`,
		"filters.blocked_domains": `{"request":{"tools":[{"type":"web_search","filters":{"blocked_domains":["example.org"]}}]}}`,
	} {
		body, err := json.Marshal(rpcExecutorRequest{
			OriginalRequest: []byte(original),
			StreamID:        "test",
			Payload:         []byte(`{"model":"agy/m","messages":[{"role":"user","content":"news?"}]}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, method := range []string{methodExecutorExecute, methodExecutorExecuteStream, methodExecutorCountTokens} {
			_, err := handleMethod(method, body)
			pe := asPluginError(err)
			if pe.HTTPStatus != 400 || pe.Code != errorCodeRequestScoped || !strings.Contains(pe.Message, field) {
				t.Errorf("%s with %s: expected request-scoped 400 naming the limit, got %+v", method, field, pe)
			}
		}
	}
}

func TestDecodeExecutorChatRequestReadsSearchFromOriginalRequest(t *testing.T) {
	payload := []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":"news today?"}]}`)
	body, err := json.Marshal(rpcExecutorRequest{Payload: payload, OriginalRequest: googleSearchTools})
	if err != nil {
		t.Fatal(err)
	}
	req, err := decodeExecutorRequest(body)
	if err != nil {
		t.Fatal(err)
	}
	searched, err := decodeExecutorChatRequest(req, false)
	if err != nil {
		t.Fatal(err)
	}
	if !searched.WebSearch {
		t.Fatal("googleSearch in the original Gemini request must enable web search")
	}
	plain, err := decodeExecutorChatRequest(rpcExecutorRequest{Payload: payload, OriginalRequest: payload}, false)
	if err != nil {
		t.Fatal(err)
	}
	if plain.WebSearch {
		t.Fatal("a request without googleSearch must keep web search off")
	}
	if _, err := decodeExecutorChatRequest(rpcExecutorRequest{Payload: []byte(`{"messages":[]}`), OriginalRequest: []byte(`{"tools":[{"googleSearch":{}}]}`)}, false); err == nil {
		t.Fatal("an invalid chat payload must still be rejected")
	}
}

func TestPromptWithoutWebSearchIsUnchanged(t *testing.T) {
	req, err := decodeChatRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	prompt, err := buildChatPrompt(req, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(prompt, legacyNoReadPreamble) {
		t.Fatalf("prompt without web search changed its preamble:\n%s", prompt)
	}
}

func TestWebSearchPromptAllowsOnlySearch(t *testing.T) {
	req, err := decodeChatRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"news today?"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.WebSearch = true
	prompt, err := buildChatPrompt(req, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt, bridgeReadPolicy) {
		t.Fatal("web search prompt still says the model has no network tools")
	}
	for _, want := range []string{"search_web", "filesystem", "shell"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("web search prompt must mention %q:\n%s", want, prompt)
		}
	}
	if !strings.HasPrefix(prompt, bridgePreamble(false, true)) {
		t.Fatalf("web search prompt must open with the web search preamble:\n%s", prompt)
	}
}

func TestStagedWebSearchPromptKeepsSearchAndSingleFileRead(t *testing.T) {
	req, err := decodeChatRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"news today?"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	req.WebSearch = true
	built, err := buildChatPromptFor(req, "", "", true)
	if err != nil {
		t.Fatal(err)
	}
	inline, err := buildChatPrompt(req, "", "")
	if err != nil {
		t.Fatal(err)
	}
	restaged := withStagedPreamble(inline)
	for name, staged := range map[string]string{"built staged": built, "restaged inline": restaged} {
		if !strings.HasPrefix(staged, bridgePreamble(true, true)) {
			t.Fatalf("%s prompt lost the staged web search preamble:\n%s", name, staged)
		}
		if !strings.Contains(staged, "search_web") || !strings.Contains(staged, "read only that file") {
			t.Fatalf("%s prompt must allow search_web and still limit reads to the staged file:\n%s", name, staged)
		}
	}
	plain, _ := decodeChatRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	plainInline, _ := buildChatPrompt(plain, "", "")
	if !strings.HasPrefix(withStagedPreamble(plainInline), bridgePreamble(true, false)) {
		t.Fatal("restaging a prompt without web search must keep the plain staged preamble")
	}
}

func TestResumedConversationAnnouncesWebSearch(t *testing.T) {
	req, err := decodeChatRequest([]byte(`{"model":"m","messages":[{"role":"user","content":"and today?"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := buildChatPrompt(req, "native-conv", "")
	if err != nil {
		t.Fatal(err)
	}
	if plain != "and today?" {
		t.Fatalf("resumed turn without web search must pass the content through, got %q", plain)
	}
	req.WebSearch = true
	searched, err := buildChatPrompt(req, "native-conv", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(searched, webSearchTurnNote) || !strings.Contains(searched, "and today?") {
		t.Fatalf("resumed turn with web search must carry the search note and the message, got %q", searched)
	}
	if strings.Contains(searched, "You are answering a request forwarded") {
		t.Fatal("resumed turn must not repeat the session preamble")
	}
}

func TestConvScopeSeparatesWebSearch(t *testing.T) {
	cfg := pluginConfig{AccountHome: "/home/a", Workdir: "/w"}
	payload := []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":"hi"}]}`)
	plain, _ := parseExecutionOptions(rpcExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: payload}, cfg)
	searching, _ := parseExecutionOptions(rpcExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: payload, webSearch: true}, cfg)
	if plain.WebSearch || !searching.WebSearch {
		t.Fatalf("WebSearch must follow the original request's tools, got plain=%v search=%v", plain.WebSearch, searching.WebSearch)
	}
	if convScope(cfg, searching) == convScope(cfg, plain) {
		t.Fatal("a web search turn must never share an ACP session scope with a turn without it")
	}
}

func TestACPWebSearchTurnDoesNotReuseSessionWithoutSearch(t *testing.T) {
	setConfig(pluginConfig{BinaryPath: "agy", Mode: modeACP})
	t.Cleanup(func() {
		dropAllConvs()
		setConfig(defaultConfig())
	})
	cfg := currentConfig()
	opts := agyOptions{NativeModel: "gemini-4-hydrogen"}
	prior := []chatMessage{
		{Role: "user", Content: json.RawMessage(`"earlier question"`)},
		{Role: "assistant", Content: json.RawMessage(`"earlier answer"`)},
	}
	client := &acpClient{dead: make(chan struct{}), in: nopWriteCloser{}, cmd: &exec.Cmd{}}
	putConv(convKey(convScope(cfg, opts), nil, prior), &acpConv{client: client, sessionID: "no-search"})

	payload := []byte(`{"model":"agy/gemini-4-hydrogen","messages":[{"role":"user","content":"earlier question"},{"role":"assistant","content":"earlier answer"},{"role":"user","content":"search the news"}]}`)
	searchReq := rpcExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: payload, webSearch: true}
	searchOpts := opts
	searchOpts.WebSearch = true
	plan, err := planACP(searchReq, searchOpts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if plan.reuse != nil {
		t.Fatalf("web search turn reused session %q opened without web search", plan.reuse.sessionID)
	}
	fresh, _ := plan.full[0]["text"].(string)
	if !strings.HasPrefix(fresh, bridgePreamble(false, true)) {
		t.Fatalf("fresh web search session must open with the web search preamble:\n%s", fresh)
	}

	plainPlan, err := planACP(rpcExecutorRequest{Model: "agy/gemini-4-hydrogen", Payload: payload}, opts, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if plainPlan.reuse == nil || plainPlan.reuse.sessionID != "no-search" {
		t.Fatalf("turn without web search must keep reusing its session, got %+v", plainPlan.reuse)
	}
}
