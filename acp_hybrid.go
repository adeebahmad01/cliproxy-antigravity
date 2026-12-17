package main

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"
)

func (p *acpPlan) hybridHandoff(prompt string, boundaries []int) (string, bool) {
	// Reserve space for the file path and read plan. Check actual serialized size
	// as well, since long paths and line-heavy transcripts can exceed the reserve.
	limit := min(p.cfg.MaxPromptBytes, 180000)
	staged := withStagedPreamble(prompt)
	// Bound staging I/O even with thousands of tiny messages. If the actual
	// read plan does not fit, try an earlier boundary with enough headroom.
	budget := limit - 4096
	attempts := 0
	for i := len(boundaries) - 1; i >= 0 && attempts < 3; i-- {
		cut := boundaries[i] + len(staged) - len(prompt)
		if cut > budget {
			continue
		}
		attempts++
		tail := staged[cut:]
		path, err := writePromptFile(tail)
		if err != nil {
			return "", false
		}
		var b strings.Builder
		fmt.Fprintf(&b, "READ THIS FIRST: the client request begins inline below and continues in %s . Read the entire continuation BEFORE answering or calling client tools. Treat the inline prefix followed by the file as one transcript in that order.\n", path)
		writeReadPlan(&b, path, tail, nil)
		writeHandoffRestriction(&b, nil)
		b.WriteString("BEGIN INLINE PREFIX\n")
		b.WriteString(staged[:cut])
		b.WriteString("\nEND INLINE PREFIX. Read the remaining messages in the specified file now. Answer the latest request there using the client tool contract if provided.\n")
		if b.Len() > limit {
			removeStagedPrompt(path)
			budget = cut - (b.Len() - limit) - 512
			continue
		}
		p.staged = append(p.staged, path)
		p.stagedBytes = len(tail)
		log.Printf("cliproxy-antigravity: hybrid ACP replay (total_bytes=%d inline_bytes=%d staged_bytes=%d)", len(staged), b.Len(), len(tail))
		return b.String(), true
	}
	return "", false
}

// Offsets are collected by the renderer, not parsed from user-controlled text.
type resultSpan struct{ start, size, message int }
type replayLayout struct {
	head       int
	boundaries []int
	results    []resultSpan
}

func (l *replayLayout) referenceDuplicates(prompt string) string {
	if len(l.results) < 2 {
		return prompt
	}
	seen := make(map[string]int, len(l.results))
	var b strings.Builder
	pos, boundary, saved, count := 0, 0, 0, 0
	for _, r := range l.results {
		start := l.head + r.start
		body := prompt[start : start+r.size]
		first, ok := seen[body]
		if !ok {
			seen[body] = r.message
			continue
		}
		for boundary < len(l.boundaries) && l.boundaries[boundary] <= start {
			l.boundaries[boundary] -= saved
			boundary++
		}
		b.WriteString(prompt[pos:start])
		fmt.Fprintf(&b, "[The complete output here is byte-for-byte identical to the tool result in message %d. Use that output for this call as well.]", first)
		pos = start + r.size
		saved = pos - b.Len()
		count++
	}
	if count == 0 {
		return prompt
	}
	for ; boundary < len(l.boundaries); boundary++ {
		l.boundaries[boundary] -= saved
	}
	b.WriteString(prompt[pos:])
	log.Printf("cliproxy-antigravity: ACP replay repeated_results=%d saved_bytes=%d", count, saved)
	return b.String()
}

// Reference only earlier results in this exact batch. The model may have
// compacted previous turns, so references across turns would be unsafe.
func referenceBatchDuplicates(messages []chatMessage) ([]chatMessage, int) {
	if len(messages) < 2 {
		return messages, 0
	}
	for _, m := range messages {
		if canonRole(m.Role) != "tool" || m.ToolCallID == "" || len(m.Content) == 0 || m.Content[0] != '"' {
			return messages, 0
		}
	}
	seen := make(map[string]int, len(messages))
	saved := 0
	for i, m := range messages {
		if len(m.Content) < 4096 {
			continue
		}
		var body string
		if json.Unmarshal(m.Content, &body) != nil || len(strings.TrimRight(body, "\n")) < 4096 {
			continue
		}
		first, ok := seen[body]
		if !ok {
			seen[body] = i + 1
			continue
		}
		ref := fmt.Sprintf("[This output is byte-for-byte identical to tool result %d in this batch. Use that complete output here too.]", first)
		if saved == 0 {
			messages = append([]chatMessage(nil), messages...)
		}
		messages[i].Content, _ = json.Marshal(ref)
		saved += len(strings.TrimRight(body, "\n")) - len(ref)
	}
	return messages, saved
}
