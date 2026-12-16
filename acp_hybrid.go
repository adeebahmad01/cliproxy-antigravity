package main

import (
	"fmt"
	"log"
	"strings"
)

func (p *acpPlan) hybridHandoff(prompt string, boundaries []int) (string, bool) {
	// Reserve space for the file path and read plan. Check actual serialized size
	// as well, since long paths and line-heavy transcripts can exceed the reserve.
	limit := min(p.cfg.MaxPromptBytes, 180000)
	staged := withStagedPreamble(prompt)
	for i := len(boundaries) - 1; i >= 0; i-- {
		cut := boundaries[i] + len(staged) - len(prompt)
		if cut > limit-4096 {
			continue
		}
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
			return "", false
		}
		p.staged = append(p.staged, path)
		p.stagedBytes = len(tail)
		log.Printf("cliproxy-antigravity: hybrid ACP replay (total_bytes=%d inline_bytes=%d staged_bytes=%d)", len(staged), b.Len(), len(tail))
		return b.String(), true
	}
	return "", false
}
