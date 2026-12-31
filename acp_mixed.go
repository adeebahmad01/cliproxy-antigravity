package main

import (
	"context"
	"encoding/json"
	"log"
	"regexp"
	"strings"
	"unicode"
)

// Hold partial prefixes across updates. A marker is a reason to buffer, never
// permission to execute. Ordinary tags and Markdown resume as soon as they diverge.
var acpMarkers = [...]string{"<function_calls", "<invoke", "<parameter", "```tool_calls"}

func mixedTextEnd(text string, sent int) int {
	for pos := sent; pos < len(text); pos++ {
		if text[pos] != '<' && text[pos] != '`' {
			continue
		}
		for _, marker := range acpMarkers {
			suffix := text[pos:]
			if strings.HasPrefix(marker, suffix) {
				return pos
			}
			if strings.HasPrefix(suffix, marker) && strings.ContainsRune(" \t\n\r>/'\"_", rune(suffix[len(marker)])) {
				return pos
			}
		}
	}
	return len(text)
}

const ambiguousACPBoundary = -2

// At EOF a lone angle bracket, an ordinary code span or a short prefix is
// not a protocol frame. Keep explicit examples out of the executable path.
func acpToolBoundary(text string) int {
	for pos := 0; pos < len(text); {
		i := mixedTextEnd(text, pos)
		if i == len(text) || len(text)-i < 5 {
			return -1
		}
		// A code example can precede a real request. Skip the whole quoted
		// region, not just its first marker, before inspecting later text.
		literal := false
		for pos < i {
			if text[pos] != '`' && !strings.HasPrefix(text[pos:], "~~~") {
				pos++
				continue
			}
			end := pos + 1
			for end < len(text) && text[end] == text[pos] {
				end++
			}
			closeAt := strings.Index(text[end:], text[pos:end])
			if closeAt < 0 {
				return ambiguousACPBoundary
			}
			pos = end + closeAt + (end - pos)
			if pos > i {
				literal = true
				break
			}
		}
		if literal {
			continue
		}
		prefix := text[:i]
		trimmed := strings.TrimSpace(prefix)
		line := prefix[strings.LastIndexByte(prefix, '\n')+1:]
		// A standalone tag mentioned in prose is not a call. Keep scanning
		// so a later real request is still withheld.
		if end := strings.IndexByte(text[i:], '>'); end > 1 && strings.HasPrefix(text[i:], "<") && strings.HasPrefix(text[i+end:], "> ") && !strings.ContainsAny(text[i+1:i+end], " \t\r\n<\"") {
			rest := strings.TrimSpace(text[i+end+1:])
			if rest != "" && !strings.HasPrefix(rest, "<") && !strings.Contains(rest, "</") {
				pos = i + end + 1
				continue
			}
		}
		if strings.HasSuffix(trimmed, ":") || strings.HasSuffix(trimmed, "\"") || strings.HasSuffix(trimmed, "'") || strings.HasPrefix(strings.TrimSpace(line), ">") || strings.HasPrefix(line, "    ") || strings.HasPrefix(line, "\t") {
			// Do not let a literal example exempt subsequent assistant turns.
			end := strings.Index(text[i:], "</function_calls>")
			if end < 0 {
				return ambiguousACPBoundary
			}
			if strings.Contains(text[i+1:i+end], "<function_calls>") {
				if strings.HasSuffix(trimmed, ":") && strings.TrimSpace(line) == "" {
					return i
				}
				return ambiguousACPBoundary
			}
			pos = i + end + len("</function_calls>")
			continue
		}
		return i
	}
	return -1
}

// Leading single wrappers still use the normal validator and repair path.
// Repeated wrappers need an ordered reference batch, even without prose.
func needsACPClassification(text string) bool {
	if toolCallPrefixState(text) != toolPrefixMatch {
		return true
	}
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "<function_calls>") {
		return !strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(trimmed, "```tool_calls")), "<invoke ")
	}
	body := strings.TrimSpace(strings.TrimPrefix(trimmed, "<function_calls>"))
	if end := strings.LastIndex(body, "</function_calls>"); end >= 0 && simulatedToolTurn(body[end+len("</function_calls>"):]) {
		return false
	}
	if !strings.HasPrefix(body, "<invoke ") {
		return true
	}
	// Ignore wrapper strings inside parameter values, including documentation
	// a client tool is being asked to write.
	for {
		i := strings.Index(body, "<function_calls>")
		if i < 0 {
			return false
		}
		before := body[:i]
		if strings.LastIndex(before, "<parameter") <= strings.LastIndex(before, "</parameter>") {
			return true
		}
		_, rest, ok := strings.Cut(body[i:], "</parameter>")
		if !ok {
			return false
		}
		body = rest
	}
}

// Mixed prose/tool classification is opt-in with stream recovery. Without it,
// only direct leading tool markup keeps the prior rejection path; prose and
// quoted examples remain ordinary text.
func needsMixedClassification(text string, recoveryEnabled bool) bool {
	if !needsACPClassification(text) {
		return false
	}
	if recoveryEnabled {
		return true
	}
	trimmed := strings.TrimSpace(text)
	return strings.HasPrefix(trimmed, "<function_calls>") ||
		startsInvocationTag(trimmed) ||
		startsToolFence(trimmed)
}

func startsInvocationTag(trimmed string) bool {
	const tag = "<invoke"
	if !strings.HasPrefix(trimmed, tag) {
		return false
	}
	rest := trimmed[len(tag):]
	return rest == "" || strings.ContainsRune(" \t\r\n>/_", rune(rest[0]))
}

func startsToolFence(trimmed string) bool {
	const tag = "```tool_calls"
	if !strings.HasPrefix(trimmed, tag) {
		return false
	}
	rest := trimmed[len(tag):]
	return rest == "" || strings.HasPrefix(rest, "\n") || strings.HasPrefix(rest, "\r")
}

// Reasoning is not a tool transport. Hold at most a partial marker, then
// suppress the rest of that channel if the model starts a tool frame there.
type acpReasoningGuard struct {
	pending string
	held    bool
}

func (g *acpReasoningGuard) visible(chunk string) string {
	if g.held {
		return ""
	}
	text := g.pending + chunk
	end := mixedTextEnd(text, 0)
	g.pending = ""
	if end < len(text) {
		for _, marker := range acpMarkers {
			if strings.HasPrefix(marker, text[end:]) {
				g.pending = strings.Clone(text[end:])
				return text[:end]
			}
		}
		g.held = true
	}
	return text[:end]
}

// drain releases ordinary pending reasoning when the thought channel ends.
// A held frame start is deliberately suppressed.
func (g *acpReasoningGuard) drain() string {
	if g.held {
		return ""
	}
	text := g.pending
	g.pending = ""
	return text
}

func canRepairLeadingFrame(prefix, block string, result agyResult, opts agyOptions, lateInspection, stagedOnly bool) bool {
	return !lateInspection && !stagedOnly && result.completion.canContinue() &&
		strings.TrimSpace(prefix) == "" && !hasSimulatedTurnMarker(block) && opts.recovery != nil && !opts.WebSearch
}

// Only complete invocations bounded by protocol elements can be compared
// with a fresh, strictly parsed confirmation. Never edit parameter values.
func confirmMixedACP(ctx context.Context, cfg pluginConfig, opts agyOptions, plan *acpPlan, result agyResult, conv *acpConv) (agyResult, *acpConv, error) {
	if opts.recovery == nil {
		releaseRejected(opts, conv)
		return agyResult{Usage: result.Usage}, nil, invalidToolCallError()
	}
	i := acpToolBoundary(result.Response)
	if i == ambiguousACPBoundary {
		releaseRejected(opts, conv)
		return agyResult{Usage: result.Usage}, nil, invalidToolCallError()
	}
	if i < 0 {
		return result, conv, nil
	}
	prefix, block := result.Response[:i], strings.TrimSpace(result.Response[i:])
	if normalized, ok := normalizeBridgeToolFrame(block); ok {
		block = normalized
	}
	reject := func(session *acpConv) (agyResult, *acpConv, error) {
		releaseRejected(opts, session)
		return agyResult{Usage: result.Usage}, nil, invalidToolCallError()
	}
	// Completed reads of this turn's staged prompt are not previous client
	// actions. Allow only exact confirmation, never replay or regeneration.
	stagedOnly := result.completion.stagedReadOnly
	lateInspection := lateInspectionEligible(result, opts.recovery != nil) && !stagedOnly
	if cfg.ToolCallRepairAttempts == 0 || (!result.completion.canContinue() && !stagedOnly && !lateInspection) || strings.Contains(prefix, "--- message") || strings.Contains(prefix, "<USER_REQUEST>") {
		log.Printf("cliproxy-antigravity: mixed confirmation blocked calls=%d updates=%d permissions=%d", result.completion.calls, result.completion.updates, result.completion.permissions)
		return reject(conv)
	}
	var body string
	switch {
	case strings.HasPrefix(block, "<function_calls>"):
		body = block
	case strings.HasPrefix(block, "```tool_calls\n"), strings.HasPrefix(block, "```tool_calls\r\n"):
		if !strings.HasSuffix(block, "\n```") {
			return reject(conv)
		}
		body = strings.TrimSuffix(block[strings.IndexByte(block, '\n')+1:], "```")
	default:
		trimmed := strings.TrimSpace(result.Response)
		if strings.HasPrefix(trimmed, "<invoke") && canRepairLeadingFrame("", trimmed, result, opts, lateInspection, stagedOnly) {
			return repairACPToolCall(ctx, cfg, opts, plan, result, conv)
		}
		return reject(conv)
	}
	calls, reason := parseInvokeBatch(body, plan.tools, toolNamesFromSpecs(plan.tools), nil, true, nil)
	if reason == "invalid_parameter_tag" && opts.recovery != nil && !opts.WebSearch {
		if reference := checkedInvokeBatch(body, plan.tools, true); len(reference) > 0 {
			calls, reason = reference, ""
			log.Printf("cliproxy-antigravity: requesting mixed boundary confirmation calls=%d", len(calls))
		}
	}
	// Apply the same declared-key normalization used for leading calls, but
	// only as evidence. Prose-prefixed calls still need exact confirmation.
	if reason != "" && opts.recovery != nil && !opts.WebSearch && cfg.ACPRepairParameterTags {
		if _, reference := normalizedMixedTags(block, plan.tools); len(reference) > 0 {
			calls, reason = reference, ""
			log.Printf("cliproxy-antigravity: confirming normalized mixed batch calls=%d", len(calls))
		}
	}
	if reason != "" && opts.recovery != nil && !opts.WebSearch {
		if corrected := selfCorrectedBatch(block, plan.tools); len(corrected) > 0 {
			log.Printf("cliproxy-antigravity: requesting confirmation of self-corrected batch calls=%d reason=%s tags=%s", len(corrected), reason, protocolTagShape(block))
			calls, reason = corrected, ""
		} else if cfg.ACPRepairParameterTags {
			if corrected := normalizedSelfCorrectedBatch(block, plan.tools); len(corrected) > 0 {
				log.Printf("cliproxy-antigravity: requesting confirmation of normalized self-corrected batch calls=%d reason=%s tags=%s", len(corrected), reason, protocolTagShape(block))
				calls, reason = corrected, ""
			}
		}
	}
	if reason == "" {
		reason = acpSchemaRejection(calls, plan.tools)
	}
	if reason != "" {
		log.Printf("cliproxy-antigravity: rejected mixed tool candidate reason=%s tags=%s", reason, protocolTagShape(block))
		// A malformed single leading tool frame with no prose or simulated
		// markers is a failed call attempt, not a quoted mixed reply. Repair its
		// markup through the normal leading path instead of read-only replanning.
		if canRepairLeadingFrame(prefix, block, result, opts, lateInspection, stagedOnly) &&
			strings.HasPrefix(block, "<function_calls>") && strings.Count(block, "<function_calls>") == 1 {
			return repairACPToolCall(ctx, cfg, opts, plan, result, conv)
		}
		if lateInspection {
			if inspections := replanTools(plan.tools); len(inspections) > 0 && isReplanCandidate(block) {
				return replanMixedACP(ctx, cfg, opts, plan, result, conv, prefix, inspections)
			}
			return reject(conv)
		}
		if opts.recovery != nil && !opts.WebSearch && isReplanCandidate(block) && opts.recovery.permitCorrection(result, reason, true, 1, cfg.ToolCallRepairAttempts, false) {
			if inspections := replanTools(plan.tools); len(inspections) > 0 {
				return replanMixedACP(ctx, cfg, opts, plan, result, conv, prefix, inspections)
			}
			if strings.HasSuffix(block, "</function_calls>") {
				return continueRejectedACP(ctx, cfg, opts, result, conv, prefix)
			}
		}
		return reject(conv)
	}
	if stagedOnly {
		log.Print("cliproxy-antigravity: confirming mixed batch after staged prompt read")
	}
	next, session, err := recoverACPBatch(ctx, cfg, opts, plan, result, conv, calls)
	if err != nil {
		return next, session, err
	}

	result.Usage = next.Usage
	confirmation := strings.TrimSpace(next.Response)
	if normalized, ok := normalizeBridgeToolFrame(confirmation); ok {
		confirmation = normalized
	}
	confirmed := confirmedInvokeBatch(confirmation, plan.tools, calls)
	if next.confirmedReference {
		confirmed = calls
	}
	if len(confirmed) == 0 {
		return reject(session)
	}
	log.Printf("cliproxy-antigravity: ACP confirmed mixed tool batch calls=%d", len(confirmed))
	plan.mixedCalls = confirmed
	result.Response = prefix
	return result, session, nil
}

// A damaged opening tag can still carry an explicit key. Match only at a
// parameter boundary; never infer a key by position or rewrite its value.
var referenceParameter = regexp.MustCompile(`^<(?:parameter\s+name\s*=\s*([a-zA-Z_][a-zA-Z_0-9.-]*)|name\s*=\s*"([a-zA-Z_][a-zA-Z_0-9.-]*)"|([a-zA-Z_][a-zA-Z_0-9.-]*)"?)\s*>`)

func normalizedMixedTags(frame string, tools []json.RawMessage) (string, []openAIToolCall) {
	// Never collapse multiple batches or accept a missing wrapper here.
	if countOutsideParameterValues(frame, "<function_calls>") != 1 || countOutsideParameterValues(frame, "</function_calls>") != 1 {
		return "", nil
	}
	fixed, n := repairParameterTags(frame, tools)
	if n == 0 {
		return "", nil
	}
	calls := checkedInvokeBatch(fixed, tools, false)
	if len(calls) == 0 || len(calls) != countOutsideParameterValues(frame, "<invoke ") {
		return "", nil
	}
	return fixed, calls
}

// Models repeat a damaged parameter tag verbatim when asked to confirm, so a
// strict-only check rejects every honest confirmation. Accept the same tag
// normalization as the reference, never a missing boundary, and only when
// the result reproduces the reference exactly.
func confirmedInvokeBatch(frame string, tools []json.RawMessage, expected []openAIToolCall) []openAIToolCall {
	calls := checkedInvokeBatch(frame, tools, false)
	if len(calls) == 0 {
		calls = checkedBatch(frame, tools, true, false)
	}
	if len(calls) == 0 || !sameMixedBatch(expected, calls) {
		return nil
	}
	return calls
}

// The ordinary parser can infer missing JSON parameter closes. Confirmation
// must instead have every delimiter present, including the final invoke close.
func checkedInvokeBatch(frame string, tools []json.RawMessage, reference bool) []openAIToolCall {
	return checkedBatch(frame, tools, reference, reference)
}

func checkedBatch(frame string, tools []json.RawMessage, reference, boundary bool) []openAIToolCall {
	body, ok := strings.CutPrefix(frame, "<function_calls>")
	if !ok {
		return nil
	}
	body, ok = strings.CutSuffix(body, "</function_calls>")
	if !ok {
		return nil
	}
	propertiesByTool := map[string]map[string]json.RawMessage{}
	for _, raw := range tools {
		var def struct {
			Function struct {
				Name       string
				Parameters struct{ Properties map[string]json.RawMessage }
			}
		}
		_ = json.Unmarshal(raw, &def)
		propertiesByTool[def.Function.Name] = def.Function.Parameters.Properties
	}
	declaredNames := toolNamesFromSpecs(tools)
	// Preserve every byte outside a recognized delimiter. Never combine a
	// missing call boundary with a parameter repair in the same reference.
	var normalized strings.Builder
	cursor := 0
	missingClose := false
	var names []string
	// Keep the trailing whitespace so len(body) identifies the original offset.
	for body = strings.TrimLeftFunc(body, unicode.IsSpace); body != ""; body = strings.TrimLeftFunc(body, unicode.IsSpace) {
		invoke := invokePattern.FindStringSubmatch(body)
		if invoke == nil {
			return nil
		}
		toolName := resolveToolName(invoke[1], declaredNames)
		names = append(names, invoke[1])
		body = strings.TrimLeftFunc(body[len(invoke[0]):], unicode.IsSpace)
		hasParam := false
		for {
			var tag, key string
			if m := parameterPattern.FindStringSubmatch(body); m != nil {
				tag = m[0]
				key = m[1]
				if key == "" {
					key = m[2]
				}
			}
			if tag == "" && reference && !missingClose {
				if m := referenceParameter.FindStringSubmatch(body); m != nil {
					key = m[1] + m[2] + m[3]
					if key == "parameter" || key == "invoke" || key == "function_calls" {
						return nil
					}
					tag = m[0]
					start := len(frame) - len("</function_calls>") - len(body)
					normalized.WriteString(frame[cursor:start])
					normalized.WriteString(`<parameter name="` + key + `">`)
					cursor = start + len(tag)
				}
			}
			if tag == "" {
				break
			}
			value, rest, closed := strings.Cut(body[len(tag):], "</parameter>")
			if !closed || hasMismatchedParameterClose(value, key, propertiesByTool[toolName], parameterSchemaKinds(propertiesByTool[toolName][key])) {
				return nil
			}
			if strings.Contains(value, "<parameter") {
				kinds := parameterSchemaKinds(propertiesByTool[toolName][key])
				if kinds&parameterContainer != 0 && kinds&^parameterContainer == 0 {
					if valueEnd := jsonContainerEnd(value, 0, len(value)); valueEnd >= 0 && hasStructuralParameterOpening(value[valueEnd:]) {
						return nil
					}
				}
			}
			hasParam = true
			body = strings.TrimLeftFunc(rest, unicode.IsSpace)
		}
		if rest, closed := strings.CutPrefix(body, "</invoke>"); closed {
			body = rest
			continue
		}
		if !boundary || cursor != 0 || !hasParam || !invokePattern.MatchString(body) {
			return nil
		}
		missingClose = true
		cursor = len(frame) - len("</function_calls>") - len(body)
		normalized.WriteString(frame[:cursor])
		normalized.WriteString("</invoke>")
	}
	if reference {
		if cursor == 0 {
			return nil
		}
		normalized.WriteString(frame[cursor:])
		frame = normalized.String()
	}
	calls, valid := parseToolCalls(frame, tools)
	if !valid || len(calls) != len(names) {
		return nil
	}
	declared := toolNamesFromSpecs(tools)
	for i, c := range calls {
		if c.Function.Name != resolveToolName(names[i], declared) {
			return nil
		}
	}
	return calls
}

// maskCodeSpans blanks Markdown inline and fenced code spans while preserving
// offsets, so protocol markup shown as an example cannot look structural.
func maskCodeSpans(text string) string {
	b := []byte(text)
	for pos := 0; pos < len(text); {
		if text[pos] != '`' && !strings.HasPrefix(text[pos:], "~~~") {
			pos++
			continue
		}
		end := pos + 1
		for end < len(text) && text[end] == text[pos] {
			end++
		}
		closeAt := strings.Index(text[end:], text[pos:end])
		if closeAt < 0 {
			break
		}
		stop := end + closeAt + (end - pos)
		for i := pos; i < stop; i++ {
			if b[i] != '\n' && b[i] != '\r' {
				b[i] = ' '
			}
		}
		pos = stop
	}
	return string(b)
}

// A model that notices its own malformed batch often apologizes and writes a
// clean one in the same reply. That final batch is only a reference for the
// usual confirmation: it must be the strict, complete tail of the frame, start
// outside any parameter value, and no standalone earlier batch (outside code
// spans) may parse on its own. The malformed draft and the apology never reach
// the client.
func selfCorrectedBatch(block string, tools []json.RawMessage) []openAIToolCall {
	return selfCorrectedBatchMode(block, tools, false)
}

// With declared element-style arguments and the local tag repair enabled, the
// strict trailing batch can first be rewritten into canonical parameter tags.
// Values are copied byte for byte and the repaired batch still needs exact
// same-session confirmation.
func normalizedSelfCorrectedBatch(block string, tools []json.RawMessage) []openAIToolCall {
	return selfCorrectedBatchMode(block, tools, true)
}

// normalizeSelfCorrectedBatchFromTrailingFrame recovers a complete trailing
// wrapper after Gemini's prose includes an earlier malformed draft. It is
// deliberately narrow: the suffix must be the final complete frame, and the
// normalized calls must validate against the declared schema.
func normalizeSelfCorrectedBatchFromTrailingFrame(block string, tools []json.RawMessage) []openAIToolCall {
	trimmed := strings.TrimSpace(block)
	if normalized, ok := normalizeBridgeToolFrame(trimmed); ok {
		trimmed = normalized
	}
	return selfCorrectedBatchMode(trimmed, tools, true)
}

func selfCorrectedBatchMode(block string, tools []json.RawMessage, repairTags bool) []openAIToolCall {
	if !strings.HasSuffix(block, "</function_calls>") {
		return nil
	}
	start := strings.LastIndex(block, "<function_calls>")
	if start <= 0 {
		return nil
	}
	head := block[:start]
	structure := maskCodeSpans(head)
	if hasSimulatedTurnMarker(head) || strings.LastIndex(structure, "<parameter") > strings.LastIndex(structure, "</parameter>") {
		return nil
	}
	for pos := 0; pos < len(structure); {
		open := strings.Index(structure[pos:], "<function_calls>")
		if open < 0 {
			break
		}
		open += pos
		end := strings.Index(structure[open:], "</function_calls>")
		if end < 0 {
			break
		}
		end += open
		if len(checkedInvokeBatch(head[open:end+len("</function_calls>")], tools, false)) > 0 {
			return nil
		}
		pos = end + len("</function_calls>")
	}
	tail := block[start:]
	if repairTags {
		fixed, fixes := repairParameterTags(tail, tools)
		if fixes == 0 {
			return nil
		}
		tail = fixed
	}
	calls := checkedInvokeBatch(tail, tools, false)
	if len(calls) == 0 || duplicateRepairCalls(calls) || acpSchemaRejection(calls, tools) != "" {
		return nil
	}
	return calls
}

var protocolTag = regexp.MustCompile(`</?([A-Za-z_][A-Za-z0-9_.-]{0,39})`)

var protocolShapeTagNames = map[string]bool{
	"function_calls": true,
	"invoke":         true,
	"parameter":      true,
	"invoke_calls":   true,
}

// protocolTagShape names the distinct elements of a rejected frame in order,
// skipping parameter values, so logs show its structure without its content.
func protocolTagShape(text string) string {
	var names []string
	seen := map[string]bool{}
	for text != "" && len(names) < 12 {
		loc := protocolTag.FindStringSubmatchIndex(text)
		if loc == nil {
			break
		}
		rawName, opening := text[loc[2]:loc[3]], text[loc[0]+1] != '/'
		name := rawName
		if !protocolShapeTagNames[name] {
			name = "other"
		}
		text = text[loc[1]:]
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
		if rawName == "parameter" && opening {
			if end := protocolValueEnd(text); end >= 0 {
				text = text[end:]
			} else if _, rest, ok := strings.Cut(text, "</parameter>"); ok {
				text = rest
			} else {
				break
			}
		}
	}
	return strings.Join(names, ",")
}

func sameMixedBatch(expected, got []openAIToolCall) bool {
	if len(expected) != len(got) {
		return false
	}
	for i := range expected {
		if expected[i].Function != got[i].Function {
			return false
		}
	}
	return true
}
