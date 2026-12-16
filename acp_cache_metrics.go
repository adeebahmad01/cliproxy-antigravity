package main

import (
	"encoding/json"
	"os"
	"sync"
	"time"
)

type acpCacheMetricsUsage struct {
	InputTokens      *int `json:"inputTokens"`
	CachedReadTokens *int `json:"cachedReadTokens"`
}

var acpCacheMetricsMu sync.Mutex

// appendACPCacheMetric records aggregate ACP cache and token usage without request data.
func appendACPCacheMetric(path, outcome string, usage *acpCacheMetricsUsage) {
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
	line, err := json.Marshal(event)
	if err != nil {
		return
	}
	acpCacheMetricsMu.Lock()
	defer acpCacheMetricsMu.Unlock()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}
