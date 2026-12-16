package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

const agyTOSDisabledCode = "agy_tos_disabled"

// Only the structured upstream classifier can mark an error eligible for a host save.
type structuredTOSError struct{ error }

func (e *structuredTOSError) Unwrap() error { return e.error }

var authSave = callHost

type hostAuthSaveRequest struct {
	Name string          `json:"name"`
	JSON json.RawMessage `json:"json"`
}

func handleTOSFailover(home string, err error) error {
	if !currentConfig().AutoDisableTOS {
		return err
	}
	var unconfirmed *unconfirmedTOSError
	if errors.As(err, &unconfirmed) {
		log.Printf("cliproxy-antigravity: ToS failover: account home %q returned a Terms of Service banner without a structured suspension reason; left enabled for manual review", home)
		return err
	}
	var violation *structuredTOSError
	if !errors.As(err, &violation) {
		return err
	}
	disabled, saveErr := disableAgyAuthForHome(currentAuthDir(), home)
	if saveErr != nil {
		log.Printf("cliproxy-antigravity: ToS failover: %v", saveErr)
	}
	if !disabled {
		return err
	}
	return pRetryableErrorAfter(agyTOSDisabledCode, violation.Error(), http.StatusServiceUnavailable, 1)
}

type agyAuthTarget struct {
	Type     string `json:"type"`
	Home     string `json:"home"`
	Disabled bool   `json:"disabled"`
}

func (a agyAuthTarget) matches(home string) bool {
	if !strings.EqualFold(strings.TrimSpace(a.Type), providerID) {
		return false
	}
	candidate, err := validateWorkdir(a.Home)
	return err == nil && candidate == home
}

// disableAgyAuthForHome confirms that at least one matching auth exists and
// none are still enabled after the save attempts. The host owns the writes.
func disableAgyAuthForHome(authDir, home string) (bool, error) {
	// Credentials using the process HOME cannot be identified by an empty home.
	if strings.TrimSpace(home) == "" || strings.TrimSpace(authDir) == "" {
		return false, nil
	}
	home, err := validateWorkdir(home)
	if err != nil {
		return false, err
	}
	entries, err := os.ReadDir(authDir)
	if err != nil {
		return false, err
	}
	var matched bool
	var saveErrors []error
	for _, entry := range entries {
		if !isAgyAuthFile(entry) {
			continue
		}
		path := filepath.Join(authDir, entry.Name())
		raw, err := os.ReadFile(path)
		var target agyAuthTarget
		if err != nil || json.Unmarshal(raw, &target) != nil || !target.matches(home) {
			continue
		}
		matched = true
		if !target.Disabled {
			if err := disableAuthFile(path, home, raw); err != nil {
				saveErrors = append(saveErrors, fmt.Errorf("disable %s: %w", entry.Name(), err))
			}
		}
	}
	if !matched {
		return false, nil
	}
	disabled, err := confirmAgyAuthDisabled(authDir, home)
	return disabled, errors.Join(append(saveErrors, err)...)
}

func confirmAgyAuthDisabled(authDir, home string) (bool, error) {
	entries, err := os.ReadDir(authDir)
	if err != nil {
		return false, err
	}
	var found bool
	for _, entry := range entries {
		path := filepath.Join(authDir, entry.Name())
		linked := entry.Type()&os.ModeSymlink != 0 && strings.HasSuffix(strings.ToLower(entry.Name()), ".json")
		switch {
		case isAgyAuthFile(entry):
		case linked:
			// The host can load linked JSON. Inspect it without offering it to authSave.
			target, err := os.Stat(path)
			if err != nil {
				return false, err
			}
			if !target.Mode().IsRegular() {
				return false, fmt.Errorf("auth link %s does not point to a regular file", entry.Name())
			}
		default:
			continue
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return false, err
		}
		var target agyAuthTarget
		if err := json.Unmarshal(raw, &target); err != nil {
			if linked {
				return false, fmt.Errorf("inspect auth link %s: %w", entry.Name(), err)
			}
			continue
		}
		if target.matches(home) {
			if !target.Disabled {
				return false, nil
			}
			found = true
		}
	}
	return found, nil
}

func isAgyAuthFile(entry os.DirEntry) bool {
	return entry.Type().IsRegular() && strings.HasSuffix(strings.ToLower(entry.Name()), ".json")
}

func isDisabledAgyAuth(raw []byte, home string) bool {
	var target agyAuthTarget
	return json.Unmarshal(raw, &target) == nil && target.Disabled && target.matches(home)
}

func disableAuthFile(path, home string, raw []byte) error {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	doc["disabled"] = json.RawMessage("true")
	encoded, err := json.Marshal(doc)
	if err != nil {
		return err
	}

	// This reread narrows the race window but is not a compare-and-swap.
	// The host or an operator can still change the document before the save.
	current, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !bytes.Equal(current, raw) {
		if isDisabledAgyAuth(current, home) {
			return nil
		}
		return errors.New("auth file changed while preparing the disable")
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("auth file is no longer a regular file")
	}
	_, err = authSave("host.auth.save", hostAuthSaveRequest{Name: filepath.Base(path), JSON: encoded})
	if err != nil {
		// A concurrent disable can have succeeded even when this save failed.
		if latest, readErr := os.ReadFile(path); readErr == nil && isDisabledAgyAuth(latest, home) {
			return nil
		}
	}
	return err
}
