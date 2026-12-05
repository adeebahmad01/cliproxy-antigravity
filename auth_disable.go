package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
)

type hostAuthSaveRequest struct {
	Name string          `json:"name"`
	JSON json.RawMessage `json:"json"`
}

// disableAgyAuthForHome marks every enabled agy auth file that points at home
// as disabled. It is used when an account reports a terminal license/TOS
// rejection: the auth file is the host's source of truth, so disabling it both
// removes the account from rotation and lets the host retire its ACP worker.
//
// The file is rewritten atomically to avoid the host's watcher reading a
// partially written credential. Native antigravity credentials are untouched.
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

	// Save through the host when possible: it updates the credential manager at
	// the same time, so a later host-side persist cannot restore the stale
	// enabled flag. Fall back to a direct atomic write on older hosts.
	payload := hostAuthSaveRequest{Name: filepath.Base(path), JSON: encoded}
	if _, err := callHost("host.auth.save", payload); err == nil {
		return nil
	} else {
		log.Printf("cliproxy-antigravity: host auth save failed for %s (%v); writing file directly", filepath.Base(path), err)
	}
	return writeAuthFileAtomically(path, encoded)
}

func writeAuthFileAtomically(path string, encoded []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(encoded); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
