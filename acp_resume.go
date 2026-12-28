package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

// Antigravity's prompt cache follows the session ID, not the process: a session
// resumed on a new agy acp process still reads its cached prefix. A dormant
// session (no live worker) is therefore kept, not dropped, and resumed on use.
// The index file mirrors the retained sessions so a plugin restart can do the same.

type acpSessionRecord struct {
	Key         string                 `json:"key"`
	SessionID   string                 `json:"session_id"`
	LastUsed    time.Time              `json:"last_used"`
	TTL         time.Duration          `json:"ttl"`
	Note        string                 `json:"note,omitempty"`
	Parked      bool                   `json:"parked,omitempty"`
	Active      bool                   `json:"active,omitempty"`
	Fingerprint *transcriptFingerprint `json:"fingerprint,omitempty"`
}

var convIndex = struct {
	sync.Mutex
	activate sync.Mutex // serializes setConvIndex without blocking path readers
	path     string
	version  uint64 // bumped under acpConvs; a write never replaces a newer snapshot
	written  uint64
}{}

func convIndexPath() string {
	convIndex.Lock()
	defer convIndex.Unlock()
	return convIndex.path
}

// resumeEnabled reports whether dormant sessions are kept and resumed.
func resumeEnabled() bool { return convIndexPath() != "" }

// live reports whether the session is open on a running worker.
func (c *acpConv) live() bool { return c.client != nil && c.client.alive() }

// inFlightLocked reports whether key or sessionID belongs to a turn in progress.
// The caller holds acpConvs.
func inFlightLocked(key, sessionID string) bool {
	for c, k := range acpConvs.inFlight {
		if k == key || (sessionID != "" && c.sessionID == sessionID) {
			return true
		}
	}
	return false
}

// sessionInUseLocked reports whether key or sessionID is already owned by an
// idle or in-flight session. The caller holds acpConvs.
func sessionInUseLocked(key, sessionID string) bool {
	if acpConvs.m[key] != nil {
		return true
	}
	if sessionID != "" {
		for _, c := range acpConvs.m {
			if c.sessionID == sessionID {
				return true
			}
		}
	}
	return inFlightLocked(key, sessionID)
}

// setConvIndex applies acp_session_index_file. Enabling it loads the sessions a
// previous plugin process left behind; their workers are gone, so they start dormant.
func setConvIndex(path string) {
	convIndex.activate.Lock()
	defer convIndex.activate.Unlock()

	convIndex.Lock()
	if convIndex.path == path {
		convIndex.Unlock()
		return
	}
	if path == "" {
		convIndex.path = ""
		convIndex.Unlock()
		return
	}
	// Read and merge the new file before publishing path: active writers keep
	// targeting the old path, so they cannot replace the new file before load.
	convIndex.Unlock()

	raw, err := os.ReadFile(path)
	var records []acpSessionRecord
	if err == nil {
		if json.Unmarshal(raw, &records) != nil {
			log.Printf("cliproxy-antigravity: ignoring unreadable ACP session index")
			records = nil
		}
	}
	now := time.Now()
	loaded := 0
	acpConvs.Lock()
	for _, r := range records {
		if r.Key == "" || r.SessionID == "" || sessionInUseLocked(r.Key, r.SessionID) {
			continue
		}
		c := &acpConv{sessionID: r.SessionID, lastUsed: r.LastUsed, idleTTL: r.TTL, note: r.Note, parked: r.Parked}
		if r.Fingerprint != nil {
			c.fingerprint = *r.Fingerprint
		}
		if r.Active {
			// The snapshot was written while a turn was in progress. That active
			// interval must not consume the persisted idle TTL; bound stale active
			// records and start a fresh idle window when this one is restored.
			if r.LastUsed.IsZero() || now.Sub(r.LastUsed) > maxACPSessionTTL {
				rememberClosedConv(c, "session_evicted")
				continue
			}
			c.lastUsed = now
		} else if c.expired(now) {
			rememberClosedConv(c, "session_evicted")
			continue
		}
		acpConvs.m[r.Key] = c
		loaded++
	}
	evict := trimConvsLocked(acpConvs.limit)
	convIndex.Lock()
	convIndex.path = path
	convIndex.Unlock()
	acpConvs.Unlock()
	for _, v := range evict {
		rememberClosedConv(v, evictionReason(v))
	}
	closeConvs(evict)
	if loaded > 0 {
		log.Printf("cliproxy-antigravity: loaded %d dormant ACP sessions for resume", loaded)
	}
	persistConvs()
}

// suspendAllConvs keeps retained sessions as dormant when the worker pool is
// replaced, or drops them when resume is disabled.
func suspendAllConvs() {
	if !resumeEnabled() {
		dropAllConvs()
		return
	}
	acpConvs.Lock()
	for _, c := range acpConvs.m {
		c.client = nil
	}
	acpConvs.Unlock()
	persistConvs()
}

// persistConvs writes a snapshot of the retained sessions. Only fingerprints
// and session IDs are stored, in a file readable by the current user alone.
func persistConvs() {
	path := convIndexPath()
	if path == "" {
		return
	}
	acpConvs.Lock()
	convIndex.Lock()
	convIndex.version++
	version := convIndex.version
	convIndex.Unlock()
	records := make([]acpSessionRecord, 0, len(acpConvs.m)+len(acpConvs.inFlight))
	seen := make(map[string]bool, len(acpConvs.m))
	record := func(k string, c *acpConv, active bool) acpSessionRecord {
		rec := acpSessionRecord{Key: k, SessionID: c.sessionID, LastUsed: c.lastUsed, TTL: c.ttl(), Note: c.note, Parked: c.parked, Active: active}
		if !c.fingerprint.empty() {
			fp := c.fingerprint
			rec.Fingerprint = &fp
		}
		return rec
	}
	for k, c := range acpConvs.m {
		records = append(records, record(k, c, false))
		seen[k] = true
	}
	for c, k := range acpConvs.inFlight {
		if seen[k] {
			continue
		}
		records = append(records, record(k, c, true))
	}
	acpConvs.Unlock()
	raw, err := json.Marshal(records)
	if err != nil {
		return
	}
	convIndex.Lock()
	defer convIndex.Unlock()
	if version <= convIndex.written || convIndex.path != path {
		return
	}
	if err := writePrivateFile(path, raw); err != nil {
		log.Printf("cliproxy-antigravity: ACP session index not written: %v", err)
		return
	}
	convIndex.written = version
}

func writePrivateFile(path string, raw []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".acp-sessions-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if runtime.GOOS != "windows" {
		if err := tmp.Chmod(0o600); err != nil {
			tmp.Close()
			return err
		}
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func (c *acpClient) resumeSession(ctx context.Context, sessionID, cwd string) (acpSessionInfo, error) {
	var info acpSessionInfo
	sctx, cancel := context.WithTimeout(ctx, acpSessionTimeout)
	defer cancel()
	raw, err := c.call(sctx, "session/resume", map[string]any{"sessionId": sessionID, "cwd": cwd, "mcpServers": []any{}})
	if err != nil {
		return info, err
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		return info, pError("invalid_upstream_response", "agy acp returned an invalid session/resume response", http.StatusBadGateway)
	}
	if info.SessionID == "" {
		info.SessionID = sessionID
	}
	if info.SessionID != sessionID {
		return info, pError("invalid_upstream_response", "agy acp resumed a different session", 502)
	}
	return info, nil
}
