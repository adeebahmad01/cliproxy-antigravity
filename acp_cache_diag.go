package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Fingerprints keep only short unsalted 48-bit SHA-256 hashes and indices,
// never request content.
// They are used to classify why a retained session was not found and to
// report which prompt component diverged.
type transcriptFingerprint struct {
	ScopeHash   string   `json:"scope_hash,omitempty"`
	AccountHash string   `json:"account_hash,omitempty"`
	EnvHash     string   `json:"env_hash,omitempty"`
	SystemHash  string   `json:"system_hash,omitempty"`
	SystemCount int      `json:"system_count,omitempty"`
	ToolsHash   string   `json:"tools_hash,omitempty"`
	Messages    []string `json:"message_hashes,omitempty"`
}

func shortHash(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:6])
}

func hashParts(parts []string) string {
	return shortHash(strings.Join(parts, "\x00"))
}

func fingerprintTranscript(scope, accountHome, workdir string, opts agyOptions, tools []json.RawMessage, messages []chatMessage) transcriptFingerprint {
	search := "0"
	if opts.WebSearch {
		search = "1"
	}
	fp := transcriptFingerprint{
		ScopeHash:   shortHash(scope),
		AccountHash: shortHash(accountHome),
		EnvHash:     shortHash(workdir + "\x00" + opts.NativeModel + "\x00" + opts.ReasoningEffort + "\x00" + search),
	}
	specs := make([]string, len(tools))
	for i, tool := range tools {
		specs[i] = canonJSON(tool)
	}
	sort.Strings(specs)
	fp.ToolsHash = hashParts(specs)
	fp.Messages = make([]string, 0, len(messages))
	var systemHashes []string
	for _, msg := range messages {
		hash := shortHash(canonRole(msg.Role) + "\x00" + canonText(msg.Content) + "\x00" + strings.Join(canonToolCalls(msg.ToolCalls), "\x00"))
		fp.Messages = append(fp.Messages, hash)
		if len(systemHashes) == len(fp.Messages)-1 && canonRole(msg.Role) == "system" {
			systemHashes = append(systemHashes, hash)
		}
	}
	fp.SystemCount = len(systemHashes)
	fp.SystemHash = hashParts(systemHashes)
	return fp
}

func (f transcriptFingerprint) empty() bool {
	return f.ScopeHash == "" && f.ToolsHash == "" && f.SystemHash == "" && len(f.Messages) == 0
}

func (f transcriptFingerprint) contentKey() string {
	if f.ScopeHash == "" {
		return ""
	}
	h := sha256.New()
	h.Write([]byte(f.ScopeHash))
	h.Write([]byte{0})
	h.Write([]byte(f.ToolsHash))
	h.Write([]byte{0})
	h.Write([]byte(f.SystemHash))
	h.Write([]byte{0})
	h.Write([]byte(strings.Join(f.Messages, ",")))
	return hex.EncodeToString(h.Sum(nil))
}

func commonPrefixHashes(a, b []string) int {
	limit := min(len(a), len(b))
	for i := 0; i < limit; i++ {
		if a[i] != b[i] {
			return i
		}
	}
	return limit
}

func historyHashes(fp transcriptFingerprint) []string {
	start := min(len(fp.Messages), fp.SystemCount)
	return fp.Messages[start:]
}

// looksCompacted reports whether incoming dropped or replaced earlier history
// compared with stored. Same-length in-place edits stay prefix mismatches.
func looksCompacted(stored, incoming []string) bool {
	prefix := commonPrefixHashes(stored, incoming)
	if prefix == len(incoming) && prefix < len(stored) {
		return true
	}
	if len(incoming) == len(stored) && prefix+1 < len(incoming) && strings.Join(incoming[prefix+1:], ",") == strings.Join(stored[prefix+1:], ",") {
		return false
	}
	if len(incoming) < len(stored) && (prefix > 0 || hashOverlap(stored, incoming, prefix)) {
		return true
	}
	if prefix < len(stored) && prefix < len(incoming) {
		// A shared tail after a different middle block is a rewrite/compaction.
		suffix := 0
		for suffix < len(stored)-prefix && suffix < len(incoming)-prefix && stored[len(stored)-1-suffix] == incoming[len(incoming)-1-suffix] {
			suffix++
		}
		if suffix > 0 && len(stored) != len(incoming) {
			return true
		}
	}
	return false
}

func hashOverlap(stored, incoming []string, prefix int) bool {
	known := make(map[string]bool, len(stored))
	for _, h := range stored[prefix:] {
		known[h] = true
	}
	for _, h := range incoming[prefix:] {
		if known[h] {
			return true
		}
	}
	return false
}

type closedConv struct {
	reason string
	at     time.Time
	fp     transcriptFingerprint
}

const (
	maxClosedConvs = 256
	closedConvTTL  = 6 * time.Hour
)

var closedConvs = struct {
	sync.Mutex
	m map[string]closedConv
}{m: map[string]closedConv{}}

func rememberClosedConv(c *acpConv, reason string) {
	if c == nil || reason == "" {
		return
	}
	fp := c.fingerprint
	key := fp.contentKey()
	if key == "" {
		return
	}
	now := time.Now()
	closedConvs.Lock()
	defer closedConvs.Unlock()
	for k, v := range closedConvs.m {
		if now.Sub(v.at) > closedConvTTL {
			delete(closedConvs.m, k)
		}
	}
	if len(closedConvs.m) >= maxClosedConvs {
		oldestKey := ""
		var oldest time.Time
		for k, v := range closedConvs.m {
			if oldestKey == "" || v.at.Before(oldest) {
				oldestKey, oldest = k, v.at
			}
		}
		delete(closedConvs.m, oldestKey)
	}
	closedConvs.m[key] = closedConv{reason: reason, at: now, fp: fp}
}

func closedReasonForFingerprint(fp transcriptFingerprint) (string, bool) {
	key := fp.contentKey()
	if key == "" {
		return "", false
	}
	closedConvs.Lock()
	defer closedConvs.Unlock()
	v, ok := closedConvs.m[key]
	if !ok || time.Since(v.at) > closedConvTTL {
		return "", false
	}
	return v.reason, true
}

func snapshotClosedFingerprints() []transcriptFingerprint {
	now := time.Now()
	closedConvs.Lock()
	defer closedConvs.Unlock()
	out := make([]transcriptFingerprint, 0, len(closedConvs.m))
	for k, v := range closedConvs.m {
		if now.Sub(v.at) > closedConvTTL {
			delete(closedConvs.m, k)
			continue
		}
		out = append(out, v.fp)
	}
	return out
}

func forgetClosedConv(fp transcriptFingerprint) {
	key := fp.contentKey()
	if key == "" {
		return
	}
	closedConvs.Lock()
	delete(closedConvs.m, key)
	closedConvs.Unlock()
}

// classifyReplayMiss derives a specific replay_reason and a hash/index-only
// divergence summary for a full replay that missed the session lookup.
func classifyReplayMiss(p *acpPlan) replayDiagnostic {
	in := p.fingerprint
	if reason, ok := closedReasonForFingerprint(in); ok {
		return replayDiagnostic{Reason: reason}
	}
	var stored []transcriptFingerprint
	legacy := false
	sameScope := false
	acpConvs.Lock()
	collect := func(c *acpConv) {
		if c == nil {
			return
		}
		if c.fingerprint.empty() {
			legacy = true
			return
		}
		if c.fingerprint.ScopeHash == in.ScopeHash {
			sameScope = true
		}
		stored = append(stored, c.fingerprint)
	}
	for _, c := range acpConvs.m {
		collect(c)
	}
	for c := range acpConvs.inFlight {
		collect(c)
	}
	acpConvs.Unlock()
	stored = append(stored, snapshotClosedFingerprints()...)

	inHistory := historyHashes(in)
	var best *transcriptFingerprint
	var bestRank replayRank
	for i := range stored {
		cand := &stored[i]
		if sameFingerprint(*cand, in) {
			return replayDiagnostic{Reason: "lookup_miss"}
		}
		same := cand.ScopeHash == in.ScopeHash
		sameSystem := cand.SystemHash == in.SystemHash
		sameTools := cand.ToolsHash == in.ToolsHash
		candHistory := historyHashes(*cand)
		prefix := commonPrefixHashes(candHistory, inHistory)
		overlap := prefix > 0 || hashOverlap(candHistory, inHistory, prefix)
		if !same {
			related := (sameSystem && sameTools && (overlap || len(candHistory) == len(inHistory))) || (cand.EnvHash == in.EnvHash && overlap)
			if !related {
				continue
			}
		}
		rank := replayRank{prefix: prefix, overlap: overlap, sameSystem: sameSystem, sameTools: sameTools, sameLength: len(candHistory) == len(inHistory), sameScope: same, length: len(candHistory)}
		if best == nil || betterReplayRank(rank, bestRank) {
			best, bestRank = cand, rank
		}
	}
	if best != nil {
		if best.ScopeHash == in.ScopeHash {
			return divergenceDiagnostic(in, *best)
		}
		if best.AccountHash != in.AccountHash && best.EnvHash == in.EnvHash {
			return replayDiagnostic{Reason: "account_switched"}
		}
		if best.AccountHash == in.AccountHash && best.EnvHash != in.EnvHash {
			return replayDiagnostic{Reason: "scope_changed", Divergence: "scope", DivergenceIndex: -1, DivergenceHash: in.EnvHash}
		}
		if best.AccountHash != in.AccountHash {
			return replayDiagnostic{Reason: "account_switched"}
		}
		return divergenceDiagnostic(in, *best)
	}
	if legacy || sameScope {
		return replayDiagnostic{Reason: "lookup_miss"}
	}
	return replayDiagnostic{Reason: "no_session"}
}

func sameFingerprint(a, b transcriptFingerprint) bool {
	return a.ScopeHash == b.ScopeHash && a.AccountHash == b.AccountHash && a.EnvHash == b.EnvHash &&
		a.SystemHash == b.SystemHash && a.SystemCount == b.SystemCount && a.ToolsHash == b.ToolsHash &&
		slices.Equal(a.Messages, b.Messages)
}

type replayRank struct {
	prefix, length        int
	overlap, sameSystem   bool
	sameTools, sameLength bool
	sameScope             bool
}

func betterReplayRank(a, b replayRank) bool {
	if a.prefix != b.prefix {
		return a.prefix > b.prefix
	}
	if a.overlap != b.overlap {
		return a.overlap
	}
	if a.sameSystem != b.sameSystem {
		return a.sameSystem
	}
	if a.sameTools != b.sameTools {
		return a.sameTools
	}
	if a.sameLength != b.sameLength {
		return a.sameLength
	}
	if a.sameScope != b.sameScope {
		return a.sameScope
	}
	return a.length > b.length
}

func divergenceDiagnostic(in, stored transcriptFingerprint) replayDiagnostic {
	prefix := commonPrefixHashes(stored.Messages, in.Messages)
	if stored.SystemHash != in.SystemHash {
		index := prefix
		if index > in.SystemCount {
			index = in.SystemCount
		}
		return replayDiagnostic{Reason: "prefix_mismatch", Divergence: "system", DivergenceIndex: index, DivergenceHash: in.SystemHash}
	}
	if stored.ToolsHash != in.ToolsHash {
		return replayDiagnostic{Reason: "prefix_mismatch", Divergence: "tools", DivergenceIndex: -1, DivergenceHash: in.ToolsHash}
	}
	if looksCompacted(historyHashes(stored), historyHashes(in)) {
		return replayDiagnostic{Reason: "compaction_detected", Divergence: "messages", DivergenceIndex: prefix, DivergenceHash: divergenceHashAt(in, prefix)}
	}
	return replayDiagnostic{Reason: "prefix_mismatch", Divergence: "messages", DivergenceIndex: prefix, DivergenceHash: divergenceHashAt(in, prefix)}
}

func divergenceHashAt(fp transcriptFingerprint, index int) string {
	if index >= 0 && index < len(fp.Messages) {
		return fp.Messages[index]
	}
	if len(fp.Messages) > 0 {
		return fp.Messages[len(fp.Messages)-1]
	}
	return ""
}

func reuseFingerprint(reuse *acpConv, plan *acpPlan) transcriptFingerprint {
	if reuse != nil {
		if fp := convFingerprintCopy(reuse); !fp.empty() {
			return fp
		}
	}
	if plan != nil {
		return plan.fingerprint
	}
	return transcriptFingerprint{}
}

// errorReplayReason labels a retry full replay caused by an upstream error.
func errorReplayReason(err error) string {
	if err == nil {
		return "error_reset"
	}
	if sessionGone(err) {
		return "session_evicted"
	}
	if errors.Is(err, errACPWorkerExited) {
		return "worker_lost"
	}
	if lower := strings.ToLower(err.Error()); strings.Contains(lower, "resident agy") || strings.Contains(lower, "worker") && strings.Contains(lower, "exited") || strings.Contains(lower, "agy acp exited") {
		return "worker_lost"
	}
	return "error_reset"
}
