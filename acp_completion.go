package main

import (
	"encoding/json"
	"log"
	"sort"
	"strconv"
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

func (c acpCompletion) nativeActivity() bool {
	return c.calls > 0 || c.updates > 0
}

// Retain only the metadata needed to distinguish a prompt handoff from
// unrelated actions. Never rely on a display title or log paths or call IDs.
type acpReadEvent struct {
	id, path, status               string
	read                           bool
	startLine, endLine, byteOffset int64
	hasStart, hasEnd, hasByte      bool
	unknownRange                   bool
}

func parseReadBound(raw json.RawMessage) (int64, bool) {
	var n int64
	if json.Unmarshal(raw, &n) != nil || n < 0 {
		return 0, false
	}
	return n, true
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
		case "startline", "start_line":
			n, ok := parseReadBound(value)
			if !ok {
				return nil
			}
			e.startLine, e.hasStart = n, true
		case "endline", "end_line":
			n, ok := parseReadBound(value)
			if !ok {
				return nil
			}
			e.endLine, e.hasEnd = n, true
		case "byteoffset", "byte_offset":
			n, ok := parseReadBound(value)
			if !ok {
				return nil
			}
			e.byteOffset, e.hasByte = n, true
		case "offset", "limit":
			if _, ok := parseReadBound(value); !ok {
				return nil
			}
			e.unknownRange = true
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

type stagedByteRange struct{ start, end int64 }

// acpStagedLayout stores rendered line ends for the staged prompt file so
// completed read ranges can be checked against full coverage.
type acpStagedLayout struct {
	ends []int64
}

func newACPStagedLayout(text string) *acpStagedLayout {
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	ends := make([]int64, len(lines))
	var total int64
	for i, line := range lines {
		n := i + 1
		rendered := int64(len(strconv.Itoa(n)) + 2 + len(line) + 1)
		total += rendered
		ends[i] = total
	}
	return &acpStagedLayout{ends: ends}
}

func (l *acpStagedLayout) lines() int64 {
	if l == nil {
		return 0
	}
	return int64(len(l.ends))
}

func (l *acpStagedLayout) total() int64 {
	if l == nil || len(l.ends) == 0 {
		return 0
	}
	return l.ends[len(l.ends)-1]
}

func (l *acpStagedLayout) lineStart(line int64) int64 {
	if l == nil || line <= 1 {
		return 0
	}
	return l.ends[line-2]
}

type acpStagedReads struct {
	path      string
	pending   map[string]acpReadEvent
	unsafe    bool
	completed int
	layout    *acpStagedLayout
	covered   []stagedByteRange
}

func (r *acpStagedReads) addCoverage(start, end int64) {
	if r.layout == nil {
		return
	}
	if start < 0 {
		start = 0
	}
	if total := r.layout.total(); end > total {
		end = total
	}
	if start >= end {
		return
	}
	r.covered = append(r.covered, stagedByteRange{start, end})
	sort.Slice(r.covered, func(i, j int) bool { return r.covered[i].start < r.covered[j].start })
	merged := r.covered[:0]
	for _, span := range r.covered {
		if len(merged) == 0 || span.start > merged[len(merged)-1].end {
			merged = append(merged, span)
		} else if span.end > merged[len(merged)-1].end {
			merged[len(merged)-1].end = span.end
		}
	}
	r.covered = merged
}

func (r *acpStagedReads) complete() bool {
	if r == nil || r.unsafe || r.layout == nil {
		return false
	}
	total := r.layout.total()
	if total <= 0 {
		return false
	}
	var pos int64
	for _, span := range r.covered {
		if span.start > pos {
			return false
		}
		if span.end > pos {
			pos = span.end
		}
	}
	return pos >= total
}

func (r *acpStagedReads) recordCompleted(e acpReadEvent) {
	if r.layout == nil || e.unknownRange {
		return
	}
	totalLines := r.layout.lines()
	if totalLines <= 0 {
		return
	}
	if !e.hasStart && !e.hasEnd && !e.hasByte {
		if totalLines <= agyReadMaxLines && r.layout.total() <= agyReadMaxBytes {
			r.addCoverage(0, r.layout.total())
		}
		return
	}
	start := int64(1)
	if e.hasStart && e.startLine > 0 {
		start = e.startLine
	}
	end := totalLines
	if e.hasEnd {
		end = e.endLine
	}
	if start < 1 {
		start = 1
	}
	if end > totalLines {
		end = totalLines
	}
	if start > totalLines || end < start {
		return
	}
	from := r.layout.lineStart(start)
	to := r.layout.ends[end-1]
	if e.hasByte {
		if e.byteOffset >= to-from {
			return
		}
		begin := from + e.byteOffset
		stop := begin + agyReadMaxBytes
		if stop > to {
			stop = to
		}
		r.addCoverage(begin, stop)
		return
	}
	if end-start+1 > agyReadMaxLines {
		return
	}
	if to-from > agyReadMaxBytes {
		stop := from + agyReadMaxBytes
		if stop > to {
			stop = to
		}
		r.addCoverage(from, stop)
		return
	}
	r.addCoverage(from, to)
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
	if r.pending == nil {
		r.pending = make(map[string]acpReadEvent)
	}
	var read acpReadEvent
	if u.Kind == "tool_call" {
		if !e.read || e.path != r.path {
			r.unsafe = true
			return
		}
		if _, exists := r.pending[e.id]; exists {
			r.unsafe = true
			return
		}
		read = *e
		r.pending[e.id] = read
	} else {
		base, exists := r.pending[e.id]
		if !exists {
			r.unsafe = true
			return
		}
		read = base
		read.status = e.status
		if e.hasStart || e.hasEnd || e.hasByte || e.unknownRange {
			read.startLine, read.endLine, read.byteOffset = e.startLine, e.endLine, e.byteOffset
			read.hasStart, read.hasEnd, read.hasByte, read.unknownRange = e.hasStart, e.hasEnd, e.hasByte, e.unknownRange
		}
	}
	switch read.status {
	case "completed":
		delete(r.pending, e.id)
		r.completed++
		r.recordCompleted(read)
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
