package tools

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"testing"
)

func TestBugReportRequiresInvocationAuthorityAndScope(t *testing.T) {
	raw := jsontext.Value(`{"content":"# authority\nbody"}`)
	withScope := WithScope(t.Context(), NewScope(t.TempDir()))
	withHandler := WithBugReportHandler(t.Context(), func(context.Context) (BugReportAuthority, error) {
		return BugReportAuthority{SessionID: "session"}, nil
	})
	for _, test := range []struct {
		name string
		ctx  context.Context
		want error
	}{
		{
			name: "MissingHandler",
			ctx:  withScope,
			want: ErrNoInvocationAuthority,
		},
		{
			name: "MissingScope",
			ctx:  withHandler,
			want: ErrNoScope,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := BugReportTool(&BugReportParams{}).Run(test.ctx, raw)
			if !errors.Is(result.Error, test.want) {
				t.Errorf("error = %v, want %v", result.Error, test.want)
			}
		})
	}
}
