package main

import (
	"os"
	"strings"
	"testing"
)

func TestStagedText(t *testing.T) {
	const clean = "literal \\u0000\tNZ 日本語 🥝\r\n"
	const dirty = "PDF\x00\x08\x1b\x1f\x7f\xff"
	const escaped = `PDF\u0000\u0008\u001b\u001f\u007f�`
	for _, tc := range []struct{ name, input, want string }{
		{"clean", clean, clean},
		{"controls", clean + dirty, clean + escaped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := new(acpPlan)
			p.cfg.MaxPromptBytes = 1
			defer p.release()
			_, err := p.applyPromptLimit(tc.input, 1, true, nil)
			if err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(p.staged[0])
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != tc.want || p.stagedBytes != len(b) {
				t.Fatalf("staged %q, reported %d bytes; want %q", b, p.stagedBytes, tc.want)
			}
		})
	}
}

func TestHybridStagedText(t *testing.T) {
	p := new(acpPlan)
	p.cfg.MaxPromptBytes = 12000
	defer p.release()
	prefix := "header\n"
	tail := strings.Repeat("a\x00\n", 5000)
	if _, ok := p.hybridHandoff(prefix+tail, []int{len(prefix)}); !ok {
		t.Fatal("expected hybrid handoff")
	}
	b, err := os.ReadFile(p.staged[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != strings.Repeat("a\\u0000\n", 5000) || p.stagedBytes != len(b) {
		t.Fatalf("unexpected tail: %d bytes, reported %d", len(b), p.stagedBytes)
	}
}
