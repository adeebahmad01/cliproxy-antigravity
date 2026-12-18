package main

import (
	"strings"
	"testing"
)

const idleBanner = "\n⚠ agent executor error: generating and executing: request failed: stream idle timeout (5m0s): context deadline exceeded\n"

func TestACPIdleBanner(t *testing.T) {
	for _, s := range []string{
		idleBanner,
		strings.Replace(idleBanner, "):", ") :", 1),
		strings.Replace(strings.Replace(idleBanner, "⚠", "⚠️  ", 1), "5m0s", "1m2.5s", 1),
	} {
		for i := 1; i <= len(s); i++ {
			if !streamHeldForLeadingBanner(s[:i], 0) {
				t.Fatalf("released at byte %d", i)
			}
		}
		_, err := acpTurnResult("id", s, agyUsage{})
		if err == nil {
			t.Fatal("missing error")
		}
		p := asPluginError(err)
		if p.Code != "agy_upstream_stream_timeout" || p.HTTPStatus != 504 || !p.Retryable {
			t.Fatal(p)
		}
	}
	for _, s := range []string{"example: " + idleBanner, idleBanner + "example", strings.Replace(idleBanner, "5m0s", "oops", 1), strings.Replace(idleBanner, "⚠", "", 1)} {
		if agyErrorBanner(s) || streamHeldForLeadingBanner(s, 0) {
			t.Errorf("misclassified %s", s)
		}
	}
}
