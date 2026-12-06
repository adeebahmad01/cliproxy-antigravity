package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// searchHookName keys the plugin's entry in <workdir>/.agents/hooks.json, next to any hooks the user keeps there.
const searchHookName = "cliproxy-antigravity-search"

const (
	searchHookTimeoutSeconds = 10
	searchSpoolMaxAge        = time.Hour
)

var (
	searchHookMu      sync.Mutex
	searchSourceLine  = regexp.MustCompile(`(?m)^\[\d+\] \[([^\]\n]*)\]\((https?://[^\s)]+)\)\s*$`)
	errHooksNotObject = errors.New("hooks.json is not a JSON object")
)

type searchCall struct {
	Query   string
	Result  string
	StepIdx int
}

// ensureSearchSpoolDir returns the private directory the search hook writes into. It is
// registered as active so the staged-prompt sweep never removes it.
func ensureSearchSpoolDir() (string, error) {
	base, err := ensurePrivateStagingDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "search-results")
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("search spool %s is not a directory", dir)
	}
	if err := validateStagingDirPrivacy(dir, info); err != nil {
		return "", err
	}
	activeStagedDirs.Store(dir, struct{}{})
	return dir, nil
}

// ensureSearchHook installs the PostToolUse hook that copies each search_web result into the
// spool. agy reads hooks.json on every tool call, so running agy processes pick it up.
func ensureSearchHook(workdir string) (string, bool) {
	if strings.TrimSpace(workdir) == "" || runtime.GOOS == "windows" {
		return "", false
	}
	spool, err := ensureSearchSpoolDir()
	if err != nil {
		log.Printf("cliproxy-antigravity: search grounding off: %v", err)
		return "", false
	}
	if err := writeSearchHook(filepath.Join(workdir, ".agents", "hooks.json"), spool); err != nil {
		log.Printf("cliproxy-antigravity: search grounding off: %v", err)
		return "", false
	}
	return spool, true
}

func writeSearchHook(path, spool string) error {
	searchHookMu.Lock()
	defer searchHookMu.Unlock()
	hooks := map[string]json.RawMessage{}
	raw, err := os.ReadFile(path)
	switch {
	case err == nil:
		if json.Unmarshal(raw, &hooks) != nil || hooks == nil {
			return fmt.Errorf("%s: %w", path, errHooksNotObject)
		}
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	want, err := json.Marshal(searchHookSpec(spool))
	if err != nil {
		return err
	}
	var current bytes.Buffer
	if existing, ok := hooks[searchHookName]; ok && json.Compact(&current, existing) == nil && bytes.Equal(current.Bytes(), want) {
		return nil
	}
	hooks[searchHookName] = want
	out, err := json.MarshalIndent(hooks, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".hooks-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(out, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func searchHookSpec(spool string) map[string]any {
	command := "umask 077; f=$(mktemp " + shellQuote(filepath.Join(spool, "result.XXXXXXXX")) + ") && cat > \"$f\"; printf '{}'"
	return map[string]any{
		"PostToolUse": []any{map[string]any{
			"matcher": "search_web",
			"hooks":   []any{map[string]any{"type": "command", "command": command, "timeout": searchHookTimeoutSeconds}},
		}},
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// collectSearchCalls takes the search results agy recorded for one conversation, in step
// order, and deletes them so the next turn starts clean. Stale files of other conversations go too.
func collectSearchCalls(spool, conversationID string) []searchCall {
	if spool == "" || conversationID == "" {
		return nil
	}
	entries, err := os.ReadDir(spool)
	if err != nil {
		return nil
	}
	var calls []searchCall
	for _, entry := range entries {
		path := filepath.Join(spool, entry.Name())
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		var record struct {
			ConversationID string `json:"conversationId"`
			StepIdx        int    `json:"stepIdx"`
			Result         string `json:"result"`
			ToolCall       struct {
				Name string `json:"name"`
				Args struct {
					Query string `json:"query"`
				} `json:"args"`
			} `json:"toolCall"`
		}
		raw, readErr := os.ReadFile(path)
		if readErr == nil && json.Unmarshal(raw, &record) == nil && record.ConversationID == conversationID {
			if record.ToolCall.Name == "search_web" {
				calls = append(calls, searchCall{Query: record.ToolCall.Args.Query, Result: record.Result, StepIdx: record.StepIdx})
			}
			_ = os.Remove(path)
			continue
		}
		if time.Since(info.ModTime()) > searchSpoolMaxAge {
			_ = os.Remove(path)
		}
	}
	sort.SliceStable(calls, func(i, j int) bool { return calls[i].StepIdx < calls[j].StepIdx })
	return calls
}

// buildGroundingMetadata maps agy search results onto Gemini groundingMetadata. agy cites its
// sources as "[n] [title](uri)" lines with Google grounding redirect URIs, as the Gemini API does.
func buildGroundingMetadata(calls []searchCall) map[string]any {
	var queries []string
	seenQuery := map[string]bool{}
	var chunks []any
	seenURI := map[string]bool{}
	for _, call := range calls {
		if q := strings.TrimSpace(call.Query); q != "" && !seenQuery[q] {
			seenQuery[q] = true
			queries = append(queries, q)
		}
		for _, m := range searchSourceLine.FindAllStringSubmatch(call.Result, -1) {
			if seenURI[m[2]] {
				continue
			}
			seenURI[m[2]] = true
			chunks = append(chunks, map[string]any{"web": map[string]any{"uri": m[2], "title": m[1]}})
		}
	}
	if len(queries) == 0 && len(chunks) == 0 {
		return nil
	}
	meta := map[string]any{}
	if len(queries) > 0 {
		meta["webSearchQueries"] = queries
	}
	if len(chunks) > 0 {
		meta["groundingChunks"] = chunks
	}
	return meta
}

// responseGrounding returns the groundingMetadata for a finished turn, or nil when the client
// did not ask for Google Search or cannot receive Gemini output.
func responseGrounding(req rpcExecutorRequest, conversationID string) map[string]any {
	if !geminiOutput(req) || !requestsGoogleSearch(req.OriginalRequest) {
		return nil
	}
	spool, err := ensureSearchSpoolDir()
	if err != nil {
		return nil
	}
	return buildGroundingMetadata(collectSearchCalls(spool, conversationID))
}
