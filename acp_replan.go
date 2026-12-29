package main

import (
	"context"
	"encoding/json"
	"log"
	"slices"
	"strings"
)

// Tool argument values are arbitrary data, such as source files that define
// this protocol themselves. Transcript markers inside them are content, not a
// simulated turn.
func simulatedTurnMarker(text string) bool {
	return strings.Contains(text, "--- message") || strings.Contains(text, "<USER_REQUEST>")
}

func parameterOpenIndex(frame string) int {
	for start := 0; ; {
		i := strings.Index(frame[start:], "<parameter")
		if i < 0 {
			return -1
		}
		at := start + i
		after := at + len("<parameter")
		if after == len(frame) || strings.ContainsRune(" \t\r\n>", rune(frame[after])) {
			return at
		}
		start = after
	}
}

// parameterValueEnd mirrors parseInvokeBatch: a parameter value ends at the
// first closing tag or at the next structural parameter opening. Do not mask
// across an explicit close, so transcript markers after it remain visible.
func parameterValueEnd(body string) int {
	closeAt := strings.Index(body, "</parameter>")
	openAt := parameterOpenIndex(body)
	switch {
	case openAt >= 0 && (closeAt < 0 || openAt < closeAt):
		return openAt
	case closeAt >= 0:
		return closeAt + len("</parameter>")
	default:
		return -1
	}
}

// protocolValueEnd keeps a literal closing tag inside a value masked for the
// log-only protocol shape helper. It is not used for safety decisions.
func protocolValueEnd(body string) int {
	for search := 0; ; {
		i := strings.Index(body[search:], "</parameter>")
		if i < 0 {
			return -1
		}
		at := search + i
		rest := strings.TrimLeft(body[at+len("</parameter>"):], " \t\r\n")
		if rest == "" || strings.HasPrefix(rest, "</invoke") || strings.HasPrefix(rest, "<invoke") ||
			strings.HasPrefix(rest, "<parameter") || strings.HasPrefix(rest, "<function_calls") ||
			strings.HasPrefix(rest, "</function_calls") {
			return at + len("</parameter>")
		}
		search = at + len("</parameter>")
	}
}

func hasSimulatedTurnMarker(frame string) bool {
	for {
		open := parameterOpenIndex(frame)
		if open < 0 {
			return simulatedTurnMarker(frame)
		}
		if simulatedTurnMarker(frame[:open]) {
			return true
		}
		body := frame[open+len("<parameter"):]
		end := parameterValueEnd(body)
		if end < 0 {
			return simulatedTurnMarker(frame[open:])
		}
		frame = body[end:]
	}
}

// Recognition is deliberately weaker than validation: an unknown inner tag
// can trigger a new inspection, but the discarded frame is never dispatched.
func isReplanCandidate(frame string) bool {
	body, ok := strings.CutPrefix(strings.TrimSpace(frame), "<function_calls>")
	if !ok || hasSimulatedTurnMarker(body) {
		return false
	}
	// A closed example followed by explanatory prose is not a new task.
	// A stray tag after the close can still be a broken batch.
	const closeTag = "</function_calls>"
	if end := strings.LastIndex(body, closeTag); end >= 0 {
		tail := strings.TrimSpace(body[end+len(closeTag):])
		if tail != "" && !strings.HasPrefix(tail, "<") {
			return false
		}
	}
	body = strings.TrimSpace(body)
	return strings.HasPrefix(body, "<") && !strings.HasPrefix(body, "</")
}

// Recognize a failed correction without accepting its contents. In particular,
// stripping progress or a fence here must never make a call executable.
func retryableInspectionFrame(frame string) bool {
	if hasSimulatedTurnMarker(frame) {
		return false
	}
	i := acpToolBoundary(frame)
	if i < 0 {
		return false
	}
	candidate := frame[i:]
	if isReplanCandidate(candidate) {
		return true
	}
	for _, wrapper := range toolCallWrappers[1:] {
		body, ok := strings.CutPrefix(candidate, wrapper.open)
		if !ok {
			continue
		}
		if end := strings.Index(body, wrapper.close); end >= 0 {
			if strings.TrimSpace(body[end+len(wrapper.close):]) != "" {
				return false
			}
			body = body[:end]
		}
		return isReplanCandidate("<function_calls>" + body)
	}
	return false
}

// Without a verifiable reference, a fresh request may inspect state but must
// never substitute a new write, command, or delegation for a rejected batch.
// Large malformed batches are brittle to regenerate byte-for-byte. Discard
// rather than repeatedly asking the model to reconstruct every action.
func malformedBatchNeedsReplan(frame string) bool {
	return isReplanCandidate(frame) && strings.Count(frame, "<invoke ") > 8
}

var replanReadOnlyTools = map[string]bool{
	"read_file":      true,
	"search_files":   true,
	"web_search":     true,
	"websearch":      true,
	"web_extract":    true,
	"skills_list":    true,
	"skill_view":     true,
	"find_path":      true,
	"grep":           true,
	"list_directory": true,
	"diagnostics":    true,
	"read":           true,
	"glob":           true,
	"ls":             true,
	"web_fetch":      true,
	"webfetch":       true,
}

func replanTools(tools []json.RawMessage) []string {
	var allowed []string
	for _, name := range toolNamesFromSpecs(tools) {
		if replanReadOnlyTools[lastToolNameSegment(name)] {
			allowed = append(allowed, name)
		}
	}
	return allowed
}

func replanMixedACP(ctx context.Context, cfg pluginConfig, opts agyOptions, plan *acpPlan, result agyResult, conv *acpConv, prefix string, allowed []string) (agyResult, *acpConv, error) {
	const instruction = `No tool was executed from the discarded batch. This is a formatting failure, not a permission denial. Continue the original assignment under all its restrictions. Choose one next action independently from the original task and prior results. Use only the allowed read-only tools to inspect authorized workspace, reference, or web state; never write, execute commands, delegate, or repeat a completed or denied action. Do not use local tools or ask for approval. Return only one complete <function_calls> block with one <invoke> and explicit <parameter name="key">value</parameter> elements. No prose, examples, or simulated results. If no safe read-only action remains, reply STOP. Allowed client tools: `
	ctx = opts.recovery.begin(ctx)
	base := instruction + strings.Join(allowed, ", ")
	note := base
	lastFailure := ""
	stalled := false
	baselineFrame := result.Response
	for attempt := 1; ; attempt++ {
		if maxExt := cfg.ToolCallRepairMaxExtended; maxExt > 0 {
			if stalled && attempt-1 >= cfg.ToolCallRepairAttempts {
				break
			}
			if attempt > cfg.ToolCallRepairAttempts+maxExt {
				break
			}
		}
		if round := attempt - cfg.ToolCallRepairAttempts; round > 0 {
			if err := opts.recovery.waitForRepair(round); err != nil {
				if err == errACPClientGone {
					closeConvs([]*acpConv{conv})
					return result, nil, err
				}
				break
			}
		}
		if ctx.Err() != nil {
			break
		}
		next, session, err, retryable := runACPOnce(ctx, cfg, opts, []acpPromptBlock{{"type": "text", "text": note}}, func(acpUpdate) error { return nil }, nil, conv)
		next = carryACPNativeActivity(next, result)
		next.Usage.addTurn(result.Usage)
		if err != nil {
			return next, session, acpRepairReplayError(err, retryable)
		}
		result, conv = next, session
		if !next.completion.canContinue() {
			break
		}
		frame := strings.TrimSpace(next.Response)
		calls := checkedInvokeBatch(frame, plan.tools, false)
		retry := false
		hint := "Return only the XML wrapper, without progress text or Markdown fences. Check every name and closing tag."
		signature := "wrapper"
		if len(calls) == 0 {
			retry = retryableInspectionFrame(frame)
		} else {
			// Inspect the entire batch before deciding to retry its shape. Never
			// select a subset of a batch, or retry a prohibited or repeated action.
			baseline, _ := parseToolCalls(strings.TrimSpace(baselineFrame), plan.tools)
			unsafe := duplicateRepairCallsBeyond(calls, baseline) || (attempt > cfg.ToolCallRepairAttempts && duplicateRepairCalls(calls))
			for _, call := range calls {
				if !slices.Contains(allowed, call.Function.Name) || alreadyRequested(plan.messages, call) {
					unsafe = true
					break
				}
			}
			if unsafe {
				break
			}
			switch {
			case len(calls) > 1:
				hint = "The last batch contained multiple inspections. Choose only one and wait for its result."
				signature = "multiple"
			case acpSchemaRejection(calls, plan.tools) != "":
				hint = "Include all required arguments with their declared types. Never guess missing values."
				schemaReason, _ := acpSchemaRejectionAt(calls, plan.tools)
				signature = "schema:" + schemaReason
			default:
				plan.mixedCalls = calls
				result.Response = prefix
				log.Printf("cliproxy-antigravity: ACP replanned one inspection attempt=%d", attempt)
				return result, conv, nil
			}
			retry = true
		}
		if !opts.recovery.permitCorrection(next, "", retry, attempt+1, cfg.ToolCallRepairAttempts, false) {
			break
		}
		if signature == lastFailure {
			if !stalled && attempt >= cfg.ToolCallRepairAttempts {
				log.Printf("cliproxy-antigravity: ACP inspection replan stalled reason=%s", signature)
			}
			stalled = true
		} else {
			stalled = false
		}
		lastFailure = signature
		note = base + ". " + hint
	}
	releaseRejected(opts, conv)
	log.Print("cliproxy-antigravity: ACP inspection replan stopped without dispatch")
	return agyResult{Usage: result.Usage}, nil, invalidToolCallError()
}

func alreadyRequested(history []chatMessage, call openAIToolCall) bool {
	key := call.Function.Name + "(" + canonJSON(json.RawMessage(call.Function.Arguments)) + ")"
	for _, msg := range history {
		if canonRole(msg.Role) == "assistant" && slices.Contains(canonToolCalls(msg.ToolCalls), key) {
			return true
		}
	}
	return false
}
