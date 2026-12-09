package tools

import (
	"context"
	"os"
	"testing"
)

func testContext(t *testing.T) context.Context {
	t.Helper()
	root, err := os.Getwd()
	if err != nil {
		t.Fatalf("working directory: %v", err)
	}
	ctx := WithScope(t.Context(), NewScope(root))
	ctx = WithInvocationMetadata(ctx, InvocationMetadata{
		Model:        "test-model",
		Effort:       "high",
		SystemPrompt: "test system prompt",
	})
	return WithBugReportHandler(ctx, func(context.Context) (BugReportAuthority, error) {
		return BugReportAuthority{SessionID: "test-session"}, nil
	})
}
