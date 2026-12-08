package main

import (
	"errors"
	"fmt"
	"log"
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
	classified := classifyAgyError(err, stderr)
	classified = handleTOSFailover(cfg.AccountHome, classified)
	noteAccountCooldownFromError(cfg.AccountHome, classified)
	return classified
}

// handleTOSFailover keeps a terminal ToS rejection from aborting the client
// request. The host treats tos_violation as terminal: it disables the
// credential and returns 403, which forces clients such as Zed to retry by
// hand. Instead the plugin disables the auth file itself and returns a normal
// retryable 503 so the host rotates to the next credential within the same
// request. The file write also makes the host's watcher retire the account's
// ACP worker.
func handleTOSFailover(home string, err error) error {
	if err == nil {
		return nil
	}
	var pe *pluginError
	if !errors.As(err, &pe) || pe.Code != tosViolationCode {
		return err
	}
	if !currentConfig().AutoDisableTOS {
		return err
	}
	paths, derr := disableAgyAuthForHome(currentAuthDir(), home)
	if len(paths) == 0 {
		log.Printf("cliproxy-antigravity: tos failover: no auth file disabled for home %q: %v", home, derr)
		return err
	}
	for _, path := range paths {
		log.Printf("cliproxy-antigravity: tos failover: disabled auth file %s", filepath.Base(path))
	}
	if derr != nil {
		log.Printf("cliproxy-antigravity: tos failover: partial disable for home %q: %v", home, derr)
	}
	return pRetryableErrorAfter("agy_tos_disabled", pe.Message, http.StatusServiceUnavailable, 1)
}

// noteAccountCooldownFromError applies only account-wide policy. Quota and
// rate-limit errors are model/group scoped, so they must never rest every model
// on the account or retire its worker. Only an invalid-license rejection is
// treated as account-wide here.
func noteAccountCooldownFromError(home string, err error) {
	if err == nil {
		return
	}
	var pe *pluginError
	if !errors.As(err, &pe) {
		return
	}
	switch pe.Code {
	case "agy_license_unavailable":
	default:
		return
	}
	d := time.Duration(pe.RetryAfterSeconds) * time.Second
	if d <= 0 {
		d = time.Minute
	}
	accountCooldowns.set(home, d, pe.Code)
	retireACPAccount(home, "agy acp account cooling down")
}
