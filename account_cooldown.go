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

// accountCooldownNote keeps an Antigravity account out of rotation until its
// quota resets. CLIProxyAPI cools a credential per model, but Antigravity
// consumes quota per account: picking the same account for another model after
// an exhausted 429 burns a request and can extend the limit. The registry below
// is deliberately account-scoped (not model-scoped), so every model skips the
// account until the reset time.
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
	until := time.Now().Add(d)
	r.mu.Lock()
	defer r.mu.Unlock()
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

// classifyAgyErrorForAccount classifies an execution error and records any
// quota window against the account that produced it.
func classifyAgyErrorForAccount(cfg pluginConfig, err error, stderr string) error {
	classified := classifyAgyError(err, stderr)
	classified = handleTOSFailover(cfg.AccountHome, classified)
	noteAccountCooldownFromError(cfg.AccountHome, classified)
	return classified
}

// handleTOSFailover keeps a terminal license/TOS rejection from aborting the
// client request. The host treats tos_violation as terminal: it disables the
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

// noteAccountCooldownFromError records the account cooldown when a classified
// error carries a reset window. Capacity and other transient failures stay with
// the host's model-scoped cooldown; quota and license failures bench the whole
// account because they cannot be fixed by switching models.
func noteAccountCooldownFromError(home string, err error) {
	if err == nil {
		return
	}
	var pe *pluginError
	if !errors.As(err, &pe) {
		return
	}
	switch pe.Code {
	case "agy_rate_limit", "agy_quota_exhausted", "agy_license_unavailable":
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
