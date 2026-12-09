package agent

import (
	"os"
	"testing"

	"patel.codes/llm/internal/security"
)

func TestMain(m *testing.M) {
	temp, err := os.MkdirTemp("", "yah-agent-test-")
	if err != nil {
		panic(err)
	}
	if err := os.Setenv("HOME", temp); err != nil {
		panic(err)
	}
	if err := security.InitializePaths(); err != nil {
		panic(err)
	}
	security.SetSession(testSessionID)
	code := m.Run()
	if err := os.RemoveAll(temp); err != nil && code == 0 {
		code = 1
	}
	os.Exit(code)
}

func TestReproChildFinalEvaluatesUndeliverableNudge(t *testing.T) {
	t.Parallel()
	a, evaluator, journal := newFinalOrderingAgent(t, finalDueResponses("child final"), nil)
	result, err := a.Chat(t.Context(), "task")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if result == nil {
		t.Fatalf("result = nil, want final result")
	}
	if got, want := result.Outcome, TurnFinal; got != want {
		t.Errorf("outcome = %v, want %v", got, want)
	}
	if got, want := result.Text, "child final"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
	if got, want := len(evaluator.requests), 0; got != want {
		t.Errorf("post-final evaluator requests = %d, want %d", got, want)
	}
	if got, want := journalNudgeEmissions(t, journal), 0; got != want {
		t.Errorf("post-final emissions = %d, want %d", got, want)
	}
}
