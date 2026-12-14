package main

import (
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// accountCooldownNote temporarily pauses an account for account-wide failures.
// Quota errors stay scoped to the host's model or the usage cache's quota group.
type accountCooldownNote struct {
	until  time.Time
	reason string
}

type accountCooldownRegistry struct {
	mu      sync.Mutex
	entries map[string]accountCooldownNote
}

var accountCooldowns = &accountCooldownRegistry{entries: map[string]accountCooldownNote{}}

// accountCooldownKey identifies the account behind cfg. Auth files always set
// AccountHome; without one, the process home is the only account in play.
func accountCooldownKey(cfg pluginConfig) string {
	return accountCooldownKeyForHome(cfg.AccountHome)
}

func accountCooldownKeyForHome(home string) string {
	if trimmed := strings.TrimSpace(home); trimmed != "" {
		if abs, err := filepath.Abs(trimmed); err == nil {
			return abs
		}
		return filepath.Clean(trimmed)
	}
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		return filepath.Clean(home)
	}
	return "default-home"
}

func (r *accountCooldownRegistry) set(home string, d time.Duration, reason string) {
	if d <= 0 {
		return
	}
	key := accountCooldownKeyForHome(home)
	now := time.Now()
	until := now.Add(d)
	r.mu.Lock()
	defer r.mu.Unlock()
	// Prune expired entries so a long-lived process does not retain an entry
	// for every account it has ever cooled.
	for k, note := range r.entries {
		if !note.until.After(now) {
			delete(r.entries, k)
		}
	}
	if existing, ok := r.entries[key]; ok && existing.until.After(until) {
		return
	}
	r.entries[key] = accountCooldownNote{until: until, reason: reason}
}

func (r *accountCooldownRegistry) remaining(home string) (time.Duration, string) {
	key := accountCooldownKeyForHome(home)
	r.mu.Lock()
	defer r.mu.Unlock()
	note, ok := r.entries[key]
	if !ok {
		return 0, ""
	}
	if d := time.Until(note.until); d > 0 {
		return d, note.reason
	}
	delete(r.entries, key)
	return 0, ""
}

func (r *accountCooldownRegistry) clear(home string) {
	key := accountCooldownKeyForHome(home)
	r.mu.Lock()
	delete(r.entries, key)
	r.mu.Unlock()
}

func (r *accountCooldownRegistry) reset() {
	r.mu.Lock()
	r.entries = map[string]accountCooldownNote{}
	r.mu.Unlock()
}

// accountCoolingError reports the cooling account as a retryable 429 so
// CLIProxyAPI fails over to another credential instead of queueing the request
// against an account that cannot serve it yet.
func accountCoolingError(cfg pluginConfig) error {
	remaining, reason := accountCooldowns.remaining(cfg.AccountHome)
	if remaining <= 0 {
		return nil
	}
	label := "quota"
	switch reason {
	case "agy_license_unavailable":
		label = "license"
	case "agy_rate_limit", "":
		label = "quota"
	}
	seconds := int(math.Ceil(remaining.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	message := fmt.Sprintf("Antigravity account is cooling down for another %s (%s)", remaining.Round(time.Second), label)
	return pRetryableErrorAfter("agy_account_cooling", message, http.StatusTooManyRequests, seconds)
}

// classifyAgyErrorForAccount classifies an execution error and applies any
// account-wide policy that follows from it. Quota and rate-limit results stay
// scoped to their model/quota group and never reach the account registry.
func classifyAgyErrorForAccount(cfg pluginConfig, err error, stderr string) error {
	return applyAgyAccountError(cfg.AccountHome, classifyAgyError(err, stderr))
}

func applyAgyAccountError(home string, err error) error {
	err = handleTOSFailover(home, err)
	noteAccountCooldownFromError(home, err)
	return err
}

// noteAccountCooldownFromError only pauses a whole account for license errors.
// A quota or rate-limit error need not affect other models.
func noteAccountCooldownFromError(home string, err error) {
	if err == nil {
		return
	}
	var pe *pluginError
	if !errors.As(err, &pe) {
		return
	}
	if pe.Code == "agy_rate_limit" {
		markAccountLimitsStale(pluginConfig{AccountHome: home})
		// Explicit HOME can isolate the keyring. Invalidate both views of
		// the process home without sharing their credentials or snapshots.
		if processHome, err := os.UserHomeDir(); err == nil && processHome != "" {
			if home == "" {
				markAccountLimitsStale(pluginConfig{AccountHome: filepath.Clean(processHome)})
			} else if filepath.Clean(home) == filepath.Clean(processHome) {
				markAccountLimitsStale(pluginConfig{})
			}
		}
		return
	}
	if !pe.Retryable || pe.Code != "agy_license_unavailable" {
		return
	}
	d := time.Duration(pe.RetryAfterSeconds) * time.Second
	if d <= 0 {
		d = time.Minute
	}
	accountCooldowns.set(home, d, pe.Code)
	retireACPAccount(home, "agy acp account cooling down")
}
