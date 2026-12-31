package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	acpImageMaxBytes     = 20 << 20
	acpImageFetchTimeout = 30 * time.Second
	acpDiscoverTimeout   = 20 * time.Second
	acpMaxRedirects      = 5
)

// useACP reports whether a request runs on the resident agy. Requests carrying a
// conversation_id stay on print mode so conversations.go handles native resumes and handoffs.
// Video also uses print mode. ACP can receive audio and documents as resource links.
func useACP(cfg pluginConfig, opts agyOptions) bool {
	return cfg.Mode == modeACP && strings.TrimSpace(opts.ConversationID) == "" && !opts.HasVideo
}

// remoteFetchClientOverride lets tests inject an HTTP client without bypassing SSRF tests.
var remoteFetchClientOverride *http.Client

func isDisallowedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	// Carrier-grade NAT (100.64.0.0/10) and documentation/benchmark ranges.
	if ip4 := ip.To4(); ip4 != nil {
		if ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127 {
			return true
		}
		if (ip4[0] == 192 && ip4[1] == 0 && (ip4[2] == 0 || ip4[2] == 2)) ||
			(ip4[0] == 198 && (ip4[1] == 18 || ip4[1] == 19 || (ip4[1] == 51 && ip4[2] == 100))) ||
			(ip4[0] == 203 && ip4[1] == 0 && ip4[2] == 113) {
			return true
		}
	}
	return false
}

func validateRemoteURL(rawURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return nil, fmt.Errorf("invalid attachment URL: %w", err)
	}
	if u.Scheme != "https" {
		return nil, fmt.Errorf("unsupported attachment URL scheme %q", u.Scheme)
	}
	if u.User != nil {
		return nil, fmt.Errorf("attachment URLs with embedded credentials are not allowed")
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return nil, fmt.Errorf("attachment URL has no host")
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return nil, fmt.Errorf("attachment URL host %q is not allowed", host)
	}
	if ip := net.ParseIP(host); ip != nil && isDisallowedIP(ip) {
		return nil, fmt.Errorf("attachment URL IP %s is not allowed", ip)
	}
	return u, nil
}

func newSSRFSafeHTTPClient() *http.Client {
	if remoteFetchClientOverride != nil {
		return remoteFetchClientOverride
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			var safeIPs []net.IPAddr
			for _, ipAddr := range ips {
				if isDisallowedIP(ipAddr.IP) {
					return nil, fmt.Errorf("refusing connection to non-public IP %s", ipAddr.IP)
				}
				safeIPs = append(safeIPs, ipAddr)
			}
			if len(safeIPs) == 0 {
				return nil, fmt.Errorf("no IP addresses resolved for %s", host)
			}
			var lastErr error
			for _, ipAddr := range safeIPs {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
				if err == nil {
					return conn, nil
				}
				lastErr = err
			}
			return nil, lastErr
		},
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= acpMaxRedirects {
				return fmt.Errorf("too many redirects")
			}
			// Never forward signed query URLs across cross-origin redirects.
			req.Header.Del("Referer")
			_, err := validateRemoteURL(req.URL.String())
			return err
		},
	}
}

func fetchRemoteAttachment(rawURL string, maxBytes int64) ([]byte, string, error) {
	return fetchRemoteAttachmentContext(context.Background(), rawURL, maxBytes)
}

func fetchRemoteAttachmentContext(ctx context.Context, rawURL string, maxBytes int64) ([]byte, string, error) {
	if _, err := validateRemoteURL(rawURL); err != nil {
		return nil, "", err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	fetchCtx, cancel := context.WithTimeout(ctx, acpImageFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, "", err
	}
	client := newSSRFSafeHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("fetching attachment: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("fetching attachment: HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("fetching attachment: %w", err)
	}
	if int64(len(raw)) > maxBytes {
		return nil, "", fmt.Errorf("attachment larger than %d bytes", maxBytes)
	}
	mime := strings.TrimSpace(strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0])
	return raw, mime, nil
}

// acpImageBlock turns a data URL or public http(s) URL into an ACP image block. Local paths are
// refused: in ACP mode nothing on the CLIProxyAPI host is readable through a request.
func acpImageBlock(ref string) (acpPromptBlock, error) {
	ref = strings.TrimSpace(ref)
	switch {
	case strings.HasPrefix(ref, "data:"):
		comma := strings.IndexByte(ref, ',')
		if comma < 0 || !strings.Contains(ref[:comma], ";base64") {
			return nil, fmt.Errorf("unsupported data URL: base64 encoding is required")
		}
		mime := strings.TrimPrefix(strings.SplitN(ref[:comma], ";", 2)[0], "data:")
		data := ref[comma+1:]
		if _, err := base64.StdEncoding.DecodeString(data); err != nil {
			return nil, fmt.Errorf("invalid base64 image: %w", err)
		}
		return acpPromptBlock{"type": "image", "mimeType": nonEmpty(mime, "image/png"), "data": data}, nil
	case strings.HasPrefix(ref, "http://"), strings.HasPrefix(ref, "https://"):
		raw, mime, err := fetchRemoteAttachment(ref, acpImageMaxBytes)
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(mime, "image/") {
			mime = http.DetectContentType(raw)
		}
		return acpPromptBlock{"type": "image", "mimeType": mime, "data": base64.StdEncoding.EncodeToString(raw)}, nil
	default:
		return nil, fmt.Errorf("only data: and https image URLs are accepted in acp mode")
	}
}

func buildACPBlocks(p *acpPlan) ([]acpPromptBlock, []string, error) {
	var attachments []acpPromptBlock
	var layout *replayLayout
	if p.cfg.ACPHybridStaging && p.cfg.MaxPromptAction == promptActionStage && p.cfg.MaxPromptBytes > 0 && p.opts.ConversationID == "" && lastAssistantIndex(p.chatReq.Messages) >= 0 {
		layout = new(replayLayout)
	}
	prompt, err := renderChatPrompt(p.chatReq, p.opts.ConversationID, p.cfg.Workdir, false, &attachments, nil, currentTurnStart(p.chatReq.Messages), layout)
	if err != nil {
		return nil, nil, err
	}
	if limit := p.cfg.MaxPromptBytes; p.cfg.MaxPromptAction == promptActionTrim && limit > 0 && len(prompt) > limit && len(attachments) == 0 {
		// Attachments are rendered once (a URL may be single-use), so those prompts stage instead.
		trimmed, dropped, err := trimMiddleForACP(p.chatReq, p.opts, p.cfg, limit)
		if err != nil {
			return nil, nil, err
		}
		if dropped > 0 {
			log.Printf("cliproxy-antigravity: trimmed oversized acp prompt (%d -> %d bytes, max_prompt_bytes=%d, dropped %d of %d messages, tools=%d, model=%s)", len(prompt), len(trimmed), limit, dropped, len(p.chatReq.Messages), len(p.tools), p.opts.NativeModel)
			prompt = trimmed
		}
		// When nothing can be dropped far enough, applyPromptLimit stages the untrimmed prompt below.
	}
	if layout != nil && len(attachments) == 0 && len(prompt) > p.cfg.MaxPromptBytes {
		if p.cfg.ACPReferenceRepeatedResults {
			prompt = layout.referenceDuplicates(prompt)
		}
		if len(prompt) > p.cfg.MaxPromptBytes {
			if hybrid, ok := p.hybridHandoff(prompt, layout.boundaries); ok {
				return []acpPromptBlock{{"type": "text", "text": hybrid}}, nil, nil
			}
		}
	}
	paths := mediaPathsFromBlocks(attachments)
	if prompt, err = p.applyPromptLimit(prompt, len(p.chatReq.Messages), false, paths); err != nil {
		releaseMediaRefs(paths)
		return nil, nil, err
	}
	blocks := []acpPromptBlock{{"type": "text", "text": prompt}}
	return append(blocks, attachments...), paths, nil
}

// trimMiddleForACP fits a full ACP prompt under limit by dropping the oldest messages after the
// leading system/developer messages and the first user message (usually the task), and inserting one
// note at the gap. The newest messages stay complete. It returns the trimmed prompt and the number of
// dropped messages, or ("", 0) when no amount of dropping fits: the preserved head plus the newest
// message alone is over the limit, and the caller stages the full prompt instead.
func trimMiddleForACP(chatReq chatCompletionRequest, opts agyOptions, cfg pluginConfig, limit int) (string, int, error) {
	msgs := chatReq.Messages
	turnStart := currentTurnStart(msgs)
	head := 0
	for head < len(msgs) && canonRole(msgs[head].Role) == "system" {
		head++
	}
	if head < len(msgs) {
		head++
	}
	droppable := len(msgs) - head - 1 // always keep the newest message
	if droppable < 1 {
		return "", 0, nil
	}
	build := func(drop int) (string, int, error) {
		// Never start the kept tail on tool results whose tool call was dropped; drop them too.
		for head+drop < len(msgs)-1 && canonRole(msgs[head+drop].Role) == "tool" {
			drop++
		}
		note, err := json.Marshal(fmt.Sprintf("[%d earlier messages were omitted here to fit the agy input limit. The newest messages follow in full.]", drop))
		if err != nil {
			return "", 0, err
		}
		trimmed := chatReq
		trimmed.Messages = append(append(append([]chatMessage(nil), msgs[:head]...), chatMessage{Role: "user", Content: note}), msgs[head+drop:]...)
		// Keep the original media boundary even if trimming removes the assistant
		// message that separated historical attachments from the current turn.
		trimmedTurnStart := turnStart
		if turnStart > head {
			trimmedTurnStart = head + 1 + max(0, turnStart-head-drop)
		}
		var none []acpPromptBlock
		text, err := renderChatPrompt(trimmed, opts.ConversationID, cfg.Workdir, false, &none, nil, trimmedTurnStart, nil)
		return text, drop, err
	}
	// Binary search for the fewest dropped messages that fit.
	best, bestDrop := "", 0
	for lo, hi := 1, droppable; lo <= hi; {
		mid := (lo + hi) / 2
		text, dropped, err := build(mid)
		if err != nil {
			return "", 0, err
		}
		if len(text) <= limit {
			best, bestDrop, hi = text, dropped, mid-1
		} else {
			lo = mid + 1
		}
	}
	return best, bestDrop, nil
}

// executeNonStreamACP also returns the staged prompt size, which is zero for an inline prompt.
func executeNonStreamACP(req rpcExecutorRequest, cfg pluginConfig, opts agyOptions) (agyResult, int, error) {
	plan, err := planACP(req, opts, cfg)
	if err != nil {
		return agyResult{}, 0, err
	}
	defer plan.release()

	var parked *acpConv
	opts.parkConv = func(c *acpConv) bool {
		if parked != nil {
			return false
		}
		parked = c
		return true
	}
	result, conv, err := runACP(context.Background(), cfg, opts, plan, nil, nil, nil)
	if err == nil {
		declared := declaredTools(req.Payload)
		toolCalls, isToolCall, toolErr := decodeToolReply(result.Response, declared)
		if toolErr == nil {
			if !isToolCall && len(declared) > 0 {
				if boundary := acpToolBoundary(result.Response); boundary == ambiguousACPBoundary || (boundary >= 0 && bridgeToolProtocolCandidate(result.Response[:boundary], result.Response[boundary:], declared)) {
					releaseRejected(opts, conv)
					plan.parkFailed(parked, "")
					return agyResult{ConversationID: result.ConversationID, Usage: result.Usage}, 0, unsafeToolFrameError()
				}
			}
			if parked != nil {
				closeConvs([]*acpConv{parked})
			}
			plan.retainConv(conv, result.Response, toolCalls, isToolCall)
			return result, plan.stagedBytes, nil
		}
		releaseRejected(opts, conv)
		result = agyResult{ConversationID: result.ConversationID, Usage: result.Usage}
		err = toolErr
	} else {
		result = agyResult{ConversationID: result.ConversationID}
	}
	plan.parkFailed(parked, "")
	return result, 0, err
}

// Hold only unresolved prefixes of known banners; ordinary warning-led
// assistant output should start streaming as soon as it diverges. Leading
// whitespace is held so a banner split after it is still seen at position 0.
func streamHeldForLeadingBanner(streamed string, emittedLen int) bool {
	if emittedLen != 0 {
		return false
	}
	trimmed := strings.TrimLeftFunc(streamed, unicode.IsSpace)
	if trimmed == "" || !utf8.FullRuneInString(trimmed) {
		return true
	}
	rest, ok := strings.CutPrefix(trimmed, "⚠")
	if !ok {
		return false
	}
	rest = strings.TrimLeftFunc(strings.TrimPrefix(rest, "\ufe0f"), unicode.IsSpace)
	if !utf8.FullRuneInString(rest) {
		return true
	}
	return streamCouldBeErrorBanner(strings.ToLower(rest))
}

// streamCouldBeErrorBanner reports whether the text after a leading ⚠ is still
// compatible with a known banner. Once the wording diverges from every banner
// starter, ordinary warning-led output can stream immediately instead of being
// held until the turn completes.
func streamCouldBeErrorBanner(lower string) bool {
	if agyIdleBanner(lower, true) {
		return true
	}
	// NOT_FOUND is classified only as an exact standalone banner, so release
	// the hold as soon as non-space text follows it.
	if strings.HasPrefix(agyNotFoundBanner, lower) {
		return true
	}
	if after, ok := strings.CutPrefix(lower, agyNotFoundBanner); ok {
		return strings.TrimSpace(after) == ""
	}
	for _, prefix := range [...]string{
		"no capacity available for model ",
		"our servers are experiencing high traffic",
		"unavailable (code 503)",
		agyLicensePrefix,
		agyEligibilityPrefix,
		agyTOsBannerPrefix,
		agyWeeklyLimitPrefix,
	} {
		if strings.HasPrefix(prefix, lower) || strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	const quotaAnchor = "individual quota reached"
	if strings.HasPrefix(quotaAnchor, lower) {
		return true
	}
	if after, ok := strings.CutPrefix(lower, quotaAnchor); ok {
		// Only the structured "reached. Please upgrade…" / "reached: … Resets
		// in…" banner qualifies; "reached is a dashboard metric" is a normal
		// answer and should stream.
		after = strings.TrimLeft(after, " \t")
		return after == "" || strings.ContainsAny(after[:1], ".-:,")
	}
	return false
}

// executeStreamACP mirrors executeStream's SSE framing, fed by ACP agent_message_chunk updates;
// agent_thought_chunk updates stream as reasoning_content.
func executeStreamACP(req rpcExecutorRequest, cfg pluginConfig, opts agyOptions) {
	streamID := req.StreamID
	plan, err := planACP(req, opts, cfg)
	if err != nil {
		closePluginStream(streamID, err)
		return
	}
	defer plan.release()

	out := newChatStream(req, "")
	defer out.stopKeepalive()
	search := startSearchTurn(req, cfg)
	defer search.end()
	out.reportSearch(search)
	acpCtx, acpCancel := context.WithCancel(context.Background())
	defer acpCancel()
	startKeepalive := func() {
		out.startKeepalive(streamKeepaliveInterval(cfg), func(error) { acpCancel() })
	}
	// The host stops considering other accounts after the first payload, even
	// if it was just a role, an empty keepalive or an ACP reasoning update.
	deferred := cfg.ACPDeferStreamStart
	var thoughts strings.Builder
	flushThoughts := func() error {
		deferred = false
		if thoughts.Len() == 0 {
			return nil
		}
		err := out.emit(map[string]any{"reasoning_content": thoughts.String()}, nil, nil)
		thoughts.Reset()
		return err
	}
	var streamed strings.Builder
	graceElapsed := false
	releaseReasoning := func() error {
		if !deferred || strings.TrimSpace(thoughts.String()) == "" || (streamed.Len() > 0 && streamHeldForLeadingBanner(streamed.String(), 0)) {
			return nil
		}
		if err := flushThoughts(); err != nil {
			return err
		}
		startKeepalive()
		return nil
	}
	if deferred && cfg.ACPStreamGracePeriod > 0 {
		opts.onStreamGrace = func() error { graceElapsed = true; return releaseReasoning() }
	}
	emittedLen := 0
	isToolCallStream := false
	toolDecisionPending := opts.HasTools
	var reasoningGuard acpReasoningGuard
	resetBuffers := func() {
		streamed.Reset()
		thoughts.Reset()
		reasoningGuard = acpReasoningGuard{}
		graceElapsed = false
		isToolCallStream = false
		toolDecisionPending = opts.HasTools
		emittedLen = 0
	}
	var processUpdate func(acpUpdate, bool) error
	processUpdate = func(u acpUpdate, guarded bool) error {
		if opts.HasTools && guarded && u.Kind == "agent_thought_chunk" {
			u.Text = reasoningGuard.visible(u.Text)
			if u.Text == "" {
				return nil
			}
		}
		if !deferred && cfg.ACPFirstResponseTimeout > 0 && !out.hasSent() {
			if strings.TrimSpace(u.Text) == "" {
				if u.Kind == "agent_message_chunk" {
					streamed.WriteString(u.Text)
				}
				return nil
			}
			startKeepalive()
		}
		if u.Kind == "agent_thought_chunk" {
			if deferred {
				const maxDeferredThoughtBytes = 64 << 10
				if len(u.Text) <= maxDeferredThoughtBytes-thoughts.Len() {
					thoughts.WriteString(u.Text)
					if graceElapsed {
						return releaseReasoning()
					}
					return nil
				}
				if err := flushThoughts(); err != nil {
					return err
				}
				startKeepalive()
			}
			return out.emit(map[string]any{"reasoning_content": u.Text}, nil, nil)
		}
		streamed.WriteString(u.Text)
		if toolDecisionPending {
			switch toolCallPrefixState(streamed.String()) {
			case toolPrefixMatch:
				isToolCallStream = true
				toolDecisionPending = false
			case toolPrefixNone:
				toolDecisionPending = false
			}
		}
		if isToolCallStream || toolDecisionPending {
			return nil
		}
		end := streamed.Len()
		if opts.HasTools {
			end = mixedTextEnd(streamed.String(), emittedLen)
			if end == emittedLen {
				return nil
			}
		}
		pending := streamed.String()[emittedLen:end]
		if streamHeldForLeadingBanner(streamed.String(), emittedLen) {
			// Hold leading whitespace and a leading ⚠ banner: upstream failures
			// are surfaced as an assistant message by agy and must not be
			// emitted as success.
			return nil
		}
		if deferred {
			if err := flushThoughts(); err != nil {
				return err
			}
			startKeepalive()
		}
		emittedLen = end
		return out.emit(map[string]any{"content": pending}, nil, nil)
	}
	onUpdate := func(u acpUpdate) error {
		if opts.HasTools && u.Kind != "agent_thought_chunk" {
			if pending := reasoningGuard.drain(); pending != "" {
				if err := processUpdate(acpUpdate{Kind: "agent_thought_chunk", Text: pending}, false); err != nil {
					return err
				}
			}
		}
		return processUpdate(u, true)
	}
	flushReasoningGuard := func() error {
		if !opts.HasTools {
			return nil
		}
		if pending := reasoningGuard.drain(); pending != "" {
			return processUpdate(acpUpdate{Kind: "agent_thought_chunk", Text: pending}, false)
		}
		return nil
	}

	if cfg.ACPRecoveryTimeout > 0 {
		opts.recovery = &acpRecovery{timeout: cfg.ACPRecoveryTimeout}
		defer opts.recovery.close()
		opts.recovery.probe = func() error {
			out.mu.Lock()
			defer out.mu.Unlock()
			return out.emitChunk(streamID, nil)
		}
		opts.recovery.reset = func() bool {
			if out.hasSent() || emittedLen != 0 || !deferred {
				return false
			}
			resetBuffers()
			return true
		}
	}
	plan.canRepair = func() bool { return emittedLen == 0 }
	plan.outputCommitted = out.hasSent
	plan.resetOutput = func() bool {
		if out.hasSent() || emittedLen != 0 {
			return false
		}
		resetBuffers()
		return true
	}
	// A rejected batch's idle session waits here until the outcome is known.
	var parked *acpConv
	opts.parkConv = func(c *acpConv) bool {
		if parked != nil {
			return false
		}
		parked = c
		return true
	}
	defer func() {
		if parked != nil {
			closeConvs([]*acpConv{parked})
		}
	}()
	parkFailed := func() {
		if parked != nil {
			plan.parkFailed(parked, streamed.String()[:emittedLen])
			parked = nil
		}
	}
	result, conv, err := runACP(
		acpCtx,
		cfg,
		opts,
		plan,
		onUpdate,
		func() {
			if !deferred {
				startKeepalive()
			}
		},
		func() bool { return !out.hasSent() },
	)
	search.setConversation(result.ConversationID)
	out.stopKeepalive()
	if kErr := out.keepaliveFailure(); kErr != nil {
		if conv != nil {
			rememberClosedConv(conv, "error_reset")
			closeConvs([]*acpConv{conv})
		}
		out.closeError(kErr)
		return
	}
	if err == errACPClientGone {
		return
	}
	closeFailure := func(failure error) {
		if opts.recovery != nil && asPluginError(failure).Code == "invalid_tool_call" {
			// Preserve a real terminal failure without exposing parser details
			// or marking a healthy credential as unavailable.
			failure = pError(errorCodeRequestScoped, "Could not safely complete this step. No actions from the rejected batch were sent.", http.StatusUnprocessableEntity)
		}
		out.closeError(failure)
	}
	if err != nil {
		parkFailed()
		closeFailure(err)
		return
	}
	if flushErr := flushReasoningGuard(); flushErr != nil {
		if conv != nil {
			rememberClosedConv(conv, "error_reset")
			closeConvs([]*acpConv{conv})
		}
		out.closeError(flushErr)
		return
	}

	fullResponse := nonEmpty(result.Response, streamed.String())
	toolCalls := plan.mixedCalls
	continued := opts.recovery != nil && opts.recovery.continued
	if len(toolCalls) > 0 || continued {
		fullResponse = result.Response
	}
	isToolCall := len(toolCalls) > 0
	declared := declaredTools(req.Payload)
	if opts.HasTools && emittedLen == 0 && !isToolCall {
		var toolErr error
		toolCalls, isToolCall, toolErr = decodeToolReply(fullResponse, declared)
		if toolErr != nil {
			releaseRejected(opts, conv)
			parkFailed()
			closeFailure(toolErr)
			return
		}
	}
	if opts.HasTools && !isToolCall {
		if boundary := acpToolBoundary(fullResponse); boundary == ambiguousACPBoundary || (boundary >= 0 && bridgeToolProtocolCandidate(fullResponse[:boundary], fullResponse[boundary:], declared)) {
			releaseRejected(opts, conv)
			parkFailed()
			closeFailure(unsafeToolFrameError())
			return
		}
	}
	plan.retainConv(conv, fullResponse, toolCalls, isToolCall)
	if !isToolCall && strings.TrimSpace(fullResponse) == "" {
		if plan.stagedBytes > 0 {
			out.closeError(emptyResponseErrorForStaged(plan.stagedBytes))
		} else {
			out.closeError(emptyResponseError())
		}
		return
	}
	if deferred {
		if err := flushThoughts(); err != nil {
			out.closeError(err)
			return
		}
	}
	if isToolCall {
		if len(plan.mixedCalls) > 0 && len(result.Response) > emittedLen {
			if err := out.emit(map[string]any{"content": result.Response[emittedLen:]}, nil, nil); err != nil {
				out.closeError(err)
				return
			}
		}
		if err := out.emit(map[string]any{"tool_calls": toolCalls}, nil, nil); err != nil {
			out.closeError(err)
			return
		}
		finish := "tool_calls"
		if err := out.emit(map[string]any{}, &finish, nil); err != nil {
			out.closeError(err)
			return
		}
		if streamWantsUsage(req) {
			if err := out.emit(map[string]any{}, nil, openAIUsage(result.Usage)); err != nil {
				out.closeError(err)
				return
			}
		}
		out.finish()
		return
	}

	// Never flush a rejected suffix after a buffered replacement.
	answer := streamed.String()
	if continued || (emittedLen == 0 && strings.TrimSpace(answer) == "") {
		answer = result.Response
	}
	if len(answer) > emittedLen {
		if err := out.emit(map[string]any{"content": answer[emittedLen:]}, nil, nil); err != nil {
			out.closeError(err)
			return
		}
	}
	finish := "stop"
	if err := out.emit(map[string]any{}, &finish, nil); err != nil {
		out.closeError(err)
		return
	}
	if streamWantsUsage(req) {
		if err := out.emit(map[string]any{}, nil, openAIUsage(result.Usage)); err != nil {
			out.closeError(err)
			return
		}
	}
	out.finish()
}

// discoverModelsACP lists the models of cfg's account from its resident agy.
func discoverModelsACP(cfg pluginConfig) ([]modelInfo, map[string]string, error) {
	if err := beginACPWork(); err != nil {
		return nil, nil, err
	}
	defer endACPWork()

	// Discovery reuses a live pooled worker (sharing it with execution) and may
	// start one, but it never evicts warm conversation workers.
	c := livePooledACP(cfg)
	discoveryStarted := false
	if c == nil {
		var err error
		if c, err = acquireACPDiscovery(cfg); err != nil {
			return nil, nil, err
		}
		discoveryStarted = true
	}
	// livePooledACP and acquireACPDiscovery return an already-reserved worker.
	defer func() {
		if discoveryStarted {
			releaseACPDiscovery(c)
			return
		}
		c.busy.Add(-1)
		trimACPAfterWork()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), acpDiscoverTimeout)
	defer cancel()
	cwd := resolveSessionWorkdir(cfg.Workdir)
	set, err := c.listModels(ctx, cwd)
	if err != nil {
		return nil, nil, err
	}
	var models []modelInfo
	mapping := map[string]string{}
	seen := map[string]bool{}
	add := func(o acpModelOption, description string) {
		id := "agy/" + o.ID
		if seen[id] {
			return
		}
		seen[id] = true
		label := nonEmpty(o.Name, humanizeModelName(o.ID))
		models = append(models, modelInfo{
			ID:                         id,
			Object:                     "model",
			OwnedBy:                    "google-antigravity-cli",
			DisplayName:                label,
			Name:                       id,
			Description:                description,
			SupportedGenerationMethods: []string{"chat"},
			UserDefined:                true,
		})
		mapping[id] = o.ID
		mapping[label] = o.ID
	}
	for _, o := range set.Bases {
		add(o, "Discovered from the resident agy acp session with configurable reasoning effort.")
	}
	for _, o := range set.Variants {
		add(o, "Discovered from the resident agy acp session.")
	}
	if len(models) == 0 {
		return nil, nil, fmt.Errorf("agy acp reported no models")
	}
	return models, mapping, nil
}

func processHomeServesRequests() bool {
	homes, _ := enabledAgyHomes(currentAuthDir())
	for _, home := range homes {
		if home == "" {
			return true
		}
	}
	return false
}

// safeGo runs fn on a goroutine that can never take the CLIProxyAPI process down with a panic.
func safeGo(name string, fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("cliproxy-antigravity: %s panic: %v", name, r)
			}
		}()
		fn()
	}()
}
