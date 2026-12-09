package tools

import (
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteFileCases(t *testing.T) {
	for _, tc := range []struct {
		name    string
		path    string
		initial string
		want    string
	}{
		{"TestWriteNewFile", "f.txt", "", "hello world\n"},
		{"TestWriteOverwrite", "f.txt", "stale contents that must vanish", "fresh\n"},
		{"TestWriteCreatesParents", filepath.Join("a", "b", "c", "f.txt"), "", "nested\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, tc.path)
			if tc.initial != "" {
				if err := os.WriteFile(path, []byte(tc.initial), 0o600); err != nil {
					t.Fatalf("seed write: %v", err)
				}
			}
			if _, err := runWriteTest(t, path, tc.want); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			got, err := os.ReadFile(filepath.Join(dir, tc.path))
			if err != nil {
				t.Fatalf("read back: %v", err)
			}
			if string(got) != tc.want {
				t.Errorf("file = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWriteUsesScopeRoot(t *testing.T) {
	dir := t.TempDir()
	ctx := WithScope(testContext(t), NewScope(dir))
	result := WriteTool().Run(ctx, jsontext.Value(`{"path":"file.txt","content":"assigned"}`))
	if result.Error != nil {
		t.Fatalf("Run: %v", result.Error)
	}
	got, err := os.ReadFile(filepath.Join(dir, "file.txt"))
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if want := "assigned"; string(got) != want {
		t.Errorf("content = %q, want %q", got, want)
	}
}
