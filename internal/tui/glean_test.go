package tui

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
)

func TestGleanFeedbackAndPresentation(t *testing.T) {
	failed := errors.New("request failed")
	for _, tt := range []struct {
		name        string
		file        bool
		gleanErr    error
		feedbackErr error
	}{
		{name: "Filed", file: true},
		{name: "NotFiled"},
		{
			name:        "FeedbackFailed",
			file:        true,
			feedbackErr: failed,
		},
		{
			name:     "GleanFailed",
			file:     true,
			gleanErr: failed,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var submitted []string
				m := newOwnedTestModel(t, nil, nil, "session", "", Params{Feedback: func(_ context.Context, text string) (string, error) {
					submitted = append(submitted, text)
					return "", tt.feedbackErr
				}})
				m.glean = func(context.Context, string) (string, bool, error) {
					return "finding", tt.file, tt.gleanErr
				}
				m, cmd, _ := m.reduceSubmission(submission{source: submitTerminal, text: "/glean question"})
				for _, msg := range collectMsgs(t, cmd) {
					m, _ = updateModel(m, msg)
				}
				var want []string
				text := "finding"
				if tt.gleanErr != nil {
					text = "glean: request failed; try again"
				} else if tt.file {
					want = []string{"[AGENT] finding"}
					if tt.feedbackErr != nil {
						text += "\n\nFeedback: request failed"
					} else {
						text += "\n\nFeedback submitted."
					}
				}
				if !slices.Equal(submitted, want) {
					t.Errorf("feedback = %v, want %v", submitted, want)
				}
				if got := m.live().Text; got != text {
					t.Errorf("popup = %q, want %q", got, text)
				}
			})
		})
	}
}
