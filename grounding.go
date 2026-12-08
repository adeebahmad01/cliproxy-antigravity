package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// searchHookName keys the plugin's entry in the account's global agy hooks.json, next to any
// hooks kept there.
const searchHookName = "cliproxy-antigravity-search"

const (
	searchHookTimeoutSeconds = 10
	searchSpoolMaxAge        = time.Hour
	searchRecordPrefix       = "result."
	searchHooksLockName      = ".hooks.lock"
	newHooksFileMode         = 0o600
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

// searchTurn owns one Google Search turn's records in the spool. Every execution path ends it,
// so a failed turn leaves nothing behind for the next turn of its conversation.
type searchTurn struct {
	mu           sync.Mutex
	spool        string
	started      time.Time
	grounding    bool
	conversation string
	done         bool
}

// startSearchTurn returns nil when the client did not ask for Google Search. The hook is
// installed only when the reply can carry groundingMetadata.
func startSearchTurn(req rpcExecutorRequest, cfg pluginConfig) *searchTurn {
	if !requestsGoogleSearch(req.OriginalRequest) {
		return nil
	}
	spool, err := ensureSearchSpoolDir()
	if err != nil {
		log.Printf("cliproxy-antigravity: search grounding off: %v", err)
		return nil
	}
	turn := &searchTurn{spool: spool, started: time.Now()}
	if geminiOutput(req) {
		turn.grounding = ensureSearchHook(cfg.AccountHome, spool)
	}
	return turn
}

// setConversation names the agy conversation (print) or ACP session the turn ran in.
func (t *searchTurn) setConversation(id string) {
	if t == nil || strings.TrimSpace(id) == "" {
		return
	}
	t.mu.Lock()
	t.conversation = id
	t.mu.Unlock()
}

// groundingMetadata takes the turn's search results; the turn reports them once.
func (t *searchTurn) groundingMetadata() map[string]any {
	if t == nil {
		return nil
	}
	calls := t.take()
	if !t.grounding {
		return nil
	}
	return buildGroundingMetadata(calls)
}

// end removes whatever the turn recorded and did not report.
func (t *searchTurn) end() {
	if t != nil {
		t.take()
	}
}

func (t *searchTurn) take() []searchCall {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.done {
		return nil
	}
	t.done = true
	return collectSearchCalls(t.spool, t.conversation, t.started)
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

// searchHooksPath is the global agy hooks file of an account home the plugin manages. A
// project's own .agents/ directory is never touched.
func searchHooksPath(accountHome string) string {
	return filepath.Join(accountHome, ".gemini", "config", "hooks.json")
}

// ensureSearchHook installs the PostToolUse hook that copies each search_web result into the
// spool. agy reads hooks.json on every tool call, so running agy processes pick it up.
func ensureSearchHook(accountHome, spool string) bool {
	if strings.TrimSpace(accountHome) == "" || runtime.GOOS == "windows" {
		return false
	}
	if err := writeSearchHook(searchHooksPath(accountHome), spool); err != nil {
		log.Printf("cliproxy-antigravity: search grounding off: %v", err)
		return false
	}
	return true
}

// writeSearchHook adds or updates the plugin's entry and keeps the rest of the file: the other
// entries in their order, the file mode, and a symlinked file's target.
func writeSearchHook(path, spool string) error {
	searchHookMu.Lock()
	defer searchHookMu.Unlock()
	unlock, err := lockFileExclusive(filepath.Join(spool, searchHooksLockName))
	if err != nil {
		return err
	}
	defer unlock()

	target, err := resolveHooksTarget(path)
	if err != nil {
		return err
	}
	var members []jsonMember
	mode := fs.FileMode(newHooksFileMode)
	raw, err := os.ReadFile(target)
	switch {
	case err == nil:
		if members, err = decodeJSONObject(raw); err != nil {
			return fmt.Errorf("%s: %w", target, errHooksNotObject)
		}
		info, statErr := os.Stat(target)
		if statErr != nil {
			return statErr
		}
		mode = info.Mode().Perm()
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}

	want, err := marshalUnescaped(searchHookSpec(spool))
	if err != nil {
		return err
	}
	if !setJSONMember(&members, searchHookName, want) {
		return nil
	}
	return replaceFile(target, encodeJSONObject(members), mode)
}

// resolveHooksTarget follows a symlinked hooks.json, so the rename replaces the file it points
// to instead of the link.
func resolveHooksTarget(path string) (string, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return path, nil
	}
	if err != nil {
		return "", err
	}
	if info.Mode()&fs.ModeSymlink == 0 {
		return path, nil
	}
	return filepath.EvalSymlinks(path)
}

func replaceFile(target string, content []byte, mode fs.FileMode) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".hooks-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), target)
}

func searchHookSpec(spool string) map[string]any {
	command := "umask 077; f=$(mktemp " + shellQuote(filepath.Join(spool, searchRecordPrefix+"XXXXXXXX")) + ") && cat > \"$f\"; printf '{}'"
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

type jsonMember struct {
	key   string
	value json.RawMessage
}

// decodeJSONObject reads a top-level JSON object as its members in file order.
func decodeJSONObject(raw []byte) ([]jsonMember, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errHooksNotObject
	}
	var members []jsonMember
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := tok.(string)
		if !ok {
			return nil, errHooksNotObject
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		members = append(members, jsonMember{key: key, value: value})
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errHooksNotObject
	}
	return members, nil
}

// setJSONMember replaces or appends key and reports whether anything changed.
func setJSONMember(members *[]jsonMember, key string, value []byte) bool {
	for i, m := range *members {
		if m.key != key {
			continue
		}
		var current bytes.Buffer
		if json.Compact(&current, m.value) == nil && bytes.Equal(current.Bytes(), value) {
			return false
		}
		(*members)[i].value = value
		return true
	}
	*members = append(*members, jsonMember{key: key, value: value})
	return true
}

func encodeJSONObject(members []jsonMember) []byte {
	if len(members) == 0 {
		return []byte("{}\n")
	}
	var b bytes.Buffer
	b.WriteString("{")
	for i, m := range members {
		if i > 0 {
			b.WriteString(",")
		}
		key, _ := marshalUnescaped(m.key)
		b.WriteString("\n  ")
		b.Write(key)
		b.WriteString(": ")
		if err := json.Indent(&b, m.value, "  ", "  "); err != nil {
			b.Write(m.value)
		}
	}
	b.WriteString("\n}\n")
	return b.Bytes()
}

func marshalUnescaped(v any) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(b.Bytes(), "\n"), nil
}

// collectSearchCalls takes, in step order, the search_web results a conversation recorded since
// a turn started, and deletes every record of that conversation. Records of other conversations
// go once they are older than searchSpoolMaxAge.
func collectSearchCalls(spool, conversationID string, since time.Time) []searchCall {
	entries, err := os.ReadDir(spool)
	if err != nil {
		return nil
	}
	var calls []searchCall
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), searchRecordPrefix) {
			continue
		}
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
		if conversationID != "" && readErr == nil && json.Unmarshal(raw, &record) == nil && record.ConversationID == conversationID {
			if record.ToolCall.Name == "search_web" && !info.ModTime().Before(since) {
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
