package agent

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"patel.codes/llm/internal/security"
)

func TestMutationLogNDJSON(t *testing.T) {
	testArtifactSession(t, "mutation-framing")
	for range 2 {
		if err := appendMutationLog(mutationRecord{Tool: "edit\nname"}); err != nil {
			t.Fatalf("append mutation: %v", err)
		}
	}
	data, err := os.ReadFile(filepath.Join(security.SessionOutDir, mutationLogFile))
	if err != nil {
		t.Fatalf("read mutations: %v", err)
	}
	lines := bytes.Split(data, []byte("\n"))
	if len(lines) != 3 || len(lines[2]) != 0 {
		t.Fatalf("got log %q, want two newline-terminated records", data)
	}
	for _, line := range lines[:2] {
		var got map[string]jsontext.Value
		if err := json.Unmarshal(line, &got); err != nil {
			t.Fatalf("decode physical line: %v", err)
		}
		var tool string
		if err := json.Unmarshal(got["tool"], &tool); err != nil {
			t.Fatalf("decode tool: %v", err)
		}
		if tool != "edit\nname" {
			t.Errorf("got tool %q, want embedded newline", tool)
		}
		if _, ok := got["first_attempt"]; ok {
			t.Error("got first_attempt, want omitted false")
		}
		if success := string(got["success"]); success != "false" {
			t.Errorf("got success %s, want required false", success)
		}
		if count := string(got["edit_count"]); count != "0" {
			t.Errorf("got edit_count %s, want required zero", count)
		}
	}
}
