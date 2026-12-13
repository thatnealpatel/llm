package agent

import (
	"strings"
	"testing"
	"testing/synctest"

	"patel.codes/llm/internal/llm"
)

func TestRewriteAssistant(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   string
		want string
	}{
		// Rule 1: Go issues
		{
			name: "GoIssue",
			in:   "See https://github.com/golang/go/issues/12345 for details.",
			want: "See https://go.dev/issue/12345 for details.",
		},
		{
			name: "GoIssueHTTP",
			in:   "http://github.com/golang/go/issues/99",
			want: "https://go.dev/issue/99",
		},

		{
			name: "GoCLMain",
			in:   "https://go-review.googlesource.com/c/go/+/543210",
			want: "https://go.dev/cl/543210",
		},

		// Rule 3: Go CLs (x/ repos)
		{
			name: "GoCLXRepo",
			in:   "https://go-review.googlesource.com/c/net/+/98765",
			want: "https://go.dev/cl/98765",
		},

		// Rule 5: GitHub issues (non-Go), standalone
		{
			name: "GitHubIssueStandalone",
			in:   "Filed https://github.com/spf13/cobra/issues/42 upstream.",
			want: "Filed spf13/cobra#42 upstream.",
		},
		{
			name: "GitHubIssueFragment",
			in:   "https://github.com/foo/bar/issues/42#issuecomment-99",
			want: "foo/bar#42",
		},

		// Rule 5: skip inside markdown link targets
		{
			name: "GitHubIssueMarkdownLink",
			in:   "[#438](https://github.com/thatnealpatel/yah/issues/438)",
			want: "[#438](https://github.com/thatnealpatel/yah/issues/438)",
		},
		{
			name: "GitHubIssueMarkdownLinkWithFragment",
			in:   "[comment](https://github.com/foo/bar/issues/42#issuecomment-99)",
			want: "[comment](https://github.com/foo/bar/issues/42#issuecomment-99)",
		},

		// Rule 6: arXiv (new-style)
		{
			name: "ArXivNewStyle",
			in:   "https://arxiv.org/abs/2401.12345",
			want: "arXiv:2401.12345",
		},
		{
			name: "ArXivVersionSuffix",
			in:   "https://arxiv.org/abs/2401.12345v2",
			want: "arXiv:2401.12345",
		},

		// Rule 6: arXiv (old-style)
		{
			name: "ArXivOldStyle",
			in:   "https://arxiv.org/abs/math/0211159",
			want: "arXiv:math/0211159",
		},

		// Rule 7: trailing filler
		{
			name: "FillerLetMeKnow",
			in:   "Here is the answer.\n\nLet me know if you need anything else!",
			want: "Here is the answer.",
		},
		{
			name: "FillerHappyTo",
			in:   "Done.\n\nHappy to help with more!",
			want: "Done.",
		},
		{
			name: "FillerHopeThis",
			in:   "Result.\n\nHope this helps!",
			want: "Result.",
		},
		{
			name: "FillerFeelFree",
			in:   "All good.\n\nFeel free to ask if you have questions.",
			want: "All good.",
		},

		// Mid-document filler survives
		{
			name: "MidDocFillerSurvives",
			in:   "First part.\n\nLet me know if you want more.\n\nSecond part.",
			want: "First part.\n\nLet me know if you want more.\n\nSecond part.",
		},

		// No match returns input
		{
			name: "NoMatch",
			in:   "Plain text with no URLs.",
			want: "Plain text with no URLs.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, want := rewriteAssistant(tt.in), tt.want; got != want {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}

func TestChatRewritesReply(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const (
			raw  = "See https://github.com/golang/go/issues/999 for context.\n\nLet me know if you need more!"
			want = "See https://go.dev/issue/999 for context."
		)

		provider := &fakeProvider{responses: []*llm.Response{{
			Text:       raw,
			Message:    assistantMsg(raw),
			StopReason: llm.StopEndTurn,
		}}}
		a := newTestAgent(t, scriptHandler{complete: provider.respond}, nil)

		got, err := a.Chat(t.Context(), "hi")
		if err != nil {
			t.Fatalf("Chat: %v", err)
		}
		if got.Text != want {
			t.Errorf("reply:\ngot  %q\nwant %q", got.Text, want)
		}

		synctest.Wait()
		var found bool
		for _, msg := range a.history {
			if msg.Role == llm.RoleAssistant && strings.Contains(msg.Text, "go.dev/issue/999") {
				found = true
				break
			}
		}
		if !found {
			t.Error("rewritten text not found in history")
		}
	})
}
