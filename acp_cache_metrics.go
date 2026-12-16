package main

import (
	"encoding/json"
	"os"
	"runtime"
	"sync"
	"time"
)

type acpCacheMetricsUsage struct {
	InputTokens      *int `json:"inputTokens"`
	CachedReadTokens *int `json:"cachedReadTokens"`
}

type followupMetric struct {
	idle         time.Duration
	previous     *acpCacheMetricsUsage
	bytes, saved int
}

var acpCacheMetricsMu sync.Mutex

// appendACPCacheMetric records aggregate ACP cache and token usage without request data.
func appendACPCacheMetric(path, outcome string, usage *acpCacheMetricsUsage, follow *followupMetric) {
	if path == "" {
		return
	}
	available := usage != nil && usage.InputTokens != nil && usage.CachedReadTokens != nil
	event := map[string]any{
		"time":            time.Now().UTC().Format(time.RFC3339Nano),
		"cache":           outcome,
		"usage_available": available,
	}
	if available {
		event["prompt_tokens"] = *usage.InputTokens + *usage.CachedReadTokens
		event["cached_tokens"] = *usage.CachedReadTokens
	}
	if follow != nil {
		event["idle_ms"] = follow.idle.Milliseconds()
		event["followup_bytes"] = follow.bytes
		event["duplicate_bytes_saved"] = follow.saved
		if prev := follow.previous; prev != nil && prev.InputTokens != nil && prev.CachedReadTokens != nil {
			event["previous_prompt_tokens"] = *prev.InputTokens + *prev.CachedReadTokens
			event["previous_cached_tokens"] = *prev.CachedReadTokens
		}
	}
	line, err := json.Marshal(event)
	if err != nil {
		return
	}
	acpCacheMetricsMu.Lock()
	defer acpCacheMetricsMu.Unlock()
	// Never append to a link, device or publicly readable log. Check the
	// opened file too, in case the administrator rotated it between calls.
	info, err := os.Lstat(path)
	flags := os.O_APPEND | os.O_WRONLY
	if os.IsNotExist(err) {
		flags |= os.O_CREATE | os.O_EXCL
	} else if err != nil || !info.Mode().IsRegular() {
		return
	}
	f, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || (info != nil && !os.SameFile(info, opened)) || (runtime.GOOS != "windows" && opened.Mode().Perm()&0077 != 0) {
		return
	}
	_, _ = f.Write(append(line, '\n'))
}
