package main

import (
	"net/http"
	"sync"
	"time"
)

// Only the fingerprint of a completed transcript is retained. Credentials are
// deliberately excluded: rotating accounts must not reset a tripped guard.
type missRecord struct {
	count   int
	expires time.Time
}

var cacheMisses = struct {
	sync.Mutex
	entries map[string]missRecord
}{entries: make(map[string]missRecord)}

func (p *acpPlan) checkCacheMisses(req rpcExecutorRequest, last int, now time.Time) error {
	if p.cfg.ACPZeroCacheGuardTokens == 0 || last < 0 {
		return nil
	}
	scope, _ := req.Metadata["caller_scope"].(string)
	if scope == "" {
		return nil
	}
	guardCfg := p.cfg
	guardCfg.AccountHome = ""
	p.guardScope = scope + "\x00" + convScope(guardCfg, p.opts)
	key := convKey(p.guardScope, p.tools, p.messages[:last+1])
	cacheMisses.Lock()
	r := cacheMisses.entries[key]
	cacheMisses.Unlock()
	if now.Before(r.expires) {
		if r.count >= 2 {
			return pError(errorCodeRequestScoped, "Quota protection: two consecutive large ACP follow-ups reported zero cached tokens. Compact this conversation, start a new thread, or wait 15 minutes after the last miss.", http.StatusRequestEntityTooLarge)
		}
		p.previousMisses = r.count
	}
	return nil
}

func (p *acpPlan) trackCacheMiss(history []chatMessage, u *acpCacheMetricsUsage, now time.Time) {
	if p.guardScope == "" || u == nil || u.InputTokens == nil || u.CachedReadTokens == nil || *u.CachedReadTokens != 0 || *u.InputTokens < p.cfg.ACPZeroCacheGuardTokens {
		return
	}
	count := p.previousMisses
	switch p.cacheMetric {
	case "lookup_reuse":
		count++
	case "full_replay", "retry_full_replay":
		// An uncached failover is expected. Do not count it as another miss,
		// but do not erase a prior warm miss just because the account changed.
		if count == 0 {
			return
		}
	default:
		return
	}
	key := convKey(p.guardScope, p.tools, history)
	cacheMisses.Lock()
	defer cacheMisses.Unlock()
	for k, r := range cacheMisses.entries {
		if !now.Before(r.expires) {
			delete(cacheMisses.entries, k)
		}
	}
	if old, ok := cacheMisses.entries[key]; ok && old.count >= count {
		return
	}
	if len(cacheMisses.entries) >= 4096 {
		return
	}
	cacheMisses.entries[key] = missRecord{count, now.Add(15 * time.Minute)}
}
