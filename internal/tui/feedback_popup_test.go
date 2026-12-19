package tui

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"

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

func TestFeedbackDraftSurvivesWatcherChat(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "session", "", Params{})
	m.enterFeedback()
	m.feedbackInput.SetValue("unsent draft")
	announcement := submission{source: submitBrowser, text: "MAINTAINER left comments for you to address on CL 1"}
	for _, want := range []SubmitKind{SubmitAccepted, SubmitQueued} {
		next, _, got := m.reduceSubmission(announcement)
		if got != want {
			t.Fatalf("announcement admission = %v, want %v", got, want)
		}
		if next.overlay != overlayFeedback || next.feedbackInput.Value() != "unsent draft" {
			t.Fatal("announcement disturbed feedback draft")
		}
		m = next
	}
}

func TestFeedbackRequiresExplicitSubmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var submitted []string
		s := newSession(nil, "session", "", Params{
			Headless: true,
			Prefill:  "/feedback",
			Feedback: func(_ context.Context, text string) (string, error) {
				submitted = append(submitted, text)
				return "", nil
			},
		}, tea.WithoutSignalHandler())
		run := make(chan error, 1)
		go func() {
			_, err := s.Run(t.Context())
			run <- err
		}()
		defer func() {
			s.Terminate()
			if err := <-run; err != nil {
				t.Errorf("session run error = %v, want nil", err)
			}
		}()
		synctest.Wait()
		s.program.Send(tea.KeyMsg{Type: tea.KeyEnter})
		s.program.Send(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("unsent draft")})
		synctest.Wait()
		if got, want := s.Live().Overlay, "feedback"; got != want {
			t.Fatalf("open overlay = %q, want %q", got, want)
		}

		if got := s.Submit(t.Context(), "/feedback"); got != SubmitModalBusy {
			t.Errorf("reopen over draft = %v, want SubmitModalBusy", got)
		}
		synctest.Wait()
		if len(submitted) != 0 {
			t.Errorf("feedback submitted before Enter = %q, want none", submitted)
		}
		if got, want := s.Live().Overlay, "feedback"; got != want {
			t.Fatalf("overlay after command = %q, want %q", got, want)
		}

		s.program.Send(tea.KeyMsg{Type: tea.KeyEnter})
		synctest.Wait()
		const want = "This feedback was produced by a human.\nunsent draft"
		if len(submitted) != 1 || submitted[0] != want {
			t.Errorf("feedback submitted after Enter = %q, want [%q]", submitted, want)
		}

		if got, want := s.SubmitFeedback(t.Context(), "late feedback"), SubmitModalBusy; got != want {
			t.Errorf("closed form feedback admission = %v, want %v", got, want)
		}
		if got, want := s.Submit(t.Context(), "/feedback"), SubmitCommand; got != want {
			t.Fatalf("reopen feedback = %v, want %v", got, want)
		}
		if got, want := s.SubmitFeedback(t.Context(), "browser feedback"), SubmitCommand; got != want {
			t.Errorf("browser feedback admission = %v, want %v", got, want)
		}
		synctest.Wait()
		if got, want := submitted, []string{want, "This feedback was produced by a human.\nbrowser feedback"}; !slices.Equal(got, want) {
			t.Errorf("feedback submissions = %q, want %q", got, want)
		}
	})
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
