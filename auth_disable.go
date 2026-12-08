package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// authSave persists a credential document through the host. It is a variable
// so tests can exercise the host-owned path without a live host.
var authSave = callHost

type hostAuthSaveRequest struct {
	Name string          `json:"name"`
	JSON json.RawMessage `json:"json"`
}

// disableAgyAuthForHome marks every enabled agy auth file that points at home
// as disabled after an opt-in, structured ToS rejection. The auth file is the
// host's source of truth, so disabling it removes the account from rotation and
// lets the host retire its ACP worker.
//
// The plugin re-reads the document to check that it still matches before
// submitting updated JSON via host.auth.save. This narrows the race window but
// is not a compare-and-swap: a concurrent host write can still race the save.
// The plugin never writes the file itself or changes native Antigravity credentials.
func disableAgyAuthForHome(authDir, home string) ([]string, error) {
	if strings.TrimSpace(authDir) == "" {
		return nil, fmt.Errorf("auth dir is not known yet")
	}
	entries, err := os.ReadDir(authDir)
	if err != nil {
		return nil, err
	}
	home = filepath.Clean(strings.TrimSpace(home))
	var disabled []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
			continue
		}
		path := filepath.Join(authDir, entry.Name())
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var meta struct {
			Type     string `json:"type"`
			Home     string `json:"home"`
			Disabled bool   `json:"disabled"`
		}
		if json.Unmarshal(raw, &meta) != nil {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(meta.Type), "agy") || meta.Disabled {
			continue
		}
		if home == "" {
			if strings.TrimSpace(meta.Home) != "" {
				continue
			}
		} else if filepath.Clean(strings.TrimSpace(meta.Home)) != home {
			continue
		}
		if err := disableAuthFile(path, raw); err != nil {
			return disabled, fmt.Errorf("disable %s: %w", filepath.Base(path), err)
		}
		disabled = append(disabled, path)
	}
	return disabled, nil
}

func disableAuthFile(path string, raw []byte) error {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	doc["disabled"] = json.RawMessage("true")
	encoded, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')

	// Optimistic concurrency check: the raw document was read by the caller
	// before it was parsed. If the host or an operator changed it since then,
	// leave it alone and let the caller report the failure instead of
	// clobbering the newer content.
	current, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, raw) {
		return fmt.Errorf("auth file changed while preparing the disable")
	}

	// host.auth.save is the only writer: the host updates its credential
	// manager and the file together. A plugin-side atomic rename cannot
	// coordinate with concurrent host/operator changes.
	payload := hostAuthSaveRequest{Name: filepath.Base(path), JSON: encoded}
	_, err = authSave("host.auth.save", payload)
	return err
}
