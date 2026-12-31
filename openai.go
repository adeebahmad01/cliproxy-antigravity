package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"unicode/utf8"
)

type chatCompletionRequest struct {
	Model         string            `json:"model"`
	Messages      []chatMessage     `json:"messages"`
	Tools         []json.RawMessage `json:"tools,omitempty"`
	ToolChoice    any               `json:"tool_choice,omitempty"`
	Stream        bool              `json:"stream"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
	conversationFields
	ReplaySummary string `json:"agy_replay_summary,omitempty"`
	WebSearch     bool   `json:"-"`
}

type chatMessage struct {
	Role       string          `json:"role"`
	Name       string          `json:"name,omitempty"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
}

type openAIToolCall struct {
	Index    int                    `json:"index"`
	ID       string                 `json:"id"`
	Type     string                 `json:"type"`
	Function openAIFunctionCallDesc `json:"function"`
}

type openAIFunctionCallDesc struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

func decodeChatRequest(raw []byte) (chatCompletionRequest, error) {
	var req chatCompletionRequest
	if len(raw) == 0 {
		return req, pError(errorCodeRequestScoped, "chat-completions payload is empty", http.StatusBadRequest)
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return req, pError(errorCodeRequestScoped, "invalid chat-completions JSON: "+err.Error(), http.StatusBadRequest)
	}
	if len(req.Messages) == 0 {
		return req, pError(errorCodeRequestScoped, "messages must contain at least one message", http.StatusBadRequest)
	}
	return req, nil
}

func addHandoffContext(req *chatCompletionRequest) error {
	if summary := strings.TrimSpace(req.ReplaySummary); summary != "" {
		content, _ := json.Marshal("Summary of the prior conversation:\n" + summary)
		req.Messages = append([]chatMessage{{Role: "user", Content: content}}, req.Messages...)
		return nil
	}
	for _, msg := range req.Messages[:len(req.Messages)-1] {
		if strings.EqualFold(strings.TrimSpace(msg.Role), "assistant") {
			return nil
		}
	}
	return pError(errorCodeRequestScoped, "Continuing on another account requires earlier chat messages or an agy_replay_summary, not just the latest turn.", http.StatusBadRequest)
}

// bridgeReadPolicy is the v0.3.2 "no file access" boundary. The staged variant is
// used only for the single file this plugin created for the current turn.
const (
	bridgeReadPolicy       = "You have no filesystem, shell, network, or editor tools for this request: do not read files, run commands, or inspect the environment. Answer from the conversation text alone, and never leave the reply empty.\n\n"
	bridgeReadPolicyStaged = "You have no shell, editor, or network tools for this request: do not modify files, run commands, or inspect the environment. The caller will name exactly one request file; read only that file and nothing else. Answer from it, and never leave the reply empty.\n\n"

	bridgeReadPolicyMedia = "You have no shell, editor, or network tools for this request: do not modify files, run commands, or inspect the environment. Read only the files listed under Staged attachments and nothing else. Answer from their contents, and never leave the reply empty.\n\n"
	// The staged+media variant is only used when an oversized prompt that also
	// carries attachments is handed off through a staged request file.
	bridgeReadPolicyStagedMedia = "You have no shell, editor, or network tools for this request: do not modify files, run commands, or inspect the environment. The caller will name exactly one request file; read only that file, and then only the files listed under Staged attachments, and nothing else. Answer from them, and never leave the reply empty.\n\n"

	bridgeSearchPolicy       = "You have no filesystem, shell, editor, browser, or URL-fetching tools for this request: do not read files, run commands, or inspect the environment. " + webSearchAllowance + "Answer from the conversation text and those search results, and never leave the reply empty.\n\n"
	bridgeSearchPolicyStaged = "You have no shell, editor, browser, or URL-fetching tools for this request: do not modify files, run commands, or inspect the environment. The caller will name exactly one request file; read only that file and nothing else. " + webSearchAllowance + "Never leave the reply empty.\n\n"

	bridgeSearchPolicyMedia       = "You have no shell, editor, browser, or URL-fetching tools for this request: do not modify files, run commands, or inspect the environment. Read only the files listed under Staged attachments and nothing else. " + webSearchAllowance + "Answer from their contents and those search results, and never leave the reply empty.\n\n"
	bridgeSearchPolicyStagedMedia = "You have no shell, editor, browser, or URL-fetching tools for this request: do not modify files, run commands, or inspect the environment. The caller will name exactly one request file; read only that file, and then only the files listed under Staged attachments, and nothing else. " + webSearchAllowance + "Answer from them and those search results, and never leave the reply empty.\n\n"

	webSearchAllowance = "Web search is enabled: use your search_web tool when the answer needs current or external information, and cite the source URLs you rely on. "
	webSearchTurnNote  = "Web search is enabled for this turn: use your search_web tool when the answer needs current or external information, and cite the source URLs you rely on.\n\n"
)

// bridgePreamble opens a prompt that starts a fresh agy session.
func bridgePreamble(staged, media, webSearch bool) string {
	return "You are answering a request forwarded through an OpenAI-compatible chat-completions bridge to the official Antigravity CLI.\n" +
		"Follow the system and developer instructions in the conversation below, then answer the latest user request. Return only the assistant response.\n" +
		bridgePolicy(staged, media, webSearch)
}

func bridgePolicy(staged, media, webSearch bool) string {
	switch {
	case staged && media && webSearch:
		return bridgeSearchPolicyStagedMedia
	case staged && media:
		return bridgeReadPolicyStagedMedia
	case media && webSearch:
		return bridgeSearchPolicyMedia
	case media:
		return bridgeReadPolicyMedia
	case staged && webSearch:
		return bridgeSearchPolicyStaged
	case staged:
		return bridgeReadPolicyStaged
	case webSearch:
		return bridgeSearchPolicy
	}
	return bridgeReadPolicy
}

// withStagedPreamble lets a prompt that was built once (building fetches ACP attachments) be staged.
func withStagedPreamble(prompt string) string {
	for _, media := range []bool{false, true} {
		for _, webSearch := range []bool{false, true} {
			if rest, ok := strings.CutPrefix(prompt, bridgePreamble(false, media, webSearch)); ok {
				return bridgePreamble(true, media, webSearch) + rest
			}
		}
	}
	// A resumed media turn starts with the read policy alone.
	if rest, ok := strings.CutPrefix(prompt, bridgeReadPolicyMedia); ok {
		return bridgeReadPolicyStagedMedia + rest
	}
	if rest, ok := strings.CutPrefix(prompt, bridgeSearchPolicyMedia); ok {
		return bridgeSearchPolicyStagedMedia + rest
	}
	return prompt
}

func buildChatPrompt(req chatCompletionRequest, convID, workdir string) (string, error) {
	return buildChatPromptWithAttachments(req, convID, workdir, false, nil, nil)
}

// buildChatPromptTracked renders the print prompt and returns the staged media
// paths whose cache references stay held. The caller must release them once agy
// exits, including error and cancellation paths.
func buildChatPromptTracked(req chatCompletionRequest, convID, workdir string) (string, []string, error) {
	var mediaRefs []string
	prompt, err := buildChatPromptWithAttachments(req, convID, workdir, false, nil, &mediaRefs)
	return prompt, mediaRefs, err
}

func hasToolCalls(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var calls []json.RawMessage
	return json.Unmarshal(raw, &calls) != nil || len(calls) != 0
}

func currentTurnStart(messages []chatMessage) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if strings.EqualFold(strings.TrimSpace(messages[i].Role), "assistant") && !hasToolCalls(messages[i].ToolCalls) {
			return i + 1
		}
	}
	return 0
}

// buildChatPromptWithAttachments renders the forwarded prompt and, when attachments
// is non-nil (ACP mode), encodes image/audio/video/file blocks into *attachments.
func buildChatPromptWithAttachments(req chatCompletionRequest, convID, workdir string, staged bool, attachments *[]acpPromptBlock, mediaRefs *[]string) (string, error) {
	return renderChatPrompt(req, convID, workdir, staged, attachments, mediaRefs, currentTurnStart(req.Messages), nil)
}

func renderChatPrompt(req chatCompletionRequest, convID, workdir string, staged bool, attachments *[]acpPromptBlock, mediaRefs *[]string, turnStart int, layout *replayLayout) (string, error) {
	messages := req.Messages
	if convID != "" {
		// The native session already saw the last assistant message, even if
		// it requested tools and the media turn is still in progress.
		for i := len(messages) - 1; i >= 0; i-- {
			if strings.EqualFold(strings.TrimSpace(messages[i].Role), "assistant") {
				if i+1 < len(messages) {
					messages = messages[i+1:]
					turnStart = max(0, turnStart-i-1)
				}
				break
			}
		}
	}

	prefix := func() string {
		// Print mode stages media into mediaRefs; ACP mode links it as resource_link
		// attachments. Either way the model must be allowed to read those files.
		var mediaPaths []string
		if mediaRefs != nil {
			mediaPaths = append(mediaPaths, *mediaRefs...)
		}
		if attachments != nil {
			for _, p := range mediaPathsFromBlocks(*attachments) {
				if !slices.Contains(mediaPaths, p) {
					mediaPaths = append(mediaPaths, p)
				}
			}
		}
		media := len(mediaPaths) > 0
		var b strings.Builder
		if convID == "" {
			b.WriteString(bridgePreamble(staged, media, req.WebSearch))
		} else if media {
			b.WriteString(bridgePolicy(staged, true, req.WebSearch))
		} else if req.WebSearch {
			b.WriteString(webSearchTurnNote)
		}
		if media {
			writeAttachmentPaths(&b, "Staged attachments:", mediaPaths)
			b.WriteByte('\n')
		}
		return b.String()
	}

	// Keep the native resume fast path for a single plain user message.
	if convID != "" && len(messages) == 1 && (strings.TrimSpace(messages[0].Role) == "" || strings.EqualFold(strings.TrimSpace(messages[0].Role), "user")) && len(req.Tools) == 0 && !req.WebSearch && messages[0].ToolCallID == "" && !hasToolCalls(messages[0].ToolCalls) {
		content, err := messageContent(messages[0].Content, workdir, attachments, mediaRefs, true)
		if err != nil {
			return "", pError(errorCodeRequestScoped, fmt.Sprintf("message: %v", err), http.StatusBadRequest)
		}
		return prefix() + content, nil
	}

	var b strings.Builder
	// The client-tools contract goes first: agy caps the inline prompt and truncates
	// from the tail, so a trailing instruction block is the first thing to be lost.
	if len(req.Tools) > 0 {
		writeToolInstruction(&b, req.Tools)
	}

	for i, msg := range messages {
		// Record real message boundaries rather than searching untrusted transcript text.
		if layout != nil && i > 0 && canonRole(msg.Role) != "tool" {
			layout.boundaries = append(layout.boundaries, b.Len())
		}
		role := strings.TrimSpace(strings.ToLower(msg.Role))
		if role == "" {
			role = "user"
		}
		content, err := messageContent(msg.Content, workdir, attachments, mediaRefs, i >= turnStart)
		if err != nil {
			return "", pError(errorCodeRequestScoped, fmt.Sprintf("message %d: %v", i+1, err), http.StatusBadRequest)
		}

		b.WriteString("--- message ")
		b.WriteString(fmt.Sprintf("%d", i+1))
		b.WriteString(" role=")
		b.WriteString(role)
		if msg.Name != "" {
			b.WriteString(" name=")
			b.WriteString(msg.Name)
		}
		if msg.ToolCallID != "" {
			b.WriteString(" tool_call_id=")
			b.WriteString(msg.ToolCallID)
		}
		b.WriteString(" ---\n")
		if content != "" {
			if layout != nil && role == "tool" && len(content) >= 4096 && len(msg.Content) > 0 && msg.Content[0] == '"' {
				layout.results = append(layout.results, resultSpan{b.Len(), len(content), i + 1})
			}
			b.WriteString(content)
			if !strings.HasSuffix(content, "\n") {
				b.WriteByte('\n')
			}
		}
		if hasToolCalls(msg.ToolCalls) {
			b.WriteString("Prior assistant tool calls:\n")
			// Replayed in the format the model is asked to answer in.
			var calls []openAIToolCall
			decoded := json.Unmarshal(msg.ToolCalls, &calls) == nil
			argsByCall := make([]map[string]json.RawMessage, len(calls))
			for i, call := range calls {
				if strings.TrimSpace(call.Function.Arguments) != "" && json.Unmarshal([]byte(call.Function.Arguments), &argsByCall[i]) != nil {
					decoded = false
				}
			}
			// Keep undecodable arguments verbatim rather than replaying an empty call.
			if !decoded {
				b.WriteString(compactJSON(string(msg.ToolCalls)) + "\n")
				continue
			}
			b.WriteString("<function_calls>\n")
			for i, call := range calls {
				args := argsByCall[i]
				b.WriteString("<invoke name=\"" + call.Function.Name + "\" id=\"" + call.ID + "\">\n")
				for _, key := range slices.Sorted(maps.Keys(args)) {
					text := string(args[key])
					_ = json.Unmarshal(args[key], &text)
					// Add a formatting newline where replay would otherwise lose one.
					if strings.HasPrefix(text, "\n") || strings.HasPrefix(text, "\r\n") {
						text = "\n" + text
					}
					if strings.HasSuffix(text, "\n") {
						text += "\n"
					}
					b.WriteString("<parameter name=\"" + key + "\">" + text + "</parameter>\n")
				}
				b.WriteString("</invoke>\n")
			}
			b.WriteString("</function_calls>\n")
		}
	}

	head := prefix()
	if layout != nil {
		layout.head = len(head)
		for i := range layout.boundaries {
			layout.boundaries[i] += len(head)
		}
	}
	return head + b.String(), nil
}

// writeToolInstruction renders the client-side tool calling contract.
func writeToolInstruction(b *strings.Builder, tools []json.RawMessage) {
	b.WriteString("[SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING]\n")
	b.WriteString("The client application has provided the following tools:\n")
	for _, tool := range tools {
		b.WriteString(compactJSON(string(tool)))
		b.WriteByte('\n')
	}
	if names := toolNamesFromSpecs(tools); len(names) > 0 {
		b.WriteString("\nCall tools by these exact names (case-sensitive), never a paraphrase such as \"Agent\" for \"subagent\": ")
		b.WriteString(strings.Join(names, ", "))
		b.WriteString("\n")
	}
	b.WriteString("\nIf a client tool call is needed, reply ONLY with this block, one <invoke> per call:\n")
	b.WriteString("<function_calls>\n<invoke name=\"tool_name\">\n<parameter name=\"param_name\">value</parameter>\n</invoke>\n</function_calls>\n")
	b.WriteString("Write strings without quoting or escaping. Use JSON for lists and objects, and for scalars only if the schema rules out strings. One line break next to each parameter tag is removed.\n")
	b.WriteString("For example, a string parameter can contain a literal newline, but a JSON object containing a string must encode that newline as \\n inside the JSON string.\n")
	b.WriteString("Use only declared parameter names, once per call. Parameter tags are reserved; do not include them in values.\n")
	b.WriteString("If no tool call is needed, provide your regular assistant response without a <function_calls> block.\n")
	b.WriteString("Stop at </function_calls>. Never simulate tool results, subsequent user turns, or client messages.\n")
	b.WriteString("Do not execute local commands for client tools; the client application will run them and return the result.\n\n")
}

// promptStagingDir returns the staging root. Every turn gets its own directory
// inside it, so one staged prompt can never be listed, replaced, or deleted via a
// predictable name.
func promptStagingDir() string {
	if stagingDirOverride != "" {
		return stagingDirOverride
	}
	return filepath.Join(os.TempDir(), "cliproxy-prompts")
}

// stagingDirOverride lets tests isolate the staging root.
var stagingDirOverride string

// activeStagedDirs holds the turn directories still in use, which the sweep must not remove.
var activeStagedDirs sync.Map

// ensurePrivateStagingDir creates the staging root and refuses to use one another
// local user could control. MkdirAll keeps an existing directory's mode and owner,
// so a shared /tmp entry created first by someone else would otherwise be accepted.
func ensurePrivateStagingDir() (string, error) {
	dir := promptStagingDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("staging path %s is not a directory", dir)
	}
	// Privacy is validated per platform: Unix has mode bits and an owner uid, while
	// Windows reports 0777 for every writable directory and relies on ACLs.
	if err := validateStagingDirPrivacy(dir, info); err != nil {
		return "", err
	}
	return dir, nil
}

// sweepStaleStagingDirs removes staging directories older than an hour that are not active.
func sweepStaleStagingDirs(base string) {
	entries, readErr := os.ReadDir(base)
	if readErr != nil {
		return
	}
	for _, entry := range entries {
		stale := filepath.Join(base, entry.Name())
		if _, active := activeStagedDirs.Load(stale); active {
			continue
		}
		if info, statErr := entry.Info(); statErr == nil && time.Since(info.ModTime()) > time.Hour {
			_ = os.RemoveAll(stale)
		}
	}
}

// writePromptFile stages an oversized prompt in its own private directory and
// returns the file path. The caller removes the directory when the turn ends.
func writePromptFile(prompt string) (string, error) {
	base, err := ensurePrivateStagingDir()
	if err != nil {
		return "", err
	}
	// Sweep directories left behind by a crashed turn. A turn can outlast the hour (print_timeout), so its directory is skipped.
	sweepStaleStagingDirs(base)
	dir, err := os.MkdirTemp(base, "turn-")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "prompt.txt")
	// O_EXCL: never follow or reuse a file someone else placed here.
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if _, err := file.WriteString(prompt); err != nil {
		_ = file.Close()
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := file.Close(); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	activeStagedDirs.Store(filepath.Dir(path), struct{}{})
	return path, nil
}

// removeStagedPrompt deletes the staged turn directory that holds path.
func removeStagedPrompt(path string) {
	if strings.TrimSpace(path) == "" {
		return
	}
	dir := filepath.Dir(path)
	activeStagedDirs.Delete(dir)
	// Only clean up directories this plugin created.
	if filepath.Dir(dir) == promptStagingDir() && strings.HasPrefix(filepath.Base(dir), "turn-") {
		_ = os.RemoveAll(dir)
		return
	}
	_ = os.Remove(path)
}

// agy's read_file returns at most this many lines, or this many bytes of the range rendered as "N: line".
const (
	agyReadMaxLines = 800
	agyReadMaxBytes = 46080
)

type readChunk struct{ start, end, offset int }

// stagedReadChunks splits text into read_file ranges that each fit one call, so agy can read the
// whole file in one round of parallel calls. A line too long for one call is read by ByteOffset.
func stagedReadChunks(text string) []readChunk {
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	var chunks []readChunk
	start, size := 1, 0
	for i, line := range lines {
		n := i + 1
		rendered := len(strconv.Itoa(n)) + 2 + len(line) + 1
		if size > 0 && (size+rendered > agyReadMaxBytes || n-start >= agyReadMaxLines) {
			chunks = append(chunks, readChunk{start, n - 1, 0})
			start, size = n, 0
		}
		if rendered > agyReadMaxBytes {
			for off := 0; off < rendered-1; off += agyReadMaxBytes {
				chunks = append(chunks, readChunk{n, n, off})
			}
			start = n + 1
			continue
		}
		size += rendered
	}
	if size > 0 {
		chunks = append(chunks, readChunk{start, len(lines), 0})
	}
	return chunks
}

// maxReadPlanCalls keeps the listed plan far below agy's inline prompt limit; it covers about 2.9 MB.
const maxReadPlanCalls = 64

// writeReadPlan lists every read_file call needed for the staged file and asks for all of them at once.
func writeReadPlan(b *strings.Builder, path, text string, mediaPaths []string) {
	writeReadPlanWithMedia(b, path, text, mediaPaths)
	if len(mediaPaths) > 0 {
		writeAttachmentPaths(b, "Allowed attachment paths (and no others):", mediaPaths)
	}
}

func writeHandoffRestriction(b *strings.Builder, mediaPaths []string) {
	if len(mediaPaths) > 0 {
		b.WriteString("Do not modify files, run local commands, or inspect the machine beyond reading the request file and those listed attachments.\n")
	} else {
		b.WriteString("Do not modify files, run local commands, or inspect the machine beyond reading that file.\n")
	}
}

func writeReadPlanWithMedia(b *strings.Builder, path, text string, mediaPaths []string) {
	instruction := "Do not read any other file.\n"
	if len(mediaPaths) > 0 {
		instruction = "After reading the request, read only the attachments listed below as needed. Do not read any other files.\n"
	}
	chunks := stagedReadChunks(text)
	if len(chunks) > maxReadPlanCalls {
		b.WriteString("Read the request file in full before answering: use your file-reading tool with offset/limit and keep reading until you have consumed every line. " + instruction)
		return
	}
	b.WriteString("Read the request file in full before answering with the read_file calls below. Issue ALL of them together, in parallel, in your first response. If a read still reports a partial read, continue it with the ByteOffset it names. " + instruction)
	for _, c := range chunks {
		fmt.Fprintf(b, "- read_file Path=%s StartLine=%d EndLine=%d ByteOffset=%d\n", path, c.start, c.end, c.offset)
	}
}

// fileHandoffPromptFor is the short inline prompt sent when the request is staged.
func fileHandoffPromptFor(path, staged string, hasTools bool, mediaPaths ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "READ THIS FIRST: this turn's complete client request (%d bytes) is stored in the file %s .\n", len(staged), path)
	writeReadPlan(&b, path, staged, mediaPaths)
	if hasTools {
		b.WriteString("The file begins with a [SYSTEM INSTRUCTION: CLIENT-SIDE TOOL CALLING] block that defines the client's tools, followed by the conversation transcript and the latest user request.\n")
		b.WriteString("Follow those instructions exactly: answer the latest user request, and when a client tool call is required reply ONLY with the <function_calls> block described there.\n")
	} else {
		b.WriteString("The file contains the system/developer instructions, the conversation transcript, and the latest user request.\n")
		b.WriteString("Follow those instructions and answer the latest user request directly without leaving the reply empty.\n")
	}
	writeHandoffRestriction(&b, mediaPaths)
	return b.String()
}

func writeAttachmentPaths(b *strings.Builder, heading string, paths []string) {
	b.WriteString(heading + "\n")
	seen := make(map[string]bool, len(paths))
	for _, path := range paths {
		if !seen[path] {
			fmt.Fprintf(b, "- %q\n", path)
			seen[path] = true
		}
	}
}

func stagePrintImage(ref, workdir string) (string, error) {
	var data []byte
	var mimeType string
	var err error
	switch {
	case strings.HasPrefix(ref, "data:image/"):
		data, mimeType, err = decodeMediaRef(ref, "image/png")
	case strings.HasPrefix(ref, "https://"):
		data, mimeType, err = fetchRemoteAttachment(ref, acpImageMaxBytes)
		if err == nil && !strings.HasPrefix(mimeType, "image/") {
			mimeType = http.DetectContentType(data)
		}
	default:
		return "", fmt.Errorf("only image data URLs and HTTPS image URLs are accepted")
	}
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(mimeType, "image/") || len(data) == 0 || len(data) > acpImageMaxBytes {
		return "", fmt.Errorf("invalid image attachment type or size")
	}
	return stageMedia(data, mimeType, "", workdir, nil)
}

// Preview renders without staging. Execution replays inline images from history
// but never fetches historical URLs or reloads other historical media.
func messageContent(raw json.RawMessage, workdir string, attachments *[]acpPromptBlock, mediaRefs *[]string, currentTurn bool) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}

	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s, nil
	}

	var blocks []map[string]any
	if err := json.Unmarshal(raw, &blocks); err != nil {
		releaseAndClearAttachments(attachments)
		return "", fmt.Errorf("content must be a string or an array of content blocks")
	}

	var parts []string
	for _, block := range blocks {
		kind, _ := block["type"].(string)
		switch kind {
		case "text", "input_text", "output_text", "":
			if text, ok := block["text"].(string); ok && text != "" {
				parts = append(parts, text)
			}
		case "image_url", "input_image", "image":
			imgURL := ""
			if imgMap, ok := block["image_url"].(map[string]any); ok {
				imgURL, _ = imgMap["url"].(string)
			} else if srcMap, ok := block["source"].(map[string]any); ok {
				if b64Data, ok := srcMap["data"].(string); ok {
					mediaType, _ := srcMap["media_type"].(string)
					if mediaType == "" {
						mediaType = "image/png"
					}
					imgURL = fmt.Sprintf("data:%s;base64,%s", mediaType, b64Data)
				}
			} else if strURL, ok := block["url"].(string); ok {
				imgURL = strURL
			}

			if imgURL = strings.TrimSpace(imgURL); imgURL != "" {
				if !currentTurn && !strings.HasPrefix(imgURL, "data:") {
					parts = append(parts, "[Earlier image not reloaded]")
					continue
				}
				if attachments != nil {
					imgBlock, err := acpImageBlock(imgURL)
					if err != nil {
						releaseAndClearAttachments(attachments)
						return "", err
					}
					*attachments = append(*attachments, imgBlock)
					parts = append(parts, "[Attached image]")
					continue
				}
				if mediaRefs == nil {
					parts = append(parts, "[Attached image]")
					continue
				}
				stagedPath, err := stagePrintImage(imgURL, workdir)
				if err != nil {
					parts = append(parts, "[Attachment unavailable]")
					continue
				}
				*mediaRefs = append(*mediaRefs, stagedPath)
				parts = append(parts, fmt.Sprintf("[Attached image: %s (inspect this image file to answer the request)]", stagedPath))
			}
		case "input_audio", "video_url", "input_video", "file", "input_file":
			earlier := "[Earlier " + mediaKindLabel(kind) + " attachment not reloaded]"
			// ACP replays inline (base64/data URL) history attachments, as it does for
			// data images: a fresh session needs them and they cost no download. Remote
			// refs and print mode skip history so old URLs are not fetched every turn.
			if !currentTurn && (attachments == nil || !inlineMediaBlock(block)) {
				parts = append(parts, earlier)
				continue
			}
			if attachments == nil {
				if mediaRefs == nil {
					continue
				}
				mention, label, err := acpPrintMediaMention(block, workdir, mediaRefs)
				if errors.Is(err, errMissingMediaData) && (kind == "file" || kind == "input_file") {
					continue // Unresolvable file IDs were historically ignored in print mode.
				}
				if err != nil {
					// Print historically ignored these blocks. Keep text and usable
					// attachments even if a reference (including history) is unavailable.
					// Do not include the underlying error or a potentially signed URL.
					parts = append(parts, "[Attachment unavailable]")
					continue
				}
				parts = append(parts, fmt.Sprintf("[Attached %s]\n%s", label, mention))
				continue
			}
			requestKeep := map[string]bool{}
			for _, p := range mediaPathsFromBlocks(*attachments) {
				requestKeep[p] = true
			}
			link, label, err := acpMediaBlock(block, workdir, requestKeep)
			if errors.Is(err, errMissingMediaData) && (kind == "file" || kind == "input_file") {
				continue // File IDs cannot be resolved by the plugin.
			}
			if err != nil && !currentTurn {
				// A bad attachment from an earlier turn must not fail every later turn.
				parts = append(parts, earlier)
				continue
			}
			if err != nil {
				releaseAndClearAttachments(attachments)
				return "", err
			}
			*attachments = append(*attachments, link)
			parts = append(parts, fmt.Sprintf("[Attached %s]", label))
		default:
			if text, ok := block["text"].(string); ok && text != "" {
				parts = append(parts, text)
			}
		}
	}
	return strings.Join(parts, "\n"), nil
}

// declaredTools lists the tool specs the client advertised.
func declaredTools(payload []byte) []json.RawMessage {
	var req struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(payload, &req); err != nil {
		return nil
	}
	return req.Tools
}

// toolNamesFromSpecs extracts the advertised function names from tools[].
func toolNamesFromSpecs(tools []json.RawMessage) []string {
	names := make([]string, 0, len(tools))
	for _, raw := range tools {
		var tool struct {
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if err := json.Unmarshal(raw, &tool); err == nil && strings.TrimSpace(tool.Function.Name) != "" {
			names = append(names, tool.Function.Name)
		}
	}
	return names
}

// compactJSON removes insignificant whitespace from valid JSON so multi-line
// tool arguments cannot split single-line SSE frames on translated routes.
func compactJSON(s string) string {
	var out bytes.Buffer
	if json.Compact(&out, []byte(s)) == nil && out.Len() > 0 {
		return out.String()
	}
	return s
}

// normalizeArguments renders tool arguments as the single-line JSON text clients expect. Some
// models double-encode them as a JSON string ({"command":"ls"} quoted) or pretty-print newlines,
// which breaks translated SSE frames when embedded raw.
func normalizeArguments(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "{}"
	}
	if strings.HasPrefix(trimmed, "\"") {
		var inner string
		if err := json.Unmarshal(raw, &inner); err == nil {
			unquoted := strings.TrimSpace(inner)
			if unquoted == "" || unquoted == "null" {
				return "{}"
			}
			if json.Valid([]byte(unquoted)) {
				return compactJSON(unquoted)
			}
		}
	}
	if json.Valid([]byte(trimmed)) {
		return compactJSON(trimmed)
	}
	return trimmed
}

// toolNameAliases maps the human names models reach for onto the tool names
// clients advertise. Keep this list explicit: guessing from substrings silently
// rewrites calls the model meant as something else.
var toolNameAliases = map[string]string{
	"agent":     "subagent",
	"task":      "subagent",
	"subagent":  "subagent",
	"delegate":  "subagent",
	"command":   "bash",
	"shell":     "bash",
	"terminal":  "bash",
	"readfile":  "read",
	"writefile": "write",
}

func lastToolNameSegment(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	return strings.ToLower(trimmed[strings.LastIndexAny(trimmed, ":/.")+1:])
}

// resolveToolName snaps a model-emitted name onto one of the advertised tools.
// Clients drop calls whose name they cannot resolve, so an unmatched "Agent" for
// an advertised "subagent" silently loses the turn. Matching is deliberately
// strict: exact, then case-insensitive, then an explicit alias, then an equal
// trailing namespace segment ("tools:subagent" -> "subagent").
func resolveToolName(name string, declared []string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || len(declared) == 0 {
		return trimmed
	}
	for _, candidate := range declared {
		if candidate == trimmed {
			return candidate
		}
	}
	lowered := strings.ToLower(trimmed)
	for _, candidate := range declared {
		if strings.ToLower(candidate) == lowered {
			return candidate
		}
	}
	if alias, ok := toolNameAliases[lowered]; ok {
		for _, candidate := range declared {
			if strings.ToLower(candidate) == alias {
				return candidate
			}
		}
	}
	segment := lastToolNameSegment(trimmed)
	if segment != "" {
		matched := ""
		for _, candidate := range declared {
			if lastToolNameSegment(candidate) == segment {
				if matched != "" {
					matched = "" // ambiguous, do not guess
					break
				}
				matched = candidate
			}
		}
		if matched != "" {
			return matched
		}
	}
	return trimmed
}

// Both streaming and final parsing use these exact opening markers.
var toolCallWrappers = [...]struct{ open, close string }{
	{"<function_calls>", "</function_calls>"},
	{"```tool_calls\n", "\n```"},
	{"```tool_calls\r\n", "\n```"},
}

var (
	invokePattern    = regexp.MustCompile(`^<invoke name="([^"<>]+)"(?: id="[^"<>]*")?\s*>`)
	parameterPattern = regexp.MustCompile(`^<parameter[ \t\r\n]+name[ \t\r\n]*=[ \t\r\n]*(?:"([^"<>]+)"|'([^'<>]+)')[ \t\r\n]*>`)
)

var (
	mismatchedParamClosePattern = regexp.MustCompile(`</([A-Za-z_][A-Za-z0-9_.-]*)[ \t\r\n]*>[ \t\r\n]*(?:<parameter(?:[ \t\r\n>/]|$)|<invoke(?:[ \t\r\n>/]|$)|</invoke(?:[ \t\r\n>/]|$)|</function_calls(?:[ \t\r\n>/]|$))`)
	xmlCloseBeforeOpenPattern   = regexp.MustCompile(`</([A-Za-z_][A-Za-z0-9_.-]*)[ \t\r\n]*>[ \t\r\n]*<([A-Za-z_][A-Za-z0-9_.-]*)[ \t\r\n>/]`)
)

// hasMismatchedParameterClose detects an explicit closing tag that appears
// before an adjacent parameter or wrapper boundary inside a scanned value so
// the parser fails closed instead of swallowing subsequent arguments.
func hasMismatchedParameterClose(value, key string, props map[string]json.RawMessage, kinds parameterKinds) bool {
	if kinds&parameterContainer != 0 {
		trimmed := strings.TrimSpace(value)
		if trimmed != "" && (trimmed[0] == '{' || trimmed[0] == '[') && json.Valid([]byte(trimmed)) {
			return false
		}
	}
	if mismatchedParamClosePattern.MatchString(value) {
		return true
	}
	if len(props) > 0 {
		for _, m := range xmlCloseBeforeOpenPattern.FindAllStringSubmatch(value, -1) {
			closeTag, openTag := m[1], m[2]
			_, openDeclared := props[openTag]
			if !openDeclared {
				continue
			}
			_, closeDeclared := props[closeTag]
			if closeTag == key || closeDeclared {
				return true
			}
		}
	}
	return false
}

const (
	bridgeUserRequestedOpen       = "<user_requested>"
	bridgeUserRequestedClose      = "</user_requested>"
	bridgeUserRequestOpen         = "<USER_REQUEST>"
	bridgeUserRequestClose        = "</USER_REQUEST>"
	bridgeAdditionalMetadataOpen  = "<ADDITIONAL_METADATA>"
	bridgeAdditionalMetadataClose = "</ADDITIONAL_METADATA>"
)

func hasBridgeMetadataMarker(text string) bool {
	for _, marker := range []string{
		bridgeUserRequestedOpen,
		bridgeUserRequestedClose,
		bridgeUserRequestOpen,
		bridgeUserRequestClose,
		bridgeAdditionalMetadataOpen,
		bridgeAdditionalMetadataClose,
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

func isCleanBridgeMetadataBody(body string) bool {
	return !containsToolProtocolMarkup(body) &&
		!simulatedTurnMarker(body) &&
		!strings.Contains(body, "[The client-side tools") &&
		!strings.Contains(body, bridgeAdditionalMetadataOpen) &&
		!strings.Contains(body, bridgeAdditionalMetadataClose) &&
		!strings.Contains(body, bridgeUserRequestOpen) &&
		!strings.Contains(body, bridgeUserRequestClose) &&
		!strings.Contains(body, bridgeUserRequestedOpen) &&
		!strings.Contains(body, bridgeUserRequestedClose)
}

func consumeBridgeAdditionalMetadata(suffix string) (string, bool) {
	rest, ok := strings.CutPrefix(suffix, bridgeAdditionalMetadataOpen)
	if !ok {
		return suffix, false
	}
	closeAt := strings.Index(rest, bridgeAdditionalMetadataClose)
	if closeAt < 0 || !isCleanBridgeMetadataBody(rest[:closeAt]) {
		return "", false
	}
	return strings.TrimSpace(rest[closeAt+len(bridgeAdditionalMetadataClose):]), true
}

func consumeBridgeUserRequestBlock(suffix, openTag, closeTag string) (string, bool) {
	rest, ok := strings.CutPrefix(suffix, openTag)
	if !ok {
		return suffix, false
	}
	closeAt := strings.Index(rest, closeTag)
	if closeAt < 0 {
		return "", false
	}
	inner := strings.TrimSpace(rest[:closeAt])
	for inner != "" {
		next, consumed := consumeBridgeAdditionalMetadata(inner)
		if !consumed {
			return "", false
		}
		inner = next
	}
	return strings.TrimSpace(rest[closeAt+len(closeTag):]), true
}

func consumeBridgeMetadataSuffix(suffix string) bool {
	sawMetadata := false
	for suffix != "" {
		switch {
		case strings.HasPrefix(suffix, bridgeUserRequestedClose):
			sawMetadata = true
			suffix = strings.TrimSpace(strings.TrimPrefix(suffix, bridgeUserRequestedClose))
		case strings.HasPrefix(suffix, bridgeUserRequestClose):
			sawMetadata = true
			suffix = strings.TrimSpace(strings.TrimPrefix(suffix, bridgeUserRequestClose))
		case strings.HasPrefix(suffix, bridgeUserRequestOpen):
			next, ok := consumeBridgeUserRequestBlock(suffix, bridgeUserRequestOpen, bridgeUserRequestClose)
			if !ok {
				return false
			}
			sawMetadata = true
			suffix = next
		case strings.HasPrefix(suffix, bridgeUserRequestedOpen):
			next, ok := consumeBridgeUserRequestBlock(suffix, bridgeUserRequestedOpen, bridgeUserRequestedClose)
			if !ok {
				return false
			}
			sawMetadata = true
			suffix = next
		case strings.HasPrefix(suffix, bridgeAdditionalMetadataOpen):
			next, ok := consumeBridgeAdditionalMetadata(suffix)
			if !ok {
				return false
			}
			sawMetadata = true
			suffix = next
		default:
			return false
		}
	}
	return sawMetadata
}

func containsToolProtocolMarkup(text string) bool {
	lower := strings.ToLower(text)
	for _, marker := range []string{
		"<function_calls", "</function_calls", "<invoke", "</invoke", "<parameter", "</parameter", "```tool_calls",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// normalizeBridgeToolFrame removes only the bridge metadata that can follow a
// complete XML tool wrapper. Unknown trailing content is deliberately left
// untouched so the caller's strict parser can reject it.
func normalizeBridgeToolFrame(response string) (string, bool) {
	text := strings.TrimSpace(response)
	if !strings.HasPrefix(text, "<function_calls>") {
		return response, false
	}
	closeAt := strings.LastIndex(text, "</function_calls>")
	if closeAt < len("<function_calls>") {
		return response, false
	}
	frameEnd := closeAt + len("</function_calls>")
	suffix := strings.TrimSpace(text[frameEnd:])
	if suffix == "" {
		return text[:frameEnd], true
	}
	if !consumeBridgeMetadataSuffix(suffix) {
		return response, false
	}
	frame := text[:frameEnd]
	// When recognized bridge metadata follows a duplicate closing wrapper,
	// collapse only excess closing tags outside parameter values.
	for {
		prefix, dup := strings.CutSuffix(strings.TrimRightFunc(frame[:len(frame)-len("</function_calls>")], unicode.IsSpace), "</function_calls>")
		if !dup {
			break
		}
		candidate := prefix + "</function_calls>"
		if countOutsideParameterValues(candidate, "<function_calls>") < countOutsideParameterValues(candidate, "</function_calls>") {
			break
		}
		frame = candidate
	}
	return frame, true
}

func ordinaryToolExamplePrefix(prefix string) bool {
	lines := strings.Split(prefix, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			return true
		}
		for _, word := range strings.Fields(line) {
			word = strings.Trim(word, "*_~`\"'.,:;!?()[]{}<>")
			if strings.EqualFold(word, "example") || strings.EqualFold(word, "sample") || strings.EqualFold(word, "documentation") {
				return true
			}
		}
		return false
	}
	return false
}

// completeToolFramePrefix reports the end of a complete, declared batch at
// the start of frame. It tries each structural wrapper close so a literal close
// tag inside a parameter value remains argument data.
func completeToolFramePrefix(frame string, tools []json.RawMessage) (int, bool) {
	text := strings.TrimSpace(frame)
	if !strings.HasPrefix(text, "<function_calls>") {
		return 0, false
	}
	search := len("<function_calls>")
	for search < len(text) {
		closeAt := strings.Index(text[search:], "</function_calls>")
		if closeAt < 0 {
			return 0, false
		}
		end := search + closeAt + len("</function_calls>")
		if _, ok := parseToolCalls(text[:end], tools); ok {
			return end, true
		}
		search = end
	}
	return 0, false
}

// bridgeToolProtocolCandidate distinguishes a structural tool suffix from a
// wrapper shown as ordinary prose. It is recognition only; parsing and
// confirmation still decide whether a call is safe to dispatch.
func bridgeToolProtocolCandidate(prefix, frame string, tools []json.RawMessage) bool {
	if ordinaryToolExamplePrefix(prefix) {
		return false
	}
	text := strings.TrimSpace(frame)
	if !strings.HasPrefix(text, "<function_calls>") {
		return false
	}
	if end, complete := completeToolFramePrefix(text, tools); complete {
		suffix := strings.TrimSpace(text[end:])
		if suffix == "" {
			// Recovery-disabled mixed replies historically remain literal text;
			// only a trailing bridge/protocol suffix needs this final guard.
			return false
		}
		if strings.HasPrefix(suffix, "<") || strings.HasPrefix(suffix, "```tool_calls") {
			return true
		}
		// A non-structural suffix is unsafe only when this is a genuinely
		// mixed reply. Leading wrapper examples intentionally remain text.
		return strings.TrimSpace(prefix) != ""
	}
	return hasBridgeMetadataMarker(text)
}

// parseToolCalls accepts only a complete leading wrapper, and validates the whole
// block before returning any calls.
func parseToolCalls(response string, tools []json.RawMessage) ([]openAIToolCall, bool) {
	calls, _ := parseToolCallsWithReason(response, tools, toolNamesFromSpecs(tools))
	return calls, len(calls) > 0
}

func parseToolCallsWithReason(response string, tools []json.RawMessage, names []string) ([]openAIToolCall, string) {
	return parseToolFrame(response, tools, names, nil)
}

func parseToolFrame(response string, tools []json.RawMessage, names []string, position *int) ([]openAIToolCall, string) {
	if len(names) == 0 {
		return nil, ""
	}
	text := strings.TrimSpace(response)
	if normalized, ok := normalizeBridgeToolFrame(text); ok {
		text = normalized
	}
	for _, wrapper := range toolCallWrappers {
		if rest, leading := strings.CutPrefix(text, wrapper.open); leading {
			if body, complete := strings.CutSuffix(rest, wrapper.close); complete {
				return parseInvokeBatch(body, tools, names, nil, false, position)
			}
			return nil, "unclosed_wrapper"
		}
	}
	return nil, ""
}

// A model can continue a valid call with a simulated bridge transcript. Match
// only the start of the suffix, never markers in arguments or explanatory prose.
var simulatedTurnHeader = regexp.MustCompile(`^--- message(?: [0-9]+)? role=(?:tool|user)(?:[ \t]+(?:name|tool_call_id)=[^\s]+)* ---`)

func simulatedToolTurn(suffix string) bool {
	suffix = strings.TrimSpace(suffix)
	// Some models emit a localized speaker label before the request envelope.
	if label, rest, ok := strings.Cut(suffix, "\n"); ok && (strings.TrimSpace(label) == "ユーザー" || strings.EqualFold(strings.TrimSpace(label), "user")) && strings.HasPrefix(strings.TrimSpace(rest), "<USER_REQUEST>") {
		suffix = strings.TrimSpace(rest)
	}
	if rest, ok := strings.CutPrefix(suffix, "<USER_REQUEST>"); ok {
		suffix = strings.TrimSpace(rest)
	}
	return simulatedTurnHeader.MatchString(suffix) || strings.HasPrefix(suffix, "[The client-side tools listed earlier in this conversation are still available.")
}

// A malformed completion is not an account outage. CPA cools credentials on 502.
func invalidToolCallError() error {
	return pError("invalid_tool_call", "The model returned an invalid client tool call. No tool call was sent. Try the request again.", http.StatusUnprocessableEntity)
}

func unsafeToolFrameError() error {
	return pError(errorCodeRequestScoped, "Could not safely complete this step. No actions from the rejected batch were sent.", http.StatusUnprocessableEntity)
}

// decodeToolReply separates rejected tool attempts from ordinary text without
// exposing arguments in either logs or the client error.
func decodeToolReply(response string, tools []json.RawMessage) ([]openAIToolCall, bool, error) {
	return decodeToolReplyReason(response, tools, nil)
}

func decodeToolReplyReason(response string, tools []json.RawMessage, rejection *string) ([]openAIToolCall, bool, error) {
	return decodeToolFrame(response, tools, rejection, nil)
}

func decodeToolFrame(response string, tools []json.RawMessage, rejection *string, position *int) ([]openAIToolCall, bool, error) {
	names := toolNamesFromSpecs(tools)
	calls, reason := parseToolFrame(response, tools, names, position)
	if len(calls) > 0 || len(names) == 0 {
		return calls, len(calls) > 0, nil
	}
	text := strings.TrimSpace(response)
	for _, wrapper := range toolCallWrappers {
		if body, leading := strings.CutPrefix(text, wrapper.open); leading {
			// A closed example followed by prose still belongs in the text channel,
			// but trailing protocol markup is a malformed call, never literal text.
			if end := strings.LastIndex(body, wrapper.close); end >= 0 && end+len(wrapper.close) < len(body) {
				if _, example := parseToolCalls(text[:len(wrapper.open)+end+len(wrapper.close)], tools); example {
					suffix := body[end+len(wrapper.close):]
					if simulatedToolTurn(suffix) {
						reason = "simulated_tool_turn"
					} else if acpToolBoundary(suffix) == -1 {
						return nil, false, nil
					}
				}
			}
			body = strings.TrimSpace(body)
			if rest, invoke := strings.CutPrefix(body, "<invoke"); invoke && (malformedInvokeRest(rest) || !strings.Contains(body, "<function_calls>")) {
				if rejection != nil {
					*rejection = reason
				}
				log.Printf("cliproxy-antigravity: rejected malformed client tool call (reason=%s tags=%s)", reason, protocolTagShape(text))
				return nil, false, invalidToolCallError()
			}
			break
		}
	}
	if rest, invoke := strings.CutPrefix(text, "<invoke"); invoke && malformedInvokeRest(rest) {
		reason := "unclosed_wrapper"
		if rejection != nil {
			*rejection = reason
		}
		log.Printf("cliproxy-antigravity: rejected malformed client tool call (reason=%s tags=%s)", reason, protocolTagShape(text))
		return nil, false, invalidToolCallError()
	}
	return nil, false, nil
}

func malformedInvokeRest(rest string) bool {
	return rest == "" || strings.HasPrefix(rest, ">") || strings.TrimLeftFunc(rest, unicode.IsSpace) != rest || strings.HasPrefix(rest, "_name")
}

// nextToolDelimiter caches one absolute match (or EOF) per delimiter. Value
// offsets only advance, so each delimiter searches disjoint spans of text even
// when a recovered parameter leaves a cached match for a later call.
func nextToolDelimiter(text, delimiter string, start int, cursor *int) int {
	if *cursor < start {
		if i := strings.Index(text[start:], delimiter); i >= 0 {
			*cursor = start + i
		} else {
			*cursor = len(text)
		}
	}
	return *cursor
}

func parseInvokes(body string, tools []json.RawMessage, names []string, fixes *[]parameterFix) ([]openAIToolCall, string) {
	return parseInvokeBatch(body, tools, names, fixes, false, nil)
}

// A shorthand tag is evidence for matching a separate, strictly parsed
// confirmation only. Never enable it for ordinary tool decoding.
var mixedParameterPattern = regexp.MustCompile(`^<([a-zA-Z_][a-zA-Z_0-9]*)` + `">`)

// jsonContainerEnd returns the end of the first complete JSON container at
// valueStart without repeatedly re-validating prefixes.
// hasInvocationTransition reports a closing invoke tag followed by another
// invocation before the parameter's own closing tag.
func isInvocationOpening(s string) bool {
	const tag = "<invoke"
	if !strings.HasPrefix(s, tag) || len(s) == len(tag) {
		return false
	}
	switch s[len(tag)] {
	case ' ', '\t', '\r', '\n', '>', '/':
		return true
	}
	return false
}

func hasInvocationTransition(value string) bool {
	const invokeClose = "</invoke>"
	for {
		i := strings.Index(value, invokeClose)
		if i < 0 {
			return false
		}
		rest := strings.TrimLeftFunc(value[i+len(invokeClose):], unicode.IsSpace)
		for {
			if strings.HasPrefix(rest, "</function_calls>") {
				rest = strings.TrimLeftFunc(rest[len("</function_calls>"):], unicode.IsSpace)
				continue
			}
			if strings.HasPrefix(rest, "<function_calls>") {
				rest = strings.TrimLeftFunc(rest[len("<function_calls>"):], unicode.IsSpace)
				continue
			}
			break
		}
		if isInvocationOpening(rest) {
			return true
		}
		value = value[i+len(invokeClose):]
	}
}

func jsonContainerEnd(text string, valueStart, limit int) int {
	if valueStart < 0 || valueStart >= limit || limit > len(text) {
		return -1
	}
	dec := json.NewDecoder(strings.NewReader(text[valueStart:limit]))
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return -1
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') {
		return -1
	}
	end := valueStart + int(dec.InputOffset())
	if end < valueStart || end > limit {
		return -1
	}
	return end
}

func hasStructuralParameterOpening(s string) bool {
	for pos := 0; ; {
		i := strings.Index(s[pos:], "<parameter")
		if i < 0 {
			return false
		}
		i += pos
		after := i + len("<parameter")
		if after < len(s) && strings.ContainsRune(" \t\r\n", rune(s[after])) {
			return true
		}
		pos = after
	}
}

// nextStructuralParameterOpen reports a recovered next-parameter boundary.
// Only pure container-valued parameters use missing-close recovery, and only
// after a complete JSON container; literal "<parameter" text inside a value
// stays data.
func nextStructuralParameterOpen(text string, valueStart, limit int, kinds parameterKinds, cursor *int) int {
	if kinds&parameterContainer == 0 || kinds&^parameterContainer != 0 {
		return len(text)
	}
	valueEnd := jsonContainerEnd(text, valueStart, limit)
	if valueEnd < 0 {
		return len(text)
	}
	paramOpen := nextToolDelimiter(text, "<parameter", valueEnd, cursor)
	for paramOpen < len(text) && paramOpen < limit {
		after := paramOpen + len("<parameter")
		if after < len(text) && strings.ContainsRune(" \t\r\n", rune(text[after])) {
			return paramOpen
		}
		paramOpen = nextToolDelimiter(text, "<parameter", after, cursor)
	}
	return len(text)
}

func parseInvokeBatch(body string, tools []json.RawMessage, names []string, fixes *[]parameterFix, mixedCandidate bool, position *int) ([]openAIToolCall, string) {
	propertiesByTool := map[string]map[string]json.RawMessage{}
	for _, raw := range tools {
		var tool struct {
			Function struct {
				Name       string
				Parameters struct{ Properties map[string]json.RawMessage }
			}
		}
		_ = json.Unmarshal(raw, &tool)
		propertiesByTool[tool.Function.Name] = tool.Function.Parameters.Properties
	}
	// Keep body a suffix of text so its length gives its absolute offset.
	body = strings.TrimSpace(body)
	text := body
	nextParamClose, nextParamOpen, nextInvokeClose := -1, -1, -1
	var calls []openAIToolCall
	// Mixed replies sometimes restart the outer wrapper between calls. Only
	// consume wrappers at invocation boundaries, never inside argument data.
	depth, lastOpen := 0, false
	wrapped := mixedCandidate && strings.HasPrefix(body, "<function_calls>")
	for ; body != ""; body = strings.TrimLeftFunc(body, unicode.IsSpace) {
		if wrapped {
			if rest, ok := strings.CutPrefix(body, "<function_calls>"); ok {
				depth++
				lastOpen = true
				body = rest
				continue
			}
			if rest, ok := strings.CutPrefix(body, "</function_calls>"); ok {
				if depth == 0 || lastOpen {
					return nil, "invalid_wrapper"
				}
				depth--
				body = rest
				continue
			}
			if depth == 0 {
				return nil, "outside_wrapper"
			}
			lastOpen = false
		}
		if position != nil {
			*position = len(calls) + 1
		}
		m := invokePattern.FindStringSubmatch(body)
		if m == nil {
			return nil, "invalid_invoke"
		}
		body = strings.TrimLeftFunc(body[len(m[0]):], unicode.IsSpace)
		name := resolveToolName(m[1], names)
		if !slices.Contains(names, name) {
			return nil, "unknown_tool"
		}
		args := map[string]any{}
		for !strings.HasPrefix(body, "</invoke>") {
			param := parameterPattern.FindStringSubmatch(body)
			if param == nil && mixedCandidate {
				param = mixedParameterPattern.FindStringSubmatch(body)
			}
			if param == nil {
				// Log only structural categories, never model-generated names or values.
				shape := "text"
				switch {
				case body == "":
					shape = "end"
				case strings.HasPrefix(body, "<parameter"):
					shape = "parameter_open"
				case strings.HasPrefix(body, "</parameter"):
					shape = "parameter_close"
				case strings.HasPrefix(body, "<invoke"):
					shape = "invoke_open"
				case strings.HasPrefix(body, "</invoke"):
					shape = "invoke_close"
				case strings.HasPrefix(body, "<"):
					shape = "other_tag"
				}
				log.Printf("cliproxy-antigravity: invalid parameter boundary shape=%s call=%d parsed_args=%d", shape, len(calls)+1, len(args))
				return nil, "invalid_parameter_tag"
			}
			key := param[1]
			if key == "" {
				key = param[2]
			}
			schema, declared := propertiesByTool[name][key]
			if !declared {
				return nil, "undeclared_parameter"
			}
			if _, duplicate := args[key]; duplicate {
				return nil, "duplicate_parameter"
			}
			kinds := parameterSchemaKinds(schema)
			valueStart := len(text) - len(body) + len(param[0])
			paramClose := nextToolDelimiter(text, "</parameter>", valueStart, &nextParamClose)
			paramOpen := nextStructuralParameterOpen(text, valueStart, paramClose, kinds, &nextParamOpen)
			recovered := paramClose == len(text) || paramOpen < paramClose
			valueEnd, restStart := paramClose, paramClose
			if recovered && mixedCandidate {
				return nil, "missing_parameter_close"
			}
			if recovered {
				// Use only the first boundary before the explicit close (or EOF).
				// Do not look for a later boundary if validation fails.
				invokeClose := nextToolDelimiter(text, "</invoke>", valueStart, &nextInvokeClose)
				valueEnd = min(paramOpen, invokeClose)
				if valueEnd >= paramClose {
					return nil, "missing_parameter_close"
				}
				restStart = valueEnd
			} else {
				restStart += len("</parameter>")
			}
			body = strings.TrimLeftFunc(text[restStart:], unicode.IsSpace)
			valueText := trimParameterLineBreaks(text[valueStart:valueEnd])
			if !recovered && kinds&^parameterContainer != 0 && hasInvocationTransition(valueText) {
				return nil, "invalid_unclosed_parameter_value"
			}
			if !recovered && hasMismatchedParameterClose(text[valueStart:valueEnd], key, propertiesByTool[name], kinds) {
				return nil, "invalid_parameter_tag"
			}
			args[key] = valueText
			value := strings.TrimSpace(valueText)
			var kind parameterKinds
			if value != "" {
				kind = parameterJSONKind(value[0])
			}
			valid := json.Valid([]byte(value))
			if fixes != nil && !valid && !recovered && kinds == kind && (kind == parameterArray || kind == parameterObject) {
				if fixed, ok := escapeJSXSpace(value); ok {
					start := valueStart + strings.Index(text[valueStart:valueEnd], value)
					*fixes = append(*fixes, parameterFix{start, start + len(value), fixed})
					value, valid = fixed, true
				}
			}
			// Infer a missing delimiter only for a complete JSON container
			// matching a declared container shape. Do not repair free text,
			// ambiguous schemas, or truncated JSON.
			if recovered && (!valid || kinds&^parameterContainer != 0 || kinds&kind == 0) {
				return nil, "invalid_unclosed_parameter_value"
			}
			// When the schema rules out strings, the value must be JSON of
			// an allowed kind; otherwise the whole batch stays text.
			if kinds&(parameterString|parameterUnspecified) == 0 && (!valid || kinds&kind == 0) {
				return nil, "invalid_parameter_value"
			}
			if valid && kind != parameterString && kinds&parameterUnspecified == 0 && kinds&kind != 0 && (kinds&parameterString == 0 || kind&parameterContainer != 0) {
				args[key] = json.RawMessage(value)
			}
		}
		body = body[len("</invoke>"):]
		raw, _ := json.Marshal(args)
		i := len(calls)
		calls = append(calls, openAIToolCall{Index: i, ID: fmt.Sprintf("call_%s_%d", newCallID(), i), Type: "function", Function: openAIFunctionCallDesc{Name: name, Arguments: string(raw)}})
	}
	if lastOpen {
		return nil, "empty_block"
	}
	if len(calls) == 0 {
		return nil, "empty_block"
	}
	return calls, ""
}

// Trim a single formatting line break at each edge, leaving other whitespace intact.
func trimParameterLineBreaks(text string) string {
	if rest, ok := strings.CutPrefix(text, "\r\n"); ok {
		text = rest
	} else {
		text = strings.TrimPrefix(text, "\n")
	}
	if rest, ok := strings.CutSuffix(text, "\r\n"); ok {
		return rest
	}
	return strings.TrimSuffix(text, "\n")
}

type parameterKinds uint8

const (
	parameterString parameterKinds = 1 << iota
	parameterObject
	parameterArray
	parameterOther // non-string scalar
	parameterUnspecified
	parameterContainer = parameterObject | parameterArray
)

func parameterJSONKind(first byte) parameterKinds {
	switch first {
	case '"':
		return parameterString
	case '{':
		return parameterObject
	case '[':
		return parameterArray
	default:
		return parameterOther
	}
}

// parameterSchemaKinds looks only at top-level shape hints for decoding. It
// doesn't resolve references or validate required fields, literals, or nested values.
func parameterSchemaKinds(raw json.RawMessage) parameterKinds {
	var s struct {
		Type                any
		Enum                []json.RawMessage
		Const               json.RawMessage
		AnyOf, OneOf, AllOf []json.RawMessage
	}
	if json.Unmarshal(raw, &s) != nil {
		return parameterUnspecified
	}
	var kinds parameterKinds
	addType := func(name any) {
		switch name {
		case "string":
			kinds |= parameterString
		case "object":
			kinds |= parameterObject
		case "array":
			kinds |= parameterArray
		case "number", "integer", "boolean", "null":
			kinds |= parameterOther
		default:
			kinds |= parameterUnspecified
		}
	}
	switch types := s.Type.(type) {
	case []any:
		for _, name := range types {
			addType(name)
		}
	case nil:
	default:
		addType(types)
	}
	// An explicit type remains a constraint even when a subschema
	// doesn't declare its own type.
	if kinds == 0 {
		for _, literal := range append(s.Enum, s.Const) {
			if len(literal) > 0 {
				kinds |= parameterJSONKind(literal[0])
			}
		}
		for _, branch := range append(s.AnyOf, s.OneOf...) {
			kinds |= parameterSchemaKinds(branch)
		}
	}
	if kinds == 0 {
		kinds = parameterUnspecified
	}
	// Unlike a union, every allOf branch applies. A branch without a
	// known kind doesn't narrow the other branches' type constraints.
	for _, branch := range s.AllOf {
		required := parameterSchemaKinds(branch)
		if required&parameterUnspecified != 0 {
			continue
		}
		if kinds&parameterUnspecified != 0 {
			kinds = required
		} else {
			kinds &= required
		}
	}
	if kinds == 0 {
		return parameterUnspecified
	}
	return kinds
}

// emptyResponseError marks a turn where agy finished successfully without any
// assistant text or client tool call, often because it spent the turn running
// its own built-in tools. An empty completion would make clients retry the
// identical request in a loop. Retryable: a fresh attempt, or
// a fallback model, can still answer.
func emptyResponseError() error {
	return pRetryableError(
		"empty_assistant_response",
		"agy returned no assistant text or client tool call; it may have run its own tools instead of answering. Retry the request or switch models.",
		http.StatusBadGateway,
	)
}

func emptyResponseErrorForStaged(stagedBytes int) error {
	return pRetryableError(
		"empty_assistant_response",
		fmt.Sprintf("agy returned no assistant text after staging a %d-byte prompt: agy may have blocked reading the staged temp file (requires agy >= 1.5.14 auto mode or dangerously_skip_permissions: true without sandbox blocking temp reads); you can also set max_prompt_action: error or max_prompt_bytes: 0", stagedBytes),
		http.StatusBadGateway,
	)
}

// emptyPrintResponseError explains an empty print-mode turn. agy cancels the
// turn on the first soft-denied native tool call, so whenever it reports one,
// that tool is the cause and is named instead of guessing at the staged read.
func emptyPrintResponseError(stagedBytes int, denied []agyDeniedAction, denyEnabled bool) error {
	var names []string
	readDenied, covered := false, false
	for _, action := range denied {
		name := strings.TrimSpace(action.DisplayName)
		kind := strings.TrimSpace(action.Action)
		if kind == "read_file" || strings.EqualFold(name, "read") {
			readDenied = true
		}
		if coveredByNativeToolDeny(kind) {
			covered = true
		}
		switch {
		case name != "" && kind != "" && !strings.EqualFold(name, kind):
			name += " (" + kind + ")"
		case name == "":
			name = kind
		}
		if name != "" {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		if stagedBytes > 0 {
			return emptyResponseErrorForStaged(stagedBytes)
		}
		return emptyResponseError()
	}
	staged := ""
	if stagedBytes > 0 {
		staged = fmt.Sprintf(" after staging a %d-byte prompt", stagedBytes)
	}
	advice := "Retry the request or use mode: acp"
	if covered && !denyEnabled {
		advice = "Retry the request, use mode: acp, or set deny_native_tools: true so the model gets a tool error and can recover (it replaces the deny rules in agy's settings.json for each print run)"
	}
	if readDenied && stagedBytes > 0 {
		advice += "; if the denied read was the staged prompt file, allow read_file for the staging directory (agy >= 1.5.14 auto mode allows it) or set max_prompt_action: error or max_prompt_bytes: 0"
	}
	return pRetryableError(
		"empty_assistant_response",
		fmt.Sprintf("agy returned no assistant text%s: print mode soft-denied the native tool call %s and cancelled the turn. %s", staged, strings.Join(names, ", "), advice),
		http.StatusBadGateway,
	)
}

// promptTooLargeError marks a request that exceeded max_prompt_bytes when
// max_prompt_action is set to error. Non-retryable at the same payload so
// clients know to compact before retrying.
func promptTooLargeError(promptBytes, limit int) error {
	return promptTooLargeErrorWithContext(promptBytes, limit, 0, 0)
}

func promptTooLargeErrorWithContext(promptBytes, limit, msgCount, toolCount int) error {
	if msgCount > 0 || toolCount > 0 {
		return pError(
			errorCodeRequestScoped,
			fmt.Sprintf("built prompt is %d bytes (%d messages, %d tools), exceeding max_prompt_bytes (%d); compact the conversation or raise max_prompt_bytes", promptBytes, msgCount, toolCount, limit),
			http.StatusRequestEntityTooLarge,
		)
	}
	return pError(
		errorCodeRequestScoped,
		fmt.Sprintf("built prompt is %d bytes, exceeding max_prompt_bytes (%d); compact the conversation or raise max_prompt_bytes", promptBytes, limit),
		http.StatusRequestEntityTooLarge,
	)
}

func newCallID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err == nil {
		return hex.EncodeToString(buf)
	}
	return fmt.Sprintf("%d", time.Now().UnixNano())
}

// streamWantsUsage reports whether a stream should end with a usage chunk.
// Direct OpenAI routes honor stream_options.include_usage; translated routes
// (Gemini, Claude, Responses) always need the usage chunk so CLIProxyAPI can
// populate usageMetadata and cached-token counts even when SourceFormat is "openai".
func streamWantsUsage(req rpcExecutorRequest) bool {
	path, _ := req.Metadata["request_path"].(string)
	if path == "/v1/chat/completions" || path == "/v1/completions" {
		return requestWantsUsage(req.Payload)
	}
	if path != "" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(req.SourceFormat)) {
	case "", "openai", "chat-completions", "openai-chat":
		return requestWantsUsage(req.Payload)
	default:
		return true
	}
}

func requestWantsUsage(raw []byte) bool {
	req, err := decodeChatRequest(raw)
	return err == nil && req.StreamOptions.IncludeUsage
}

func estimateTokens(text string) int {
	n := utf8.RuneCountInString(text)
	if n == 0 {
		return 0
	}
	return (n + 3) / 4
}

func makeChatCompletion(requestedModel string, tools []json.RawMessage, result agyResult) ([]byte, error) {
	model := displayModel(requestedModel)
	toolCalls, isToolCall, err := decodeToolReply(result.Response, tools)
	if err != nil {
		return nil, err
	}
	if !isToolCall && strings.TrimSpace(result.Response) == "" {
		return nil, emptyResponseError()
	}

	var message map[string]any
	var finishReason string
	if isToolCall {
		finishReason = "tool_calls"
		message = map[string]any{
			"role":       "assistant",
			"content":    nil,
			"tool_calls": toolCalls,
		}
	} else {
		finishReason = "stop"
		message = map[string]any{
			"role":    "assistant",
			"content": result.Response,
		}
	}

	payload := map[string]any{
		"id":      newCompletionID(),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
			"finish_reason": finishReason,
		}},
		"usage": openAIUsage(result.Usage),
	}
	if result.ConversationID != "" {
		payload["conversation_id"] = result.ConversationID
	}
	return json.Marshal(payload)
}

func openAIUsage(usage agyUsage) map[string]any {
	if usage.latest != nil {
		usage = *usage.latest
	}
	total := usage.TotalTokens
	if total == 0 {
		total = usage.InputTokens + usage.OutputTokens
	}
	out := map[string]any{
		"prompt_tokens":     usage.InputTokens,
		"completion_tokens": usage.OutputTokens,
		"total_tokens":      total,
	}
	if usage.ThinkingTokens > 0 {
		out["completion_tokens_details"] = map[string]any{"reasoning_tokens": usage.ThinkingTokens}
	}
	if usage.CacheReadTokens > 0 {
		out["prompt_tokens_details"] = map[string]any{"cached_tokens": usage.CacheReadTokens}
	}
	return out
}

func displayModel(model string) string {
	if strings.TrimSpace(model) == "" {
		return "agy/default"
	}
	return model
}

func newCompletionID() string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err == nil {
		return "chatcmpl-agy-" + hex.EncodeToString(buf)
	}
	return fmt.Sprintf("chatcmpl-agy-%d", time.Now().UnixNano())
}

func makeChatChunk(id string, created int64, model string, delta map[string]any, finishReason *string, usage map[string]any, conversationID string) []byte {
	choice := map[string]any{
		"index": 0,
		"delta": delta,
	}
	if finishReason == nil {
		choice["finish_reason"] = nil
	} else {
		choice["finish_reason"] = *finishReason
	}
	body := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": created,
		"model":   model,
		"choices": []any{choice},
	}
	if strings.TrimSpace(conversationID) != "" {
		body["conversation_id"] = strings.TrimSpace(conversationID)
	}
	if usage != nil {
		body["choices"] = []any{}
		body["usage"] = usage
	}
	raw, _ := json.Marshal(body)
	return raw
}

var (
	chatStreamEmitChunk = emitPluginStreamChunk
	chatStreamClose     = closePluginStream
)

// chatStream writes Chat Completions chunks to a plugin stream. The role chunk waits
// for the first real output (or keepalive tick after startup) so startup errors can
// still reach the host's retry path.
type chatStream struct {
	mu             sync.Mutex
	streamID       string
	completionID   string
	created        int64
	model          string
	conversationID string
	rawChunks      bool
	sentRole       bool
	closed         bool
	emitChunk      func(string, []byte) error
	closeStream    func(string, error)
	keepaliveStop  chan struct{}
	keepaliveErr   error
	keepaliveOnce  sync.Once
	keepaliveWG    sync.WaitGroup

	output           executorOutput
	search           *searchTurn
	pendingToolCalls []openAIToolCall
}

func newChatStream(req rpcExecutorRequest, conversationID string) *chatStream {
	path, _ := req.Metadata["request_path"].(string)
	return &chatStream{
		streamID:       req.StreamID,
		completionID:   newCompletionID(),
		created:        time.Now().Unix(),
		model:          displayModel(req.Model),
		conversationID: conversationID,
		// The OpenAI HTTP handlers frame plain JSON chunks and send [DONE].
		// Other entrypoints may translate these chunks as SSE, so keep that framing.
		// Gemini output goes out as bare JSON objects: the host frames them for the client.
		rawChunks:   geminiOutput(req) || path == "/v1/chat/completions" || path == "/v1/completions",
		emitChunk:   chatStreamEmitChunk,
		closeStream: chatStreamClose,
		output:      outputFor(req),
	}
}

// reportSearch makes the finish chunk carry the turn's groundingMetadata.
func (s *chatStream) reportSearch(turn *searchTurn) {
	s.mu.Lock()
	s.search = turn
	s.mu.Unlock()
}

func (s *chatStream) setConversationID(conversationID string) {
	s.mu.Lock()
	s.conversationID = conversationID
	s.mu.Unlock()
}

func (s *chatStream) hasSent() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sentRole
}

func (s *chatStream) sendLocked(delta map[string]any, finishReason *string, usage map[string]any) error {
	chunk, ok := s.output.streamChunk(s, delta, finishReason, usage)
	if !ok {
		return nil
	}
	return s.emitChunk(s.streamID, chunk)
}

func (s *chatStream) emitLocked(delta map[string]any, finishReason *string, usage map[string]any) error {
	if s.closed {
		return errors.New("stream already closed")
	}
	if !s.sentRole {
		if err := s.sendLocked(map[string]any{"role": "assistant"}, nil, nil); err != nil {
			return err
		}
		s.sentRole = true
	}
	return s.sendLocked(delta, finishReason, usage)
}

func (s *chatStream) emit(delta map[string]any, finishReason *string, usage map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.emitLocked(delta, finishReason, usage)
}

func (s *chatStream) keepaliveFailure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keepaliveErr
}

func (s *chatStream) emitKeepalive(stop <-chan struct{}) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-stop:
		return nil
	default:
	}
	if s.closed {
		return nil
	}
	if err := s.emitLocked(map[string]any{"content": ""}, nil, nil); err != nil {
		s.keepaliveErr = err
		return err
	}
	return nil
}

// startKeepalive emits no-op content deltas on interval until stopKeepalive or
// terminal closure. If an emission fails, onErr runs so the caller can abort the
// upstream execution immediately. Tests can pass any positive duration; config enforces >= 15s.
func (s *chatStream) startKeepalive(interval time.Duration, onErr func(error)) {
	if interval <= 0 {
		return
	}
	s.mu.Lock()
	if s.closed || s.keepaliveStop != nil {
		s.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	s.keepaliveStop = stop
	s.keepaliveWG.Add(1)
	s.mu.Unlock()

	safeGo("streamKeepalive", func() {
		defer s.keepaliveWG.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if err := s.emitKeepalive(stop); err != nil {
					if onErr != nil {
						onErr(err)
					}
					return
				}
			}
		}
	})
}

// stopKeepalive stops the keepalive ticker and waits for any in-flight tick
// emission to finish before terminal chunks or [DONE] are written.
func (s *chatStream) stopKeepalive() {
	s.mu.Lock()
	stop := s.keepaliveStop
	s.mu.Unlock()
	if stop == nil {
		return
	}
	s.keepaliveOnce.Do(func() { close(stop) })
	s.keepaliveWG.Wait()
}

func (s *chatStream) finish() {
	s.stopKeepalive()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	streamID, rawChunks, emitChunk, closeStream := s.streamID, s.rawChunks, s.emitChunk, s.closeStream
	s.mu.Unlock()
	finishPluginStream(streamID, rawChunks, emitChunk, closeStream)
}

func (s *chatStream) closeError(err error) {
	s.stopKeepalive()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	streamID, closeStream := s.streamID, s.closeStream
	s.mu.Unlock()
	closeStream(streamID, err)
}

// isPathUnder reports whether path is base or below it, comparing cleaned paths.
func isPathUnder(path, base string) bool {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	absBase, err := filepath.Abs(base)
	if err != nil {
		return false
	}
	absPath, absBase = filepath.Clean(absPath), filepath.Clean(absBase)
	if absPath == absBase {
		return true
	}
	return strings.HasPrefix(absPath, absBase+string(filepath.Separator))
}
