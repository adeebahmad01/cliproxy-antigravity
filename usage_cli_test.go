//go:build !windows

package main

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFetchAgyLimitsDirectAndLegacy(t *testing.T) {
	for _, tc := range []struct {
		name, behavior string
		wantError      bool
	}{
		{"direct", "", false},
		{"legacy", `echo 'Error: unexpected argument "usage".' >&2; exit 2`, false},
		{"no fallback on auth failure", `echo 'not logged in' >&2; exit 1`, true},
		{"no fallback on malformed output", `echo garbage; exit 0`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			home := t.TempDir()
			t.Setenv("TEST_AGY_HOME", home)
			t.Setenv("TEST_AGY_WORKDIR", dir)
			binary := filepath.Join(dir, "agy")
			fixture := strings.ReplaceAll(strings.ReplaceAll(usageFixture, `"response":"..."`, `"response":"0%"`), "0.925955057144165", "0.00139")
			script := `#!/bin/sh
set -eu
[ "$HOME" = "$TEST_AGY_HOME" ]
[ . -ef "$TEST_AGY_WORKDIR" ]
case "$*" in
  'usage --json')
    [ "$#" -eq 2 ]
    if read -r unexpected; then exit 3; fi
    ` + tc.behavior + `
    ;;
  '--output-format json --print-timeout 30s')
    read -r prompt
    [ "$prompt" = /usage ]
    touch legacy-called
    ;;
  *) exit 4 ;;
esac
cat <<'JSON'
` + fixture + `
JSON
`
			if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			limits, err := fetchAgyLimits(pluginConfig{BinaryPath: binary, AccountHome: home, Workdir: dir})
			if (err != nil) != tc.wantError {
				t.Fatalf("fetchAgyLimits error = %v, want error: %v", err, tc.wantError)
			}
			if !tc.wantError {
				if len(limits.Groups) == 0 {
					t.Fatal("missing quota groups")
				}
				f := limits.Groups[0].Buckets[0].RemainingFraction
				if f == nil || *f != 0.00139 {
					t.Fatalf("lost precise quota fraction: %v", f)
				}
			}
			_, err = os.Stat(filepath.Join(dir, "legacy-called"))
			if tc.name == "legacy" && err != nil || tc.name != "legacy" && !os.IsNotExist(err) {
				t.Fatalf("unexpected legacy invocation state: %v", err)
			}
		})
	}
}

func TestFetchAgyLimitsVerificationChallenge(t *testing.T) {
	const link = "https://accounts.google.com/v3/signin/continue?test=1&source=agy"
	for _, tc := range []struct {
		name, stderr, exit, wantLink string
		challenge                    bool
	}{
		{"plain", "Please verify your account in your browser to continue: " + link, "1", link, true},
		{"structured", `AGY_ERROR: {"reason":"VALIDATION_REQUIRED","short_error":"https:\/\/accounts.google.com\/v3\/signin\/continue?test=1\u0026source=agy"}`, "1", link, true},
		{"zero exit without quota", "Verify your account to continue: " + link, "0", link, true},
		{"lookalike", "Verify your account to continue: https://accounts.google.com.example.test/v3/signin/continue?a=mock", "1", "", true},
		{"other Google path", "Verify your account to continue: https://accounts.google.com/other?a=mock", "1", "", true},
		{"no verification URL", "Verify your account to continue", "1", "", true},
		{"generic permission error", "Permission denied: " + link, "1", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			binary := filepath.Join(dir, "agy")
			t.Setenv("TEST_AGY_STDERR", tc.stderr)
			redirect := " >&2"
			if tc.name == "structured" {
				redirect = "" // Some CLI versions emit the challenge on stdout.
			}
			if err := os.WriteFile(binary, []byte("#!/bin/sh\n[ \"$*\" = 'usage --json' ] || exit 99\nprintf '%s\\n' \"$TEST_AGY_STDERR\""+redirect+"\nexit "+tc.exit+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			_, err := fetchAgyLimits(pluginConfig{BinaryPath: binary, AccountHome: dir, Workdir: dir})
			if err == nil || isAgyQuotaVerificationError(err) != tc.challenge {
				t.Fatalf("unexpected quota error: %v", err)
			}
			if !tc.challenge {
				return
			}
			var pe *pluginError
			if !errors.As(err, &pe) || pe.HTTPStatus != http.StatusForbidden || pe.Retryable {
				t.Fatalf("expected a non-retryable 403: %#v", err)
			}
			want := "Verify your account to continue"
			if tc.wantLink != "" {
				want += ": " + tc.wantLink
			}
			if pe.Message != want {
				t.Fatalf("message = %q, want %q", pe.Message, want)
			}
		})
	}
}
