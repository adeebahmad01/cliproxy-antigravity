package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"
)

func carryACPNativeActivity(next, previous agyResult) agyResult {
	next.nativeActivity = next.nativeActivity || next.completion.nativeActivity() || previous.nativeActivity || previous.completion.nativeActivity()
	return next
}

// The receiver is the newest turn. A missing usage report must not
// destroy the last known context or turn cumulative counts into context.
func (u *agyUsage) addTurn(previous agyUsage) {
	if previous == (agyUsage{}) {
		return
	}
	if *u == (agyUsage{}) {
		*u = previous
		return
	}
	if u.latest == nil {
		latest := *u
		u.latest = &latest
	}
	u.InputTokens += previous.InputTokens
	u.OutputTokens += previous.OutputTokens
	u.ThinkingTokens += previous.ThinkingTokens
	u.CacheReadTokens += previous.CacheReadTokens
	u.TotalTokens += previous.TotalTokens
}

// Never replay the transcript or open a fresh session. Buffer the continuation
// until we know whether it is text, a client tool call, or another failure.
func repairACPEmpty(ctx context.Context, cfg pluginConfig, opts agyOptions, result agyResult, conv *acpConv) (agyResult, *acpConv, error) {
	const note = "The previous turn ended without a reply to the client. Continue from the current state and provide the requested answer using the original response format. Do not repeat completed actions."
	for attempt := 1; attempt <= cfg.EmptyResponseRepairAttempts; attempt++ {
		if strings.TrimSpace(result.Response) != "" || !result.completion.canContinue() {
			break
		}
		ctx = opts.recovery.begin(ctx)
		if err := ctx.Err(); err != nil {
			rememberClosedConv(conv, "error_reset")
			closeConvs([]*acpConv{conv})
			if err == context.Canceled {
				return result, nil, errACPClientGone
			}
			return result, nil, classifyAgyError(err, "")
		}
		next, session, err, retryable := runACPOnce(ctx, cfg, opts, []acpPromptBlock{{"type": "text", "text": note}}, func(acpUpdate) error { return nil }, nil, conv)
		next = carryACPNativeActivity(next, result)
		next.Usage.addTurn(result.Usage)
		log.Printf("cliproxy-antigravity: ACP empty response continuation attempt=%d failed=%t empty=%t", attempt, err != nil, strings.TrimSpace(next.Response) == "")
		if err != nil {
			return next, session, acpRepairReplayError(err, retryable)
		}
		result, conv = next, session
	}
	return result, conv, nil
}

// Without a trustworthy reference batch, a regenerated action cannot be
// verified. Allow one buffered answer from existing evidence, never tools.
func continueRejectedACP(ctx context.Context, cfg pluginConfig, opts agyOptions, result agyResult, conv *acpConv, prefix string) (agyResult, *acpConv, error) {
	const note = `No tool was executed from the malformed batch. This was a formatting failure, not a permission denial. Preserve all actual permissions and restrictions. This is a non-interactive handoff. Return only JSON: {"status":"blocked","findings":["verified fact","work remaining"]}. Use status "complete" only if the original assignment is already complete from existing evidence. Write one declarative finding per item in the original language, keeping quoted examples intact. Do not address the user, ask questions, seek permission, execute actions, include tool markup or claim unperformed work. If there are no verified findings, use an empty array and status "blocked".`
	ctx = opts.recovery.begin(ctx)
	next, session, err, retryable := runACPOnce(ctx, cfg, opts, []acpPromptBlock{{"type": "text", "text": note}}, func(acpUpdate) error { return nil }, nil, conv)
	next = carryACPNativeActivity(next, result)
	next.Usage.addTurn(result.Usage)
	if err != nil {
		return next, session, acpRepairReplayError(err, retryable)
	}
	answer := strings.TrimSpace(next.Response)
	if !next.completion.canContinue() || strings.TrimSpace(prefix) == answer || !isContinuationAnswer(answer) {
		releaseRejected(opts, session)
		return agyResult{Usage: next.Usage}, nil, invalidToolCallError()
	}
	answer = renderHandoff(answer)
	if answer == "" || answer == strings.TrimSpace(prefix) {
		releaseRejected(opts, session)
		return agyResult{Usage: next.Usage}, nil, invalidToolCallError()
	}
	if strings.TrimSpace(prefix) != "" && !strings.HasSuffix(prefix, "\n") {
		prefix += "\n"
	}
	next.Response = prefix + answer
	opts.recovery.continued = true
	log.Printf("cliproxy-antigravity: ACP text-only continuation blocked=%t", strings.HasPrefix(strings.ToLower(answer), "blocked:"))
	return next, session, nil
}

// acpRepairReplayFailure retains the original repair-turn error while marking it
// eligible for a pre-output full replay. It keeps a single Unwrap so callers can
// remove the marker without losing the underlying error or its retry metadata.
type acpRepairReplayFailure struct{ err error }

func (e *acpRepairReplayFailure) Error() string {
	return errACPRepairReplay.Error() + ": " + e.err.Error()
}

func (e *acpRepairReplayFailure) Unwrap() error { return e.err }

func (e *acpRepairReplayFailure) Is(target error) bool {
	return target == errACPRepairReplay || errors.Is(e.err, target)
}

// acpRepairReplayError wraps a retryable runACPOnce failure from a repair,
// continuation or replan turn so runACP can replay the full transcript before
// any answer text was sent, instead of surfacing the raw upstream error.
func acpRepairReplayError(err error, retryable bool) error {
	if err == nil || !retryable {
		return err
	}
	return &acpRepairReplayFailure{err: err}
}

// stripACPRepairReplay removes the pre-output replay marker while preserving the
// original failure and its retry metadata.
func stripACPRepairReplay(err error) error {
	var replay *acpRepairReplayFailure
	if errors.As(err, &replay) {
		return replay.err
	}
	return err
}

// releaseRejected hands an idle session whose turn ended in a rejected tool
// batch to the request, which may keep it for the client's next attempt.
func releaseRejected(opts agyOptions, conv *acpConv) {
	if conv == nil {
		return
	}
	if opts.parkConv != nil && opts.parkConv(conv) {
		return
	}
	rememberClosedConv(conv, "error_reset")
	closeConvs([]*acpConv{conv})
}

// Render only declared findings, never free-form fallback prose or extra
// fields such as requests for approval. Normal assistant output bypasses this.
func renderHandoff(raw string) string {
	const blocked = "Blocked: the rejected batch was not sent. The caller must reassess the unfinished work under the original permissions."
	var report struct {
		Status   string   `json:"status"`
		Findings []string `json:"findings"`
	}
	if json.Unmarshal([]byte(raw), &report) != nil || (report.Status != "complete" && report.Status != "blocked") {
		return blocked
	}
	var retained []string
	for _, fact := range report.Findings {
		fact = strings.TrimSpace(fact)
		if fact == "" {
			continue
		}
		if !isContinuationAnswer(fact) {
			return ""
		}
		if cut := handoffRequestStart(fact); cut >= 0 {
			report.Status = "blocked"
			fact = strings.TrimSpace(fact[:cut])
		}
		if fact != "" {
			retained = append(retained, fact)
		}
	}
	if len(retained) == 0 {
		return blocked
	}
	answer := strings.Join(retained, "\n")
	if report.Status == "blocked" {
		return "Blocked: " + answer
	}
	return answer
}

// Defense in depth for requests incorrectly put in a findings item. Mask
// quoted literals without moving byte offsets, then retain preceding facts.
var handoffLiteral = regexp.MustCompile("`[^`\\n]*`|\"[^\"\\n]*\"|“[^”\\n]*”|‘[^’\\n]*’|«[^»\\n]*»")
var handoffURL = regexp.MustCompile(`(?i)\b(?:https?://|www\.)[^\s"'<>]*[A-Za-z0-9/_#=&%+~-]`)
var handoffOptionalChain = regexp.MustCompile(`\b[A-Za-z_$][A-Za-z0-9_$]*\?\.[A-Za-z0-9_$]+`)
var handoffRequestPattern = regexp.MustCompile(`(?i)[?？؟]|\b(?:please\s+(?:allow|approve|authori[sz]e|confirm|permit|reply|let me|grant|retry|provide|send)|(?:need|require|await|waiting for)\s+(?:your|user)\s+(?:permission|approval|authori[sz]ation|confirmation|reply|input)|(?:once|when|if) you (?:give|approve|confirm|allow|send|provide)|(?:can|could|would|will) you (?:send|provide|approve|confirm|allow|let|grant)|(?:can|may|should) I (?:continue|proceed|retry|run)|(?:mohon|tolong) (?:izin|konfirmasi|kirim|setujui)|boleh saya)\b|请(?:确认|允许|批准)`)

func maskHandoffSpans(s string, re *regexp.Regexp) string {
	return re.ReplaceAllStringFunc(s, func(m string) string { return strings.Repeat(" ", len(m)) })
}

func handoffRequestStart(fact string) int {
	plain := handoffLiteral.ReplaceAllStringFunc(fact, func(s string) string { return strings.Repeat(" ", len(s)) })
	plain = maskHandoffSpans(plain, handoffURL)
	plain = maskHandoffSpans(plain, handoffOptionalChain)
	loc := handoffRequestPattern.FindStringIndex(plain)
	if loc == nil {
		return -1
	}
	start := 0
	for i, r := range plain[:loc[0]] {
		switch r {
		case '\n', '。', '！', '；', ';':
			start = i + len(string(r))
		case '.', '!':
			if i+1 < len(plain) && strings.ContainsRune(" \t\r\n", rune(plain[i+1])) {
				start = i + 1
			}
		}
	}
	return start
}

func isContinuationAnswer(answer string) bool {
	lower := strings.ToLower(answer)
	switch lower {
	case "", "stop", "text":
		return false
	}

	// Match markup, not protocol words: a substantive answer may name a client
	// setting such as parallel_tool_calls.
	for _, marker := range []string{"invalid client tool call", "invalid_tool_call", "<function_calls", "</function_calls", "```tool_calls", "<invoke", "<parameter", "</invoke", "</parameter", "--- message", "<user_request>"} {
		if strings.Contains(lower, marker) {
			return false
		}
	}
	return !simulatedToolTurn(answer)
}

// Keep rejected output inside its ACP session. Buffer correction turns entirely:
// neither malformed markup nor a prose apology can replace a client tool call.
func repairACPToolCall(ctx context.Context, cfg pluginConfig, opts agyOptions, plan *acpPlan, result agyResult, conv *acpConv) (agyResult, *acpConv, error) {
	return recoverACPBatch(ctx, cfg, opts, plan, result, conv, nil)
}

func toolFailureSignature(reason string, position int, schema bool) string {
	if reason == "" {
		return ""
	}
	if schema {
		return fmt.Sprintf("schema:%s:%d", reason, position)
	}
	return fmt.Sprintf("%s:%d", reason, position)
}

// With an expected batch, corrections must match the original mixed reply
// exactly. Without one, only a rejected leading tool attempt enters recovery.
func recoverACPBatch(ctx context.Context, cfg pluginConfig, opts agyOptions, plan *acpPlan, result agyResult, conv *acpConv, expected []openAIToolCall) (agyResult, *acpConv, error) {
	tools := plan.tools
	var reason string
	var position int
	var calls []openAIToolCall
	var valid bool
	var rejected error
	originalCalls := expected
	schemaRejected := false
	if expected != nil {
		reason, rejected = "confirmation", invalidToolCallError()
	} else {
		calls, valid, rejected = decodeToolFrame(result.Response, tools, &reason, &position)
		originalCalls = calls
	}
	if expected == nil && valid {
		if schemaReason, pos := acpSchemaRejectionAt(calls, tools); schemaReason != "" {
			reason, position = schemaReason, pos
			rejected = invalidToolCallError()
			schemaRejected = true
		}
	}
	if rejected == nil {
		return result, conv, nil
	}
	// Native activity means earlier client actions may already be visible. Never
	// regenerate or locally repair this batch; only one fresh inspection is safe.
	if expected == nil && lateInspectionEligible(result, opts.recovery != nil) {
		if !opts.WebSearch && isReplanCandidate(result.Response) {
			if allowed := replanTools(tools); len(allowed) > 0 {
				return replanMixedACP(ctx, cfg, opts, plan, result, conv, "", allowed)
			}
		}
		releaseRejected(opts, conv)
		return agyResult{ConversationID: result.ConversationID, Usage: result.Usage}, nil, rejected
	}
	localRepair := result.completion.canContinue()
	if localRepair && ctx.Err() == nil {
		start := time.Now()
		fixed, paramFixes, jsxFixes := result.Response, 0, 0
		if cfg.ACPRepairParameterTags && expected == nil {
			if repaired, count := repairParameterTags(result.Response, tools); count > 0 {
				fixed, paramFixes = repaired, count
			}
		}
		tryJSX := cfg.ACPRepairJSXSpaces && (paramFixes > 0 || reason == "invalid_parameter_value") && !parseSucceeds(fixed, tools)
		if tryJSX {
			if repaired, count := repairJSXReply(fixed, tools); count > 0 {
				fixed, jsxFixes = repaired, count
			}
		}
		if paramFixes > 0 || jsxFixes > 0 {
			fixedCalls, ok := parseToolCalls(fixed, tools)
			if ok && len(fixedCalls) == countOutsideParameterValues(fixed, "<invoke ") && acpSchemaRejection(fixedCalls, tools) == "" {
				result.Response = fixed
				if paramFixes > 0 {
					log.Printf("cliproxy-antigravity: local parameter tag repair fixes=%d reason=%s elapsed_us=%d", paramFixes, reason, time.Since(start).Microseconds())
				}
				if jsxFixes > 0 {
					log.Printf("cliproxy-antigravity: local JSX repair parameters=%d elapsed_us=%d", jsxFixes, time.Since(start).Microseconds())
				}
				return result, conv, nil
			}
		}
	}
	if expected == nil && opts.recovery != nil && !opts.WebSearch && (localRepair || lateInspectionEligible(result, opts.recovery != nil)) && malformedBatchNeedsReplan(result.Response) {
		if allowed := replanTools(tools); len(allowed) > 0 {
			return replanMixedACP(ctx, cfg, opts, plan, result, conv, "", allowed)
		}
	}
	usage := result.Usage
	previous := result
	retryable := true
	immediate := cfg.ToolCallRepairAttempts
	if expected != nil && opts.recovery == nil {
		immediate = 1
	}
	attempts := 0
	confirmMismatch := false
	stalled := false
	lastFailure := ""
	markFailure := func(reason string, position int, schema bool) {
		signature := toolFailureSignature(reason, position, schema)
		if signature == "" {
			stalled, lastFailure = false, ""
			return
		}
		if signature == lastFailure {
			if !stalled && attempts >= immediate {
				log.Printf("cliproxy-antigravity: ACP tool repair stalled reason=%s", reason)
			}
			stalled = true
		} else {
			stalled = false
		}
		lastFailure = signature
	}
	if rejected != nil {
		markFailure(reason, position, schemaRejected)
	}
	for {
		attempt := attempts + 1
		if maxExt := cfg.ToolCallRepairMaxExtended; maxExt > 0 && attempt > immediate+maxExt {
			break
		}
		if !opts.recovery.permitCorrection(previous, reason, retryable, attempt, immediate, opts.WebSearch) {
			break
		}
		if stalled && attempts >= immediate && (cfg.ToolCallRepairMaxExtended == 0 || expected != nil) {
			break
		}
		// After the immediate repair budget, discard a still-invalid batch and ask
		// for one safe read-only inspection instead of burning extended repairs.
		if attempt > immediate && expected == nil && opts.recovery != nil && !opts.WebSearch && isReplanCandidate(result.Response) && isReplanCandidate(previous.Response) {
			if allowed := replanTools(tools); len(allowed) > 0 {
				return replanMixedACP(ctx, cfg, opts, plan, previous, conv, "", allowed)
			}
		}
		extended := attempt - immediate
		if extended > 0 {
			if err := opts.recovery.waitForRepair(extended); err != nil {
				if err == errACPClientGone {
					closeConvs([]*acpConv{conv})
					return agyResult{Usage: usage}, nil, err
				}
				break
			}
		}
		ctx = opts.recovery.begin(ctx)
		if err := ctx.Err(); err != nil {
			closeConvs([]*acpConv{conv})
			if err == context.Canceled && opts.recovery != nil {
				return result, nil, errACPClientGone
			}
			return result, nil, classifyAgyError(err, "")
		}
		note := fmt.Sprintf("Your previous client tool call was rejected (%s). No tool was executed. Return only the corrected call(s) for the same intended action, using the original function_calls wrapper and complete invoke and parameter tags. Use only declared tools and parameters, each parameter once, with values matching the declared types. Do not add actions or explanations.", reason)
		if reason == "invalid_parameter_tag" {
			note += ` Inside each invoke use only <parameter name="declared_name">value</parameter> elements. Replace declared_name with the exact argument name. No commas, extra attributes, Markdown, or text between tags. Close each invoke with </invoke>.`
			if attempt > 1 {
				note += ` Rebuild the whole batch from scratch with one tag per line, preserving every action, argument value and call order. Check all closing tags before responding.`
			}
		}
		if opts.recovery != nil && attempt > 1 {
			switch reason {
			case "invalid_parameter_value", "invalid_unclosed_parameter_value":
				note += ` Re-encode object and array arguments as strict JSON. Inside JSON strings escape quotes, backslashes and line breaks. Keep plain string parameters literal.`
			case "unclosed_wrapper", "invalid_invoke", "expected_tool_call":
				note += ` Reconstruct the complete original batch: one <function_calls> wrapper, each <invoke name="tool_name"> closed with </invoke>, then </function_calls>. Stop immediately after the closing wrapper.`
			}
		}
		if extended > 0 {
			note = `No tool was executed. Reconstruct the complete batch from the original request, not the rejected markup. Preserve the exact actions, order, argument names and values. Do not execute anything locally. Return only the corrected batch. If unsure, reply STOP.`
			if extended%2 == 1 {
				note += ` Use this structure with actual declared names and values: <function_calls><invoke name="tool_name"><parameter name="argument_name">value</parameter></invoke></function_calls>. Repeat parameter elements for arguments and invoke elements for calls. No punctuation between elements.`
			} else {
				note += ` Check the nesting from inside out: close each parameter before the next, each invoke before the next, and the single function_calls wrapper last. Use double-quoted name attributes only. Use literal strings and strict JSON for arrays and objects.`
			}
			log.Printf("cliproxy-antigravity: ACP extended tool repair round=%d reason=%s", extended, reason)
		}
		if opts.recovery != nil {
			switch reason {
			case "unknown_tool", "undeclared_parameter", "missing_required_parameter", "invalid_parameter_type", "duplicate_parameter":
				note += ` Check every call against the original tool declarations. Include all required arguments, use exact declared names and types, and provide each key once. Do not guess missing values. If unsure reply STOP.`
			}
		}
		if expected != nil {
			if confirmMismatch {
				note = `No tool was executed. Your previous reply changed an argument value compared with the trailing block in your original response. Reply only TEXT if that trailing block was an example, quotation, or transcript, if you are unsure, or if you now want different actions. Only if you still request the exact original trailing block to execute now, unchanged, reply with only YES. Do not return tool markup in this reply.`
			} else {
				note = `No tool was executed. Was the trailing block in your original response a request to the client to perform actions now? For examples, quotations, transcripts, or any uncertainty, reply only TEXT. Only if requesting execution now, return one <function_calls> wrapper containing every original invoke exactly once, followed by one </function_calls>. No repeated wrappers or prose. Use complete parameter tags and preserve every name, value and the original order.`
			}
		}
		if opts.recovery != nil {
			note += ` This is a format check, not a permission denial. Do not ask the user to reply or approve a retry. Respect all actual restrictions and leave authorization to the client.`
		}
		attempts = attempt
		blocks := []acpPromptBlock{{"type": "text", "text": note}}
		start := time.Now()
		next, session, err, runRetryable := runACPOnce(ctx, cfg, opts, blocks, func(acpUpdate) error { return nil }, nil, conv)
		next = carryACPNativeActivity(next, previous)
		if cfg.ACPCacheMetricsFile != "" {
			log.Printf("cliproxy-antigravity: ACP model repair attempt=%d elapsed_ms=%d failed=%t prompt_tokens=%d cached_tokens=%d output_tokens=%d", attempt, time.Since(start).Milliseconds(), err != nil, next.Usage.InputTokens, next.Usage.CacheReadTokens, next.Usage.OutputTokens)
		}
		if err != nil {
			if opts.recovery != nil {
				next.Usage.addTurn(usage)
			}
			return next, session, acpRepairReplayError(err, runRetryable)
		}
		conv = session
		next.Usage.addTurn(usage)
		usage = next.Usage
		previous = next
		if confirmMismatch {
			if !next.completion.canContinue() {
				break
			}
			if strings.EqualFold(strings.TrimSpace(next.Response), "YES") {
				if acpSchemaRejection(expected, tools) != "" {
					break
				}
				next.confirmedReference = true
				log.Printf("cliproxy-antigravity: ACP confirmation accepted original batch after value mismatch calls=%d", len(expected))
				return next, conv, nil
			}
			if len(confirmedInvokeBatch(strings.TrimSpace(next.Response), tools, expected)) > 0 {
				log.Printf("cliproxy-antigravity: ACP confirmation reproduced original batch after value mismatch calls=%d", len(expected))
				return next, conv, nil
			}
			log.Print("cliproxy-antigravity: ACP confirmation value mismatch not affirmed")
			break
		}
		if expected != nil && strings.TrimSpace(next.Response) == "TEXT" && next.completion.canContinue() {
			// A declined confirmation never authorizes releasing the held XML.
			break
		}
		reason = "expected_tool_call"
		position = 0
		calls, valid, err = decodeToolFrame(next.Response, tools, &reason, &position)
		if err == nil {
			position = 0
		}
		if !valid && expected != nil && next.completion.canContinue() && opts.recovery != nil && cfg.ACPRepairParameterTags && !opts.WebSearch {
			if echoed := normalizeSelfCorrectedBatchFromTrailingFrame(next.Response, tools); len(echoed) > 0 {
				if sameMixedBatch(expected, echoed) {
					log.Printf("cliproxy-antigravity: confirmation reproduced normalized trailing batch calls=%d", len(echoed))
					next.confirmedReference = true
					return next, conv, nil
				}
			}
		}
		if !valid && expected != nil && next.completion.canContinue() && opts.recovery != nil && cfg.ACPRepairParameterTags && !opts.WebSearch {
			if fixed, echoed := normalizedMixedTags(next.Response, tools); len(echoed) > 0 {
				if !sameMixedBatch(expected, echoed) {
					break
				}
				next.Response = fixed
				calls, valid, err = echoed, true, nil
			}
		}
		if !valid && expected != nil && next.completion.canContinue() {
			// The exact-match check below still decides; a changed echo stops.
			if echoed := checkedBatch(strings.TrimSpace(next.Response), tools, true, false); len(echoed) > 0 {
				log.Printf("cliproxy-antigravity: confirmation repeated reference parameter tags calls=%d", len(echoed))
				calls, valid, err = echoed, true, nil
			}
		}
		retryable = err != nil
		if err != nil {
			markFailure(reason, position, false)
		}
		if valid {
			if schemaReason, pos := acpSchemaRejectionAt(calls, tools); schemaReason != "" {
				reason, position = schemaReason, pos
				markFailure(reason, position, true)
				retryable = true
				continue
			}
		}
		if valid {
			if expected != nil {
				if !next.completion.canContinue() {
					break
				}
				if !sameMixedBatch(expected, calls) {
					if opts.recovery == nil || opts.recovery.timeout <= 0 || opts.WebSearch {
						break
					}
					confirmMismatch = true
					retryable = true
					reason = "confirmation"
					continue
				}
			}
			if opts.recovery != nil && !next.completion.canContinue() {
				log.Print("cliproxy-antigravity: rejected ambiguous extended tool correction")
				break
			}
			if opts.recovery != nil && expected == nil &&
				(duplicateRepairCallsBeyond(calls, originalCalls) || (attempt > immediate && duplicateRepairCalls(calls))) {
				log.Print("cliproxy-antigravity: rejected ambiguous extended tool correction")
				break
			}
			log.Printf("cliproxy-antigravity: repaired client tool call after %d attempt(s)", attempt)
			next.Usage = usage
			return next, conv, nil
		}

	}
	log.Printf("cliproxy-antigravity: client tool repair exhausted after %d attempt(s)", attempts)
	releaseRejected(opts, conv)

	return agyResult{ConversationID: result.ConversationID, Usage: usage}, nil, rejected
}

// countOutsideParameterValues counts marker occurrences that are structural
// rather than argument content. Literal protocol text inside a parameter value
// (for example editing documentation about this protocol) is skipped.
func countOutsideParameterValues(frame, marker string) int {
	count := 0
	for frame != "" {
		open := parameterOpenIndex(frame)
		if open < 0 {
			return count + strings.Count(frame, marker)
		}
		count += strings.Count(frame[:open], marker)
		body := frame[open:]
		closeAt := strings.Index(body, "</parameter>")
		if closeAt < 0 {
			return count
		}
		frame = body[closeAt+len("</parameter>"):]
	}
	return count
}

func parseSucceeds(response string, tools []json.RawMessage) bool {
	calls, ok := parseToolCalls(response, tools)
	return ok && len(calls) > 0
}

// Fresh call IDs cannot distinguish an accidental repeated action. Reject
// the entire extended correction rather than silently dropping one call.
func duplicateRepairCalls(calls []openAIToolCall) bool {
	for _, count := range callMultiplicity(calls) {
		if count > 1 {
			return true
		}
	}
	return false
}

// callMultiplicity counts identical canonical calls in a batch.
func callMultiplicity(calls []openAIToolCall) map[openAIFunctionCallDesc]int {
	counts := make(map[openAIFunctionCallDesc]int, len(calls))
	for _, call := range calls {
		key := call.Function
		key.Arguments = canonJSON(json.RawMessage(key.Arguments))
		counts[key]++
	}
	return counts
}

// duplicateRepairCallsBeyond rejects only duplicates whose multiplicity grew
// beyond the original rejected batch. A nil baseline keeps the strict policy.
func duplicateRepairCallsBeyond(calls, baseline []openAIToolCall) bool {
	base := callMultiplicity(baseline)
	for key, count := range callMultiplicity(calls) {
		if count > 1 && count > base[key] {
			return true
		}
	}
	return false
}

type parameterFix struct {
	start, end int
	value      string
}

// Only escape an exact JSX space expression inside an existing JSON string.
// Never guess missing delimiters, change scalar types, or touch valid JSON.
func escapeJSXSpace(value string) (string, bool) {
	const raw = `{" "}`
	if !strings.Contains(value, raw) {
		return "", false
	}
	var b strings.Builder
	inside := false
	last := 0
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '\\':
			if inside {
				i++
			}
		case '"':
			inside = !inside
		case '{':
			if inside && strings.HasPrefix(value[i:], raw) {
				b.WriteString(value[last:i])
				b.WriteString(`{\" \"}`)
				i += len(raw) - 1
				last = i + 1
			}
		}
	}
	if last == 0 {
		return "", false
	}
	b.WriteString(value[last:])
	fixed := b.String()
	return fixed, json.Valid([]byte(fixed))
}

func repairJSXReply(response string, tools []json.RawMessage) (string, int) {
	text := strings.TrimSpace(response)
	for _, wrapper := range toolCallWrappers {
		body, ok := strings.CutPrefix(text, wrapper.open)
		if !ok {
			continue
		}
		body, ok = strings.CutSuffix(body, wrapper.close)
		if !ok {
			break
		}
		body = strings.TrimSpace(body)
		var fixes []parameterFix
		if calls, _ := parseInvokes(body, tools, toolNamesFromSpecs(tools), &fixes); len(calls) == 0 || len(fixes) == 0 {
			break
		}
		var b strings.Builder
		b.WriteString(wrapper.open)
		pos := 0
		for _, fix := range fixes {
			b.WriteString(body[pos:fix.start])
			b.WriteString(fix.value)
			pos = fix.end
		}
		b.WriteString(body[pos:])
		b.WriteString(wrapper.close)
		if _, valid := parseToolCalls(b.String(), tools); valid {
			return b.String(), len(fixes)
		}
	}
	return "", 0
}
