package main

import (
	"bytes"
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
)

// Session reuse: Antigravity only hits its prompt cache inside one session, so a finished turn stays
// open under a fingerprint of the transcript the client will resend and the next turn continues it.

type acpConv struct {
	client    *acpClient
	sessionID string
	lastUsed  time.Time
	lastUsage *acpCacheMetricsUsage
	// idleTTL is how long the session may sit unused before it is closed; retainConv sets it from
	// acp_session_idle_ttl (requests with tools) or acp_oneshot_session_ttl (tool-less turns).
	idleTTL time.Duration
	// note prefixes the next follow-up. parked marks a session kept after a
	// rejected tool batch; a lineage parks once so a repeating failure starts fresh.
	note   string
	parked bool
	// fingerprint holds short hashes of the transcript that stored this session.
	// It is used only for replay diagnostics and never contains request content.
	fingerprint transcriptFingerprint
}

func (c *acpConv) ttl() time.Duration {
	if c.idleTTL > 0 {
		return c.idleTTL
	}
	return defaultACPSessionIdleTTL
}

func (c *acpConv) expired(now time.Time) bool {
	return now.Sub(c.lastUsed) > c.ttl()
}

var acpConvs = struct {
	sync.Mutex
	m map[string]*acpConv
	// inFlight maps a session taken for an active turn back to its lookup key.
	// It stays in the persisted index so a restart during the turn can resume it.
	inFlight map[*acpConv]string
	// limit mirrors acp_session_cache_size. It lives under this lock, not configState, so an
	// insertion and a concurrent change of the limit always agree on the cap.
	limit int
}{m: map[string]*acpConv{}, inFlight: map[*acpConv]string{}, limit: defaultACPSessionCacheSize}

// sweepConvsLocked removes expired or dead sessions other than keep and returns them for closing.
// The caller holds acpConvs and closes the returned sessions after unlocking.
func sweepConvsLocked(keep *acpConv, now time.Time) []*acpConv {
	var evict []*acpConv
	for k, v := range acpConvs.m {
		// With resume a session outlives its worker; without it a dead worker ends it.
		if v != keep && (v.expired(now) || (!v.live() && !resumeEnabled())) {
			evict = append(evict, v)
			delete(acpConvs.m, k)
		}
	}
	return evict
}

func closeConvs(convs []*acpConv) {
	forgetConv := false
	acpConvs.Lock()
	for _, v := range convs {
		if v == nil {
			continue
		}
		if _, ok := acpConvs.inFlight[v]; ok {
			delete(acpConvs.inFlight, v)
			forgetConv = true
		}
		if v.sessionID != "" {
			for c := range acpConvs.inFlight {
				if c.sessionID == v.sessionID {
					delete(acpConvs.inFlight, c)
					forgetConv = true
				}
			}
		}
	}
	acpConvs.Unlock()
	if forgetConv {
		persistConvs()
	}
	for _, v := range convs {
		v := v
		if v == nil || v.client == nil {
			continue
		}
		safeGo("closeConv", func() { v.client.closeSession(v.sessionID) })
	}
}

func forgetInFlightSession(sessionID string) {
	if sessionID == "" {
		return
	}
	removed := false
	acpConvs.Lock()
	for c := range acpConvs.inFlight {
		if c.sessionID == sessionID {
			delete(acpConvs.inFlight, c)
			removed = true
		}
	}
	acpConvs.Unlock()
	if removed {
		persistConvs()
	}
}

// setConvFingerprint publishes a fingerprint update under the same lock used by
// persistConvs and classifyReplayMiss. The conversation may already be visible
// in acpConvs.inFlight after takeConv.
func setConvFingerprint(c *acpConv, fp transcriptFingerprint) {
	if c == nil {
		return
	}
	acpConvs.Lock()
	c.fingerprint = fp
	acpConvs.Unlock()
}

func convFingerprintCopy(c *acpConv) transcriptFingerprint {
	if c == nil {
		return transcriptFingerprint{}
	}
	acpConvs.Lock()
	fp := c.fingerprint
	acpConvs.Unlock()
	return fp
}

func evictionReason(c *acpConv) string {
	if c != nil && c.client != nil && !c.live() {
		return "worker_lost"
	}
	return "session_evicted"
}

// takeConv removes the conversation stored under key, so two requests never share a live turn.
// Expiry is enforced here as well as on insertion: after a quiet period nothing else has swept
// the cache, and an expired session must not be resumed.
func takeConv(key string) *acpConv {
	now := time.Now()
	acpConvs.Lock()
	c := acpConvs.m[key]
	delete(acpConvs.m, key)
	evict := sweepConvsLocked(nil, now)
	if c != nil && c.expired(now) {
		evict = append(evict, c)
		c = nil
	}
	if c != nil && (!c.live() && !resumeEnabled()) {
		evict = append(evict, c)
		c = nil
	}
	if c != nil {
		acpConvs.inFlight[c] = key
	}
	acpConvs.Unlock()
	for _, v := range evict {
		rememberClosedConv(v, evictionReason(v))
	}
	closeConvs(evict)
	persistConvs()
	return c
}

func putConv(key string, c *acpConv) {
	now := time.Now()
	c.lastUsed = now
	var evict []*acpConv
	var replaced []*acpConv
	acpConvs.Lock()
	if old := acpConvs.m[key]; old != nil && old != c {
		replaced = append(replaced, old)
	}
	for v, k := range acpConvs.inFlight {
		if v == c || k == key || (c.sessionID != "" && v.sessionID == c.sessionID) {
			delete(acpConvs.inFlight, v)
		}
	}
	acpConvs.m[key] = c
	fingerprint := c.fingerprint
	evict = append(evict, sweepConvsLocked(c, now)...)
	evict = append(evict, trimConvsLocked(acpConvs.limit)...)
	acpConvs.Unlock()
	forgetClosedConv(fingerprint)
	for _, v := range evict {
		rememberClosedConv(v, evictionReason(v))
	}
	closeConvs(append(replaced, evict...))
	persistConvs()
}

// trimConvsLocked evicts the least recently used sessions until at most limit remain.
// The caller holds acpConvs and closes the returned sessions after unlocking.
func trimConvsLocked(limit int) []*acpConv {
	var evict []*acpConv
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
	return evict
}

// setConvCacheSize applies acp_session_cache_size, trimming right away when it was lowered instead
// of at the next insertion. setConfig calls it after releasing configState.
func setConvCacheSize(limit int) {
	if limit <= 0 {
		limit = defaultACPSessionCacheSize
	}
	acpConvs.Lock()
	acpConvs.limit = limit
	evict := trimConvsLocked(limit)
	acpConvs.Unlock()
	for _, v := range evict {
		rememberClosedConv(v, evictionReason(v))
	}
	closeConvs(evict)
	if len(evict) > 0 {
		persistConvs()
	}
}

// restoreConv puts an unused conversation back unless a newer entry already replaced key.
func restoreConv(key string, c *acpConv) {
	if c == nil {
		return
	}
	if !c.live() && !resumeEnabled() {
		acpConvs.Lock()
		delete(acpConvs.inFlight, c)
		acpConvs.Unlock()
		persistConvs()
		return
	}
	closeUnused := false
	acpConvs.Lock()
	delete(acpConvs.inFlight, c)
	if existing := acpConvs.m[key]; existing == nil {
		c.lastUsed = time.Now()
		acpConvs.m[key] = c
	} else if existing != c {
		closeUnused = true
	}
	acpConvs.Unlock()
	if closeUnused {
		closeConvs([]*acpConv{c})
	}
	persistConvs()
}

func dropAllConvs() {
	acpConvs.Lock()
	acpConvs.m = map[string]*acpConv{}
	acpConvs.inFlight = map[*acpConv]string{}
	acpConvs.Unlock()
	closedConvs.Lock()
	closedConvs.m = map[string]closedConv{}
	closedConvs.Unlock()
	persistConvs()
}

// acpPlan carries the prompts for a request: when a stored session matches the history, only
// follow is built up front so historical attachment URLs are only fetched on a cache miss/replay.
type acpPlan struct {
	canRepair       func() bool      // Streaming only: false after answer text is sent.
	outputCommitted func() bool      // Streaming only: true once any chunk was sent to the client.
	resetOutput     func() bool      // Streaming only: drops uncommitted buffered output before replay.
	mixedCalls      []openAIToolCall // Confirmed separately from the streamed prose.
	full            []acpPromptBlock
	hasFull         bool
	follow          []acpPromptBlock
	reuse           *acpConv
	scope           string
	tools           []json.RawMessage
	messages        []chatMessage
	chatReq         chatCompletionRequest
	opts            agyOptions
	cfg             pluginConfig
	debug           string
	cacheMetric     string
	followupSaved   int
	replay          replayDiagnostic
	fingerprint     transcriptFingerprint
	mediaRefs       []string
	// staged lists the prompt files written for this request; stagedBytes is the size of the latest.
	staged       []string
	stagedBytes  int
	stagedLayout *acpStagedLayout
	stagedRead   bool // agy completed reads covering the whole staged prompt file in this request.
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

// release runs when the turn has ended, so agy has already read any staged prompt file.
func (p *acpPlan) release() {
	p.releaseMedia()
	for _, path := range p.staged {
		removeStagedPrompt(path)
	}
	p.staged = nil
}

// applyPromptLimit rejects or stages text over max_prompt_bytes: agy acp drops the tail of long inline input.
func (p *acpPlan) applyPromptLimit(text string, messages int, followUp bool, paths []string) (string, error) {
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
	if !followUp || len(paths) > 0 {
		text = withStagedPreamble(text)
	}
	path, err := writePromptFile(text)
	if err != nil {
		return "", pError("prompt_staging_failed", "failed to stage the oversized prompt: "+err.Error(), http.StatusInternalServerError)
	}
	p.staged = append(p.staged, path)
	p.stagedBytes = len(text)
	p.stagedLayout = newACPStagedLayout(text)
	log.Printf("cliproxy-antigravity: staged oversized acp %s (%d bytes > max_prompt_bytes=%d, messages=%d, tools=%d, model=%s)", kind, len(text), limit, messages, tools, p.opts.NativeModel)
	if followUp {
		return followUpHandoffPrompt(path, text, tools > 0, paths...), nil
	}
	return fileHandoffPromptFor(path, text, tools > 0, paths...), nil
}

func convScope(cfg pluginConfig, opts agyOptions) string {
	scope := cfg.AccountHome + "\x00" + cfg.Workdir + "\x00" + opts.NativeModel + "\x00" + opts.ReasoningEffort
	if opts.WebSearch {
		scope += "\x00web-search"
	}
	return scope
}

func planACP(req rpcExecutorRequest, opts agyOptions, cfg pluginConfig) (*acpPlan, error) {
	chatReq, err := decodeExecutorChatRequest(req, cfg.StripClientMetadata)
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
		plan.cacheMetric = "fresh"
		convDebug(plan.debug, map[string]any{"event": "lookup", "skip": "no assistant turn", "n": len(chatReq.Messages), "src": req.SourceFormat})
		if _, err := plan.ensureFull(); err != nil {
			return nil, err
		}
		return plan, nil
	}
	ensureFingerprint := func() transcriptFingerprint {
		if plan.fingerprint.empty() {
			plan.fingerprint = fingerprintTranscript(plan.scope, cfg.AccountHome, cfg.Workdir, opts, plan.tools, chatReq.Messages[:last+1])
		}
		return plan.fingerprint
	}
	// A turn that ended with an empty reply is kept under the whole submitted transcript, so only an
	// exact retry of that turn resumes it. Its session already holds the new messages, but they are
	// sent again in case agy never read them (for example a staged file that has since been removed).
	rkey := retryKey(plan.scope, plan.tools, chatReq.Messages)
	if conv := takeConv(rkey); conv != nil {
		setConvFingerprint(conv, ensureFingerprint())
		plan.cacheMetric = "retry_reuse"
		convDebug(plan.debug, map[string]any{"event": "lookup-retry", "key": rkey[:12], "hit": true, "n": len(chatReq.Messages), "src": req.SourceFormat})
		note := emptyRetryNote
		if conv.note != "" {
			note = conv.note
			plan.cacheMetric = "failure_retry_reuse"
		}
		if err := plan.planFollowUp(conv, last, note); err != nil {
			restoreConv(rkey, conv)
			return nil, err
		}
		return plan, nil
	}
	key := convKey(plan.scope, plan.tools, chatReq.Messages[:last+1])
	conv := takeConv(key)
	if conv != nil {
		plan.cacheMetric = "lookup_reuse"
		fp := ensureFingerprint()
		if convFingerprintCopy(conv).empty() {
			setConvFingerprint(conv, fp)
		}
	} else {
		plan.cacheMetric = "full_replay"
	}
	if plan.debug != "" {
		convDebug(plan.debug, map[string]any{"event": "lookup", "key": key[:12], "hit": conv != nil, "n": len(chatReq.Messages),
			"tools": len(chatReq.Tools), "scope": plan.scope, "src": req.SourceFormat, "msgs": describeMessages(chatReq.Messages[:last+1])})
	}
	if conv != nil {
		if conv.note != "" {
			plan.cacheMetric = "failure_reuse"
		}
		if err := plan.planFollowUp(conv, last, conv.note); err != nil {
			restoreConv(key, conv)
			return nil, err
		}
		return plan, nil
	}
	// Some clients record a failed turn as their own assistant notice, then add
	// the next user message. The session kept for a retry of that turn already
	// holds everything before the notice, so continue it from the notice.
	if last > 0 && !strings.EqualFold(strings.TrimSpace(chatReq.Messages[last-1].Role), "assistant") && lastAssistantIndex(chatReq.Messages[:last]) >= 0 && !hasToolCalls(chatReq.Messages[last].ToolCalls) {
		nkey := retryKey(plan.scope, plan.tools, chatReq.Messages[:last])
		if conv := takeConv(nkey); conv != nil {
			setConvFingerprint(conv, ensureFingerprint())
			plan.cacheMetric = "failure_notice_reuse"
			convDebug(plan.debug, map[string]any{"event": "lookup-notice", "key": nkey[:12], "hit": true, "n": len(chatReq.Messages), "src": req.SourceFormat})
			if err := plan.planFollowUp(conv, last-1, failedNoticeNote); err != nil {
				restoreConv(nkey, conv)
				return nil, err
			}
			return plan, nil
		}
	}
	ensureFingerprint()
	plan.replay = classifyReplayMiss(plan)
	if _, err := plan.ensureFull(); err != nil {
		return nil, err
	}
	return plan, nil
}

// emptyRetryNote prefixes the resent messages when a client retries a turn that ended empty.
const emptyRetryNote = "[The previous attempt at this turn ended without a reply. The same messages follow again; answer them now.]\n\n"

// planFollowUp continues conv with only the messages after index last, prefixed by note.
func (p *acpPlan) planFollowUp(conv *acpConv, last int, note string) error {
	var attachments []acpPromptBlock
	messages := p.messages[last+1:]
	if p.cfg.ACPReferenceRepeatedResults && len(p.tools) > 0 && note == "" && p.cfg.MaxPromptAction == promptActionStage {
		messages, p.followupSaved = referenceBatchDuplicates(messages)
	}
	text, err := buildFollowUpPrompt(messages, len(p.tools) > 0, p.cfg.Workdir, &attachments)
	if err == nil {
		// A reused session was opened under the no-file-access policy, so a follow-up
		// that links media must grant reading exactly those staged files.
		paths := mediaPathsFromBlocks(attachments)
		if len(paths) > 0 {
			var b strings.Builder
			b.WriteString(bridgePolicy(false, true, p.opts.WebSearch))
			writeAttachmentPaths(&b, "Staged attachments:", paths)
			b.WriteByte('\n')
			note = b.String() + note
		}
		text, err = p.applyPromptLimit(note+text, len(p.messages)-(last+1), true, paths)
	}
	if err != nil {
		releaseMediaRefs(mediaPathsFromBlocks(attachments))
		return err
	}
	p.reuse = conv
	p.follow = append([]acpPromptBlock{{"type": "text", "text": text}}, attachments...)
	p.mediaRefs = append(p.mediaRefs, mediaPathsFromBlocks(attachments)...)
	return nil
}

// retryKey fingerprints a whole submitted transcript for a session kept after an empty reply. The
// scope marker keeps it apart from the keys of finished turns, which always end with a reply.
// The new turn's content is also hashed verbatim: convKey drops whitespace so echoed replies match,
// but a whitespace-only edit to the unanswered turn is a different request and must not reuse it.
func retryKey(scope string, tools []json.RawMessage, messages []chatMessage) string {
	h := sha256.New()
	h.Write([]byte(convKey(scope+"\x00empty-retry", tools, messages)))
	for _, m := range messages[lastAssistantIndex(messages)+1:] {
		h.Write([]byte{0})
		h.Write([]byte(canonContent(m.Content)))
	}
	return hex.EncodeToString(h.Sum(nil))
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
		// Closing the session would make the client's retry replay the whole history. Keep it for an
		// exact retry of this turn only: a different follow-up must not continue a session that has
		// already seen this turn. A first turn has no history worth keeping and is closed as before.
		// A fresh session whose full prompt was staged holds only the file handoff, not the history
		// (agy may never have read the file), so it cannot continue the conversation either.
		fullPromptStaged := p.reuse == nil && len(p.staged) > 0
		if last := lastAssistantIndex(p.messages); last >= 0 && last < len(p.messages)-1 && !fullPromptStaged {
			key := retryKey(p.scope, p.tools, p.messages)
			fp := p.fingerprint
			if fp.empty() {
				fp = convFingerprintCopy(conv)
			}
			setConvFingerprint(conv, fp)
			forgetClosedConv(fp)
			convDebug(p.debug, map[string]any{"event": "keep-after-empty", "key": key[:12], "n": len(p.messages)})
			putConv(key, conv)
			return
		}
		safeGo("closeConv", func() { conv.client.closeSession(conv.sessionID) })
		return
	}
	conv.note, conv.parked = "", false
	assistant := chatMessage{Role: "assistant"}
	if isToolCall {
		assistant.Content = json.RawMessage("null")
		if len(p.mixedCalls) > 0 {
			assistant.Content, _ = json.Marshal(reply)
		}
		assistant.ToolCalls, _ = json.Marshal(toolCalls)
	} else {
		assistant.Content, _ = json.Marshal(reply)
	}
	history := append(append([]chatMessage(nil), p.messages...), assistant)
	key := convKey(p.scope, p.tools, history)
	fp := fingerprintTranscript(p.scope, p.cfg.AccountHome, p.cfg.Workdir, p.opts, p.tools, history)
	setConvFingerprint(conv, fp)
	forgetClosedConv(fp)
	if p.debug != "" {
		convDebug(p.debug, map[string]any{"event": "store", "key": key[:12], "n": len(history), "tools": len(p.tools),
			"scope": p.scope, "msgs": describeMessages(history)})
	}
	putConv(key, conv)
}

// Notes for the next attempt after a rejected tool batch. Neither claims the
// rejected calls ran: the client received none of them.
const (
	failedRetryNote    = "[The previous attempt at this turn failed before reaching the client, and no tool call from it was executed. The same messages follow again; answer them now.]\n\n"
	failedContinueNote = "[Your previous reply failed: the client received only its leading text, and no tool call from it was executed. Continue from the messages below.]\n\n"
	failedNoticeNote   = "[The previous attempt at this turn failed before reaching the client, and no tool call from it was executed. The client's messages since then follow; answer the latest one.]\n\n"
)

// parkFailed keeps a session whose turn ended in a rejected tool batch, so the
// client's next attempt continues it instead of replaying the whole history:
// an exact retry when nothing reached the client, or a follow-up that carries
// the streamed text as the assistant turn. A lineage parks only once, and a
// staged prompt must have been read, or the session may not hold the history.
func (p *acpPlan) parkFailed(conv *acpConv, emitted string) {
	if conv == nil {
		return
	}
	last := lastAssistantIndex(p.messages)
	ok := !conv.parked && conv.live() && last >= 0 && last < len(p.messages)-1 && (len(p.staged) == 0 || p.stagedRead)
	if !ok {
		rememberClosedConv(conv, "error_reset")
		closeConvs([]*acpConv{conv})
		return
	}
	conv.parked = true
	conv.lastUsage = nil
	if len(p.tools) == 0 {
		conv.idleTTL = p.cfg.ACPOneShotSessionTTL
	} else {
		conv.idleTTL = p.cfg.ACPSessionIdleTTL
	}
	var key string
	if strings.TrimSpace(emitted) == "" {
		conv.note = failedRetryNote
		key = retryKey(p.scope, p.tools, p.messages)
		fp := p.fingerprint
		if fp.empty() {
			fp = convFingerprintCopy(conv)
		}
		setConvFingerprint(conv, fp)
	} else {
		conv.note = failedContinueNote
		content, _ := json.Marshal(emitted)
		history := append(append([]chatMessage(nil), p.messages...), chatMessage{Role: "assistant", Content: content})
		key = convKey(p.scope, p.tools, history)
		setConvFingerprint(conv, fingerprintTranscript(p.scope, p.cfg.AccountHome, p.cfg.Workdir, p.opts, p.tools, history))
	}
	convDebug(p.debug, map[string]any{"event": "park-failed", "key": key[:12], "n": len(p.messages), "text": emitted != ""})
	log.Printf("cliproxy-antigravity: parked ACP session after rejected tool batch text=%t", strings.TrimSpace(emitted) != "")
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
		content, err := messageContent(messages[0].Content, workdir, attachments, nil, true)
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
		content, err := messageContent(msg.Content, workdir, attachments, nil, true)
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
		b.WriteString("\n[The client-side tools listed earlier in this conversation are still available. To call one, reply ONLY with a <function_calls> block as instructed earlier.]\n")
	}
	return b.String(), nil
}

// followUpHandoffPrompt is sent on a reused session, which already holds the tool contract and history.
func followUpHandoffPrompt(path, staged string, hasTools bool, mediaPaths ...string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "READ THIS FIRST: the next messages of this conversation (%d bytes) are stored in the file %s .\n", len(staged), path)
	writeReadPlan(&b, path, staged, mediaPaths)
	if len(mediaPaths) == 0 {
		b.WriteString("The bridge wrote this file for this turn, so it is the one exception to the earlier rule against reading files.\n")
	} else {
		b.WriteString("Only this request file and the listed attachments are exceptions to the earlier file restriction for this turn.\n")
	}
	if hasTools {
		b.WriteString("Then continue the conversation from those messages. When a client tool call is required reply ONLY with the <function_calls> block as instructed earlier.\n")
	} else {
		b.WriteString("Then continue the conversation from those messages and answer directly without leaving the reply empty.\n")
	}
	writeHandoffRestriction(&b, mediaPaths)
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
	// A client may enumerate the same functions in a different order on each turn.
	// Sort only the fingerprint, never the prompt or the transcript itself.
	specs := make([]string, len(tools))
	for i, t := range tools {
		specs[i] = canonJSON(t)
	}
	sort.Strings(specs)
	for _, spec := range specs {
		write(spec)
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
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // Schema limits and tool arguments can exceed float64 precision.
	if !json.Valid(raw) || dec.Decode(&v) != nil {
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
