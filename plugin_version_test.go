package main

import (
	"os"
	"strings"
	"testing"
)

const expectedReleaseVersion = "0.18.6"

func TestReleaseVersionDefaultsStayAligned(t *testing.T) {
	if pluginVersion != expectedReleaseVersion {
		t.Fatalf("plugin.go default version = %q, want %q", pluginVersion, expectedReleaseVersion)
	}
	if got := pluginRegistration().Metadata.Version; got != expectedReleaseVersion {
		t.Fatalf("registered plugin version = %q, want %q", got, expectedReleaseVersion)
	}

	makefile, err := os.ReadFile("Makefile")
	if err != nil {
		t.Fatal(err)
	}
	const assignment = "VERSION ?="
	var found bool
	for _, line := range strings.Split(string(makefile), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, assignment) {
			continue
		}
		if found {
			t.Fatalf("Makefile has multiple %q assignments", assignment)
		}
		found = true
		got := strings.TrimSpace(strings.TrimPrefix(line, assignment))
		if got != expectedReleaseVersion {
			t.Fatalf("Makefile default version = %q, want %q", got, expectedReleaseVersion)
		}
	}
	if !found {
		t.Fatalf("Makefile is missing %q assignment", assignment)
	}
}
