package main

import (
	"encoding/json"
	"strings"
)

// clientMetadataPrefixes are transport header lines that some clients (Claude Code)
// serialize into their system prompt. They mean nothing to agy.
var clientMetadataPrefixes = []string{"x-anthropic-billing-header:", "anthropic-version:", "anthropic-beta:"}

// stripClientMetadata removes standalone client transport header lines from system and
// developer messages in place. User, assistant and tool messages are never touched.
func stripClientMetadata(messages []chatMessage) {
	for i := range messages {
		if canonRole(messages[i].Role) != "system" {
			continue
		}
		messages[i].Content = stripMetadataContent(messages[i].Content)
	}
}

// stripMetadataContent handles both string content and an array of content parts,
// rewriting only "text" parts and keeping every other field as sent.
func stripMetadataContent(raw json.RawMessage) json.RawMessage {
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return marshalOr(stripMetadataLines(text), raw)
	}
	var parts []map[string]json.RawMessage
	if json.Unmarshal(raw, &parts) != nil {
		return raw
	}
	changed := false
	for _, part := range parts {
		var kind, partText string
		if raw, ok := part["type"]; ok && json.Unmarshal(raw, &kind) != nil {
			continue
		}
		// Same text part kinds that messageContent renders into the prompt.
		switch kind {
		case "text", "input_text", "output_text", "":
		default:
			continue
		}
		if json.Unmarshal(part["text"], &partText) != nil {
			continue
		}
		if stripped := stripMetadataLines(partText); stripped != partText {
			part["text"] = marshalOr(stripped, part["text"])
			changed = true
		}
	}
	if !changed {
		return raw
	}
	return marshalOr(parts, raw)
}

func stripMetadataLines(text string) string {
	lines := strings.Split(text, "\n")
	kept := lines[:0:0]
	for _, line := range lines {
		lower := strings.ToLower(strings.TrimSpace(line))
		drop := false
		for _, prefix := range clientMetadataPrefixes {
			if strings.HasPrefix(lower, prefix) {
				drop = true
				break
			}
		}
		if !drop {
			kept = append(kept, line)
		}
	}
	if len(kept) == len(lines) {
		return text
	}
	return strings.Join(kept, "\n")
}

func marshalOr(v any, fallback json.RawMessage) json.RawMessage {
	out, err := json.Marshal(v)
	if err != nil {
		return fallback
	}
	return out
}
