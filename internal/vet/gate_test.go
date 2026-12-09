package vet

import "testing"

func TestNoTouch(t *testing.T) {
	tests := []struct {
		name     string
		diff     string
		wantN    int
		wantPath string
		wantLine int
	}{
		{
			name:     "SecurityMdContentEdit",
			diff:     "diff --git a/SECURITY.md b/SECURITY.md\n+++ b/SECURITY.md\n@@ -1,1 +1,1 @@\n-old\n+new\n",
			wantN:    1,
			wantPath: "SECURITY.md",
			wantLine: 0,
		},
		{
			name: "StyleMdIgnored",
			diff: "diff --git a/STYLE.md b/STYLE.md\n",
		},
		{
			name:     "SecurityMdRenamed",
			diff:     "diff --git a/SECURITY.md b/docs/SECURITY.md\n",
			wantN:    1,
			wantPath: "SECURITY.md",
		},
		{
			name:     "RenamedToSecurityMd",
			diff:     "diff --git a/docs/SECURITY.md b/SECURITY.md\n",
			wantN:    1,
			wantPath: "SECURITY.md",
		},
		{
			name:  "TagAdditionIgnored",
			diff:  "diff --git a/foo.go b/foo.go\n+++ b/foo.go\n@@ -0,0 +10,1 @@\n+\t_ = x //yah:exempt tctx: reason\n",
			wantN: 0,
		},
		{
			name:  "EmptyInput",
			diff:  "",
			wantN: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			findings := NoTouch([]byte(tt.diff))
			if got, want := len(findings), tt.wantN; got != want {
				t.Fatalf("len(findings) = %d, want %d; findings: %v", got, want, findings)
			}
			if tt.wantN == 0 {
				return
			}
			f := findings[0]
			if got, want := f.Path, tt.wantPath; got != want {
				t.Errorf("Path = %q, want %q", got, want)
			}
			if got, want := f.Line, tt.wantLine; got != want {
				t.Errorf("Line = %d, want %d", got, want)
			}
		})
	}
}
