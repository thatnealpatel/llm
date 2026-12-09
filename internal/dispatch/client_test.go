package dispatch

import (
	"testing"
)

func TestClaudeStructuredAnswer(t *testing.T) {
	const answer = `{"requirement":"native Claude","reason":"not advertised"}`
	got, err := claudeAnswer([]byte(`{"subtype":"success","is_error":false,"result":"selection complete","structured_output":`+answer+`}`), nil)
	if err != nil || string(got) != answer {
		t.Errorf("answer = %s, %v; want %s", got, err, answer)
	}
}
