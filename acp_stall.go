package main

import (
	"log"
	"strings"
	"time"
)

// One prompt owns its timer. Measure upstream updates, including tool calls
// that the streaming adapter intentionally withholds until validated.
type acpProgress struct {
	start, last                           time.Time
	firstThought, firstAnswer             time.Time
	maxGap                                time.Duration
	answerBytes, thoughtBytes, toolEvents int
	timer                                 *time.Timer
	tick                                  <-chan time.Time
	idle                                  time.Duration
	phase                                 string
}

func (w *acpProgress) arm(d time.Duration) {
	if d <= 0 {
		if w.timer != nil {
			w.timer.Stop()
		}
		w.tick = nil
		return
	}
	if w.timer == nil {
		w.timer = time.NewTimer(d)
	} else {
		w.timer.Reset(d)
	}
	w.tick = w.timer.C
}

func (w *acpProgress) observe(u acpUpdate) {
	now := time.Now()
	switch u.Kind {
	case "tool_call", "tool_call_update":
		w.toolEvents++
	case "agent_message_chunk", "agent_thought_chunk":
		if strings.TrimSpace(u.Text) == "" {
			return
		}
		if u.Kind == "agent_message_chunk" {
			if w.firstAnswer.IsZero() {
				w.firstAnswer = now
			}
			w.answerBytes += len(u.Text)
		} else {
			if w.firstThought.IsZero() {
				w.firstThought = now
			}
			w.thoughtBytes += len(u.Text)
		}
	default:
		return
	}
	w.maxGap = max(w.maxGap, now.Sub(w.last))
	w.last = now
	w.phase = "inactivity"
	w.arm(w.idle)
}

func (w *acpProgress) finish(report bool) {
	if w.timer != nil {
		w.timer.Stop()
	}
	if !report {
		return
	}
	ms := func(t time.Time) int64 {
		if t.IsZero() {
			return -1
		}
		return t.Sub(w.start).Milliseconds()
	}
	now := time.Now()
	log.Printf("cliproxy-antigravity: ACP progress elapsed_ms=%d first_thought_ms=%d first_answer_ms=%d max_gap_ms=%d answer_bytes=%d thought_bytes=%d tool_events=%d", ms(now), ms(w.firstThought), ms(w.firstAnswer), max(w.maxGap, now.Sub(w.last)).Milliseconds(), w.answerBytes, w.thoughtBytes, w.toolEvents)
}
