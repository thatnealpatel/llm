package tools

import (
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func seedFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "file.txt")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write seed: %v", err)
	}
	return path
}

func readBack(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	return string(data)
}

func editWith(t *testing.T, path string, edits []map[string]string) Result {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"path": path, "edits": edits})
	if err != nil {
		t.Fatalf("marshal edit: %v", err)
	}
	return EditTool().Run(testContext(t), raw)
}

func wantEditError(t *testing.T, res Result, code EditErrorCode) {
	t.Helper()
	if !errors.Is(res.Error, code) {
		t.Errorf("error = %v, want %v", res.Error, code)
	}
}

func TestEditDefinitionAndFileTools(t *testing.T) {
	def := EditTool().Definition()
	if got, want := def.Name, EditName; got != want {
		t.Errorf("name = %q, want %q", got, want)
	}
	fileTools := FileTools()
	if got, want := len(fileTools), 3; got != want {
		t.Fatalf("tool count = %d, want %d", got, want)
	}
	for i, want := range []string{ReadName, EditName, WriteName} {
		if got := fileTools[i].Definition().Name; got != want {
			t.Errorf("tool %d = %q, want %q", i, got, want)
		}
	}
}
