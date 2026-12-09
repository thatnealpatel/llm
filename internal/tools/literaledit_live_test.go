package tools

import (
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEditSchemaRejection(t *testing.T) {
	path := seedFile(t, "hello\n")
	tests := []struct {
		name  string
		input string
	}{
		{name: "EmptyEdits", input: `{"path":"` + path + `","edits":[]}`},
		{name: "MissingNew", input: `{"path":"` + path + `","edits":[{"old":"hello"}]}`},
		{name: "UnknownEditField", input: `{"path":"` + path + `","edits":[{"old":"hello","new":"world","extra":true}]}`},
		{name: "TopLevelOldAndNew", input: `{"path":"` + path + `","old":"hello","new":"world"}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := EditTool().Run(testContext(t), jsontext.Value(test.input))
			wantEditError(t, result, CodeInvalidArgument)
		})
	}
}

func TestEditEmptyOldRejected(t *testing.T) {
	path := seedFile(t, "hello\n")
	wantEditError(t, editWith(t, path, []map[string]string{{"old": "", "new": "x"}}), CodeInvalidArgument)
}

func TestEditPreservesFileMode(t *testing.T) {
	path := seedFile(t, "echo hello\n")
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	result := editWith(t, path, []map[string]string{{"old": "hello", "new": "world"}})
	if result.Error != nil {
		t.Fatalf("edit: %v", result.Error)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if got, want := info.Mode().Perm(), os.FileMode(0o755); got != want {
		t.Errorf("mode = %o, want %o", got, want)
	}
}

func TestEditMutationReport(t *testing.T) {
	path := seedFile(t, "alpha beta\n")
	result := editWith(t, path, []map[string]string{{"old": "alpha", "new": "A"}, {"old": "beta", "new": "BB"}})
	if result.Error != nil {
		t.Fatalf("edit: %v", result.Error)
	}
	if result.Mutation == nil {
		t.Fatalf("mutation = nil, want report")
	}
	got := result.Mutation
	if got.Format != "literal" || got.EditCount != 2 || got.SourceBytes != 9 || got.ReplBytes != 3 || !got.Success || got.FailReason != "" || got.CanonicalPath != canonicalPath(path) {
		t.Errorf("mutation = %+v, want literal successful 2-edit report for %q", got, canonicalPath(path))
	}
}

func TestEditOutputBounded(t *testing.T) {
	path := seedFile(t, "x\n")
	result := editWith(t, path, []map[string]string{{"old": "x", "new": strings.Repeat("y", maxEditOutput*2)}})
	if result.Error != nil {
		t.Fatalf("edit: %v", result.Error)
	}
	if got, want := len(result.Output), maxEditOutput; got > want {
		t.Errorf("output length = %d, want at most %d", got, want)
	}
}

func TestEditMultipleReplacements(t *testing.T) {
	path := seedFile(t, "alpha beta gamma delta\n")
	res := editWith(t, path, []map[string]string{
		{"old": " gamma", "new": ""},
		{"old": "alpha", "new": "ALPHA"},
	})
	if res.Error != nil {
		t.Fatalf("edit: %v", res.Error)
	}
	if got, want := readBack(t, path), "ALPHA beta delta\n"; got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
	if strings.Contains(res.Output, "snapshot") {
		t.Errorf("output = %q, want no snapshot claim", res.Output)
	}
}

func TestEditBatchAtomicity(t *testing.T) {
	path := seedFile(t, "alpha beta\n")
	res := editWith(t, path, []map[string]string{
		{"old": "alpha", "new": "ALPHA"},
		{"old": "missing", "new": "MISSING"},
	})
	wantEditError(t, res, CodeNoMatch)
	if got, want := readBack(t, path), "alpha beta\n"; got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
}

func TestEditAllResolveAgainstPreEditBytes(t *testing.T) {
	path := seedFile(t, "AB\n")
	res := editWith(t, path, []map[string]string{
		{"old": "A", "new": "B"},
		{"old": "BB", "new": "X"},
	})
	wantEditError(t, res, CodeNoMatch)
	if got, want := readBack(t, path), "AB\n"; got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
}

func TestEditOverlapIsAtomic(t *testing.T) {
	path := seedFile(t, "hello world\n")
	res := editWith(t, path, []map[string]string{
		{"old": "hello world", "new": "A"},
		{"old": "hello", "new": "B"},
	})
	wantEditError(t, res, CodeOverlap)
	if res.Error == nil || !strings.Contains(res.Error.Error(), "edits[1] and edits[0]") {
		t.Errorf("error = %v, want original edit indices", res.Error)
	}
	if got, want := readBack(t, path), "hello world\n"; got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
}

func TestEditDiagnostics(t *testing.T) {
	tests := []struct {
		name    string
		content string
		old     string
		code    EditErrorCode
		want    string
	}{
		{
			name:    "NoMatch",
			content: "alpha   beta\n",
			old:     "alpha beta",
			code:    CodeNoMatch,
			want:    "whitespace differences",
		},
		{
			name:    "Ambiguous",
			content: "foo\nfoo\n",
			old:     "foo",
			code:    CodeAmbiguous,
			want:    "matches 2 locations",
		},
		{
			name:    "OverlappingOccurrences",
			content: "aaa\n",
			old:     "aa",
			code:    CodeAmbiguous,
			want:    "matches 2 locations",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := seedFile(t, test.content)
			res := editWith(t, path, []map[string]string{{"old": test.old, "new": "x"}})
			wantEditError(t, res, test.code)
			if !strings.Contains(res.Error.Error(), test.want) { //yah:exempt errprose: Whitespace mismatch and ambiguity details must remain visible beyond the structured error code.
				t.Errorf("error = %q, want substring %q", res.Error, test.want)
			}
			if got, want := readBack(t, path), test.content; got != want {
				t.Errorf("content = %q, want %q", got, want)
			}
		})
	}
}

func TestEditCurrentContentsWithoutRead(t *testing.T) {
	path := seedFile(t, "before\n")
	if err := os.WriteFile(path, []byte("current\n"), 0o600); err != nil {
		t.Fatalf("out-of-band write: %v", err)
	}
	res := editWith(t, path, []map[string]string{{"old": "current", "new": "after"}})
	if res.Error != nil {
		t.Fatalf("edit: %v", res.Error)
	}
	if got, want := readBack(t, path), "after\n"; got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
}

func TestEditMissingPath(t *testing.T) {
	wantEditError(t, editWith(t, filepath.Join(t.TempDir(), "missing"), []map[string]string{{"old": "x", "new": "y"}}), CodeFileNotFound)
}

func TestEditUsesScopeRoot(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(path, []byte("before"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	ctx := WithScope(testContext(t), NewScope(dir))
	result := EditTool().Run(ctx, jsontext.Value(`{"path":"file.txt","edits":[{"old":"before","new":"after"}]}`))
	if result.Error != nil {
		t.Fatalf("edit: %v", result.Error)
	}
	if got, want := readBack(t, path), "after"; got != want {
		t.Errorf("content = %q, want %q", got, want)
	}
}
