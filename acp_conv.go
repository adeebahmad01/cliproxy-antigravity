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
	acpMaxChunkBytes = 100000 // 100 KB per chunk for full-history replay
)

// acpMaxChunkBytesOverride allows unit tests to override the chunk size limit.
var acpMaxChunkBytesOverride int

type acpConv struct {
	client    *acpClient
	sessionID string
	lastUsed  time.Time
	idleTTL   time.Duration
}

func (c *acpConv) ttl() time.Duration {
	if c.idleTTL > 0 {
		return c.idleTTL
	}
	return defaultACPSessionIdleTTL
}

func acpSessionCacheSize() int {
	if n := currentConfig().ACPSessionCacheSize; n > 0 {
		return n
	}
	return defaultACPSessionCacheSize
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
	limit := acpSessionCacheSize()
	var evict []*acpConv
	acpConvs.Lock()
	if old := acpConvs.m[key]; old != nil && old != c {
		evict = append(evict, old)
	}
	acpConvs.m[key] = c
	for k, v := range acpConvs.m {
		if v != c && (time.Since(v.lastUsed) > v.ttl() || !v.client.alive()) {
			evict = append(evict, v)
			delete(acpConvs.m, k)
		}
	}
	for len(acpConvs.m) > limit {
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
	lookupKey string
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

	// Multi-chunk: enforce cfg.MaxPromptBytes on every chunk.
	if p.cfg.MaxPromptBytes > 0 {
		for idx, chunk := range chunks {
			chunkSize := p.estimatePromptBytes(chunk)
			if chunkSize <= p.cfg.MaxPromptBytes {
				continue
			}
			if p.cfg.MaxPromptAction == promptActionError {
				p.release()
				return nil, promptTooLargeErrorWithContext(chunkSize, p.cfg.MaxPromptBytes, len(p.chatReq.Messages), len(p.chatReq.Tools))
			}
			if chunkText, ok := chunk[0]["text"].(string); ok {
				limited, err := p.applyPromptLimit(chunkText, len(p.chatReq.Messages), idx == len(chunks)-1)
				if err != nil {
					p.release()
					return nil, err
				}
				chunk[0]["text"] = limited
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

const acpToolReminder = "\n[The client-side tools listed earlier in this conversation are still available. To call one, reply ONLY with a ```tool_calls JSON block as instructed earlier.]\n"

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
			b.WriteString(acpToolReminder)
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

	// Determine which tail messages fit in the final chunk (including the tool reminder if present).
	// Always keep at least the latest message in the final chunk; any earlier tail messages that
	// overflow maxBytes are prepended into historicalChunks in order so no messages are dropped.
	toolReminder := ""
	if hasTools {
		toolReminder = acpToolReminder
	}
	finalBytes := len(toolReminder)
	firstKept := len(formatted)
	for i := len(formatted) - 1; i >= tailStart; i-- {
		msg := formatted[i]
		if i < len(formatted)-1 && finalBytes+msg.byteSize > maxBytes {
			break
		}
		firstKept = i
		finalBytes += msg.byteSize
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

	// Process historical messages and any overflow tail messages (0 .. firstKept-1) in order.
	for i := 0; i < firstKept; i++ {
		msg := formatted[i]
		parts := splitHistoricalMessage(msg.text, effectiveMaxBytes)
		for partIdx, part := range parts {
			partBytes := len(part)

			// Check if adding this chunk part would exceed the limit.
			// Flush whenever current chunk has content and adding this part would exceed limit.
			// This includes chunk 0 (which has headerText) so header+msg[0] never exceeds effectiveMaxBytes.
			if currentBytes+partBytes > effectiveMaxBytes && currentBytes > 0 {
				historicalChunks = append(historicalChunks, chunkData{
					text:        currentText,
					attachments: currentAttachments,
				})
				currentText = ""
				currentAttachments = nil
				currentBytes = 0
				hasChunkContent = false
			}

			currentText += part
			currentBytes += partBytes
			if partIdx == 0 {
				currentAttachments = append(currentAttachments, msg.attachments...)
			}
			hasChunkContent = true
		}
	}

	// Flush last historical chunk if it has any message content.
	if hasChunkContent || (firstKept == 0 && len(headerText) > 0) {
		historicalChunks = append(historicalChunks, chunkData{
			text:        currentText,
			attachments: currentAttachments,
		})
	}

	// Build final chunk with kept tail messages (firstKept to end).
	var finalText strings.Builder
	var finalAttachments []acpPromptBlock
	for i := firstKept; i < len(formatted); i++ {
		finalText.WriteString(formatted[i].text)
		finalAttachments = append(finalAttachments, formatted[i].attachments...)
	}
	if toolReminder != "" {
		finalText.WriteString(toolReminder)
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

	// Track all media refs acquired while formatting messages so releaseMedia() never leaks any.
	for _, fm := range formatted {
		p.mediaRefs = append(p.mediaRefs, mediaPathsFromBlocks(fm.attachments)...)
	}

	return chunks, nil
}

// splitHistoricalMessage splits a single formatted message into UTF-8-safe chunks fitting within
// maxBytes, preserving the message header ("--- message N role=... ---") on each chunk when space allows.
func splitHistoricalMessage(msgText string, maxBytes int) []string {
	if maxBytes <= 0 || len(msgText) <= maxBytes {
		return []string{msgText}
	}

	headerEnd := strings.Index(msgText, " ---\n")
	if headerEnd == -1 {
		headerEnd = 0
	} else {
		headerEnd += len(" ---\n")
	}

	if headerEnd > 0 && headerEnd <= maxBytes/2 && maxBytes-headerEnd >= utf8.UTFMax {
		header := msgText[:headerEnd]
		body := msgText[headerEnd:]
		bodyParts := splitUTF8(body, maxBytes-headerEnd)
		if len(bodyParts) > 0 {
			parts := make([]string, 0, len(bodyParts))
			for _, bp := range bodyParts {
				parts = append(parts, header+bp)
			}
			return parts
		}
	}

	return splitUTF8(msgText, maxBytes)
}

func splitUTF8(s string, maxBytes int) []string {
	if s == "" {
		return nil
	}
	if maxBytes <= 0 || len(s) <= maxBytes {
		return []string{s}
	}
	var parts []string
	for len(s) > 0 {
		if len(s) <= maxBytes {
			parts = append(parts, s)
			break
		}
		cut := maxBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		if cut == 0 {
			_, size := utf8.DecodeRuneInString(s)
			if size <= 0 {
				size = 1
			}
			cut = size
		}
		parts = append(parts, s[:cut])
		s = s[cut:]
	}
	return parts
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
	plan.lookupKey = key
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
	if len(p.tools) == 0 {
		conv.idleTTL = p.cfg.ACPOneShotSessionTTL
	} else {
		conv.idleTTL = p.cfg.ACPSessionIdleTTL
	}
	if !isToolCall && strings.TrimSpace(reply) == "" {
		if p.lookupKey != "" {
			convDebug(p.debug, map[string]any{"event": "keep-after-empty", "key": p.lookupKey[:12], "n": len(p.messages)})
			restoreConv(p.lookupKey, conv)
			return
		}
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
