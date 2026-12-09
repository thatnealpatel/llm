package agent

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"patel.codes/llm/internal/security"
)

var overflowName = regexp.MustCompile(`^([a-zA-Z0-9_]+)-([a-zA-Z]+)\.txt$`)

func TestWriteOverflow(t *testing.T) {
	cases := []struct {
		name   string
		output string
	}{
		{"ASCII", "hello world"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sid := testArtifactSession(t, "sess-"+tc.name)
			path, err := writeOverflow(sid, "tool", tc.output)
			if err != nil {
				t.Fatalf("writeOverflow: %v", err)
			}

			dir := filepath.Join(security.SpillRoot, sid)
			if got, want := filepath.Dir(path), dir; got != want {
				t.Errorf("got %q, want %q", got, want)
			}

			base := filepath.Base(path)
			m := overflowName.FindStringSubmatch(base)
			if m == nil {
				t.Fatalf("filename %q does not match %v", base, overflowName)
			}

			di, err := os.Stat(dir)
			if err != nil {
				t.Fatalf("stat dir: %v", err)
			}
			if got, want := di.Mode().Perm(), os.FileMode(0o700); got != want {
				t.Errorf("got dir mode %v, want %v", got, want)
			}

			fi, err := os.Stat(path)
			if err != nil {
				t.Fatalf("stat file: %v", err)
			}
			if got, want := fi.Mode().Perm(), os.FileMode(0o600); got != want {
				t.Errorf("got file mode %v, want %v", got, want)
			}

			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read file: %v", err)
			}
			if string(got) != tc.output {
				t.Errorf("got %q, want %q", got, tc.output)
			}
		})
	}
}

func TestWriteOverflowSanitizesTool(t *testing.T) {
	cases := []struct {
		name     string
		tool     string
		wantTool string
	}{
		{"PathTraversal", "../../../etc", "etc"},
		{"SlashInject", "tool/../../passwd", "passwd"},
		{"PrefixStripped", "tool_bash", "bash"},
		{"NoPrefixKept", "bash", "bash"},
		{"Empty", "", "unknown"},
		{"AllSpecial", "/../.", "unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sid := testArtifactSession(t, "sess-sanitize-"+tc.name)
			path, err := writeOverflow(sid, tc.tool, "data-"+tc.name)
			if err != nil {
				t.Fatalf("writeOverflow: %v", err)
			}
			dir := filepath.Join(security.SpillRoot, sid)
			if got := filepath.Dir(path); got != dir {
				t.Errorf("path escaped spill dir: got %q, want %q", got, dir)
			}
			m := overflowName.FindStringSubmatch(filepath.Base(path))
			if m == nil {
				t.Fatalf("filename %q does not match pattern", filepath.Base(path))
			}
			if m[1] != tc.wantTool {
				t.Errorf("got tool %q, want %q", m[1], tc.wantTool)
			}
		})
	}
}

func TestWriteOverflowDistinct(t *testing.T) {
	sid := testArtifactSession(t, "sess-distinct")
	const same = "same bytes"
	p1, err := writeOverflow(sid, "tool", same)
	if err != nil {
		t.Fatalf("writeOverflow: %v", err)
	}
	p2, err := writeOverflow(sid, "tool", same)
	if err != nil {
		t.Fatalf("writeOverflow: %v", err)
	}
	if p1 == p2 {
		t.Errorf("got identical paths %q for identical content; want distinct", p1)
	}
}
