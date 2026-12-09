package tools

import (
	"encoding/json/jsontext"
	"errors"
	"testing"
)

func TestYtopRejectsSampleSeconds(t *testing.T) {
	result := YtopTool().Run(t.Context(), jsontext.Value(`{"sample_seconds":1}`))
	if !errors.Is(result.Error, errUnknownInputField) {
		t.Errorf("error = %v, want %v", result.Error, errUnknownInputField)
	}
}
