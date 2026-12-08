package main

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestAccountCooldownBlocksAccountUntilExpiry(t *testing.T) {
	accountCooldowns.reset()
	t.Cleanup(accountCooldowns.reset)

	home := t.TempDir()
	cfg := pluginConfig{AccountHome: home}
	if err := accountCoolingError(cfg); err != nil {
		t.Fatalf("fresh account reported cooling: %v", err)
	}

	noteAccountCooldownFromError(home, pRetryableErrorAfter("agy_license_unavailable", "weekly limit", http.StatusTooManyRequests, 120))

	cooling := accountCoolingError(cfg)
	if cooling == nil {
		t.Fatal("cooling account was not blocked")
	}
	var pe *pluginError
	if !errors.As(cooling, &pe) {
		t.Fatalf("cooling error type = %T", cooling)
	}
	if pe.Code != "agy_account_cooling" || pe.HTTPStatus != http.StatusTooManyRequests || !pe.Retryable {
		t.Fatalf("cooling error = %+v", pe)
	}
	if pe.RetryAfterSeconds <= 0 || pe.RetryAfterSeconds > 120 {
		t.Fatalf("retry after = %d, want (0,120]", pe.RetryAfterSeconds)
	}

	// The cooldown is account-scoped: another auth home still serves.
	other := pluginConfig{AccountHome: t.TempDir()}
	if err := accountCoolingError(other); err != nil {
		t.Fatalf("unrelated account blocked: %v", err)
	}
}

func TestAccountCooldownSetPrunesExpiredEntries(t *testing.T) {
	accountCooldowns.reset()
	t.Cleanup(accountCooldowns.reset)

	expired := t.TempDir()
	accountCooldowns.set(expired, time.Millisecond, "agy_license_unavailable")
	time.Sleep(5 * time.Millisecond)
	accountCooldowns.set(t.TempDir(), time.Minute, "agy_license_unavailable")

	accountCooldowns.mu.Lock()
	_, retained := accountCooldowns.entries[accountCooldownKeyForHome(expired)]
	accountCooldowns.mu.Unlock()
	if retained {
		t.Fatal("expired entry was not pruned when a new cooldown was stored")
	}
}

func TestAccountCooldownExpires(t *testing.T) {
	accountCooldowns.reset()
	t.Cleanup(accountCooldowns.reset)

	home := t.TempDir()
	accountCooldowns.set(home, 15*time.Millisecond, "agy_rate_limit")
	time.Sleep(40 * time.Millisecond)
	if err := accountCoolingError(pluginConfig{AccountHome: home}); err != nil {
		t.Fatalf("expired cooldown still blocks: %v", err)
	}
	accountCooldowns.mu.Lock()
	_, retained := accountCooldowns.entries[accountCooldownKeyForHome(home)]
	accountCooldowns.mu.Unlock()
	if retained {
		t.Fatal("expired cooldown entry was not removed")
	}
}

func TestAccountCooldownIgnoresTransientErrors(t *testing.T) {
	accountCooldowns.reset()
	t.Cleanup(accountCooldowns.reset)

	home := t.TempDir()
	noteAccountCooldownFromError(home, pRetryableErrorAfter("agy_upstream_unavailable", "no capacity", http.StatusServiceUnavailable, 120))
	noteAccountCooldownFromError(home, pRetryableErrorAfter("agy_quota_exhausted", "Gemini quota", http.StatusTooManyRequests, 120))
	noteAccountCooldownFromError(home, pRetryableErrorAfter("agy_rate_limit", "model rate limit", http.StatusTooManyRequests, 120))
	if err := accountCoolingError(pluginConfig{AccountHome: home}); err != nil {
		t.Fatalf("transient capacity error cooled the account: %v", err)
	}
}

func TestAccountCooldownKeepsLongestWindow(t *testing.T) {
	accountCooldowns.reset()
	t.Cleanup(accountCooldowns.reset)

	home := t.TempDir()
	noteAccountCooldownFromError(home, pRetryableErrorAfter("agy_license_unavailable", "short", http.StatusTooManyRequests, 600))
	noteAccountCooldownFromError(home, pRetryableErrorAfter("agy_license_unavailable", "long", http.StatusTooManyRequests, 30))
	remaining, _ := accountCooldowns.remaining(home)
	if remaining < 9*time.Minute {
		t.Fatalf("short window replaced the long one: %v", remaining)
	}
}

func TestAccountCoolingMessageNamesQuota(t *testing.T) {
	accountCooldowns.reset()
	t.Cleanup(accountCooldowns.reset)

	home := t.TempDir()
	accountCooldowns.set(home, time.Minute, "agy_rate_limit")
	err := accountCoolingError(pluginConfig{AccountHome: home})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "quota") {
		t.Fatalf("cooling message = %v", err)
	}
}
