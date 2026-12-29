package main

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const testTOSBanner = "⚠ This service has been disabled in this account for violating the Terms of Service."
const testLicenseBanner = "⚠ You do not have a valid license of this product."

func setupTOSAuth(t *testing.T, cfg pluginConfig) (string, *[]string) {
	t.Helper()
	oldCfg, oldDir, oldSave := currentConfig(), currentAuthDir(), authSave
	t.Cleanup(func() { setConfig(oldCfg); setAuthDir(oldDir); authSave = oldSave })
	setConfig(cfg)
	dir := t.TempDir()
	setAuthDir(dir)
	path := filepath.Join(dir, "agy.json")
	writeTOSAuth(t, path, cfg.AccountHome, false)
	var saves []string
	authSave = func(method string, payload any) (json.RawMessage, error) {
		req, ok := payload.(hostAuthSaveRequest)
		if !ok || method != "host.auth.save" {
			t.Fatalf("unexpected host call: %s (%T)", method, payload)
		}
		saves = append(saves, req.Name)
		return nil, os.WriteFile(filepath.Join(dir, req.Name), req.JSON, 0o600)
	}
	return path, &saves
}

func writeTOSAuth(t *testing.T, path, home string, disabled bool) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"type": "agy", "home": home, "disabled": disabled, "extra": "keep me"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return raw
}

func expectTOSResult(t *testing.T, err error, code string, status, delay int, retryable ...bool) {
	t.Helper()
	got := asPluginError(err).envelopeError()
	wantRetryable := delay > 0
	if len(retryable) > 0 {
		wantRetryable = retryable[0]
	}
	if got.Code != code || got.HTTPStatus != status || got.Retryable != wantRetryable || got.RetryAfterSeconds != delay {
		t.Fatalf("error = %+v, want %s/%d after=%d", got, code, status, delay)
	}
}

func TestTOSFailoverPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, msg, stderr, code string
		status, delay           int
		disableTOS, licenseFlag bool
	}{
		{"tos", "failed", `AGY_ERROR: {"reason":"TOS_VIOLATION","status":"PERMISSION_DENIED"}`, agyTOSDisabledCode, 503, 1, true, false},
		{"suspension", "failed", `AGY_ERROR: {"reason":"SERVICE_SUSPENDED","error_code":403}`, agyTOSDisabledCode, 503, 1, true, false},
		{"contact support", "failed", `AGY_ERROR: {"reason":"TOS_VIOLATION_CONTACT_SUPPORT","status":"PERMISSION_DENIED"}`, agyTOSDisabledCode, 503, 1, true, false},
		{"workspace contact support", "failed", `AGY_ERROR: {"reason":"WORKSPACE_TOS_VIOLATION_CONTACT_SUPPORT","error_code":403}`, agyTOSDisabledCode, 503, 1, true, false},
		{"near miss reason", "failed", `AGY_ERROR: {"reason":"TOS_VIOLATION_PENDING","status":"PERMISSION_DENIED"}`, "agy_permission_denied", 403, 0, true, true},
		{"opt out", "failed", `AGY_ERROR: {"reason":"TOS_VIOLATION"}`, "agy_permission_denied", 403, 0, false, true},
		{"text", testTOSBanner, "", "agy_permission_denied", 403, 0, true, true},
		{"bare reason", "SERVICE_SUSPENDED", "", "agy_permission_denied", 403, 0, true, true},
		{"malformed", testTOSBanner, `AGY_ERROR: {"reason":"TOS_VIOLATION"`, "agy_permission_denied", 403, 0, true, true},
		{"plain 403", "failed", `AGY_ERROR: {"status":"PERMISSION_DENIED","error_code":403}`, "agy_permission_denied", 403, 0, true, true},
		{"plain license", testLicenseBanner, "", "agy_license_unavailable", 503, 30, true, false},
		{"terminal license", testLicenseBanner, "", "agy_license_unavailable", 403, 0, true, true},
		{"structured license", "failed", `AGY_ERROR: {"short_error":"You do not have a valid license of this product."}`, "agy_license_unavailable", 403, 0, true, true},
		{"conflicting license", testLicenseBanner, `AGY_ERROR: {"reason":"TOS_VIOLATION"}`, "agy_license_unavailable", 403, 0, true, true},
		{"eligibility", "failed", `AGY_ERROR: {"short_error":"Eligibility check failed: account is not eligible for Antigravity."}`, "agy_account_not_eligible", 403, 30, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.AccountHome = t.TempDir()
			cfg.AutoDisableTOS, cfg.AutoDisableInvalidLicense = tc.disableTOS, tc.licenseFlag
			path, saves := setupTOSAuth(t, cfg)
			// Plain permission denials fail over to another credential; the ToS
			// paths stay non-retryable.
			gotErr := classifyAgyErrorForAccount(cfg, errors.New(tc.msg), tc.stderr)
			if tc.name == "near miss reason" || tc.name == "plain 403" {
				expectTOSResult(t, gotErr, tc.code, tc.status, tc.delay, true)
			} else {
				expectTOSResult(t, gotErr, tc.code, tc.status, tc.delay)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			disabled := tc.code == agyTOSDisabledCode
			if (len(*saves) > 0) != disabled || isDisabledAgyAuth(raw, cfg.AccountHome) != disabled || !strings.Contains(string(raw), `"extra":"keep me"`) {
				t.Fatalf("saves = %v, auth = %s", *saves, raw)
			}
		})
	}
}

// A text-only banner never disables the account, but with auto_disable_tos on
// the error must say that the operator has to review it (#91).
func TestTOSFailoverTextBannerFlagsManualReview(t *testing.T) {
	const banner = "⚠ This service has been disabled in this account for violation of Terms of Service. Please submit an appeal to continue using this product. Submit Appeal: https://antigravity.google.com/appeal"
	for _, tc := range []struct {
		name, msg, stderr string
		autoDisable, note bool
	}{
		{"text banner", banner, "", true, true},
		{"structured banner without reason", "failed", `AGY_ERROR: {"status":"PERMISSION_DENIED","error_code":403,"short_error":` + string(mustJSON(t, banner)) + `}`, true, true},
		{"stderr banner with reasonless AGY_ERROR", "failed", banner + "\n" + `AGY_ERROR: {"status":"PERMISSION_DENIED","error_code":403}`, true, true},
		{"opted out", banner, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs strings.Builder
			previousLog := log.Writer()
			log.SetOutput(&logs)
			t.Cleanup(func() { log.SetOutput(previousLog) })
			cfg := defaultConfig()
			cfg.AccountHome = t.TempDir()
			cfg.AutoDisableTOS = tc.autoDisable
			path, saves := setupTOSAuth(t, cfg)
			got := classifyAgyErrorForAccount(cfg, errors.New(tc.msg), tc.stderr)
			expectTOSResult(t, got, "agy_permission_denied", 403, 0)
			if msg := asPluginError(got).Message; strings.Contains(msg, agyTOSManualReviewNote) != tc.note {
				t.Fatalf("message = %q, want manual review note = %t", msg, tc.note)
			}
			if strings.Contains(logs.String(), "left enabled for manual review") != tc.note {
				t.Fatalf("log = %q, want manual review log = %t", logs.String(), tc.note)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(*saves) != 0 || isDisabledAgyAuth(raw, cfg.AccountHome) {
				t.Fatalf("text banner disabled the auth: saves = %v, auth = %s", *saves, raw)
			}
		})
	}
}

// With auto_disable_tos off, a ToS banner in the joined error text must not
// replace a structured quota error: behaviour is unchanged (#97 review).
func TestTOSBannerDoesNotReplaceQuotaErrorWhenOptedOut(t *testing.T) {
	stderr := testTOSBanner + "\n" + `AGY_ERROR: {"status":"RESOURCE_EXHAUSTED","error_code":429,"retryable":true}`
	for _, tc := range []struct {
		name        string
		autoDisable bool
		code        string
		status      int
		retryable   bool
	}{
		{"opted out keeps quota error", false, "agy_rate_limit", 429, true},
		{"opted in flags manual review", true, "agy_permission_denied", 403, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.AccountHome = t.TempDir()
			cfg.AutoDisableTOS = tc.autoDisable
			path, saves := setupTOSAuth(t, cfg)
			got := asPluginError(classifyAgyErrorForAccount(cfg, errors.New("failed"), stderr))
			if got.Code != tc.code || got.HTTPStatus != tc.status || got.Retryable != tc.retryable {
				t.Fatalf("error = %+v, want %s/%d retryable=%t", got, tc.code, tc.status, tc.retryable)
			}
			if strings.Contains(got.Message, agyTOSManualReviewNote) != tc.autoDisable {
				t.Fatalf("message = %q, want manual review note = %t", got.Message, tc.autoDisable)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(*saves) != 0 || isDisabledAgyAuth(raw, cfg.AccountHome) {
				t.Fatalf("banner disabled the auth: saves = %v, auth = %s", *saves, raw)
			}
		})
	}
}

func TestTOSFailoverAuthSelection(t *testing.T) {
	cfg := defaultConfig()
	cfg.AutoDisableTOS = true
	cfg.AccountHome = t.TempDir()
	path, saves := setupTOSAuth(t, cfg)
	dir := filepath.Dir(path)
	writeTOSAuth(t, path, cfg.AccountHome, true)
	writeTOSAuth(t, filepath.Join(dir, "no-home.json"), "", false)
	other := filepath.Join(dir, "other.json")
	writeTOSAuth(t, other, t.TempDir(), false)
	native := filepath.Join(dir, "native.json")
	if err := os.WriteFile(native, []byte(`{"type":"antigravity","home":`+string(mustJSON(t, cfg.AccountHome))+`}`), 0o600); err != nil {
		t.Fatal(err)
	}
	const stderr = `AGY_ERROR: {"reason":"TOS_VIOLATION"}`
	err := classifyAgyError(nil, stderr)
	expectTOSResult(t, handleTOSFailover(cfg.AccountHome, err), agyTOSDisabledCode, 503, 1)
	for _, home := range []string{"", " \t", t.TempDir()} {
		if got := handleTOSFailover(home, err); got != err {
			t.Fatalf("home %q changed original error: %v", home, got)
		}
	}
	nonStructured := pError(tosViolationCode, "no evidence", http.StatusForbidden)
	if got := handleTOSFailover(cfg.AccountHome, nonStructured); got != nonStructured || len(*saves) != 0 {
		t.Fatalf("unexpected failover or save: %v, %v", got, *saves)
	}
	writeTOSAuth(t, path, cfg.AccountHome, false)
	authSave = func(string, any) (json.RawMessage, error) { return nil, errors.New("save failed") }
	if got := handleTOSFailover(cfg.AccountHome, err); got != err {
		t.Fatalf("failed save changed original error: %v", got)
	}
	authSave = func(string, any) (json.RawMessage, error) {
		writeTOSAuth(t, path, cfg.AccountHome, true)
		return nil, errors.New("concurrent save won")
	}
	expectTOSResult(t, handleTOSFailover(cfg.AccountHome, err), agyTOSDisabledCode, 503, 1)
}

func TestTOSFailoverEnabledSiblingBlocksFailover(t *testing.T) {
	cfg := defaultConfig()
	cfg.AutoDisableTOS = true
	cfg.AccountHome = t.TempDir()
	path, _ := setupTOSAuth(t, cfg)
	writeTOSAuth(t, path, cfg.AccountHome, true)
	sibling := filepath.Join(filepath.Dir(path), "sibling.json")
	original := writeTOSAuth(t, sibling, cfg.AccountHome, false)
	attempts := 0
	authSave = func(_ string, payload any) (json.RawMessage, error) {
		if req := payload.(hostAuthSaveRequest); req.Name != filepath.Base(sibling) {
			t.Fatalf("unexpected save: %s", req.Name)
		}
		attempts++
		return nil, errors.New("host refused sibling save")
	}
	originalErr := classifyAgyError(nil, `AGY_ERROR: {"reason":"TOS_VIOLATION"}`)
	if got := handleTOSFailover(cfg.AccountHome, originalErr); got != originalErr {
		t.Errorf("got %s; want original tos_violation/403", asPluginError(got).Code)
	}
	if current, err := os.ReadFile(sibling); err != nil || string(current) != string(original) || attempts != 1 {
		t.Fatalf("sibling unexpectedly changed: %s, err=%v, save attempts=%d", current, err, attempts)
	}
}

func TestTOSFailoverConfirmsFinalAuthState(t *testing.T) {
	cfg := defaultConfig()
	cfg.AutoDisableTOS = true
	cfg.AccountHome = t.TempDir()
	path, _ := setupTOSAuth(t, cfg)
	writeTOSAuth(t, path, cfg.AccountHome, true)
	sibling := filepath.Join(filepath.Dir(path), "sibling.json")
	writeTOSAuth(t, sibling, cfg.AccountHome, false)
	authSave = func(_ string, payload any) (json.RawMessage, error) {
		req := payload.(hostAuthSaveRequest)
		// The host re-enables a record the initial scan already visited.
		writeTOSAuth(t, path, cfg.AccountHome, false)
		return nil, os.WriteFile(filepath.Join(filepath.Dir(path), req.Name), req.JSON, 0o600)
	}
	originalErr := classifyAgyError(nil, `AGY_ERROR: {"reason":"TOS_VIOLATION"}`)
	if got := handleTOSFailover(cfg.AccountHome, originalErr); got != originalErr {
		t.Fatalf("got %s; want original tos_violation/403 after host re-enabled a sibling", asPluginError(got).Code)
	}
}

func TestTOSFailoverSymlinkedAuth(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation may require privileges")
	}
	for _, tc := range []struct {
		name                         string
		matching, disabled, dangling bool
	}{
		{"enabled matching link", true, false, false},
		{"disabled matching link", true, true, false},
		{"enabled unrelated link", false, false, false},
		{"unreadable link", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := defaultConfig()
			cfg.AutoDisableTOS = true
			cfg.AccountHome = t.TempDir()
			path, saves := setupTOSAuth(t, cfg)
			writeTOSAuth(t, path, cfg.AccountHome, true)
			target := filepath.Join(t.TempDir(), "target.json")
			var original []byte
			if !tc.dangling {
				home := cfg.AccountHome
				if !tc.matching {
					home = t.TempDir()
				}
				original = writeTOSAuth(t, target, home, tc.disabled)
			}
			if err := os.Symlink(target, filepath.Join(filepath.Dir(path), "linked.json")); err != nil {
				t.Fatal(err)
			}
			originalErr := classifyAgyError(nil, `AGY_ERROR: {"reason":"TOS_VIOLATION"}`)
			got := handleTOSFailover(cfg.AccountHome, originalErr)
			if tc.dangling || (tc.matching && !tc.disabled) {
				if got != originalErr {
					t.Errorf("got %s; want original tos_violation/403", asPluginError(got).Code)
				}
			} else {
				expectTOSResult(t, got, agyTOSDisabledCode, 503, 1)
			}
			if len(*saves) != 0 {
				t.Fatalf("unexpected host saves: %v", *saves)
			}
			if !tc.dangling {
				if current, err := os.ReadFile(target); err != nil || string(current) != string(original) {
					t.Fatalf("linked target changed: %s, err=%v", current, err)
				}
			}
		})
	}
}

func TestTOSFailoverRefusesAuthReplacedBySymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation may require privileges")
	}
	cfg := defaultConfig()
	cfg.AccountHome = t.TempDir()
	path, saves := setupTOSAuth(t, cfg)
	raw := writeTOSAuth(t, path, cfg.AccountHome, false)
	target := filepath.Join(t.TempDir(), "target.json")
	if err := os.WriteFile(target, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if err := disableAuthFile(path, cfg.AccountHome, raw); err == nil || len(*saves) != 0 {
		t.Fatalf("replacement symlink accepted: err=%v, saves=%v", err, *saves)
	}
}

func TestTOSFailoverAuthReread(t *testing.T) {
	cfg := defaultConfig()
	cfg.AccountHome = t.TempDir()
	path, saves := setupTOSAuth(t, cfg)
	for _, tc := range []struct {
		name, home string
		disabled   bool
		ok         bool
	}{
		{"already disabled", cfg.AccountHome, true, true},
		{"different home", t.TempDir(), true, false},
		{"unrelated edit", cfg.AccountHome, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := writeTOSAuth(t, path, cfg.AccountHome, false)
			current := append(writeTOSAuth(t, path, tc.home, tc.disabled), '\n')
			if err := os.WriteFile(path, current, 0o600); err != nil {
				t.Fatal(err)
			}
			err := disableAuthFile(path, cfg.AccountHome, raw)
			if (err == nil) != tc.ok || len(*saves) != 0 {
				t.Fatalf("reread err = %v; host saves = %v", err, *saves)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != string(current) {
				t.Fatalf("reread overwrote the host's edit: %s, err=%v", got, err)
			}
		})
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestTOSFailoverPrint(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake agy is a shell script")
	}
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name, status, text, resultErr, streamErr, stderr, code string
			replacement                                            string
			laterStreamErr                                         string
			httpStatus, delay                                      int
		}{
			{"structured failure", "ERROR", testTOSBanner, "", "", `AGY_ERROR: {"reason":"TOS_VIOLATION"}`, agyTOSDisabledCode, "", "", 503, 1},
			{"structured success banner", "SUCCESS", testTOSBanner, "", "", `AGY_ERROR: {"reason":"SERVICE_SUSPENDED"}`, agyTOSDisabledCode, "", "", 503, 1},
			{"plain success banner", "SUCCESS", testTOSBanner, "", "", "", "agy_permission_denied", "", "", 403, 0},
			{"license success banner", "SUCCESS", testLicenseBanner, "", "", "", "agy_license_unavailable", "", "", 403, 0},
			{"license stderr followed by ToS", "ERROR", "", "", "", `AGY_ERROR: {"short_error":"You do not have a valid license of this product"}
AGY_ERROR: {"reason":"TOS_VIOLATION"}`, "agy_license_unavailable", "", "", 403, 0},
			{"eligibility stderr followed by suspension", "SUCCESS", "", "", "", `⚠ Eligibility check failed: account is not eligible for Antigravity.
AGY_ERROR: {"reason":"SERVICE_SUSPENDED"}`, "agy_account_not_eligible", "", "", 403, 30},
			{"license result error", "ERROR", "", testLicenseBanner, "", `AGY_ERROR: {"reason":"TOS_VIOLATION"}`, "agy_license_unavailable", "", "", 403, 0},
			{"eligibility result error", "ERROR", "", "Eligibility check failed: account is not eligible for Antigravity.", "", `AGY_ERROR: {"reason":"SERVICE_SUSPENDED"}`, "agy_account_not_eligible", "", "", 403, 30},
			{"license stream error", "ERROR", "", "turn failed", testLicenseBanner, `AGY_ERROR: {"reason":"TOS_VIOLATION"}`, "agy_license_unavailable", "", "", 403, 0},
			{"eligibility terminal error after generic stream error", "ERROR", "", "Eligibility check failed: account is not eligible for Antigravity.", "turn failed", `AGY_ERROR: {"reason":"TOS_VIOLATION"}`, "agy_account_not_eligible", "", "", 403, 30},
			{"license delta replaced by terminal text", "ERROR", testLicenseBanner, "", "", `AGY_ERROR: {"reason":"TOS_VIOLATION"}`, "agy_license_unavailable", "generic reply", "", 403, 0},
			{"eligibility event followed by generic error", "ERROR", "", "", "Eligibility check failed: account is not eligible for Antigravity.", `AGY_ERROR: {"reason":"SERVICE_SUSPENDED"}`, "agy_account_not_eligible", "", "turn failed", 403, 30},
		} {
			if !stream && (tc.streamErr != "" || tc.replacement != "") {
				continue
			}
			mode := "json/"
			if stream {
				mode = "stream/"
			}
			t.Run(mode+tc.name, func(t *testing.T) {
				cfg := defaultConfig()
				cfg.AccountHome = t.TempDir()
				cfg.BinaryPath = filepath.Join(t.TempDir(), "agy")
				cfg.AutoDisableTOS, cfg.AutoDisableInvalidLicense = true, true
				_, saves := setupTOSAuth(t, cfg)
				script := "#!/bin/sh\n"
				if stream && tc.text != "" {
					script += `printf '%s\n' '{"event":"step_update","step_update":{"step_type":"agent_response","text_delta":` + string(mustJSON(t, tc.text)) + "}}'\n"
				}
				script += `printf '%s\n' '` + string(mustJSON(t, map[string]any{"status": tc.status, "response": nonEmpty(tc.replacement, tc.text), "error": tc.resultErr})) + "'\n"
				for _, message := range []string{tc.streamErr, tc.laterStreamErr} {
					if message != "" {
						script += `printf '%s\n' '` + string(mustJSON(t, map[string]string{"event": "error", "message": message})) + "'\n"
					}
				}
				script += `printf '%s\n' '` + tc.stderr + "' >&2\n"
				if err := os.WriteFile(cfg.BinaryPath, []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
				var got error
				if stream {
					previousEmit, previousClose := chatStreamEmitChunk, chatStreamClose
					t.Cleanup(func() { chatStreamEmitChunk, chatStreamClose = previousEmit, previousClose })
					chatStreamEmitChunk = func(_ string, chunk []byte) error {
						t.Errorf("rejection emitted a stream chunk: %s", chunk)
						return nil
					}
					chatStreamClose = func(_ string, err error) { got = err }
					executeStream(rpcExecutorRequest{StreamID: "test"}, agyExecution{cfg: cfg, opts: agyOptions{OutputFormat: "stream-json"}})
				} else {
					_, _, got = runAgyJSON(cfg, agyOptions{}, "test")
				}
				expectTOSResult(t, got, tc.code, tc.httpStatus, tc.delay)
				if (len(*saves) > 0) != (tc.code == agyTOSDisabledCode) {
					t.Fatalf("host saves = %v", *saves)
				}
			})
		}
	}
}

func TestTOSFailoverACP(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name, message, data, code string
			status, delay             int
			licenseBanner             bool
		}{
			{"structured", "request denied", `{"reason":"SERVICE_SUSPENDED"}`, agyTOSDisabledCode, 503, 1, false},
			{"contact support reason", "request denied", `{"reason":"TOS_VIOLATION_CONTACT_SUPPORT","status":"PERMISSION_DENIED"}`, agyTOSDisabledCode, 503, 1, false},
			{"text only", testTOSBanner, `null`, "agy_permission_denied", 403, 0, false},
			{"quoted JSON", testTOSBanner, `"{\"reason\":\"TOS_VIOLATION\"}"`, "agy_permission_denied", 403, 0, false},
			{"license", testLicenseBanner, `{"reason":"TOS_VIOLATION"}`, "agy_license_unavailable", 403, 0, false},
			{"structured license", "request denied", `{"short_error":"You do not have a valid license of this product."}`, "agy_license_unavailable", 403, 0, false},
			{"license update with conflicting reason", "request denied", `{"reason":"TOS_VIOLATION"}`, "agy_license_unavailable", 403, 0, true},
		} {
			mode := "json/"
			if stream {
				mode = "stream/"
			}
			t.Run(mode+tc.name, func(t *testing.T) {
				useTempModelCache(t)
				cfg, _, _, prompts := setupFakeACP(t)
				cfg.AccountHome = t.TempDir()
				signInAccount(t, cfg.AccountHome, "tos@example.com")
				cfg.AutoDisableTOS, cfg.AutoDisableInvalidLicense = true, true
				_, saves := setupTOSAuth(t, cfg)
				if tc.licenseBanner {
					t.Setenv("ACP_TEST_LICENSE_BANNER", "1")
				}
				t.Setenv("ACP_TEST_TOS_ERROR", string(mustJSON(t, acpRPCError{Code: -32603, Message: tc.message, Data: json.RawMessage(tc.data)})))
				req := rpcExecutorRequest{StreamID: "test", Model: "agy/gemini-4-hydrogen", Payload: []byte(`{"messages":[{"role":"user","content":"hi"}]}`)}
				opts := agyOptions{NativeModel: "gemini-4-hydrogen"}
				var got error
				if stream {
					previousEmit, previousClose := chatStreamEmitChunk, chatStreamClose
					t.Cleanup(func() { chatStreamEmitChunk, chatStreamClose = previousEmit, previousClose })
					chatStreamEmitChunk = func(_ string, chunk []byte) error {
						t.Errorf("rejection emitted a stream chunk: %s", chunk)
						return nil
					}
					chatStreamClose = func(_ string, err error) { got = err }
					executeStreamACP(req, cfg, opts)
				} else {
					_, _, got = executeNonStreamACP(req, cfg, opts)
				}
				expectTOSResult(t, got, tc.code, tc.status, tc.delay)
				if wantNote := strings.HasPrefix(tc.message, "⚠ This service"); strings.Contains(asPluginError(got).Message, agyTOSManualReviewNote) != wantNote {
					t.Fatalf("message = %q, want manual review note = %t", asPluginError(got).Message, wantNote)
				}
				if (len(*saves) > 0) != (tc.code == agyTOSDisabledCode) {
					t.Fatalf("host saves = %v", *saves)
				}
				if raw, err := os.ReadFile(prompts); err != nil || strings.Count(string(raw), "\n") != 1 {
					t.Fatalf("ACP should not retry locally: prompts = %s, err = %v", raw, err)
				}
			})
		}
	}
}
