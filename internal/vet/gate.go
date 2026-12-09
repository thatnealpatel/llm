package vet

import (
	"bytes"
	"strings"
)

// A Finding is one violation found in a revision diff.
type Finding struct {
	Path string
	Line int // 0 for file-scope findings
	Text string
}

// NoTouch reports changes to SECURITY.md.
func NoTouch(diff []byte) []Finding {
	var findings []Finding

	for line := range bytes.Lines(diff) {
		s := strings.TrimRight(string(line), "\n\r")

		after, ok := strings.CutPrefix(s, "diff --git a/")
		if !ok {
			continue
		}
		if strings.HasPrefix(after, "SECURITY.md ") || strings.HasSuffix(after, " b/SECURITY.md") {
			findings = append(findings, Finding{Path: "SECURITY.md", Text: "review-protected file"})
		}
	}
	return findings
}
