package main

import (
	"context"
	"strings"
	"time"
)

// Owned by the stream worker. All recovery stages share one lazy deadline.
type acpRecovery struct {
	timeout   time.Duration
	ctx       context.Context
	cancel    context.CancelFunc
	reset     func() bool
	probe     func() error
	continued bool // A validated text-only continuation replaces held protocol bytes.
}

func (r *acpRecovery) begin(parent context.Context) context.Context {
	if r == nil || r.timeout <= 0 {
		return parent
	}
	if r.ctx == nil {
		r.ctx, r.cancel = context.WithTimeout(parent, r.timeout)
	}
	return r.ctx
}

// CPA checks the stream ID even for a zero-byte payload, but only a
// nonempty payload commits its route. Probe immediately before each retry.
func (r *acpRecovery) check() error {
	if r == nil || r.ctx == nil {
		return nil
	}
	if r.ctx.Err() == nil && r.probe != nil && r.probe() != nil {
		r.cancel()
	}
	if err := r.ctx.Err(); err != nil {
		if err == context.Canceled {
			return errACPClientGone
		}
		return classifyAgyError(err, "")
	}
	return nil
}

// Lazy multimodal reconstruction can fetch historical URLs outside the
// recovery context. Leave such retries to the host rather than exceeding it.
func (p *acpPlan) boundedReplay() bool {
	if p.hasFull {
		return true
	}
	for _, m := range p.chatReq.Messages {
		if len(m.Content) > 0 && m.Content[0] != '"' && string(m.Content) != "null" {
			return false
		}
	}
	return true
}

func (r *acpRecovery) close() {
	if r != nil && r.cancel != nil {
		r.cancel()
	}
}

// Only retry completed upstream failures without native tool activity. A 429,
// capacity cooldown or credential error belongs to CPA's pre-output routing.
func (r *acpRecovery) retryIdle(ctx context.Context, result agyResult, err error) bool {
	if r == nil || r.reset == nil || !result.completion.canContinue() {
		return false
	}
	pe := asPluginError(err)
	if pe.Code != "agy_upstream_stream_timeout" || !pe.Retryable || pe.RetryAfterSeconds != 0 {
		return false
	}
	const delay = 250 * time.Millisecond
	ctx = r.begin(ctx)
	deadline, _ := ctx.Deadline()
	return time.Until(deadline) > delay && r.reset() && waitACPRecovery(ctx, delay) == nil
}

// The parser decides validity, not retry policy. Never infer permission to
// retry from ordinary prose, a simulated transcript or native tool activity.
// lateInspectionEligible permits only a new read-only inspection after a
// native action was already observed. It never permits replaying the rejected
// batch: the client may already have executed those earlier actions.
func lateInspectionEligible(result agyResult, recoveryEnabled bool) bool {
	c := result.completion
	return recoveryEnabled && c.stop == "end_turn" && !c.unsupportedRequest && c.permissions == 0 && (c.calls > 0 || c.updates > 0)
}

func (r *acpRecovery) permitCorrection(result agyResult, reason string, rejected bool, attempt, immediate int, webSearch bool) bool {
	if immediate <= 0 {
		return false
	}
	if r == nil || r.timeout <= 0 {
		return attempt <= immediate
	}
	confirmedHandoff := reason == "confirmation" && attempt == 1 && result.completion.stagedReadOnly
	if (!result.completion.canContinue() && !confirmedHandoff) || reason == "simulated_tool_turn" {
		return false
	}
	// A broken batch can mask a simulated next turn in the parser's first
	// rejection. Check the suffix independently before requesting any repair.
	for _, wrapper := range toolCallWrappers {
		if end := strings.LastIndex(result.Response, wrapper.close); end >= 0 && simulatedToolTurn(result.Response[end+len(wrapper.close):]) {
			return false
		}
	}
	if attempt > immediate && webSearch {
		return false
	}
	return rejected || strings.TrimSpace(result.Response) == ""
}

// Pace paid correction turns without extending the original deadline. Check
// the host during longer waits, even when no client-visible bytes were sent.
func (r *acpRecovery) waitForRepair(round int) error {
	delay := time.Second << min(round-1, 4)
	for delay > 0 {
		step := min(delay, time.Second)
		if err := waitACPRecovery(r.ctx, step); err != nil || r.ctx.Err() != nil {
			return r.check()
		}
		delay -= step
		if delay > 0 {
			if err := r.check(); err != nil {
				return err
			}
		}
	}
	return nil
}

func waitACPRecovery(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ctx.Err()
	}
}
