package claude

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func runHook(t *testing.T, event string) map[string]any {
	t.Helper()
	var stdout strings.Builder
	if err := Hook(strings.NewReader(`{"hook_event_name":"`+event+`","session_id":"s"}`), &stdout, nil); err != nil {
		t.Fatalf("%s hook: %v", event, err)
	}
	if stdout.Len() == 0 {
		return nil
	}
	var output map[string]any
	if err := json.Unmarshal([]byte(stdout.String()), &output); err != nil {
		t.Fatalf("%s hook output %q: %v", event, stdout.String(), err)
	}
	return output
}

func TestInbox(t *testing.T) {
	path := filepath.Join(t.TempDir(), "claude", "session.inbox")
	t.Setenv(InboxEnv, path)
	if err := OpenInbox(path); err != nil {
		t.Fatalf("open inbox: %v", err)
	}
	if output := runHook(t, "PostToolUse"); output != nil {
		t.Errorf("empty PostToolUse output = %v, want none", output)
	}
	var recorded []string
	for _, text := range []string{"first\nline", "second"} {
		if err := Send(path, text, func() error { recorded = append(recorded, text); return nil }); err != nil {
			t.Fatalf("send %q: %v", text, err)
		}
	}
	if got, want := recorded, []string{"first\nline", "second"}; !slices.Equal(got, want) {
		t.Errorf("recorded = %q, want %q", got, want)
	}
	recordErr := errors.New("journal failed")
	if err := Send(path, "unrecorded", func() error { return recordErr }); !errors.Is(err, recordErr) {
		t.Errorf("unrecorded send error = %v, want %v", err, recordErr)
	}
	output := runHook(t, "PostToolUse")
	if got, want := output["hookSpecificOutput"], any(map[string]any{"hookEventName": "PostToolUse", "additionalContext": "first\nline\n\nsecond"}); !jsonEqual(got, want) {
		t.Errorf("PostToolUse output = %v, want %v", got, want)
	}
	if output := runHook(t, "Stop"); output != nil {
		t.Errorf("drained Stop output = %v, want none", output)
	}
	if err := Send(path, "late", func() error { return nil }); err != nil {
		t.Fatalf("send late: %v", err)
	}
	if got, want := runHook(t, "Stop"), map[string]any{"decision": "block", "reason": "late"}; !jsonEqual(got, want) {
		t.Errorf("Stop output = %v, want %v", got, want)
	}
	if err := Send(path, "undelivered", func() error { return nil }); err != nil {
		t.Fatalf("send undelivered: %v", err)
	}
	if n, err := CloseInbox(path); err != nil || n != 1 {
		t.Errorf("close = (%d, %v), want (1, nil)", n, err)
	}
	called := false
	if err := Send(path, "closed", func() error { called = true; return nil }); !errors.Is(err, ErrInboxClosed) || called {
		t.Errorf("closed send = (%v, recorded %t), want (%v, false)", err, called, ErrInboxClosed)
	}
	if output := runHook(t, "Stop"); output != nil {
		t.Errorf("closed Stop output = %v, want none", output)
	}
	if err := Hook(strings.NewReader(`{"hook_event_name":"SessionEnd"}`), &strings.Builder{}, nil); err == nil {
		t.Error("SessionEnd succeeded without a handler")
	}
	if err := Hook(strings.NewReader(`{"hook_event_name":"PreToolUse"}`), &strings.Builder{}, nil); err == nil {
		t.Error("PreToolUse hook succeeded, want unsupported event")
	}
}

func jsonEqual(a, b any) bool {
	x, errX := json.Marshal(a, json.Deterministic(true))
	y, errY := json.Marshal(b, json.Deterministic(true))
	return errX == nil && errY == nil && string(x) == string(y)
}

func TestReviewCommandInbox(t *testing.T) {
	t.Setenv(InboxEnv, "inherited")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, inbox := range []string{"", "/tmp/review's.inbox"} {
		cmd, metadata := workerCommand(t.Context(), Input{Inbox: inbox}, "", func(_ context.Context, name string, args ...string) *exec.Cmd {
			return &exec.Cmd{Path: name, Args: append([]string{name}, args...)}
		})
		var settings struct {
			Hooks map[string][]hookMatcher `json:"hooks"`
		}
		index := slices.Index(metadata.Args, "--settings")
		if err := json.Unmarshal([]byte(metadata.Args[index+1]), &settings); err != nil {
			t.Fatalf("settings: %v", err)
		}
		var env []string
		for _, entry := range cmd.Env {
			if strings.HasPrefix(entry, InboxEnv+"=") {
				env = append(env, entry)
			}
		}
		if inbox == "" {
			if settings.Hooks != nil || env != nil {
				t.Errorf("no inbox: hooks = %v, env = %q, want none", settings.Hooks, env)
			}
			continue
		}
		command := shellQuote(executable) + " " + HookCommand
		for _, event := range []string{"PostToolUse", "Stop"} {
			if got := settings.Hooks[event]; len(got) != 1 || len(got[0].Hooks) != 1 || got[0].Hooks[0].Command != command {
				t.Errorf("%s hooks = %+v, want command %q", event, got, command)
			}
		}
		if got, want := env, []string{InboxEnv + "=" + inbox}; !slices.Equal(got, want) {
			t.Errorf("inbox env = %q, want %q", got, want)
		}
	}
	if got, want := shellQuote("/a b/it's"), `'/a b/it'\''s'`; got != want {
		t.Errorf("shellQuote = %s, want %s", got, want)
	}
}
