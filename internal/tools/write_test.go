package tools

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
)

func runWriteTest(t *testing.T, path, content string) (string, error) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"path": path, "content": content})
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	res := WriteTool().Run(testContext(t), raw)
	return res.Output, res.Error
}

func TestWriteMalformedJSON(t *testing.T) {
	res := WriteTool().Run(testContext(t), jsontext.Value(`{"path": `))
	if res.Error == nil {
		t.Errorf("got output %q, want error for malformed JSON", res.Output)
	}
}

func TestWriteEmptyPath(t *testing.T) {
	res := WriteTool().Run(testContext(t), jsontext.Value(`{"path":"","content":"x"}`))
	if res.Error == nil {
		t.Errorf("got output %q, want error for empty path", res.Output)
	}
}
