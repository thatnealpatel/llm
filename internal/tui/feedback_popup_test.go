package tui

import (
	"context"
	"errors"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

func TestFeedbackSlashAvailabilityAndBusyAdmission(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "session", "", Params{Feedback: func(context.Context, string) (string, error) { return "", nil }})
	m.busy = true
	next, _, result := m.reduceSubmission(submission{source: submitTerminal, text: "/feedback"})
	if got, want := result, SubmitCommand; got != want {
		t.Errorf("busy submission = %v, want %v", got, want)
	}
	if got, want := next.overlay, overlayFeedback; got != want {
		t.Errorf("busy feedback overlay = %v, want %v", got, want)
	}
}

func TestFeedbackSubmitTrimsAndReportsStatus(t *testing.T) {
	var submitted string
	m := newOwnedTestModel(t, nil, nil, "session", "", Params{Feedback: func(_ context.Context, text string) (string, error) {
		submitted = text
		return "https://archive.example/session.tar.gz", nil
	}})
	m.enterFeedback()
	m.feedbackInput.SetValue("  feedback text\n ")
	m, cmd := updateModel(m, tea.KeyMsg{Type: tea.KeyEnter})
	if got, want := m.overlay, overlayNone; got != want {
		t.Errorf("feedback overlay = %v, want %v", got, want)
	}
	if cmd == nil {
		t.Fatal("submit command = nil, want feedback operation")
	}
	msg := cmd()
	if got, want := submitted, "This feedback was produced by a human.\nfeedback text"; got != want {
		t.Errorf("submitted text = %q, want %q", got, want)
	}
	m, _ = updateModel(m, msg)
	status, ok := (*m.scrollbackBlocks)[len(*m.scrollbackBlocks)-1].(hintBlock)
	if !ok {
		t.Fatalf("success block = %T, want hintBlock", (*m.scrollbackBlocks)[len(*m.scrollbackBlocks)-1])
	}
	if got, want := status.text, "feedback: submitted"; got != want {
		t.Errorf("success status = %q, want %q", got, want)
	}
}

func TestFeedbackCancelEmptyAndErrorStatus(t *testing.T) {
	called := false
	m := newOwnedTestModel(t, nil, nil, "session", "", Params{Feedback: func(context.Context, string) (string, error) {
		called = true
		return "", errors.New("offline")
	}})
	m.enterFeedback()
	m.feedbackInput.SetValue("draft")
	m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyEsc})
	if got, want := m.overlay, overlayNone; got != want {
		t.Errorf("cancel overlay = %v, want %v", got, want)
	}
	if called {
		t.Errorf("cancel invoked callback = %t, want false", called)
	}

	m.enterFeedback()
	m.feedbackInput.SetValue(" \n\t ")
	m, cmd := updateModel(m, tea.KeyMsg{Type: tea.KeyEnter})
	if got, want := m.overlay, overlayNone; got != want {
		t.Errorf("empty submit overlay = %v, want %v", got, want)
	}
	if cmd != nil {
		t.Errorf("empty submit command = %v, want nil", cmd)
	}
	if called {
		t.Errorf("empty submit invoked callback = %t, want false", called)
	}

	m, _ = updateModel(m, feedbackSentMsg{err: errors.New("offline")})
	status, ok := (*m.scrollbackBlocks)[len(*m.scrollbackBlocks)-1].(errorBlock)
	if !ok {
		t.Fatalf("error block = %T, want errorBlock", (*m.scrollbackBlocks)[len(*m.scrollbackBlocks)-1])
	}
	if got, want := status.msg, "feedback: offline"; got != want {
		t.Errorf("error status = %q, want %q", got, want)
	}
}

func TestFeedbackTextareaNewline(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "session", "", Params{Feedback: func(context.Context, string) (string, error) { return "", nil }})
	m.enterFeedback()
	m, _ = updateModel(m, tea.KeyMsg{Type: tea.KeyCtrlJ})
	if got, want := m.feedbackInput.Value(), "\n"; got != want {
		t.Errorf("ctrl+j feedback text = %q, want %q", got, want)
	}
}
