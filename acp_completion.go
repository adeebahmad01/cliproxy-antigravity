package main

import "log"

// Keep only activity counts, never tool payloads or reasoning text.
type acpCompletion struct {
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
	case "session/request_permission":
		c.permissions++
	}
}

func (c acpCompletion) canContinue() bool {
	return c.stop == "end_turn" && c.calls == 0 && c.updates == 0 && c.permissions == 0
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
