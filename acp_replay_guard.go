package main

import (
	"crypto/sha256"
	"log"
	"net/http"
	"sync"
	"time"
)

// CPA preserves request_id across credential attempts. Never key by transcript
// alone: a subsequent user retry or a parallel conversation gets a new budget.
type replayKey [32]byte
type replayState struct {
	started  time.Time
	stalls   int
	attempts int
}

var replayBudgets = struct {
	sync.Mutex
	entries map[replayKey]replayState
}{entries: make(map[replayKey]replayState)}

func replayRequestKey(req rpcExecutorRequest, cfg pluginConfig) replayKey {
	id, _ := req.Metadata["request_id"].(string)
	if id == "" || (cfg.ACPReplayRetryBudget == 0 && cfg.ACPMaxSlowReplays == 0 && cfg.ACPMaxReplayAttempts == 0) {
		return replayKey{}
	}
	scope, _ := req.Metadata["caller_scope"].(string)
	if scope == "" {
		return replayKey{}
	}
	return sha256.Sum256([]byte(scope + "\x00" + id))
}

func (p *acpPlan) admitReplay(now time.Time) error {
	if p.replayID == (replayKey{}) {
		return nil
	}
	replayBudgets.Lock()
	defer replayBudgets.Unlock()
	entries := replayBudgets.entries
	for k, v := range entries {
		if now.Sub(v.started) > time.Hour {
			delete(entries, k)
		}
	}
	state, found := entries[p.replayID]
	if !found {
		if len(entries) < 4096 {
			entries[p.replayID] = replayState{started: now, attempts: 1}
		}
		return nil
	}
	if p.cfg.ACPMaxReplayAttempts > 0 && state.attempts >= p.cfg.ACPMaxReplayAttempts {
		log.Printf("cliproxy-antigravity: staged replay attempt limit reached (%d)", state.attempts)
		return pError(errorCodeRequestScoped, "Quota protection: too many full history replays for this request. Compact your conversation or retry later.", http.StatusConflict)
	}
	if (p.cfg.ACPMaxSlowReplays > 0 && state.stalls >= p.cfg.ACPMaxSlowReplays) || (p.cfg.ACPReplayRetryBudget > 0 && now.Sub(state.started) >= p.cfg.ACPReplayRetryBudget) {
		log.Printf("cliproxy-antigravity: stopping repeated staged replay after %d stalls and %s", state.stalls, now.Sub(state.started).Round(time.Second))
		return pError(errorCodeRequestScoped, "Antigravity history replay retry budget exhausted. Retry this turn or compact the conversation.", http.StatusGatewayTimeout)
	}
	state.attempts++
	entries[p.replayID] = state
	return nil
}

func (p *acpPlan) recordReplay(stalled, success bool) {
	if p == nil || p.replayID == (replayKey{}) {
		return
	}
	replayBudgets.Lock()
	defer replayBudgets.Unlock()
	if success {
		delete(replayBudgets.entries, p.replayID)
		return
	}
	if state, ok := replayBudgets.entries[p.replayID]; ok && stalled {
		state.stalls++
		replayBudgets.entries[p.replayID] = state
	}
}

func (p *acpPlan) stagedReplay() bool {
	return p != nil && p.stagedBytes > 0 && (p.cacheMetric == "full_replay" || p.cacheMetric == "retry_full_replay")
}
