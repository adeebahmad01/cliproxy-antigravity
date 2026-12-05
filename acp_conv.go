package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// Session reuse: Antigravity only hits its prompt cache inside one session, so a finished turn stays
// open under a fingerprint of the transcript the client will resend and the next turn continues it.

const (
	acpConvIdleTTL   = 30 * time.Minute
	acpConvMax       = 256
	acpMaxChunkBytes = 100000 // 100 KB per chunk for full-history replay
)

// acpMaxChunkBytesOverride allows unit tests to override the chunk size limit.
var acpMaxChunkBytesOverride int

type acpConv struct {
	client    *acpClient
	sessionID string
	lastUsed  time.Time
}

var acpConvs = struct {
	sync.Mutex
	m map[string]*acpConv
}{m: map[string]*acpConv{}}

// takeConv removes the conversation stored under key, so two requests never share a live turn.
func takeConv(key string) *acpConv {
	acpConvs.Lock()
	c := acpConvs.m[key]
	delete(acpConvs.m, key)
	acpConvs.Unlock()
	if c == nil || !c.client.alive() {
		return nil
	}
	return c
}

func putConv(key string, c *acpConv) {
	c.lastUsed = time.Now()
	var evict []*acpConv
	acpConvs.Lock()
	if old := acpConvs.m[key]; old != nil && old != c {
		evict = append(evict, old)
	}
	acpConvs.m[key] = c
	for k, v := range acpConvs.m {
		if v != c && (time.Since(v.lastUsed) > acpConvIdleTTL || !v.client.alive()) {
			evict = append(evict, v)
			delete(acpConvs.m, k)
		}
	}
	for len(acpConvs.m) > acpConvMax {
		oldestKey := ""
		var oldest *acpConv
		for k, v := range acpConvs.m {
			if oldest == nil || v.lastUsed.Before(oldest.lastUsed) {
				oldestKey, oldest = k, v
			}
		}
		delete(acpConvs.m, oldestKey)
		evict = append(evict, oldest)
	}
	acpConvs.Unlock()
	for _, v := range evict {
		v := v
		safeGo("closeConv", func() { v.client.closeSession(v.sessionID) })
	}
}

// restoreConv puts an unused conversation back unless a newer entry already replaced key.
func restoreConv(key string, c *acpConv) {
	if c == nil || !c.client.alive() {
		return
	}
	closeUnused := false
	acpConvs.Lock()
	if existing := acpConvs.m[key]; existing == nil {
		c.lastUsed = time.Now()
		acpConvs.m[key] = c
	} else if existing != c {
		closeUnused = true
	}
	acpConvs.Unlock()
	if closeUnused {
		safeGo("closeConv", func() { c.client.closeSession(c.sessionID) })
	}
}

func dropAllConvs() {
	acpConvs.Lock()
	acpConvs.m = map[string]*acpConv{}
	acpConvs.Unlock()
}

// acpPlan carries the prompts for a request: when a stored session matches the history, only
// follow is built up front so historical attachment URLs are only fetched on a cache miss/replay.
type acpPlan struct {
	full      []acpPromptBlock
	hasFull   bool
	chunks    [][]acpPromptBlock
	hasChunks bool
	follow    []acpPromptBlock
	reuse     *acpConv
	scope     string
	tools     []json.RawMessage
	messages  []chatMessage
	chatReq   chatCompletionRequest
	opts      agyOptions
	cfg       pluginConfig
	debug     string
	mediaRefs []string
	// staged lists the prompt files written for this request; stagedBytes is the size of the latest.
	staged      []string
	stagedBytes int
}

func (p *acpPlan) ensureFull() ([]acpPromptBlock, error) {
	if p.hasFull {
		return p.full, nil
	}
	full, paths, err := buildACPBlocks(p)
	if err != nil {
		return nil, err
	}
	p.full = full
	p.hasFull = true
	p.mediaRefs = append(p.mediaRefs, paths...)
	return p.full, nil
}

func (p *acpPlan) releaseMedia() {
	if len(p.mediaRefs) > 0 {
		releaseMediaRefs(p.mediaRefs)
		p.mediaRefs = nil
	}
}

// maxChunkBytes returns the effective chunk size limit, respecting test override.
func (p *acpPlan) maxChunkBytes() int {
	if acpMaxChunkBytesOverride > 0 {
		return acpMaxChunkBytesOverride
	}
	return acpMaxChunkBytes
}

// ensureChunks builds and returns the prompt chunks for full-history replay.
// If the full prompt fits within maxChunkBytes (or there's only 1 message), returns a single chunk
// and applies max_prompt_bytes (413 or staging) when configured.
// Otherwise splits into multiple chunks: historical messages in leading chunks, tail messages in final chunk.
// Media refs are acquired during buildChunks and tracked in p.mediaRefs for cleanup.
func (p *acpPlan) ensureChunks() ([][]acpPromptBlock, error) {
	if p.hasChunks {
		return p.chunks, nil
	}

	if len(p.chatReq.Messages) == 0 {
		return nil, nil
	}

	maxBytes := p.maxChunkBytes()

	// Build chunks directly without calling buildACPBlocks (which would enforce MaxPromptBytes
	// and fetch media before we have a chance to chunk).
	chunks, err := p.buildChunks(maxBytes)
	if err != nil {
		// On error, release any media refs acquired during partial buildChunks.
		p.releaseMedia()
		return nil, err
	}

	// Fast path: single chunk (either because only 1 message, or everything fit).
	if len(chunks) == 1 {
		if singleText, ok := chunks[0][0]["text"].(string); ok {
			limited, err := p.applyPromptLimit(singleText, len(p.chatReq.Messages), false)
			if err != nil {
				p.releaseMedia()
				return nil, err
			}
			chunks[0][0]["text"] = limited
		}
		p.chunks = chunks
		p.hasChunks = true
		p.full = chunks[0]
		p.hasFull = true
		return p.chunks, nil
	}

	// Multi-chunk: enforce cfg.MaxPromptBytes on the FINAL chunk only.
	if p.cfg.MaxPromptBytes > 0 {
		finalChunk := chunks[len(chunks)-1]
		finalSize := p.estimatePromptBytes(finalChunk)
		if finalSize > p.cfg.MaxPromptBytes {
			if p.cfg.MaxPromptAction == promptActionError {
				p.releaseMedia()
				return nil, promptTooLargeErrorWithContext(finalSize, p.cfg.MaxPromptBytes, len(p.chatReq.Messages), len(p.chatReq.Tools))
			}
			if finalText, ok := finalChunk[0]["text"].(string); ok {
				limited, err := p.applyPromptLimit(finalText, len(p.chatReq.Messages), true)
				if err != nil {
					p.releaseMedia()
					return nil, err
				}
				finalChunk[0]["text"] = limited
			}
		}
	}

	p.chunks = chunks
	p.hasChunks = true
	return p.chunks, nil
}

// estimatePromptBytes estimates the byte size of the text content in prompt blocks.
func (p *acpPlan) estimatePromptBytes(blocks []acpPromptBlock) int {
	var total int
	for _, b := range blocks {
		if t, ok := b["text"].(string); ok {
			total += len(t)
		}
	}
	return total
}

// buildChunks splits the full prompt into chunks for replay.
// The tail (messages after the last assistant turn, or at least the final user turn) is kept together in the final chunk.
// Historical messages are split into leading chunks, each <= maxBytes.
// Non-final chunks end with a "DO NOT ANSWER YET" marker.
// The final chunk includes the tail and a tool reminder if tools are present.
func (p *acpPlan) buildChunks(maxBytes int) ([][]acpPromptBlock, error) {
	// Guard against empty messages.
	if len(p.chatReq.Messages) == 0 {
		return nil, nil
	}

	// Format each message individually with its attachments.
	type formattedMsg struct {
		text        string
		attachments []acpPromptBlock
		byteSize    int
	}
	hasTools := len(p.chatReq.Tools) > 0
	workdir := p.cfg.Workdir

	// Build the bridge header + tool instruction (goes in chunk 0).
	var header strings.Builder
	header.WriteString(bridgePreamble(false))
	if hasTools {
		writeToolInstruction(&header, p.chatReq.Tools)
	}
	headerText := header.String()

	var formatted []formattedMsg
	totalFormattedBytes := 0
	for i, msg := range p.chatReq.Messages {
		var attachments []acpPromptBlock
		content, err := messageContent(msg.Content, workdir, &attachments)
		if err != nil {
			for _, fm := range formatted {
				releaseMediaRefs(mediaPathsFromBlocks(fm.attachments))
			}
			return nil, pError(errorCodeRequestScoped, fmt.Sprintf("message %d: %v", i+1, err), http.StatusBadRequest)
		}
		var b strings.Builder
		b.WriteString("--- message ")
		b.WriteString(fmt.Sprintf("%d", i+1))
		b.WriteString(" role=")
		role := strings.TrimSpace(strings.ToLower(msg.Role))
		if role == "" {
			role = "user"
		}
		b.WriteString(role)
		if msg.Name != "" {
			b.WriteString(" name=" + msg.Name)
		}
		if msg.ToolCallID != "" {
			b.WriteString(" tool_call_id=" + msg.ToolCallID)
		}
		b.WriteString(" ---\n")
		if content != "" {
			b.WriteString(strings.TrimRight(content, "\n") + "\n")
		}
		if len(msg.ToolCalls) > 0 && string(msg.ToolCalls) != "null" && string(msg.ToolCalls) != "[]" {
			b.WriteString("Prior assistant tool calls:\n")
			b.WriteString(compactJSON(string(msg.ToolCalls)))
			b.WriteByte('\n')
		}
		msgText := b.String()
		formatted = append(formatted, formattedMsg{
			text:        msgText,
			attachments: attachments,
			byteSize:    len(msgText),
		})
		totalFormattedBytes += len(msgText)
	}

	// Fast path: single message OR everything fits in one chunk (header + all messages).
	if len(p.chatReq.Messages) <= 1 || len(headerText)+totalFormattedBytes <= maxBytes {
		var b strings.Builder
		b.WriteString(headerText)
		for _, fm := range formatted {
			b.WriteString(fm.text)
		}
		if hasTools {
			b.WriteString("\n[The client-side tools listed earlier in this conversation are still available. To call one, reply ONLY with a ```tool_calls JSON block as instructed earlier.]\n")
		}
		allAttachments := make([]acpPromptBlock, 0)
		for _, fm := range formatted {
			allAttachments = append(allAttachments, fm.attachments...)
		}
		p.mediaRefs = append(p.mediaRefs, mediaPathsFromBlocks(allAttachments)...)
		chunk := []acpPromptBlock{{"type": "text", "text": b.String()}}
		chunk = append(chunk, allAttachments...)
		return [][]acpPromptBlock{chunk}, nil
	}

	// Find the tail start index: after the last assistant message.
	lastAssistant := lastAssistantIndex(p.chatReq.Messages)
	var tailStart int
	if lastAssistant < 0 {
		// No assistant messages: only the LAST user message is the "tail".
		// Earlier user messages become historical replay.
		tailStart = len(p.chatReq.Messages) - 1
		if tailStart < 0 {
			tailStart = 0
		}
	} else {
		tailStart = lastAssistant + 1
		if tailStart >= len(p.chatReq.Messages) {
			tailStart = len(p.chatReq.Messages) - 1
		}
	}

	type chunkData struct {
		text        string
		attachments []acpPromptBlock
	}

	var historicalChunks []chunkData
	var currentText string
	var currentAttachments []acpPromptBlock
	currentBytes := 0

	// Footer budget for replay marker: "\n[HISTORY REPLAY PART X/Y - DO NOT ANSWER YET. Reply with OK only.]\n"
	const footerBudget = 85
	effectiveMaxBytes := maxBytes - footerBudget
	if effectiveMaxBytes < 1 {
		effectiveMaxBytes = maxBytes // fallback if maxBytes is absurdly small
	}

	// Track whether current chunk has any message content (beyond header for chunk 0).
	hasChunkContent := false

	// Chunk 0 starts with header.
	currentText = headerText
	currentBytes = len(headerText)

	// Process historical messages (0 to tailStart-1).
	for i := 0; i < tailStart; i++ {
		msg := formatted[i]
		msgText := msg.text
		msgBytes := msg.byteSize

		// Truncate if single message too large.
		if msgBytes > effectiveMaxBytes {
			msgText, msgBytes = truncateHistoricalMessage(msgText, effectiveMaxBytes)
		}

		// Check if adding this message would exceed the limit.
		// Flush whenever current chunk has content and adding message would exceed limit.
		// This includes chunk 0 (which has headerText) so header+msg[0] never exceeds effectiveMaxBytes.
		willExceed := currentBytes+msgBytes > effectiveMaxBytes && currentBytes > 0

		if willExceed {
			// Flush current historical chunk.
			historicalChunks = append(historicalChunks, chunkData{
				text:        currentText,
				attachments: currentAttachments,
			})
			currentText = ""
			currentAttachments = nil
			currentBytes = 0
			hasChunkContent = false
		}

		currentText += msgText
		currentBytes += msgBytes
		currentAttachments = append(currentAttachments, msg.attachments...)
		hasChunkContent = true
	}

	// Flush last historical chunk if it has any message content.
	if hasChunkContent || (tailStart == 0 && len(headerText) > 0) {
		historicalChunks = append(historicalChunks, chunkData{
			text:        currentText,
			attachments: currentAttachments,
		})
	}

	// Build final chunk with tail messages (tailStart to end).
	// If tail messages exceed maxBytes, keep only the last message(s) that fit.
	var finalText strings.Builder
	var finalAttachments []acpPromptBlock
	finalBytes := 0

	// Process tail messages in reverse to prioritize the latest ones.
	var tailTexts []string
	var tailAttachments [][]acpPromptBlock
	for i := len(formatted) - 1; i >= tailStart; i-- {
		msg := formatted[i]
		if finalBytes+msg.byteSize > maxBytes && finalBytes > 0 {
			break
		}
		tailTexts = append([]string{msg.text}, tailTexts...)
		tailAttachments = append([][]acpPromptBlock{msg.attachments}, tailAttachments...)
		finalBytes += msg.byteSize
	}
	for _, t := range tailTexts {
		finalText.WriteString(t)
	}
	for _, atts := range tailAttachments {
		finalAttachments = append(finalAttachments, atts...)
	}

	if hasTools {
		finalText.WriteString("\n[The client-side tools listed earlier in this conversation are still available. To call one, reply ONLY with a ```tool_calls JSON block as instructed earlier.]\n")
	}

	// Now assemble all chunks with proper part numbers.
	totalParts := len(historicalChunks) + 1
	var chunks [][]acpPromptBlock

	for idx, hc := range historicalChunks {
		chunkText := hc.text
		if idx < totalParts-1 {
			chunkText += fmt.Sprintf("\n[HISTORY REPLAY PART %d/%d - DO NOT ANSWER YET. Reply with OK only.]\n", idx+1, totalParts)
		}
		chunk := []acpPromptBlock{{"type": "text", "text": chunkText}}
		chunk = append(chunk, hc.attachments...)
		chunks = append(chunks, chunk)
	}

	// Final chunk.
	finalChunk := []acpPromptBlock{{"type": "text", "text": finalText.String()}}
	finalChunk = append(finalChunk, finalAttachments...)
	chunks = append(chunks, finalChunk)

	// Track all media refs across chunks.
	for _, chunk := range chunks {
		for _, block := range chunk {
			if block["type"] != "text" {
				p.mediaRefs = append(p.mediaRefs, mediaPathsFromBlocks([]acpPromptBlock{block})...)
			}
		}
	}

	return chunks, nil
}

// truncateHistoricalMessage truncates a single formatted message to fit within maxBytes,
// keeping the message header ("--- message N role=... ---") and adding a truncation marker.
// Returns the truncated text and its byte size.
func truncateHistoricalMessage(msgText string, maxBytes int) (string, int) {
	// Find the header end (after "--- message N role=... ---\n")
	headerEnd := strings.Index(msgText, " ---\n")
	if headerEnd == -1 {
		headerEnd = 0
	} else {
		headerEnd += len(" ---\n")
	}

	// Available space for body + truncation marker.
	const truncMarker = "\n...[truncated historical message]...\n"
	available := maxBytes - headerEnd - len(truncMarker)
	if available < 1 {
		// Not enough space even for header + marker; just return header + marker (may exceed maxBytes slightly).
		keep := msgText[:headerEnd] + truncMarker
		return keep, len(keep)
	}

	// Take as much of the body as fits, respecting UTF-8 rune boundaries.
	body := msgText[headerEnd:]
	if len(body) <= available {
		return msgText, len(msgText)
	}

	// Truncate at rune boundary.
	truncatedBody := body[:available]
	// Ensure we don't cut a rune in half.
	for len(truncatedBody) > 0 {
		r, size := utf8.DecodeLastRuneInString(truncatedBody)
		if r != utf8.RuneError || size > 1 {
			break
		}
		if utf8.ValidString(truncatedBody) {
			break
		}
		truncatedBody = truncatedBody[:len(truncatedBody)-1]
	}

	keep := msgText[:headerEnd] + truncatedBody + truncMarker
	return keep, len(keep)
}

// release runs when the turn has ended, so agy has already read any staged prompt file.
func (p *acpPlan) release() {
	p.releaseMedia()
	for _, path := range p.staged {
		removeStagedPrompt(path)
	}
	p.staged = nil
}

// applyPromptLimit rejects or stages text over max_prompt_bytes: agy acp drops the tail of long inline input.
func (p *acpPlan) applyPromptLimit(text string, messages int, followUp bool) (string, error) {
	limit := p.cfg.MaxPromptBytes
	if limit <= 0 || len(text) <= limit {
		return text, nil
	}
	kind, tools := "prompt", len(p.tools)
	if followUp {
		kind = "follow-up prompt"
	}
	if p.cfg.MaxPromptAction == promptActionError {
		log.Printf("cliproxy-antigravity: rejecting oversized acp %s (%d bytes > max_prompt_bytes=%d, messages=%d, tools=%d, model=%s)", kind, len(text), limit, messages, tools, p.opts.NativeModel)
		return "", promptTooLargeErrorWithContext(len(text), limit, messages, tools)
	}
	if !followUp {
		text = withStagedPreamble(text)
	}
	path, err := writePromptFile(text)
	if err != nil {
		return "", pError("prompt_staging_failed", "failed to stage the oversized prompt: "+err.Error(), http.StatusInternalServerError)
	}
	p.staged = append(p.staged, path)
	p.stagedBytes = len(text)
	log.Printf("cliproxy-antigravity: staged oversized acp %s (%d bytes > max_prompt_bytes=%d, messages=%d, tools=%d, model=%s)", kind, len(text), limit, messages, tools, p.opts.NativeModel)
	if followUp {
		return followUpHandoffPrompt(path, len(text), tools > 0), nil
	}
	return fileHandoffPromptFor(path, len(text), tools > 0), nil
}

func convScope(cfg pluginConfig, opts agyOptions) string {
	return cfg.AccountHome + "\x00" + cfg.Workdir + "\x00" + opts.NativeModel + "\x00" + opts.ReasoningEffort
}

func planACP(req rpcExecutorRequest, opts agyOptions, cfg pluginConfig) (*acpPlan, error) {
	chatReq, err := decodeChatRequest(req.Payload)
	if err != nil {
		return nil, err
	}
	plan := &acpPlan{
		scope:    convScope(cfg, opts),
		tools:    chatReq.Tools,
		messages: chatReq.Messages,
		chatReq:  chatReq,
		opts:     opts,
		cfg:      cfg,
		debug:    cfg.ConvDebugFile,
	}
	last := lastAssistantIndex(chatReq.Messages)
	if last < 0 || last == len(chatReq.Messages)-1 {
		convDebug(plan.debug, map[string]any{"event": "lookup", "skip": "no assistant turn", "n": len(chatReq.Messages), "src": req.SourceFormat})
		if _, err := plan.ensureChunks(); err != nil {
			return nil, err
		}
		return plan, nil
	}
	key := convKey(plan.scope, plan.tools, chatReq.Messages[:last+1])
	conv := takeConv(key)
	convDebug(plan.debug, map[string]any{"event": "lookup", "key": key[:12], "hit": conv != nil, "n": len(chatReq.Messages),
		"tools": len(chatReq.Tools), "scope": plan.scope, "src": req.SourceFormat, "msgs": describeMessages(chatReq.Messages[:last+1])})
	if conv != nil {
		var attachments []acpPromptBlock
		text, err := buildFollowUpPrompt(chatReq.Messages[last+1:], len(chatReq.Tools) > 0, cfg.Workdir, &attachments)
		if err == nil {
			if text, err = plan.applyPromptLimit(text, len(chatReq.Messages)-(last+1), true); err != nil {
				releaseMediaRefs(mediaPathsFromBlocks(attachments))
			}
		}
		if err == nil {
			plan.reuse = conv
			plan.follow = append([]acpPromptBlock{{"type": "text", "text": text}}, attachments...)
			plan.mediaRefs = append(plan.mediaRefs, mediaPathsFromBlocks(attachments)...)
			return plan, nil
		}
		restoreConv(key, conv)
		return nil, err
	}
	if _, err := plan.ensureChunks(); err != nil {
		return nil, err
	}
	return plan, nil
}

// retainConv keeps a finished turn's session for the request that will carry this reply as history.
func (p *acpPlan) retainConv(conv *acpConv, reply string, toolCalls []openAIToolCall, isToolCall bool) {
	if conv == nil {
		return
	}
	if !isToolCall && strings.TrimSpace(reply) == "" {
		safeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		return
	}
	assistant := chatMessage{Role: "assistant"}
	if isToolCall {
		assistant.Content = json.RawMessage("null")
		assistant.ToolCalls, _ = json.Marshal(toolCalls)
	} else {
		assistant.Content, _ = json.Marshal(reply)
	}
	history := append(append([]chatMessage(nil), p.messages...), assistant)
	key := convKey(p.scope, p.tools, history)
	convDebug(p.debug, map[string]any{"event": "store", "key": key[:12], "n": len(history), "tools": len(p.tools),
		"scope": p.scope, "msgs": describeMessages(history)})
	putConv(key, conv)
}

func lastAssistantIndex(messages []chatMessage) int {
	for i := len(messages) - 1; i >= 0; i-- {
		if strings.EqualFold(strings.TrimSpace(messages[i].Role), "assistant") {
			return i
		}
	}
	return -1
}

func startsWithSlash(text string) bool {
	return strings.HasPrefix(strings.TrimLeftFunc(text, unicode.IsSpace), "/")
}

func buildFollowUpPrompt(messages []chatMessage, hasTools bool, workdir string, attachments *[]acpPromptBlock) (string, error) {
	if !hasTools && len(messages) == 1 && canonRole(messages[0].Role) == "user" {
		content, err := messageContent(messages[0].Content, workdir, attachments)
		if err != nil {
			return "", err
		}
		// Never pass a bare "/" message to agy acp, which has no --disable-slash-commands flag.
		if !startsWithSlash(content) {
			return content, nil
		}
	}
	var b strings.Builder
	for i, msg := range messages {
		content, err := messageContent(msg.Content, workdir, attachments)
		if err != nil {
			return "", fmt.Errorf("message %d: %w", i+1, err)
		}
		b.WriteString("--- message role=" + canonRole(msg.Role))
		if msg.Name != "" {
			b.WriteString(" name=" + msg.Name)
		}
		if msg.ToolCallID != "" {
			b.WriteString(" tool_call_id=" + msg.ToolCallID)
		}
		b.WriteString(" ---\n")
		if content != "" {
			b.WriteString(strings.TrimRight(content, "\n") + "\n")
		}
	}
	if hasTools {
		b.WriteString("\n[The client-side tools listed earlier in this conversation are still available. To call one, reply ONLY with a ```tool_calls JSON block as instructed earlier.]\n")
	}
	return b.String(), nil
}

// followUpHandoffPrompt is sent on a reused session, which already holds the tool contract and history.
func followUpHandoffPrompt(path string, promptBytes int, hasTools bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "READ THIS FIRST: the next messages of this conversation (%d bytes) are stored in the file %s .\n", promptBytes, path)
	b.WriteString("Read exactly that one file in full before answering: use your file-reading tool with offset/limit and keep reading until you have consumed every line. Do not read any other file.\n")
	b.WriteString("The bridge wrote this file for this turn, so it is the one exception to the earlier rule against reading files.\n")
	if hasTools {
		b.WriteString("Then continue the conversation from those messages. When a client tool call is required reply ONLY with the fenced tool_calls JSON block as instructed earlier.\n")
	} else {
		b.WriteString("Then continue the conversation from those messages and answer directly without leaving the reply empty.\n")
	}
	b.WriteString("Do not modify files, run local commands, or inspect the machine beyond reading that file.\n")
	return b.String()
}

// convKey fingerprints a transcript. It ignores what proxies rewrite on the way back (tool call IDs,
// whitespace, argument key order, text-vs-block content) so a client's echo matches what was sent.
func convKey(scope string, tools []json.RawMessage, messages []chatMessage) string {
	h := sha256.New()
	write := func(s string) {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	write(scope)
	for _, t := range tools {
		write(canonJSON(t))
	}
	write("\x1e")
	for _, m := range messages {
		write(canonRole(m.Role))
		write(canonText(m.Content))
		for _, call := range canonToolCalls(m.ToolCalls) {
			write(call)
		}
		write("\x1e")
	}
	return hex.EncodeToString(h.Sum(nil))
}

func canonRole(role string) string {
	switch r := strings.ToLower(strings.TrimSpace(role)); r {
	case "", "user":
		return "user"
	case "developer":
		return "system"
	default:
		return r
	}
}

func canonContent(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []map[string]any
	if json.Unmarshal(raw, &blocks) != nil {
		return string(raw)
	}
	var parts []string
	for _, block := range blocks {
		if text, ok := block["text"].(string); ok {
			parts = append(parts, text)
			continue
		}
		encoded, _ := json.Marshal(block)
		sum := sha256.Sum256(encoded)
		parts = append(parts, "[block "+hex.EncodeToString(sum[:8])+"]")
	}
	return strings.Join(parts, "")
}

// canonText drops all whitespace: streamed replies come back split into parts at arbitrary points,
// sometimes mid-word, so only the non-space characters are stable.
func canonText(raw json.RawMessage) string {
	return strings.Join(strings.Fields(canonContent(raw)), "")
}

func canonToolCalls(raw json.RawMessage) []string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var calls []struct {
		Function struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &calls) != nil {
		return []string{canonJSON(raw)}
	}
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		out = append(out, c.Function.Name+"("+canonJSON(json.RawMessage(normalizeArguments(c.Function.Arguments)))+")")
	}
	sort.Strings(out)
	return out
}

// canonJSON re-encodes JSON with sorted object keys; invalid JSON is returned trimmed.
func canonJSON(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return strings.TrimSpace(string(raw))
	}
	out, _ := json.Marshal(v)
	return string(out)
}

var convDebugMu sync.Mutex

// convDebug appends one JSON line when conv_debug_file is set; it holds message excerpts, so it is
// meant for short troubleshooting sessions only.
func convDebug(path string, event map[string]any) {
	if path == "" {
		return
	}
	event["time"] = time.Now().Format(time.RFC3339Nano)
	line, err := json.Marshal(event)
	if err != nil {
		return
	}
	convDebugMu.Lock()
	defer convDebugMu.Unlock()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

func describeMessages(messages []chatMessage) []map[string]any {
	out := make([]map[string]any, 0, len(messages))
	for _, m := range messages {
		text := canonText(m.Content)
		calls := strings.Join(canonToolCalls(m.ToolCalls), ";")
		sum := sha256.Sum256([]byte(canonRole(m.Role) + "\x00" + text + "\x00" + calls))
		head, tail := text, ""
		if len(text) > 80 {
			head, tail = text[:80], text[len(text)-40:]
		}
		entry := map[string]any{"role": canonRole(m.Role), "sha": hex.EncodeToString(sum[:6]), "len": len(text), "head": head}
		if tail != "" {
			entry["tail"] = tail
		}
		if calls != "" {
			if len(calls) > 160 {
				calls = calls[:160]
			}
			entry["calls"] = calls
		}
		if len(m.Content) > 0 && m.Content[0] == '[' {
			entry["blocks"] = true
		}
		out = append(out, entry)
	}
	return out
}
