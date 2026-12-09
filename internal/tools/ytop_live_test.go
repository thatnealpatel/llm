package tools

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
)

func TestYtopOutput(t *testing.T) {
	result := YtopTool().Run(t.Context(), jsontext.Value(`{}`))
	if result.Error != nil {
		t.Fatalf("run ytop: %v", result.Error)
	}
	var output map[string]any
	if err := json.Unmarshal([]byte(result.Output), &output); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	if _, got := output["cpu_util"]; !got {
		t.Errorf("output cpu_util present = %t, want true", got)
	}
	if got, want := len(output), 7; got != want {
		t.Errorf("output fields = %d, want %d", got, want)
	}
}
