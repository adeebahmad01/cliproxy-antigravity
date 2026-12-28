package main

import (
	"fmt"
	"strings"
	"testing"
)

func TestStagedReadEvidence(t *testing.T) {
	for _, tc := range []struct {
		input  string
		unsafe bool
	}{
		{`{"Path":"/prompt","StartLine":1,"EndLine":5}`, false},
		{`{"filePath":"/other"}`, true},
		{`{"Path":"/prompt","file_path":"/other"}`, true},
		{`{"Path":"/prompt","target":"/other"}`, true},
		{`{"command":"x"}`, true},
		{`{"path":"/prompt","offset":1,"limit":2}`, false},
	} {
		r := acpStagedReads{path: "/prompt", pending: map[string]acpReadEvent{}}
		event := readEvent([]byte(`{"update":{"toolCallId":"r","kind":"read","locations":[{"path":"/prompt"}],"rawInput":` + tc.input + `,"status":"completed"}}`))
		r.observe(acpUpdate{Kind: "tool_call", tool: event})
		if r.unsafe != tc.unsafe {
			t.Errorf("input %s: unsafe=%v", tc.input, r.unsafe)
		}
	}
}

func TestStagedReadCoverageRequiresWholeFile(t *testing.T) {
	layout := newACPStagedLayout("one\ntwo\nthree\nfour\nfive\n")
	r := &acpStagedReads{path: "/prompt", pending: map[string]acpReadEvent{}, layout: layout}
	read := func(id, input string) {
		raw := []byte(`{"update":{"toolCallId":"` + id + `","kind":"read","name":"read_file","locations":[{"path":"/prompt"}],"rawInput":` + input + `,"status":"pending"}}`)
		r.observe(acpUpdate{Kind: "tool_call", tool: readEvent(raw)})
	}
	finish := func(id string) {
		raw := []byte(`{"update":{"toolCallId":"` + id + `","status":"completed"}}`)
		r.observe(acpUpdate{Kind: "tool_call_update", tool: readEvent(raw)})
	}
	read("r1", `{"Path":"/prompt","StartLine":1,"EndLine":2}`)
	finish("r1")
	if r.complete() {
		t.Fatal("partial staged read counted as complete")
	}
	read("r2", `{"Path":"/prompt","StartLine":3,"EndLine":5}`)
	finish("r2")
	if !r.complete() {
		t.Fatal("complete staged coverage not recognized")
	}

	bare := &acpStagedReads{path: "/prompt", pending: map[string]acpReadEvent{}, layout: layout}
	raw := []byte(`{"update":{"toolCallId":"r3","kind":"read","name":"read_file","locations":[{"path":"/prompt"}],"rawInput":{"Path":"/prompt"},"status":"completed"}}`)
	bare.observe(acpUpdate{Kind: "tool_call", tool: readEvent(raw)})
	if !bare.complete() {
		t.Fatal("bare read of small staged file not complete")
	}

	longLayout := newACPStagedLayout(strings.Repeat("x", 2*agyReadMaxBytes) + "\n")
	longReads := &acpStagedReads{path: "/prompt", pending: map[string]acpReadEvent{}, layout: longLayout}
	for i, off := range []int{0, agyReadMaxBytes, 2 * agyReadMaxBytes} {
		id := fmt.Sprintf("long%d", i)
		input := fmt.Sprintf(`{"Path":"/prompt","StartLine":1,"EndLine":1,"ByteOffset":%d}`, off)
		raw := []byte(`{"update":{"toolCallId":"` + id + `","kind":"read","name":"read_file","locations":[{"path":"/prompt"}],"rawInput":` + input + `,"status":"pending"}}`)
		longReads.observe(acpUpdate{Kind: "tool_call", tool: readEvent(raw)})
		done := []byte(`{"update":{"toolCallId":"` + id + `","status":"completed"}}`)
		longReads.observe(acpUpdate{Kind: "tool_call_update", tool: readEvent(done)})
		if i < 2 && longReads.complete() {
			t.Fatal("partial long-line staged read counted as complete")
		}
	}
	if !longReads.complete() {
		t.Fatal("all byte-offset staged chunks not complete")
	}
}

func TestStagedReadCoverageCountsOffsetFreeLongLine(t *testing.T) {
	longLayout := newACPStagedLayout(strings.Repeat("x", 2*agyReadMaxBytes) + "\n")
	r := &acpStagedReads{path: "/prompt", pending: map[string]acpReadEvent{}, layout: longLayout}
	raw := []byte(`{"update":{"toolCallId":"first","kind":"read","name":"read_file","locations":[{"path":"/prompt"}],"rawInput":{"Path":"/prompt","StartLine":1,"EndLine":1},"status":"completed"}}`)
	r.observe(acpUpdate{Kind: "tool_call", tool: readEvent(raw)})
	if r.complete() {
		t.Fatal("first chunk alone should not complete long-line coverage")
	}
	for i, off := range []int{agyReadMaxBytes, 2 * agyReadMaxBytes} {
		id := fmt.Sprintf("more%d", i)
		input := fmt.Sprintf(`{"Path":"/prompt","StartLine":1,"EndLine":1,"ByteOffset":%d}`, off)
		raw := []byte(`{"update":{"toolCallId":"` + id + `","kind":"read","name":"read_file","locations":[{"path":"/prompt"}],"rawInput":` + input + `,"status":"pending"}}`)
		r.observe(acpUpdate{Kind: "tool_call", tool: readEvent(raw)})
		done := []byte(`{"update":{"toolCallId":"` + id + `","status":"completed"}}`)
		r.observe(acpUpdate{Kind: "tool_call_update", tool: readEvent(done)})
	}
	if !r.complete() {
		t.Fatal("offset-free first chunk plus remaining chunks should complete coverage")
	}
}

func TestEmptyCompletionEligibility(t *testing.T) {
	for _, tt := range []struct {
		reason, kind string
		want         bool
	}{
		{"end_turn", "agent_thought_chunk", true}, {"end_turn", "tool_call", false}, {"end_turn", "tool_call_update", false}, {"end_turn", "session/request_permission", false}, {"max_tokens", "", false}, {"", "", false}, {"refusal", "", false}, {"cancelled", "", false},
	} {
		c := acpCompletion{stop: tt.reason}
		c.observe(acpUpdate{Kind: tt.kind, Text: "private"})
		if c.canContinue() != tt.want {
			t.Errorf("%+v", tt)
		}
		if tt.want && c.thoughtBytes != 7 {
			t.Fatal("missing thought count")
		}
	}
}
