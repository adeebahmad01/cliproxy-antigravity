package main

import (
	"encoding/json"
	"log"
	"strings"
)

// Keep only activity counts, never tool payloads or reasoning text.
type acpCompletion struct {
	unsupportedRequest                        bool
	stagedReadOnly                            bool
	stagedRead                                bool // The staged prompt file was read to completion at least once.
	stop                                      string
	thoughtBytes, calls, updates, permissions int
}

func (c *acpCompletion) observe(u acpUpdate) {
	switch u.Kind {
	case "agent_thought_chunk":
		c.thoughtBytes += len(u.Text)
	case "tool_call":
		c.calls++
	case "tool_call_update":
		c.updates++
	case "unsupported_agent_request":
		c.unsupportedRequest = true
	case "session/request_permission":
		c.permissions++
	}
}

func (c acpCompletion) canContinue() bool {
	return c.stop == "end_turn" && !c.unsupportedRequest && c.calls == 0 && c.updates == 0 && c.permissions == 0
}

// Retain only the metadata needed to distinguish a prompt handoff from
// unrelated actions. Never rely on a display title or log paths or call IDs.
type acpReadEvent struct {
	id, path, status string
	read             bool
}

func readEvent(raw json.RawMessage) *acpReadEvent {
	var p struct {
		Update struct {
			ToolCallID, Kind, Name, Status string
			RawInput                       map[string]json.RawMessage
			Locations                      []struct{ Path string }
		}
	}
	if json.Unmarshal(raw, &p) != nil {
		return nil
	}
	u := p.Update
	if u.ToolCallID == "" || (u.Kind != "" && u.Kind != "read") || (u.Name != "" && u.Name != "read_file" && u.Name != "view_file") {
		return nil
	}
	e := &acpReadEvent{id: u.ToolCallID, status: u.Status, read: u.Kind == "read" || u.Name != ""}
	for key, value := range u.RawInput {
		switch strings.ToLower(key) {
		case "path", "file_path", "filepath", "absolutepath", "absolute_path":
			var path string
			if json.Unmarshal(value, &path) != nil || path == "" || e.path != "" && e.path != path {
				return nil
			}
			e.path = path
		case "startline", "endline", "byteoffset", "start_line", "end_line", "byte_offset", "offset", "limit":
			var n int64
			if json.Unmarshal(value, &n) != nil || n < 0 {
				return nil
			}
		default:
			return nil
		}
	}
	for _, loc := range u.Locations {
		if loc.Path == "" || e.path != "" && e.path != loc.Path {
			return nil
		}
		e.path = loc.Path
	}
	return e
}

type acpStagedReads struct {
	path      string
	pending   map[string]bool
	unsafe    bool
	completed int
}

func (r *acpStagedReads) observe(u acpUpdate) {
	if r.unsafe || (u.Kind != "tool_call" && u.Kind != "tool_call_update") {
		return
	}
	e := u.tool
	if e == nil || e.path != "" && e.path != r.path {
		r.unsafe = true
		return
	}
	if u.Kind == "tool_call" {
		if !e.read || e.path != r.path || r.pending[e.id] {
			r.unsafe = true
			return
		}
		r.pending[e.id] = true
	} else if !r.pending[e.id] {
		r.unsafe = true
		return
	}
	switch e.status {
	case "completed":
		delete(r.pending, e.id)
		r.completed++
	case "", "pending", "in_progress":
	default:
		r.unsafe = true
	}
}

func (c acpCompletion) logEmpty() {
	reason := c.stop
	switch reason {
	case "end_turn", "max_tokens", "max_turn_requests", "cancelled", "refusal":
	default:
		reason = "unknown"
	}
	log.Printf("cliproxy-antigravity: empty ACP response stop=%s thought_bytes=%d tool_calls=%d tool_updates=%d permissions=%d", reason, c.thoughtBytes, c.calls, c.updates, c.permissions)
}
