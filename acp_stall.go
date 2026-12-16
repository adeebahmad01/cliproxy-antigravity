package main

import (
	"errors"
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

// Don't abandon a warm conversation or a costly replay on the short startup deadline.
func (p *acpPlan) firstDeadline(cfg pluginConfig, blocks []acpPromptBlock) time.Duration {
	normal := cfg.ACPFirstResponseTimeout
	if p == nil || p.cacheMetric != "fresh" || p.reuse != nil || p.stagedBytes != 0 || len(blocks) != 1 || cfg.ACPSmallPromptTimeout <= 0 || normal <= 0 || p.opts.WebSearch {
		return normal
	}
	text, ok := blocks[0]["text"].(string)
	if !ok || blocks[0]["type"] != "text" || len(text) > 120000 {
		return normal
	}
	return min(normal, cfg.ACPSmallPromptTimeout)
}

// Detach only the worker that stalled. A replacement may already have been
// installed, and unrelated active sessions on the same process must drain.
func (c *acpClient) retireAfterStall() {
	acpPool.Lock()
	if acpPool.clients[c.key] != c {
		acpPool.Unlock()
		return
	}
	delete(acpPool.clients, c.key)
	if acpPool.draining == nil {
		acpPool.draining = make(map[*acpClient]struct{})
	}
	acpPool.draining[c] = struct{}{}
	acpPool.Unlock()
	safeGo("retireStalledACP", func() {
		for c.busy.Load() > 0 && c.alive() {
			time.Sleep(100 * time.Millisecond)
		}
		// Forced cleanup may have already taken ownership of this generation.
		acpPool.Lock()
		_, owned := acpPool.draining[c]
		delete(acpPool.draining, c)
		acpPool.Unlock()
		if owned && c.alive() {
			c.shutdown(errors.New("agy acp progress timeout"))
		}
	})
}
