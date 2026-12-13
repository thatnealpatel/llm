package tui

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"patel.codes/llm/internal/agent"
)

func TestSystemPickerMenu(t *testing.T) {
	writeTestSystemProfiles(t, "review.md", "debug.v2.md", "default.md")
	for _, tt := range []struct {
		name    string
		profile string
		rows    string
	}{
		{name: "Unset", rows: "> default  (current)\n  socratic\n  dogfood\n  debug.v2\n  default (file)\n  review"},
		{
			name:    "Default",
			profile: "default",
			rows:    "> default  (current)\n  socratic\n  dogfood\n  debug.v2\n  default (file)\n  review",
		},
		{
			name:    "Custom",
			profile: "review.md",
			rows:    "  default\n  socratic\n  dogfood\n  debug.v2\n  default (file)\n> review  (current)",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := newTestModel(t)
			m.runtimeStatus.SystemProfile = tt.profile
			openTestSystemPicker(t, &m)
			if got, want := ansi.Strip(m.picker.view()), "system — ↑/↓ to choose, enter to switch, esc to cancel\n"+tt.rows; got != want {
				t.Errorf("menu = %q, want %q", got, want)
			}
		})
	}
}

func writeTestSystemProfiles(t *testing.T, names ...string) string {
	t.Helper()
	dir := testSystemProfileDir(t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create profiles directory: %v", err)
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("Test guidance."), 0o600); err != nil {
			t.Fatalf("write profile %s: %v", name, err)
		}
	}
	return dir
}

func testSystemProfileDir(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	return filepath.Join(home, ".config", "yah", "sys")
}

func openTestSystemPicker(t *testing.T, m *model) {
	t.Helper()
	m.handleSlash("/system")
	if m.overlay != overlayPicker || m.picker == nil {
		t.Fatalf("menu not opened: %v", *m.scrollback)
	}
}

func TestSystemPickerSelectUsesAgentOwner(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	writeTestSystemProfiles(t, "review.md")
	a := newTestAgent(t, &agent.Params{})
	m := newOwnedTestModel(t, a, nil, "", "", Params{})
	m.width = 80
	for _, tt := range []struct {
		row     int
		profile string
	}{
		{row: 2, profile: "dogfood"},
		{row: 3, profile: "review.md"},
		{row: 0, profile: "default"},
	} {
		openTestSystemPicker(t, &m)
		msg := requireSystemPickerResult(t, selectPickerRow(&m, tt.row))
		if msg.Err != nil {
			t.Fatalf("apply %q: %v", tt.profile, msg.Err)
		}
		m, _ = updateModel(m, msg)
		checkSystemPickerStatus(t, m, tt.profile)
		tokens := m.runtimeStatus.SystemPromptTokens
		m.openSystemPromptEditor()
		data, err := os.ReadFile(m.promptEditPath)
		if err != nil {
			t.Fatal(err)
		}
		owner := mustRuntimeStatus(t, a)
		if string(data) != owner.SystemPrompt {
			t.Errorf("editor did not open the active %q prompt", tt.profile)
		}
		if want := owner.SystemPromptTokens; tokens != want || tokens <= 0 {
			t.Errorf("selected prompt tokens = %d, want %d", tokens, want)
		}
		if got, want := strings.Join(*m.scrollback, "\n"), fmt.Sprintf("system prompt updated (%d tokens)", m.runtimeStatus.SystemPromptTokens); !strings.Contains(got, want) {
			t.Errorf("scrollback = %q, want %q", got, want)
		}
		if got, want := owner.SystemProfile, tt.profile; got != want {
			t.Errorf("owner profile = %q, want %q", got, want)
		}
	}
}

func requireSystemPickerResult(t *testing.T, cmd tea.Cmd) agent.SystemProfileResult {
	t.Helper()
	if cmd == nil {
		t.Fatalf("command = nil, want apply command")
	}
	msg := cmd()
	result, ok := msg.(agent.SystemProfileResult)
	if !ok {
		t.Fatalf("message = %T, want agent.SystemProfileResult", msg)
	}
	return result
}

func checkSystemPickerStatus(t *testing.T, m model, profile string) {
	t.Helper()
	bar := ansi.Strip(m.statusBar())
	indicator := " (review)"
	if got, want := strings.Contains(bar, indicator), profile == "review.md"; got != want {
		t.Errorf("status = %q, want presence of %q = %t", bar, indicator, want)
	}
	if strings.Contains(bar, " (default)") {
		t.Errorf("status = %q, want no default indicator", bar)
	}
}

func TestSystemPickerListError(t *testing.T) {
	dir := testSystemProfileDir(t)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatalf("create config directory: %v", err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatalf("block profile directory: %v", err)
	}
	m := newTestModel(t)
	m.width = 80
	m.handleSlash("/system")
	if got, want := m.overlay, overlayNone; got != want {
		t.Errorf("overlay = %d, want %d", got, want)
	}
	if got := strings.Join(*m.scrollback, "\n"); !strings.Contains(got, "system: list profiles:") {
		t.Errorf("scrollback = %q, want list failure", got)
	}
}

func TestSystemPickerApplyError(t *testing.T) {
	dir := writeTestSystemProfiles(t, "review.md")
	a := newTestAgent(t, &agent.Params{})
	m := newOwnedTestModel(t, a, nil, "", "", Params{})
	m.width = 80
	openTestSystemPicker(t, &m)
	if err := os.Remove(filepath.Join(dir, "review.md")); err != nil {
		t.Fatalf("remove listed profile: %v", err)
	}
	msg := requireSystemPickerResult(t, selectPickerRow(&m, 3))
	if !errors.Is(msg.Err, fs.ErrNotExist) {
		t.Errorf("apply error = %v, want %v", msg.Err, fs.ErrNotExist)
	}
	m, _ = updateModel(m, msg)
	if got := strings.Join(*m.scrollback, "\n"); !strings.Contains(got, "system: ") || strings.Contains(got, "system prompt updated") {
		t.Errorf("scrollback = %q, want apply failure without confirmation", got)
	}
	if got, want := cmp.Or(m.runtimeStatus.SystemProfile, "default"), "default"; got != want {
		t.Errorf("display profile = %q, want %q", got, want)
	}
	checkSystemPickerStatus(t, m, "default")
	openTestSystemPicker(t, &m)
	if got, want := m.picker.current, 0; got != want {
		t.Errorf("current row = %d, want %d", got, want)
	}
}

func TestSystemPickerRejectsArgumentsAndBusyWork(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, tt := range []struct {
		name string
		text string
		busy bool
		want string
	}{
		{
			name: "Argument",
			text: "/system\ton",
			want: "usage: /system",
		},
		{
			name: "Busy",
			text: "/system",
			busy: true,
			want: "system: finish current work before changing",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := newTestModel(t)
			m.busy = tt.busy
			next, _, result := m.reduceSubmission(submission{source: submitTerminal, text: tt.text})
			if got, want := result, SubmitCommand; got != want {
				t.Errorf("submission kind = %v, want %v", got, want)
			}
			if got, want := next.overlay, overlayNone; got != want {
				t.Errorf("overlay = %d, want %d", got, want)
			}
			if got := strings.Join(*next.scrollback, "\n"); !strings.Contains(got, tt.want) {
				t.Errorf("scrollback = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSystemPickerRechecksIdleOnSelection(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	m := newTestModel(t)
	openTestSystemPicker(t, &m)
	m.busy = true
	selectPickerRow(&m, 1)
	if got := strings.Join(*m.scrollback, "\n"); !strings.Contains(got, "system: finish current work before changing") {
		t.Errorf("scrollback = %q, want busy rejection", got)
	}
	if got, want := m.overlay, overlayNone; got != want {
		t.Errorf("overlay = %d, want %d", got, want)
	}
}
