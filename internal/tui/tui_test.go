package tui

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/proxy"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/supermarket"
	"patel.codes/llm/internal/tools"
	"patel.codes/llm/internal/yetwork"
)

func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "yah-tui-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create test home: %v\n", err)
		os.Exit(1)
	}
	if err := os.Setenv("HOME", home); err != nil {
		fmt.Fprintf(os.Stderr, "set test home: %v\n", err)
		os.Exit(1)
	}
	if err := security.InitializePaths(); err != nil {
		fmt.Fprintf(os.Stderr, "initialize test paths: %v\n", err)
		os.Exit(1)
	}
	security.SetSession("tui-test")

	// Initialize process-wide signal
	// machinery outside any synctest bubble.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGCONT)
	signal.Stop(signals)

	code := m.Run()
	if err := os.RemoveAll(home); err != nil && code == 0 {
		fmt.Fprintf(os.Stderr, "remove test home: %v\n", err)
		code = 1
	}
	os.Exit(code)
}

func stubCatalog() *llm.Catalog {
	efforts := []llm.Effort{llm.EffortNone, llm.EffortMinimal, llm.EffortLow, llm.EffortMedium, llm.EffortHigh, llm.EffortXHigh, llm.EffortMax}
	caps := map[string]llm.Caps{
		"test-model":          {},
		"gpt-6.1-sol":         {Supported: efforts},
		"qwen3-235b-thinking": {Supported: efforts},
	}
	for _, model := range llm.Models {
		if _, ok := caps[model.ModelID]; !ok {
			caps[model.ModelID] = llm.Caps{}
		}
	}
	return llm.NewFrozenCatalog(caps)
}

func testRuntime(model *llm.Model) *store.Runtime {
	configured := llm.Model{
		URI:             "http://127.0.0.1:1",
		Backend:         llm.OpenCode,
		ModelID:         "test-model",
		MaxOutputTokens: 1024,
		ContextWindow:   8192,
		Temperature:     0.7,
	}
	if model != nil {
		configured = *model
		if configured.URI == "" {
			configured.URI = "http://127.0.0.1:1"
		}
		if configured.ModelID == "" {
			configured.ModelID = "test-model"
		}
		if configured.MaxOutputTokens == 0 {
			configured.MaxOutputTokens = 1024
		}
		if configured.ContextWindow == 0 {
			configured.ContextWindow = 8192
		}
	}
	return &store.Runtime{Inference: store.InferenceSettings{Model: configured, SystemPrompt: "test system prompt"}}
}

func newTestModelRegistry(t *testing.T) *llm.Registry {
	t.Helper()
	models, err := llm.NewRegistry("http://model")
	if err != nil {
		t.Fatalf("llm.NewRegistry: %v", err)
	}
	return models
}

func lookupBoundTestModel(t *testing.T, id string) *llm.Model {
	t.Helper()
	model, err := newTestModelRegistry(t).Lookup(id)
	if err != nil {
		t.Fatalf("Lookup(%q): %v", id, err)
	}
	return model
}

func newTestAgent(t *testing.T, params *agent.Params) *agent.Agent {
	t.Helper()
	if params.Settings == nil {
		params.Settings = testRuntime(nil)
	}
	if params.Catalog == nil {
		params.Catalog = stubCatalog()
	}
	a, err := agent.New(t.Context(), params)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- a.Run(t.Context()) }()
	t.Cleanup(func() {
		if err := shutdownTestAgent(context.WithoutCancel(t.Context()), a); err != nil {
			t.Errorf("agent shutdown: %v", err)
		}
		<-done
	})
	return a
}

func mustRuntimeStatus(t *testing.T, a *agent.Agent) agent.RuntimeStatus {
	t.Helper()
	status, err := requestRuntimeStatus(t.Context(), a)
	if err != nil {
		t.Fatalf("runtime status: %v", err)
	}
	return status
}

func shutdownTestAgent(ctx context.Context, a *agent.Agent) error {
	request := &agent.ShutdownRequest{
		Cancel:   true,
		Cause:    agent.ErrClosed,
		Response: make(chan error, 1),
	}
	if err := a.Ask(ctx, request); err != nil {
		select {
		case <-a.Done():
			return nil
		default:
			return err
		}
	}
	return <-request.Response
}

func requestBusPending(ctx context.Context, a *agent.Agent) (int, error) {
	request := &agent.PendingInputRequest{Response: make(chan agent.PendingInput, 1)}
	if err := a.Ask(ctx, request); err != nil {
		return 0, err
	}
	return (<-request.Response).Count, nil
}

func mustBusPending(t *testing.T, a *agent.Agent) int {
	t.Helper()
	pending, err := requestBusPending(t.Context(), a)
	if err != nil {
		t.Fatalf("bus pending: %v", err)
	}
	return pending
}

func newInferenceAgent(t *testing.T, handler http.Handler, params *agent.Params) *agent.Agent {
	t.Helper()
	server := httptest.NewTestServer(t, handler)
	t.Cleanup(server.CloseClientConnections)
	client := server.Client()
	params.Settings = testRuntime(nil)
	params.Settings.Inference.Model.URI = "http://inference.test"
	params.HTTPClient = client
	return newTestAgent(t, params)
}

func writeTestCompletion(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":%q}}]}\n\n", text)
	fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func answerHandler(w http.ResponseWriter, _ *http.Request) {
	writeTestCompletion(w, "ok")
}

func TestInputHasPermanentPrompt(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "", "", Params{})
	m.input.SetWidth(20)

	if got := m.input.FocusedStyle.Prompt.GetForeground(); got != fgPrimary {
		t.Errorf("prompt foreground = %v, want %v", got, fgPrimary)
	}
	if got, want := ansi.Strip(m.input.View()), ">  "; !strings.HasPrefix(got, want) {
		t.Errorf("input view = %q, want prefix %q", got, want)
	}
	m.input, _ = m.input.Update(tea.KeyMsg{Type: tea.KeyBackspace})
	if got, want := ansi.Strip(m.input.View()), ">  "; !strings.HasPrefix(got, want) {
		t.Errorf("input view after backspace = %q, want prefix %q", got, want)
	}
	if got := m.input.Value(); got != "" {
		t.Errorf("input value = %q, want prompt excluded from editable value", got)
	}

	m.input.SetValue("first\nsecond")
	m.input.SetHeight(2)
	lines := strings.Split(ansi.Strip(m.input.View()), "\n")
	if got, want := lines[0], ">  first"; !strings.HasPrefix(got, want) {
		t.Errorf("first input line = %q, want prefix %q", got, want)
	}
	if got, want := lines[1], "   second"; !strings.HasPrefix(got, want) {
		t.Errorf("second input line = %q, want prefix %q", got, want)
	}
}

func TestHumanRate(t *testing.T) {
	tests := []struct {
		r    float64
		want string
	}{
		{0.5, "0.5 tok/s"},
		{4.2, "4.2 tok/s"},
		{9.94, "9.9 tok/s"},
		{10, "10 tok/s"},
		{41.6, "42 tok/s"},
		{128, "128 tok/s"},
	}
	for _, tt := range tests {
		if got := humanRate(tt.r); got != tt.want {
			t.Errorf("humanRate(%v) = %q, want %q", tt.r, got, tt.want)
		}
	}
}

func TestShortDuration(t *testing.T) {
	tests := []struct {
		d    time.Duration
		want string
	}{
		{0, "0s"},
		{999 * time.Millisecond, "0s"},
		{time.Second, "1s"},
		{59 * time.Second, "59s"},
		{60 * time.Second, "1m0s"},
		{95 * time.Second, "1m35s"},
	}
	for _, tt := range tests {
		if got := shortDuration(tt.d); got != tt.want {
			t.Errorf("shortDuration(%v) = %q, want %q", tt.d, got, tt.want)
		}
	}
}

func TestHumanCount(t *testing.T) {
	tests := []struct {
		n    int
		want string
	}{
		{0, "0"},
		{500, "500"},
		{999, "999"},
		{1000, "1.0k"},
		{2800, "2.8k"},
		{30000, "30k"},
		{37000, "37k"},
		{999000, "999k"},
		{1_000_000, "1.0m"},
		{2_850_000, "2.9m"},
		{9_999_999, "10.0m"},
		{10_000_000, "10m"},
		{28_517_000, "28m"},
		{100_000_000, "100m"},
		{999_000_000, "999m"},
		{999_950_000, "999m"},
		{1_000_000_000, "1.0b"},
		{1_123_000_000, "1.1b"},
	}
	for _, tt := range tests {
		if got, want := humanCount(tt.n), tt.want; got != want {
			t.Errorf("humanCount(%d) = %q, want %q", tt.n, got, want)
		}
	}
}

func TestRenderFast(t *testing.T) {
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(termenv.Ascii) })
	for _, tc := range []struct {
		name string
		mode llm.SpeedMode
		want string
	}{
		{"Standard", llm.Standard, ""},
		{"Fast", llm.Fast, styleFast.Render("fast")},
		{"UltraFast", llm.UltraFast, styleFast.Render("ultrafast")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := renderFast(tc.mode, false), tc.want; got != want {
				t.Errorf("fast status = %q, want %q", got, want)
			}
			want := strings.ReplaceAll(tc.want, "fast", "fast*")
			if got := renderFast(tc.mode, true); got != want {
				t.Errorf("recursive fast status = %q, want %q", got, want)
			}
		})
	}
	if !styleFast.GetBold() {
		t.Errorf("styleFast bold = false, want true")
	}
	if got, want := styleFast.GetForeground(), fgPrimary; got != want {
		t.Errorf("styleFast foreground = %v, want %v", got, want)
	}
}

func TestConfigurationAdmissionFollowsEditorOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, handler := newBlockedOwnedModel(t, nil, "session")
		m, turn := startBlockedTurn(t, m, handler)

		next, promptA := m.applySystemPromptEdit([]byte("prompt A"))
		m = *next.(*model)
		next, promptB := m.applySystemPromptEdit([]byte("prompt B"))
		m = *next.(*model)

		promptAResult := make(chan tea.Msg, 1)
		promptBResult := make(chan tea.Msg, 1)
		go func() { promptBResult <- promptB() }()
		synctest.Wait()
		go func() { promptAResult <- promptA() }()

		if msg := (<-promptAResult).(systemPromptSetMsg); !errors.Is(msg.err, agent.ErrConfigurationSuperseded) {
			t.Errorf("older prompt error = %v, want %v", msg.err, agent.ErrConfigurationSuperseded)
		}
		synctest.Wait()
		select {
		case msg := <-promptBResult:
			t.Errorf("newest prompt completed before turn boundary: %v", msg)
		default:
		}

		handler.unblock()
		<-turn
		if msg := (<-promptBResult).(systemPromptSetMsg); msg.err != nil {
			t.Errorf("newest prompt error = %v, want nil", msg.err)
		}
		if got, want := mustRuntimeStatus(t, m.agent).SystemPrompt, "prompt B"; got != want {
			t.Errorf("system prompt = %q, want %q", got, want)
		}
	})
}

func TestPendingConfigurationState(t *testing.T) {
	a := newTestAgent(t, &agent.Params{})
	m := newOwnedTestModel(t, a, nil, "", "", Params{})
	next, _ := m.applySystemPromptEdit([]byte("prompt A"))
	m = *next.(*model)
	promptA := m.promptPending.id
	next, _ = m.applySystemPromptEdit([]byte("prompt B"))
	m = *next.(*model)
	promptB := m.promptPending.id

	if got, want := ansi.Strip(m.pendingConfigurationView()), "<systemprompt"; got != want {
		t.Errorf("pending configuration = %q, want %q", got, want)
	}
	if cmd := m.openSystemPromptEditor(); cmd == nil {
		t.Fatalf("prompt reopen command = nil, want editor command")
	}
	if data, err := os.ReadFile(m.promptEditPath); err != nil || string(data) != "prompt B" {
		t.Errorf("reopened prompt = %q, %v; want %q, nil", data, err, "prompt B")
	}

	blocks := len(*m.scrollbackBlocks)
	updated, _ := m.Update(systemPromptSetMsg{generation: promptA, err: agent.ErrConfigurationSuperseded})
	m = updated.(model)
	if got, want := m.promptPending.text, "prompt B"; got != want {
		t.Errorf("pending draft = %q, want %q", got, want)
	}
	if got, want := len(*m.scrollbackBlocks), blocks; got != want {
		t.Errorf("scrollback blocks = %d, want %d", got, want)
	}

	status := m.runtimeStatus
	status.SystemPrompt = "prompt B"
	updated, _ = m.Update(systemPromptSetMsg{status: status, generation: promptB})
	m = updated.(model)
	if got := ansi.Strip(m.pendingConfigurationView()); got != "" {
		t.Errorf("pending configuration after settlement = %q, want empty", got)
	}
	updated, _ = m.Update(systemPromptSetMsg{generation: promptA})
	m = updated.(model)
	if got, want := m.runtimeStatus.SystemPrompt, "prompt B"; got != want {
		t.Errorf("active prompt = %q, want %q", got, want)
	}
}

func TestCtrlPEditsSystemPrompt(t *testing.T) {
	a := newTestAgent(t, &agent.Params{})
	m := newOwnedTestModel(t, a, nil, "", "", Params{})

	next, cmd := updateModel(m, tea.KeyMsg{Type: tea.KeyCtrlP})
	if cmd == nil {
		t.Fatalf("ctrl+p command = nil, want editor command")
	}
	if next.promptEditPath == "" {
		t.Fatalf("promptEditPath = %q, want temporary file", next.promptEditPath)
	}
	data, err := os.ReadFile(next.promptEditPath)
	if err != nil {
		t.Fatalf("read prompt buffer: %v", err)
	}
	if got, want := string(data), "test system prompt"; got != want {
		t.Errorf("prompt buffer = %q, want %q", got, want)
	}
	path := next.promptEditPath
	if err := os.WriteFile(path, []byte("modified\n\nfree-form"), 0o600); err != nil {
		t.Fatalf("modify prompt buffer: %v", err)
	}

	got := applySystemPromptEdit(t, next)
	if got.promptEditPath != "" {
		t.Errorf("promptEditPath = %q, want empty", got.promptEditPath)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("prompt temp file stat error = %v, want %v", err, os.ErrNotExist)
	}
	if got, want := got.runtimeStatus.SystemPrompt, "modified\n\nfree-form"; got != want {
		t.Errorf("visible system prompt = %q, want %q", got, want)
	}
	if got, want := mustRuntimeStatus(t, a).SystemPrompt, "modified\n\nfree-form"; got != want {
		t.Errorf("persisted system prompt = %q, want %q", got, want)
	}

	reopened, _ := updateModel(got, tea.KeyMsg{Type: tea.KeyCtrlP})
	data, err = os.ReadFile(reopened.promptEditPath)
	if err != nil {
		t.Fatalf("read reopened prompt buffer: %v", err)
	}
	if got, want := string(data), "modified\n\nfree-form"; got != want {
		t.Errorf("reopened prompt buffer = %q, want %q", got, want)
	}
	cleaned := applySystemPromptEdit(t, reopened)
	if got := cleaned.promptEditPath; got != "" {
		t.Errorf("promptEditPath after reopened finish = %q, want empty", got)
	}
}

func applySystemPromptEdit(t *testing.T, m model) model {
	t.Helper()
	next, cmd := m.Update(editorFinishedMsg{kind: editorSystemPrompt})
	var result systemPromptSetMsg
	found := false
	for _, msg := range collectMsgs(t, cmd) {
		if set, ok := msg.(systemPromptSetMsg); ok {
			result = set
			found = true
		}
	}
	if !found {
		t.Fatalf("system prompt edit command did not produce systemPromptSetMsg")
	}
	settled, cmd := next.Update(result)
	output := outputText(captureCommand(t, cmd))
	if want := fmt.Sprintf("system prompt updated (%d tokens)", result.status.SystemPromptTokens); !strings.Contains(output, want) {
		t.Errorf("confirmation = %q, want %q", output, want)
	}
	got, ok := settled.(model)
	if !ok {
		t.Fatalf("settled model = %T, want model", settled)
	}
	return got
}

func TestSystemPromptEditorAcceptsEmpty(t *testing.T) {
	a := newTestAgent(t, &agent.Params{})
	m := newOwnedTestModel(t, a, nil, "", "", Params{})
	path := filepath.Join(t.TempDir(), "prompt.md")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("write prompt buffer: %v", err)
	}
	m.promptEditPath = path

	next := applySystemPromptEdit(t, m)
	if got, want := next.runtimeStatus.SystemPrompt, ""; got != want {
		t.Errorf("visible system prompt = %q, want %q", got, want)
	}
	if got, want := mustRuntimeStatus(t, next.agent).SystemPrompt, ""; got != want {
		t.Errorf("persisted system prompt = %q, want %q", got, want)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("prompt temp file stat error = %v, want %v", err, os.ErrNotExist)
	}
}

func TestSystemPromptEditorReadFailureDoesNotEdit(t *testing.T) {
	a := newTestAgent(t, &agent.Params{})
	m := newTestModel(t)
	m.agent = a
	m.promptEditPath = filepath.Join(t.TempDir(), "missing.md")

	next, cmd := m.Update(editorFinishedMsg{kind: editorSystemPrompt})
	if cmd == nil {
		t.Errorf("finish command = nil, want read failure message")
	}
	if got, want := mustRuntimeStatus(t, next.(*model).agent).SystemPrompt, "test system prompt"; got != want {
		t.Errorf("system prompt = %q, want %q", got, want)
	}
}

func TestChatEditorReplacesBuffer(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "chat.md")
	if err := os.WriteFile(path, []byte("edited\nmulti\nline\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := newOwnedTestModel(t, nil, nil, "", "", Params{})
	m.input.SetWidth(40)
	m.input.SetValue("original")
	m.chatEditPath = path

	next, _ := m.Update(editorFinishedMsg{kind: editorChat})
	got := next.(*model)

	if got.chatEditPath != "" {
		t.Fatal("chatEditPath not cleared after finish")
	}
	if want := "edited\nmulti\nline"; got.input.Value() != want {
		t.Fatalf("input = %q; want %q", got.input.Value(), want)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("chat temp file still on disk after finish: %v", err)
	}
}

func TestChatEditorCancelKeepsBuffer(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "chat.md")
	if err := os.WriteFile(path, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := newOwnedTestModel(t, nil, nil, "", "", Params{})
	m.input.SetWidth(40)
	m.input.SetValue("original")
	m.chatEditPath = path

	next, _ := m.Update(editorFinishedMsg{kind: editorChat, err: errors.New("exit status 1")})
	got := next.(*model)

	if got.chatEditPath != "" {
		t.Fatal("chatEditPath not cleared after cancel")
	}
	if got.input.Value() != "original" {
		t.Fatalf("input = %q; want original buffer preserved", got.input.Value())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("chat temp file still on disk after cancel: %v", err)
	}
}

func TestEditorKindRouting(t *testing.T) {
	tests := []struct {
		name    string
		kind    editorKind
		setup   func(m *model, path string)
		wantHit string // substring in output indicating the correct handler ran
	}{
		{
			name: "chat",
			kind: editorChat,
			setup: func(m *model, path string) {
				os.WriteFile(path, []byte("original"), 0o644)
				m.chatEditPath = path
			},
			wantHit: "editor exited without saving",
		},
		{
			name:    "unknown",
			kind:    editorKind(99),
			setup:   func(m *model, path string) {},
			wantHit: "editor: unknown kind 99",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmp := t.TempDir()
			path := filepath.Join(tmp, "editor-file")

			v := newOwnedTestModel(t, nil, nil, "", "", Params{})
			m := &v
			m.input.SetWidth(40)
			m.height = 24
			tt.setup(m, path)

			_, cmd := m.Update(editorFinishedMsg{kind: tt.kind, err: errors.New("exit status 1")})
			output := captureCommand(t, cmd)
			if !strings.Contains(outputText(output), tt.wantHit) {
				t.Errorf("output = %q, want %q", output, tt.wantHit)
			}
		})
	}
}

type blockedTurnHandler struct {
	started     chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
	calls       atomic.Int32
}

func (h *blockedTurnHandler) unblock() {
	h.releaseOnce.Do(func() { close(h.release) })
}

func (h *blockedTurnHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.calls.Add(1) == 1 {
		close(h.started)
		select {
		case <-r.Context().Done():
			return
		case <-h.release:
		}
	}
	writeTestCompletion(w, "ok")
}

func newBlockedOwnedModel(t *testing.T, events *toolEventQueue, session string) (model, *blockedTurnHandler) {
	h := &blockedTurnHandler{started: make(chan struct{}), release: make(chan struct{})}
	if events == nil {
		events = newToolEventQueue()
	}
	a := newInferenceAgent(t, h, &agent.Params{Sink: (&EventSink{queue: events}).Publish})
	t.Cleanup(h.unblock)
	m := newOwnedTestModel(t, a, events, session, "", Params{})
	return m, h
}

func admissionFromCmd(t *testing.T, cmd tea.Cmd) turnAdmissionMsg {
	t.Helper()
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, child := range batch {
			if child == nil {
				continue
			}
			if admission, ok := child().(turnAdmissionMsg); ok {
				return admission
			}
		}
	}
	admission, ok := msg.(turnAdmissionMsg)
	if !ok {
		t.Fatalf("message type = %T, want turnAdmissionMsg", msg)
	}
	return admission
}

func turnResponseFromEvents(events *toolEventQueue) responseMsg {
	for {
		event, ok := events.nextOrDone(nil).(agent.TurnEvent)
		if !ok || event.Phase != agent.TurnFinished {
			continue
		}
		response := responseMsg{err: event.Err, turnID: event.TurnID}
		if event.Result != nil {
			response.text = event.Result.Text
			response.outcome = event.Result.Outcome
		}
		return response
	}
}

func startBlockedTurn(t *testing.T, m model, h *blockedTurnHandler) (model, <-chan responseMsg) {
	t.Helper()
	m.input.SetValue("original")
	next, cmd := m.submit()
	active := next.(model)
	if !active.busy {
		t.Fatal("submit did not start blocked turn")
	}
	active = foldChatStart(t, active, cmd)
	result := make(chan responseMsg, 1)
	go func() { result <- turnResponseFromEvents(active.events) }()
	<-h.started
	return active, result
}

func foldChatStart(t *testing.T, m model, cmd tea.Cmd) model {
	t.Helper()
	m, _ = updateModel(m, admissionFromCmd(t, cmd))
	return m
}

// queuedItems builds a pending queue with fixed timestamps.
func queuedItems(texts ...string) []queuedItem {
	items := make([]queuedItem, len(texts))
	for i, t := range texts {
		items[i] = queuedItem{
			source: submitTerminal,
			text:   t,
			at:     time.Date(2026, 6, 27, 18, 19, 0, 0, time.Local),
		}
	}
	return items
}

func startTestSessionLifecycle(t *testing.T, lifecycle *sessionState) {
	t.Helper()
	ctx, cancel := context.WithCancelCause(t.Context())
	go func() {
		var work sync.WaitGroup
		defer func() {
			cancel(errSessionClosed)
			work.Wait()
			lifecycle.stopWorking()
			select {
			case <-lifecycle.done:
			default:
				close(lifecycle.done)
			}
		}()
		for {
			select {
			case request := <-lifecycle.operations:
				work.Go(func() { request.result <- request.run(ctx) })
			case <-lifecycle.admission:
				return
			case <-lifecycle.done:
				return
			}
		}
	}()
	t.Cleanup(func() {
		lifecycle.closeAdmission()
		<-lifecycle.done
	})
}

func newTestSessionLifecycle(t *testing.T) *sessionState {
	t.Helper()
	lifecycle := newSessionLifecycle()
	startTestSessionLifecycle(t, &lifecycle)
	return &lifecycle
}

func TestSessionOperationAdmissionAndShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		handoff := make(chan InteractiveExit, 1)
		s := newSession(nil, "session", "", Params{
			OnInteractiveExit: func(exit InteractiveExit) { handoff <- exit },
		}, tea.WithInput(nil), tea.WithOutput(io.Discard), tea.WithoutRenderer(), tea.WithoutSignalHandler())
		runDone := make(chan error, 1)
		go func() {
			defer close(runDone)
			_, err := s.Run(t.Context())
			runDone <- err
		}()
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		operationDone := make(chan struct{})
		defer func() {
			unblock()
			s.Terminate()
			<-operationDone
			for range runDone {
			}
		}()
		synctest.Wait()

		started := make(chan struct{})
		canceled := make(chan struct{})
		cmd := s.lifecycle.command(func(ctx context.Context) tea.Msg {
			close(started)
			<-ctx.Done()
			close(canceled)
			<-release
			return nil
		})
		go func() {
			defer close(operationDone)
			cmd()
		}()
		synctest.Wait()
		select {
		case <-started:
		default:
			t.Fatal("operation did not start")
		}

		s.program.Send(tea.KeyMsg{Type: tea.KeyCtrlC})
		synctest.Wait()
		select {
		case got := <-handoff:
			if got != ExitEmergency {
				t.Errorf("exit handoff = %v, want %v", got, ExitEmergency)
			}
		default:
			t.Error("missing Ctrl-C handoff while operation is held")
		}
		select {
		case <-canceled:
		default:
			t.Error("operation not canceled before release")
		}
		select {
		case <-runDone:
			t.Error("Run returned while operation is held")
		default:
		}
		unblock()
		if err := <-runDone; err != nil {
			t.Errorf("Run() error = %v, want nil", err)
		}
		called := false
		if got := s.lifecycle.command(func(context.Context) tea.Msg { called = true; return true })(); got != nil {
			t.Errorf("closed operation result = %v, want nil", got)
		}
		if called {
			t.Errorf("closed operation executed = %t, want false", called)
		}
	})
}

type cancelBlockingTransport struct {
	started     chan struct{}
	canceled    chan struct{}
	release     chan struct{}
	finished    chan struct{}
	releaseOnce sync.Once
}

func (p *cancelBlockingTransport) unblock() {
	p.releaseOnce.Do(func() { close(p.release) })
}

func (p *cancelBlockingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	close(p.started)
	select {
	case <-r.Context().Done():
		close(p.canceled)
		<-p.release
		close(p.finished)
		return nil, context.Cause(r.Context())
	case <-p.release:
		close(p.finished)
		body := "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"}}]}\n\n" +
			"data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
			"data: [DONE]\n\n"
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	}
}

func TestSessionRunCancelsAdmittedTurnBeforeReducerDelivery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		transport := &cancelBlockingTransport{
			started:  make(chan struct{}),
			canceled: make(chan struct{}),
			release:  make(chan struct{}),
			finished: make(chan struct{}),
		}
		t.Cleanup(transport.unblock)
		finished := make(chan agent.TurnEvent, 2)
		a := newTestAgent(t, &agent.Params{
			HTTPClient: &http.Client{Transport: transport},
			Sink: func(event agent.Event) {
				if event.Kind == agent.EventTurn && event.Turn.Phase == agent.TurnFinished {
					finished <- event.Turn
				}
			},
		})
		s := newSession(a, "session", "", Params{Headless: true}, tea.WithoutSignalHandler())
		chat := s.initial
		s.initial.agent = nil
		runErr := make(chan error, 1)
		go func() {
			_, err := s.Run(t.Context())
			runErr <- err
		}()
		synctest.Wait()

		active := &agent.SubmitTurnRequest{
			Input:    []agent.BusMessage{{Role: llm.RoleUser, Content: "active turn"}},
			Response: make(chan agent.SubmitTurnResponse, 1),
			Done:     make(chan agent.TurnCompletion, 1),
		}
		if err := a.Ask(t.Context(), active); err != nil {
			t.Fatalf("submit active turn: %v", err)
		}
		activeAdmission := <-active.Response
		if activeAdmission.Err != nil {
			t.Fatalf("active admission: %v", activeAdmission.Err)
		}
		<-transport.started

		queuedAdmission := admissionFromCmd(t, chat.chatCommand(chatRequest{text: "queued turn"}))
		if queuedAdmission.err != nil {
			t.Fatalf("queued admission: %v", queuedAdmission.err)
		}
		if queuedAdmission.id == activeAdmission.ID {
			t.Fatalf("queued turn ID = %d, want ID distinct from active turn %d", queuedAdmission.id, activeAdmission.ID)
		}
		if got, want := agent.TurnID(s.lifecycle.currentTurn.Load()), queuedAdmission.id; got != want {
			t.Fatalf("shutdown turn ID = %d, want admitted queued turn %d", got, want)
		}

		s.Terminate()
		if err := <-runErr; err != nil {
			t.Errorf("Run() error = %v, want nil", err)
		}
		turn := <-finished
		if got, want := turn.TurnID, queuedAdmission.id; got != want {
			t.Errorf("canceled turn ID = %d, want queued turn %d", got, want)
		}
		if !errors.Is(turn.Err, context.Canceled) {
			t.Errorf("queued turn error = %v, want context.Canceled", turn.Err)
		}
		select {
		case <-transport.canceled:
			t.Errorf("active turn %d was canceled by session shutdown", activeAdmission.ID)
		default:
		}

		transport.unblock()
		<-transport.finished
		completion := <-active.Done
		if got, want := completion.ID, activeAdmission.ID; got != want {
			t.Errorf("active completion ID = %d, want %d", got, want)
		}
		select {
		case <-s.lifecycle.done:
		default:
			t.Errorf("session done after Run = false, want true")
		}
	})
}

func newTestSession(t *testing.T) *Session {
	t.Helper()
	s := &Session{lifecycle: newSessionLifecycle()}
	startTestSessionLifecycle(t, &s.lifecycle)
	return s
}

func isAdmissionClosed(s *Session) bool {
	select {
	case <-s.lifecycle.admission:
		return true
	default:
		return false
	}
}

func TestBrowserSubmissionIsolatesTerminalState(t *testing.T) {
	for _, tc := range []struct {
		name string
		busy bool
		want SubmitKind
	}{
		{name: "Idle", want: SubmitAccepted},
		{
			name: "Busy",
			busy: true,
			want: SubmitQueued,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newOwnedTestModel(t, nil, nil, "session", "", Params{})
			m.busy = tc.busy
			m.input.SetValue("terminal draft")
			m.input.CursorEnd()
			m.pastePending = []pastePayload{{marker: "marker", payload: "payload"}}
			m.history = []string{"older", "newer"}
			m.historyIdx = 1
			m.panelFocus = 2
			next, _, result := m.reduceSubmission(submission{source: submitBrowser, text: "browser message"})
			if got, want := result, tc.want; got != want {
				t.Errorf("result kind = %v, want %v", got, want)
			}
			if got, want := next.input.Value(), "terminal draft"; got != want {
				t.Errorf("input = %q, want %q", got, want)
			}
			if got, want := next.input.Cursor, m.input.Cursor; !reflect.DeepEqual(got, want) {
				t.Errorf("input cursor = %#v, want %#v", got, want)
			}
			if got, want := next.pastePending, m.pastePending; !reflect.DeepEqual(got, want) {
				t.Errorf("pastePending = %#v, want %#v", got, want)
			}
			if got, want := next.history, m.history; !slices.Equal(got, want) {
				t.Errorf("history = %v, want %v", got, want)
			}
			if got, want := next.historyIdx, m.historyIdx; got != want {
				t.Errorf("historyIdx = %d, want %d", got, want)
			}
			if got, want := next.overlay, m.overlay; got != want {
				t.Errorf("overlay = %v, want %v", got, want)
			}
			if got, want := next.panelFocus, m.panelFocus; got != want {
				t.Errorf("panelFocus = %d, want %d", got, want)
			}
			if tc.busy {
				if got, want := next.queuedMessageBytes, len("browser message"); got != want {
					t.Errorf("queued bytes = %d, want %d", got, want)
				}
			} else if got, want := next.busy, true; got != want {
				t.Errorf("busy = %t, want %t", got, want)
			}
		})
	}
}

func TestBrowserQueuedSubmissionCannotRestoreIntoTerminal(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "session", "", Params{})
	m.busy = true
	m.pastePending = []pastePayload{{marker: "browser message", payload: "terminal secret"}}
	m.history = []string{"terminal history"}

	next, _, result := m.reduceSubmission(submission{source: submitBrowser, text: "browser message"})
	if got, want := result, SubmitQueued; got != want {
		t.Errorf("result kind = %v, want %v", got, want)
	}
	if got, want := next.restoreQueued(), false; got != want {
		t.Errorf("restoreQueued() = %t, want %t", got, want)
	}
	if got, want := next.input.Value(), ""; got != want {
		t.Errorf("input = %q, want %q", got, want)
	}
	if got, want := next.queuedMessageBytes, len("browser message"); got != want {
		t.Errorf("queued bytes = %d, want %d", got, want)
	}
	if got, want := len(next.queuedMessages), 1; got != want {
		t.Errorf("queued message count = %d, want %d", got, want)
	}
	if got, want := next.pastePending, m.pastePending; !reflect.DeepEqual(got, want) {
		t.Errorf("pastePending = %#v, want %#v", got, want)
	}
	if got, want := next.history, m.history; !slices.Equal(got, want) {
		t.Errorf("history = %v, want %v", got, want)
	}
}

func TestRestoreQueuedSeparatesSubmissionSources(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "", "", Params{})
	m.queuedMessages = []queuedItem{
		{source: submitBrowser, text: "remote-1"},
		{source: submitTerminal, text: "local"},
		{source: submitBrowser, text: "remote-2"},
	}
	m.queuedMessageBytes = len("remote-1") + len("local") + len("remote-2")

	if got, want := m.restoreQueued(), true; got != want {
		t.Errorf("restoreQueued() = %t, want %t", got, want)
	}
	if got, want := m.input.Value(), "local"; got != want {
		t.Errorf("input = %q, want %q", got, want)
	}
	wantQueue := []queuedItem{
		{source: submitBrowser, text: "remote-1"},
		{source: submitBrowser, text: "remote-2"},
	}
	if got := m.queuedMessages; !reflect.DeepEqual(got, wantQueue) {
		t.Errorf("queued messages = %#v, want %#v", got, wantQueue)
	}
	if got, want := m.queuedMessageBytes, len("remote-1")+len("remote-2"); got != want {
		t.Errorf("queued bytes = %d, want %d", got, want)
	}
}

func TestBrowserSubmissionRejectsModal(t *testing.T) {
	tests := []struct {
		name    string
		text    string
		overlay overlay
		want    SubmitKind
	}{
		{
			name:    "PlainModal",
			text:    "browser message",
			overlay: overlayUsage,
			want:    SubmitModalBusy,
		},
		{
			name:    "Empty",
			text:    "  \n ",
			overlay: overlayUsage,
			want:    SubmitInvalid,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newOwnedTestModel(t, nil, nil, "", "", Params{})
			m.overlay = tt.overlay
			m.input.SetValue("terminal draft")

			next, cmd, result := m.reduceSubmission(submission{source: submitBrowser, text: tt.text})

			if got := result; got != tt.want {
				t.Errorf("result kind = %v, want %v", got, tt.want)
			}
			if cmd != nil {
				t.Errorf("command = %v, want nil", cmd)
			}
			if got, want := next.input.Value(), "terminal draft"; got != want {
				t.Errorf("input = %q, want %q", got, want)
			}
			if got, want := next.overlay, tt.overlay; got != want {
				t.Errorf("overlay = %v, want %v", got, want)
			}
		})
	}
}

func TestQueuedMessageLimits(t *testing.T) {
	t.Run("Items", func(t *testing.T) {
		m := newOwnedTestModel(t, nil, nil, "", "", Params{})
		m.busy = true
		m.queuedMessages = make([]queuedItem, maxQueuedMessages-1)
		m.queuedMessageBytes = maxQueuedMessages - 1

		next, _, result := m.reduceSubmission(submission{source: submitBrowser, text: "x"})
		if got, want := result, SubmitQueued; got != want {
			t.Errorf("boundary result kind = %v, want %v", got, want)
		}
		if got, want := len(next.queuedMessages), maxQueuedMessages; got != want {
			t.Errorf("queue length = %d, want %d", got, want)
		}

		next, _, result = next.reduceSubmission(submission{source: submitBrowser, text: "x"})
		if got, want := result, SubmitQuota; got != want {
			t.Errorf("overflow result kind = %v, want %v", got, want)
		}
		if got, want := len(next.queuedMessages), maxQueuedMessages; got != want {
			t.Errorf("overflow queue length = %d, want %d", got, want)
		}
	})

	t.Run("AggregateBytes", func(t *testing.T) {
		m := newOwnedTestModel(t, nil, nil, "", "", Params{})
		m.busy = true
		m.queuedMessages = queuedItems("existing")
		m.queuedMessageBytes = maxQueuedMessageBytes - len("boundary")

		next, _, result := m.reduceSubmission(submission{source: submitBrowser, text: "boundary"})
		if got, want := result, SubmitQueued; got != want {
			t.Errorf("boundary result kind = %v, want %v", got, want)
		}
		if got, want := next.queuedMessageBytes, maxQueuedMessageBytes; got != want {
			t.Errorf("queued bytes = %d, want %d", got, want)
		}

		next, _, result = next.reduceSubmission(submission{source: submitBrowser, text: "x"})
		if got, want := result, SubmitQuota; got != want {
			t.Errorf("overflow result kind = %v, want %v", got, want)
		}
		if got, want := next.queuedMessageBytes, maxQueuedMessageBytes; got != want {
			t.Errorf("overflow queued bytes = %d, want %d", got, want)
		}
	})
}

func TestTerminalQueuedMessageLimitsPreserveEditor(t *testing.T) {
	const draft = "terminal draft"
	tests := []struct {
		name  string
		input string
		setup func(*model)
	}{
		{
			name:  "Items",
			input: draft,
			setup: func(m *model) {
				m.queuedMessages = make([]queuedItem, maxQueuedMessages)
			},
		},
		{
			name:  "ExpandedPasteBytes",
			input: pasteMarker(1, 1),
			setup: func(m *model) {
				payload := "expanded paste"
				m.queuedMessages = queuedItems("existing")
				m.queuedMessageBytes = maxQueuedMessageBytes - len(payload) + 1
				m.pastePending = []pastePayload{{marker: pasteMarker(1, 1), payload: payload}}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newOwnedTestModel(t, nil, nil, "", "", Params{})
			m.busy = true
			m.input.SetValue(tt.input)
			m.history = []string{"older"}
			tt.setup(&m)

			next, cmd, result := m.reduceSubmission(submission{source: submitTerminal, text: m.input.Value()})

			if got, want := result, SubmitQuota; got != want {
				t.Errorf("result kind = %v, want %v", got, want)
			}
			if cmd != nil {
				t.Errorf("command = %v, want nil", cmd)
			}
			if got, want := next.input.Value(), tt.input; got != want {
				t.Errorf("input = %q, want %q", got, want)
			}
			if got, want := next.pastePending, m.pastePending; !reflect.DeepEqual(got, want) {
				t.Errorf("pastePending = %#v, want %#v", got, want)
			}
			if got, want := next.history, m.history; !slices.Equal(got, want) {
				t.Errorf("history = %v, want %v", got, want)
			}
			if got, want := next.queuedMessages, m.queuedMessages; !reflect.DeepEqual(got, want) {
				t.Errorf("queuedMessages = %#v, want %#v", got, want)
			}
			if got, want := next.queuedMessageBytes, m.queuedMessageBytes; got != want {
				t.Errorf("queued bytes = %d, want %d", got, want)
			}
		})
	}
}

func TestQueuedMessageBytesClearOnRemoval(t *testing.T) {
	t.Run("Flush", func(t *testing.T) {
		m := newOwnedTestModel(t, nil, nil, "", "", Params{})
		m.busy = true
		m.queuedMessages = queuedItems("first", "second")
		m.queuedMessageBytes = len("first") + len("second")

		next, _ := m.Update(responseMsg{})
		got := next.(model)
		if got.queuedMessageBytes != 0 {
			t.Errorf("queued bytes = %d, want 0", got.queuedMessageBytes)
		}
	})

	t.Run("Restore", func(t *testing.T) {
		m := newOwnedTestModel(t, nil, nil, "", "", Params{})
		m.queuedMessages = queuedItems("first", "second")
		m.queuedMessageBytes = len("first") + len("second")

		if got, want := m.restoreQueued(), true; got != want {
			t.Errorf("restoreQueued() = %t, want %t", got, want)
		}
		if got := m.queuedMessageBytes; got != 0 {
			t.Errorf("queued bytes = %d, want 0", got)
		}
	})
}

func TestSubmitMessageOwnsTransferredSubmission(t *testing.T) {
	ack := make(chan SubmitKind, 1)
	m := newOwnedTestModel(t, nil, nil, "", "", Params{})

	next, cmd := m.Update(submitMsg{
		submission: submission{source: submitBrowser, text: "transferred"},
		ack:        ack,
		state:      new(atomic.Uint32),
	})
	got := next.(model)

	if !got.busy {
		t.Errorf("busy = %t, want true", got.busy)
	}
	if got, want := cmd == nil, false; got != want {
		t.Errorf("command nil = %t, want %t", got, want)
	}
	if got, want := cap(ack), 1; got != want {
		t.Errorf("ack capacity = %d, want %d", got, want)
	}
	if got, want := <-ack, SubmitAccepted; got != want {
		t.Errorf("result kind = %v, want %v", got, want)
	}
}

type holdReducerMsg struct {
	entered chan<- struct{}
	release <-chan struct{}
}

type ownershipTransferModel struct {
	entered chan<- struct{}
	release <-chan struct{}
	mutated *atomic.Bool
}

func (m ownershipTransferModel) Init() tea.Cmd { return nil }

func (m ownershipTransferModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case holdReducerMsg:
		msg.entered <- struct{}{}
		<-msg.release
	case submitMsg:
		admitted := msg.admit()
		if admitted && m.mutated != nil {
			m.mutated.Store(true)
		}
		m.entered <- struct{}{}
		if !admitted {
			msg.ack <- SubmitCanceled
			return m, nil
		}
		<-m.release
		msg.ack <- SubmitAccepted
	}
	return m, nil
}

func (m ownershipTransferModel) View() string { return "" }

func TestSessionSubmitCancellationWhileAwaitingAcknowledgment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		mutated := new(atomic.Bool)
		s := newTestSession(t)
		s.program = tea.NewProgram(
			ownershipTransferModel{
				entered: entered,
				release: release,
				mutated: mutated,
			},
			tea.WithInput(nil),
			tea.WithOutput(io.Discard),
			tea.WithoutRenderer(),
			tea.WithoutSignalHandler(),
		)
		s.lifecycle.ready.Store(true)
		runErr := make(chan error, 1)
		go func() {
			_, err := s.program.Run()
			close(s.lifecycle.done)
			runErr <- err
		}()

		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan SubmitKind, 1)
		go func() { result <- s.Submit(ctx, "transferred") }()
		<-entered
		cancel()
		synctest.Wait()
		completed := false
		var got SubmitKind
		select {
		case got = <-result:
			completed = true
		default:
		}
		if got, want := completed, false; got != want {
			t.Errorf("Submit returned before reducer result = %t, want %t", got, want)
		}
		close(release)
		synctest.Wait()
		if !completed {
			got = <-result
		}
		if want := SubmitAccepted; got != want {
			t.Errorf("result = %v, want %v", got, want)
		}
		if got, want := mutated.Load(), true; got != want {
			t.Errorf("reducer mutated state = %t, want %t", got, want)
		}
		s.program.Quit()
		synctest.Wait()
		if err := <-runErr; err != nil {
			t.Errorf("Run() error = %v, want nil", err)
		}
	})
}

func TestSessionSubmitCancellationWhileDeliveryBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		holdEntered := make(chan struct{})
		holdRelease := make(chan struct{})
		submitEntered := make(chan struct{})
		submitRelease := make(chan struct{})
		mutated := new(atomic.Bool)
		s := newTestSession(t)
		s.program = tea.NewProgram(
			ownershipTransferModel{
				entered: submitEntered,
				release: submitRelease,
				mutated: mutated,
			},
			tea.WithInput(nil),
			tea.WithOutput(io.Discard),
			tea.WithoutRenderer(),
			tea.WithoutSignalHandler(),
		)
		s.lifecycle.ready.Store(true)
		runErr := make(chan error, 1)
		go func() {
			_, err := s.program.Run()
			close(s.lifecycle.done)
			runErr <- err
		}()

		s.program.Send(holdReducerMsg{entered: holdEntered, release: holdRelease})
		<-holdEntered
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan SubmitKind, 1)
		go func() { result <- s.Submit(ctx, "transferred") }()
		synctest.Wait()
		cancel()
		synctest.Wait()
		completed := false
		var got SubmitKind
		select {
		case got = <-result:
			completed = true
		default:
			t.Errorf("Submit returned after cancellation = false, want true")
		}
		close(holdRelease)
		<-submitEntered
		close(submitRelease)
		synctest.Wait()
		if !completed {
			got = <-result
		}
		if want := SubmitCanceled; got != want {
			t.Errorf("result = %v, want %v", got, want)
		}
		if got, want := mutated.Load(), false; got != want {
			t.Errorf("reducer mutated state = %t, want %t", got, want)
		}
		s.program.Quit()
		synctest.Wait()
		if err := <-runErr; err != nil {
			t.Errorf("Run() error = %v, want nil", err)
		}
	})
}

func TestSubmitMessageRejectsClosedAdmission(t *testing.T) {
	s := newTestSession(t)
	s.lifecycle.closeAdmission()
	ack := make(chan SubmitKind, 1)
	m := newModel(nil, nil, "", "", Params{})
	m.lifecycle = &s.lifecycle

	next, cmd := m.Update(submitMsg{
		submission: submission{source: submitBrowser, text: "too late"},
		ack:        ack,
		state:      new(atomic.Uint32),
	})
	got := next.(model)

	if got.busy {
		t.Errorf("busy = %t, want false", got.busy)
	}
	if cmd != nil {
		t.Errorf("command = %v, want nil", cmd)
	}
	if got, want := <-ack, SubmitUnavailable; got != want {
		t.Errorf("result kind = %v, want %v", got, want)
	}
}

func TestSessionWorkingTracksTurnLifecycle(t *testing.T) {
	s := newTestSession(t)
	m := newModel(nil, nil, "", "", Params{})
	m.lifecycle = &s.lifecycle
	ack := make(chan SubmitKind, 1)

	next, _ := m.Update(submitMsg{
		submission: submission{source: submitBrowser, text: "work"},
		ack:        ack,
		state:      new(atomic.Uint32),
	})
	m = next.(model)
	if got, want := <-ack, SubmitAccepted; got != want {
		t.Fatalf("result kind = %v, want %v", got, want)
	}
	if got, want := s.Working(), true; got != want {
		t.Errorf("working after submit = %t, want %t", got, want)
	}

	next, _ = m.Update(turnAdmissionMsg{id: 1})
	m = next.(model)
	next, _ = m.Update(agent.ToolEvent{Phase: agent.ToolStart, Name: tools.ReadName})
	m = next.(model)
	if got, want := s.Working(), true; got != want {
		t.Errorf("working during tool = %t, want %t", got, want)
	}

	next, _ = m.Update(responseMsg{turnID: 1})
	m = next.(model)
	if got, want := s.Working(), false; got != want {
		t.Errorf("working after turn = %t, want %t", got, want)
	}
}

func TestSessionStatusComposesOwnerAndLocalLifecycle(t *testing.T) {
	a := newInferenceAgent(t, http.HandlerFunc(answerHandler), &agent.Params{})
	done := make(chan agent.TurnCompletion, 1)
	request := &agent.SubmitTurnRequest{
		Input:     []agent.BusMessage{{Role: llm.RoleUser, Content: "finish"}},
		Streaming: true,
		Response:  make(chan agent.SubmitTurnResponse, 1),
		Done:      done,
	}
	if err := a.Ask(t.Context(), request); err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if response := <-request.Response; response.Err != nil {
		t.Fatalf("admission: %v", response.Err)
	}
	completion := <-done
	if completion.Err != nil {
		t.Fatalf("completion: %v", completion.Err)
	}
	if completion.Result == nil {
		t.Fatalf("result = nil, want final result")
	}
	if got, want := completion.Result.Outcome, agent.TurnFinal; got != want {
		t.Errorf("outcome = %v, want %v", got, want)
	}
	s := newTestSession(t)
	s.agent = a

	status, err := s.Status(t.Context())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if got, want := status, (yetwork.Status{Terminal: true, TurnsCompleted: 1}); got != want {
		t.Errorf("settled status = %+v, want %+v", got, want)
	}

	s.lifecycle.startAdmission()
	status, err = s.Status(t.Context())
	if err != nil {
		t.Fatalf("admitting Status: %v", err)
	}
	if got, want := status, (yetwork.Status{Working: true, TurnsCompleted: 1}); got != want {
		t.Errorf("admitting status = %+v, want %+v", got, want)
	}

	s.lifecycle.finishAdmission()
	s.lifecycle.queueTurn()
	s.lifecycle.promoteQueued()
	status, err = s.Status(t.Context())
	if err != nil {
		t.Fatalf("handoff Status: %v", err)
	}
	if got, want := status, (yetwork.Status{Working: true, TurnsCompleted: 1}); got != want {
		t.Errorf("handoff status = %+v, want %+v", got, want)
	}
}

func TestSessionFinishClearsWorking(t *testing.T) {
	s := newSession(nil, "session", "", Params{Headless: true})
	s.lifecycle.ready.Store(true)
	s.lifecycle.startAdmission()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, _ = s.Run(ctx)

	if got, want := s.Working(), false; got != want {
		t.Errorf("working after finish = %t, want %t", got, want)
	}
	if got, want := s.lifecycle.ready.Load(), false; got != want {
		t.Errorf("ready after finish = %t, want %t", got, want)
	}
}

func TestSessionWorkingRemainsSetAcrossQueuedTurns(t *testing.T) {
	s := newTestSession(t)
	m := newModel(nil, nil, "", "", Params{})
	m.lifecycle = &s.lifecycle
	m.setBusy(true)
	m.queuedMessages = []queuedItem{{source: submitBrowser, text: "next"}}
	m.queuedMessageBytes = len("next")

	next, _ := m.Update(responseMsg{})
	m = next.(model)

	if got, want := m.busy, true; got != want {
		t.Errorf("busy = %t, want %t", got, want)
	}
	if got, want := s.Working(), true; got != want {
		t.Errorf("working between queued turns = %t, want %t", got, want)
	}
}

func TestSessionLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSession(nil, "session", "", Params{Headless: true}, tea.WithReportFocus(), tea.WithoutSignalHandler())
		if got, want := s.Submit(t.Context(), "before run"), SubmitUnavailable; got != want {
			t.Errorf("pre-run result kind = %v, want %v", got, want)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if got, want := s.Submit(ctx, "canceled"), SubmitCanceled; got != want {
			t.Errorf("canceled result kind = %v, want %v", got, want)
		}

		runErr := make(chan error, 1)
		go func() {
			_, err := s.Run(t.Context())
			runErr <- err
		}()
		synctest.Wait()
		if got, want := s.lifecycle.ready.Load(), true; got != want {
			t.Errorf("ready = %t, want %t", got, want)
		}
		if got, want := s.Submit(t.Context(), "/u"), SubmitCommand; got != want {
			t.Errorf("running result kind = %v, want %v", got, want)
		}

		s.Terminate()
		s.Terminate()
		if got, want := s.Submit(t.Context(), "after terminate"), SubmitUnavailable; got != want {
			t.Errorf("terminated result kind = %v, want %v", got, want)
		}
		synctest.Wait()
		if err := <-runErr; err != nil {
			t.Errorf("Run() error = %v, want nil", err)
		}
		if got, want := s.lifecycle.ready.Load(), false; got != want {
			t.Errorf("ready after Run = %t, want %t", got, want)
		}
		if got, want := s.Submit(t.Context(), "after run"), SubmitUnavailable; got != want {
			t.Errorf("post-run result kind = %v, want %v", got, want)
		}
	})
}

type inferenceMessage struct {
	Role    llm.Role `json:"role"`
	Content string   `json:"content"`
}

type inferenceRequest struct {
	messages []inferenceMessage
	done     <-chan struct{}
	err      error
}

func captureInference(t *testing.T, requests chan<- inferenceRequest, handler http.Handler) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []inferenceMessage `json:"messages"`
		}
		err := json.UnmarshalRead(r.Body, &body)
		select {
		case requests <- inferenceRequest{
			messages: body.Messages,
			done:     r.Context().Done(),
			err:      err,
		}:
		default:
			t.Error("unexpected extra inference request")
		}
		handler.ServeHTTP(w, r)
	})
}

func (r inferenceRequest) checkConversation(t *testing.T, want []inferenceMessage) {
	t.Helper()
	if r.err != nil {
		t.Fatalf("decode inference request: %v", r.err)
	}
	// OpenCode gets the system prompt and the agent's harness
	// context before the conversation.
	if len(r.messages) < 2 || !slices.Equal(r.messages[2:], want) {
		t.Errorf("inference messages = %v, want context followed by %v", r.messages, want)
	}
}

func observeNextConversation(t *testing.T, a *agent.Agent, text string) {
	t.Helper()
	request := &agent.SubmitTurnRequest{
		Input:     []agent.BusMessage{{Role: llm.RoleUser, Content: text}},
		Streaming: true,
		Response:  make(chan agent.SubmitTurnResponse, 1),
		Done:      make(chan agent.TurnCompletion, 1),
	}
	if err := a.Ask(t.Context(), request); err != nil {
		t.Fatalf("submit conversation probe: %v", err)
	}
	if admission := <-request.Response; admission.Err != nil {
		t.Fatalf("admit conversation probe: %v", admission.Err)
	}
	if completion := <-request.Done; completion.Err != nil {
		t.Fatalf("complete conversation probe: %v", completion.Err)
	}
}

func TestSessionSubmitQueuesBrowserTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := make(chan inferenceRequest, 3)
		h := &blockedTurnHandler{started: make(chan struct{}), release: make(chan struct{})}
		events := NewEventSink()
		finished := make(chan agent.TurnEvent, 3)
		a := newInferenceAgent(t, captureInference(t, requests, h), &agent.Params{Sink: func(ev agent.Event) {
			events.Publish(ev)
			if ev.Kind == agent.EventTurn && ev.Turn.Phase == agent.TurnFinished {
				finished <- ev.Turn
			}
		}})
		// Bubble Tea does not join timer commands on shutdown. Suppress display-only
		// polling and animation.
		s := newSession(a, "session", "", Params{Headless: true, Events: events}, tea.WithoutSignalHandler(),
			tea.WithFilter(func(_ tea.Model, msg tea.Msg) tea.Msg {
				switch msg.(type) {
				case runtimeStatusMsg, spinner.TickMsg:
					return nil
				default:
					return msg
				}
			}))
		runErr := make(chan error, 1)
		go func() {
			_, err := s.Run(t.Context())
			runErr <- err
		}()
		defer func() {
			h.unblock()
			s.Terminate()
			if err := <-runErr; err != nil {
				t.Errorf("Run error = %v, want nil", err)
			}
		}()
		synctest.Wait()

		const first, second = "first browser turn", "second browser turn"
		if got, want := s.Submit(t.Context(), first), SubmitAccepted; got != want {
			t.Fatalf("first submit = %v, want %v", got, want)
		}
		<-h.started
		firstRequest := <-requests

		if got, want := s.Submit(t.Context(), second), SubmitQueued; got != want {
			t.Fatalf("second submit = %v, want %v", got, want)
		}
		synctest.Wait()
		status, err := s.Status(t.Context())
		if err != nil {
			t.Fatalf("queued Status: %v", err)
		}
		if got, want := status, (yetwork.Status{Working: true, PendingWork: true}); got != want {
			t.Errorf("queued status = %+v, want %+v", got, want)
		}
		if got, want := len(requests), 0; got != want {
			t.Errorf("new inference requests while first is blocked = %d, want %d", got, want)
		}
		select {
		case <-firstRequest.done:
			t.Error("first inference request canceled while second is queued")
		default:
		}

		h.unblock()
		secondRequest := <-requests
		transcript := []inferenceMessage{
			{Role: llm.RoleUser, Content: first},
			{Role: llm.RoleAssistant, Content: "ok"},
			{Role: llm.RoleUser, Content: second},
			{Role: llm.RoleAssistant, Content: "ok"},
		}
		firstRequest.checkConversation(t, transcript[:1])
		secondRequest.checkConversation(t, transcript[:3])
		for i := range 2 {
			if ev := <-finished; ev.Err != nil {
				t.Fatalf("turn %d: %v", i+1, ev.Err)
			}
		}
		synctest.Wait()
		status, err = s.Status(t.Context())
		if err != nil {
			t.Fatalf("completed Status: %v", err)
		}
		if got, want := status, (yetwork.Status{Terminal: true, TurnsCompleted: 2}); got != want {
			t.Errorf("completed status = %+v, want %+v", got, want)
		}
		const probe = "inspect retained conversation"
		observeNextConversation(t, a, probe)
		(<-requests).checkConversation(t, append(transcript, inferenceMessage{Role: llm.RoleUser, Content: probe}))
		if got, want := h.calls.Load(), int32(3); got != want {
			t.Errorf("inference calls = %d, want %d", got, want)
		}
	})
}

func TestSessionRunOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSession(nil, "session", "", Params{},
			tea.WithInput(nil),
			tea.WithOutput(io.Discard),
			tea.WithoutRenderer(),
			tea.WithoutSignalHandler(),
		)
		runErr := make(chan error, 1)
		go func() {
			_, err := s.Run(t.Context())
			runErr <- err
		}()
		synctest.Wait()
		_, err := s.Run(t.Context())
		if got, want := err, errSessionAlreadyRun; !errors.Is(got, want) {
			t.Errorf("concurrent Run() error = %v, want %v", got, want)
		}
		s.program.Quit()
		synctest.Wait()
		if err := <-runErr; err != nil {
			t.Errorf("first Run() error = %v, want nil", err)
		}

		_, err = s.Run(t.Context())
		if got, want := err, errSessionAlreadyRun; !errors.Is(got, want) {
			t.Errorf("second Run() error = %v, want %v", got, want)
		}
	})
}

func TestSessionClosesAdmissionBeforeQuit(t *testing.T) {
	s := newTestSession(t)
	s.lifecycle.ready.Store(true)
	m := newModel(nil, nil, "", "", Params{})
	m.lifecycle = &s.lifecycle

	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})

	if cmd == nil {
		t.Errorf("quit command = nil, want tea.Quit")
	}
	if got, want := isAdmissionClosed(s), true; got != want {
		t.Errorf("admission closed = %t, want %t", got, want)
	}
	if s.lifecycle.ready.Load() {
		t.Errorf("ready = true, want false")
	}
	m.Update(sessionReadyMsg{})
	if s.lifecycle.ready.Load() {
		t.Errorf("ready after bootstrap = true, want false")
	}
	if got, want := s.Submit(t.Context(), "stopping"), SubmitUnavailable; got != want {
		t.Errorf("stopping result kind = %v, want %v", got, want)
	}
}

func TestSubmitAcknowledgmentSurvivesShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSession(nil, "session", "", Params{},
			tea.WithInput(nil),
			tea.WithOutput(io.Discard),
			tea.WithoutRenderer(),
			tea.WithoutSignalHandler(),
		)
		runErr := make(chan error, 1)
		go func() {
			_, err := s.Run(t.Context())
			runErr <- err
		}()
		synctest.Wait()

		ack := make(chan SubmitKind, 1)
		s.program.Send(submitMsg{
			submission: submission{source: submitBrowser, text: "/u"},
			ack:        ack,
			state:      new(atomic.Uint32),
		})
		s.program.Send(tea.KeyMsg{Type: tea.KeyCtrlC})
		synctest.Wait()

		if err := <-runErr; err != nil {
			t.Errorf("Run() error = %v, want nil", err)
		}
		if got, want := <-ack, SubmitCommand; got != want {
			t.Errorf("ack result kind = %v, want %v", got, want)
		}
	})
}

func TestSubmitWhileBusyQueues(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "", "", Params{})
	m.input.SetWidth(40)
	m.busy = true
	m.input.SetValue("hello while busy")

	next, cmd := m.submit()
	got := next.(model)

	if !got.busy {
		t.Fatal("busy cleared by a queued submit; want it to stay true")
	}
	if len(got.queuedMessages) != 1 || got.queuedMessages[0].text != "hello while busy" {
		t.Fatalf("queuedMessages = %#v, want one item \"hello while busy\"", got.queuedMessages)
	}
	if got.queuedMessages[0].at.IsZero() {
		t.Error("queued item has a zero enqueue time; want it stamped for the HH:MM hint")
	}
	if got.input.Value() != "" {
		t.Fatalf("input = %q, want it reset after queueing", got.input.Value())
	}
	if cmd != nil {
		t.Fatal("non-nil cmd after queueing; want nil — pending items repaint via View(), not printBlock")
	}
	// A pending message lives in the live
	// region only: it must NOT be committed
	// to scrollback while held (yah#66), so
	// re-anchoring the live region never
	// freezes it in place.
	if sb := *got.scrollback; len(sb) != 0 {
		t.Errorf("scrollback = %q after queueing; want empty (pending item is live-region only)", sb)
	}
}

func TestPendingQueueRenderStyle(t *testing.T) {
	at := time.Date(2026, 6, 27, 18, 19, 0, 0, time.Local)
	m := newOwnedTestModel(t, nil, nil, "", "", Params{})
	m.width = 80
	m.queuedMessages = []queuedItem{{text: "This is a queued message?", at: at}}

	pending := m.pendingQueueView()
	if want := "18:19"; !strings.Contains(pending, want) {
		t.Errorf("pendingQueueView = %q, want the %q timestamp prefix", pending, want)
	}
	if strings.Contains(pending, "(queued)") {
		t.Errorf("pendingQueueView = %q, want no (queued) tag", pending)
	}
	committed := userBlock{"This is a queued message?"}.render(m.width)
	if pending == committed {
		t.Error("pending and committed renders are identical; want them distinct")
	}
	if strings.Contains(committed, "18:19") {
		t.Errorf("committed userBlock = %q, want no timestamp", committed)
	}
}

func TestViewPendingQueueBelowSpinner(t *testing.T) {
	m := newOwnedTestModel(t, newTestAgent(t, &agent.Params{}), nil, "", "", Params{})
	m.ready = true
	m.width, m.height = 80, 24
	m.busy = true
	m.queuedMessages = queuedItems("hovering message")

	view := ansi.Strip(m.View())
	idxPending := strings.Index(view, "hovering message")
	idxWorking := strings.Index(view, "working…")
	if idxPending < 0 {
		t.Fatalf("View() = %q, missing the pending queued text", view)
	}
	if idxWorking < 0 {
		t.Fatalf("View() = %q, missing the working spinner hint", view)
	}
	if idxWorking > idxPending {
		t.Errorf("working at %d, pending at %d; want the pending queue below the spinner, above the chat bar (see #836)", idxWorking, idxPending)
	}
}

func TestViewOmitsWhitespaceOnlyReply(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "", "", Params{})
	m, _ = updateModel(m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m.busy = true
	want := m.View()
	m.liveResponse = "\n\n"
	if got := m.View(); got != want {
		t.Errorf("View() = %q, want the same view as without a reply: %q", got, want)
	}
}

func TestViewKeepsLiveReplyWidth(t *testing.T) {
	m := newOwnedTestModel(t, nil, nil, "", "", Params{})
	m, _ = updateModel(m, tea.WindowSizeMsg{Width: 118, Height: 24})
	m.busy = true
	m.liveResponse = "Compare the family grapheme 👨‍👩‍👧‍👦 with plain text."

	reply := (agentBlock{m.liveResponse}).render(m.width)
	if !strings.Contains(m.View(), "\n"+reply+"\n") {
		t.Error("composing the live view changed the rendered reply rows")
	}
}

func TestViewSubagentPreviewBelowStreamAboveSpinner(t *testing.T) {
	m := newOwnedTestModel(t, newTestAgent(t, &agent.Params{}), nil, "", "", Params{})
	m.ready = true
	m.width, m.height = 80, 24
	m.busy = true
	m.liveResponse = "streamed intermediate response"
	m.registry.applySubagent(agent.SubagentEvent{
		Phase: agent.SubagentStarted,
		ID:    "fg-child",
		Slug:  "fg-child",
	}, time.Time{})
	m.panelFocus = 1

	view := ansi.Strip(m.View())
	idxStream := strings.Index(view, "streamed intermediate response")
	idxWorking := strings.Index(view, "working…")
	idxPreview := strings.Index(view, "╭─ ○ fg-child")
	if idxStream < 0 || idxWorking < 0 || idxPreview < 0 {
		t.Fatalf("View() indexes stream %d, working %d, preview %d; want all present", idxStream, idxWorking, idxPreview)
	}
	if !(idxStream < idxPreview && idxPreview < idxWorking) {
		t.Errorf("stream at %d, preview at %d, working at %d; want stream above preview above spinner (see #836)", idxStream, idxPreview, idxWorking)
	}
}

func TestPrefillBuffersWithoutSubmit(t *testing.T) {
	tests := []struct {
		name    string
		prefill string
	}{
		{name: "SingleLine", prefill: "fix the bug"},
		{name: "MultiLine", prefill: "line one\nline two\nline three"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newOwnedTestModel(t, nil, nil, "", "", Params{Prefill: tt.prefill})

			if got, want := m.input.Value(), tt.prefill; got != want {
				t.Errorf("input.Value() = %q, want %q", got, want)
			}
			if got, want := m.busy, false; got != want {
				t.Errorf("busy = %t, want %t", got, want)
			}
		})
	}
}

func TestWorkingLineStopwatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newOwnedTestModel(t, nil, nil, "", "", Params{})
		m.loader = diskLoader{}
		m.input.SetWidth(40)
		m.input.SetValue("hello")
		next, _ := m.submit()
		got := next.(model)

		if line := ansi.Strip(got.workingLine()); !strings.Contains(line, "working… (0s)") {
			t.Errorf("workingLine at turn start = %q, want it to contain %q", line, "working… (0s)")
		}
		time.Sleep(3*time.Minute + 20*time.Second)
		got, _ = updateModel(got, spinner.TickMsg{Time: time.Now()})
		if line := ansi.Strip(got.workingLine()); !strings.Contains(line, "working… (3m20s)") {
			t.Errorf("workingLine after 3m20s = %q, want it to contain %q", line, "working… (3m20s)")
		}
	})
}

func TestWorkedForNotice(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result *agent.TurnResult
		err    error
	}{
		{name: "Final", result: &agent.TurnResult{Outcome: agent.TurnFinal, Text: "answer"}},
		{name: "Yielded", result: &agent.TurnResult{Outcome: agent.TurnYielded}},
		{name: "Failed", err: errors.New("inference failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestModel(t)
			m.ready = true
			m.width = 80
			m.busy = true
			m.turnID = 7
			m.printBlock(hintBlock{"previous output"})
			timing := "Worked for 1m3s"
			m, _ = updateModel(m, agent.TurnEvent{
				TurnID: 7, Phase: agent.TurnFinished, Result: tc.result, Err: tc.err,
				Duration: time.Minute + 2500*time.Millisecond,
			})
			if tc.err != nil {
				if strings.Contains(m.View(), "Worked for") {
					t.Fatal("worked notice shown for failed turn")
				}
				return
			}
			if strings.Contains(strings.Join(*m.scrollback, ""), timing) {
				t.Fatal("worked notice persisted to scrollback")
			}
			output := ansi.Strip((*m.scrollback)[len(*m.scrollback)-1] + m.View())
			before, _, found := strings.Cut(output, timing)
			if !found {
				t.Fatalf("missing %q in %q", timing, output)
			}
			lines := strings.Split(before, "\n")
			if n := len(lines); n < 3 || strings.TrimSpace(lines[n-1]) != "" || strings.TrimSpace(lines[n-2]) != "" || strings.TrimSpace(lines[n-3]) == "" {
				t.Errorf("text before notice = %q, want one blank row between output and notice", before)
			}
			m, _ = updateModel(m, busPendingMsg{})
			if strings.Contains(m.View(), timing) {
				t.Fatal("worked notice remains after bus notification")
			}
		})
	}
}

func TestWorkingLineStopwatchRestartsOnQueuedFlush(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newTestAgent(t, &agent.Params{})
		m := newOwnedTestModel(t, a, nil, "sess", "", Params{})
		m.loader = diskLoader{}
		m.busy = true
		m.busyStart = time.Now()
		m.queuedMessages = queuedItems("follow-up")

		time.Sleep(100 * time.Second)
		next, _ := m.Update(responseMsg{text: "done"})
		got := next.(model)
		if !got.busy {
			t.Fatal("busy not set after flushing the queue; want a fresh turn to start")
		}
		if line := ansi.Strip(got.workingLine()); !strings.Contains(line, "(0s)") {
			t.Errorf("workingLine after queued flush = %q, want a restarted stopwatch (0s)", line)
		}
	})
}

func TestEscBeforeTurnAdmission(t *testing.T) {
	handler := &cancelThenAnswerHandler{releaseFirst: make(chan struct{})}
	events := newToolEventQueue()
	a := newInferenceAgent(t, handler, &agent.Params{Sink: (&EventSink{queue: events}).Publish})
	t.Cleanup(handler.release)
	m := newOwnedTestModel(t, a, events, "sess", "", Params{})
	m.loader = diskLoader{}
	m.input.SetValue("accepted")

	next, submitCmd := m.submit()
	next, _ = next.(model).Update(tea.KeyMsg{Type: tea.KeyEsc})
	canceling := next.(model)
	if !canceling.busy || !canceling.cancelPending {
		t.Fatal("ESC before admission did not retain cancellation intent")
	}

	finished := make(chan responseMsg, 1)
	go func() { finished <- turnResponseFromEvents(events) }()
	next, cancelCmd := canceling.Update(admissionFromCmd(t, submitCmd))
	canceling = next.(model)
	for _, msg := range collectMsgs(t, cancelCmd) {
		canceling, _ = updateModel(canceling, msg)
	}
	result := <-finished
	if !errors.Is(result.err, context.Canceled) {
		t.Errorf("turn error = %v, want context.Canceled", result.err)
	}
	next, _ = canceling.Update(result)
	settled := next.(model)
	if settled.busy || settled.cancelPending || settled.admissionPending || settled.earlyTurnEvents != nil {
		t.Errorf("settled state = busy %t, cancel %t, admission %t, early %v", settled.busy, settled.cancelPending, settled.admissionPending, settled.earlyTurnEvents)
	}
}

func TestEscBusyQueuedEchoesMessagesAfterAcknowledgment(t *testing.T) {
	m, handler := newBlockedOwnedModel(t, nil, "sess")
	m.loader = diskLoader{}
	m.width = 80
	m.input.SetWidth(40)
	m.scrollback = &[]string{}
	m.queuedMessages = []queuedItem{{text: "queued-one"}, {text: "queued-two"}}
	m, canceled := startBlockedTurn(t, m, handler)

	next, cancelCmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	cancelDone := make(chan commandResult, 1)
	go func() { cancelDone <- runNativeCommand(t.Context(), cancelCmd) }()
	canceling := next.(model)
	response := <-canceled
	handler.unblock()
	for _, msg := range (<-cancelDone).messages(t) {
		if ack, ok := msg.(cancellationAskMsg); ok {
			canceling, _ = updateModel(canceling, ack)
		}
	}
	next, _ = canceling.Update(response)
	got := next.(model)

	for _, want := range []string{"queued-one", "queued-two"} {
		if flat := strings.Join(*got.scrollback, "\n"); !strings.Contains(flat, want) {
			t.Errorf("scrollback = %q, want a userBlock echoing %q", *got.scrollback, want)
		}
	}
}

func TestSubmitWhileBusyCommandsNotQueued(t *testing.T) {
	for _, in := range []string{"/usage", ""} {
		m := newOwnedTestModel(t, nil, nil, "", "", Params{})
		m.input.SetWidth(40)
		m.busy = true
		m.input.SetValue(in)

		next, _ := m.submit()
		got := next.(model)
		if len(got.queuedMessages) != 0 {
			t.Fatalf("input %q while busy queued %#v; want nothing queued", in, got.queuedMessages)
		}
		if !got.busy {
			t.Fatalf("input %q while busy cleared busy; want it unchanged", in)
		}
	}
}

func TestResponseMsgFlushesQueue(t *testing.T) {
	a := newTestAgent(t, &agent.Params{})
	m := newOwnedTestModel(t, a, nil, "sess", "", Params{})
	m.loader = diskLoader{}
	m.busy = true
	m.queuedMessages = queuedItems("first", "second")

	next, cmd := m.Update(responseMsg{text: "done"})
	got := next.(model)

	if !got.busy {
		t.Fatal("busy not set after flushing the queue; want a fresh turn to start")
	}
	if len(got.queuedMessages) != 0 {
		t.Fatalf("queuedMessages = %#v after flush; want it cleared", got.queuedMessages)
	}
	if n := mustBusPending(t, a); n != 0 {
		t.Fatalf("bus has %d messages after flush; want 0 (deposit deferred to run goroutine)", n)
	}
	if cmd == nil {
		t.Fatal("nil cmd after flush; want the block + new-turn batch")
	}
}

func TestResponseMsgCommitsQueuedInOrder(t *testing.T) {
	a := newTestAgent(t, &agent.Params{})
	m := newOwnedTestModel(t, a, nil, "sess", "", Params{})
	m.loader = diskLoader{}
	m.width = 80
	m.busy = true
	m.queuedMessages = queuedItems("first", "second")

	m.Update(responseMsg{text: "done"})

	sb := *m.scrollback
	flat := ansi.Strip(strings.Join(sb, "\n"))
	idxReply := strings.Index(flat, "done")
	idxFirst := strings.Index(flat, "│ first")
	idxSecond := strings.Index(flat, "│ second")
	switch {
	case idxReply < 0:
		t.Fatalf("scrollback %q missing the agent reply", flat)
	case idxFirst < 0 || idxSecond < 0:
		t.Fatalf("scrollback %q missing a committed userBlock; want both queued messages", flat)
	}
	if !(idxReply < idxFirst && idxFirst < idxSecond) {
		t.Errorf("scrollback order reply=%d first=%d second=%d, want reply < first < second", idxReply, idxFirst, idxSecond)
	}
	if n := mustBusPending(t, a); n != 0 {
		t.Errorf("bus has %d messages; want 0 (deposit deferred to run goroutine)", n)
	}
}

func TestResponseMsgYieldDoesNotRenderAnswer(t *testing.T) {
	m := newOwnedTestModel(t, newTestAgent(t, &agent.Params{}), nil, "sess", "", Params{})
	m.loader = diskLoader{}
	m.busy = true

	next, _ := m.Update(responseMsg{outcome: agent.TurnYielded})
	got := next.(model)
	if got.busy {
		t.Errorf("busy = %v, want false", got.busy)
	}
	if len(*got.scrollback) != 0 {
		t.Errorf("scrollback = %v, want no answer block", *got.scrollback)
	}
}

func queuedRunner(t *testing.T, cmd tea.Cmd, payload string) tea.Cmd {
	t.Helper()
	if cmd == nil {
		t.Fatalf("missing response command")
	}
	msg := cmd()
	batch, ok := msg.(tea.BatchMsg)
	if !ok {
		t.Fatalf("cmd = %T, want tea.BatchMsg", msg)
	}
	if len(batch) != 3 || batch[0] == nil || batch[1] == nil || batch[2] == nil {
		t.Fatalf("batch has %d commands, want output, runner, spinner", len(batch))
	}
	if output := outputText(captureCommand(t, batch[0])); !strings.Contains(output, payload) {
		t.Fatalf("queued output = %q, want %q before runner", output, payload)
	}
	return batch[1]
}

type blockingCommitPersister struct {
	started     chan struct{}
	release     chan struct{}
	releaseOnce sync.Once
}

func (p *blockingCommitPersister) unblock() {
	p.releaseOnce.Do(func() { close(p.release) })
}

func (p *blockingCommitPersister) CommitMessage(m store.MessageInput) (*store.ContextSnapshot, error) {
	if m.Role == llm.RoleAssistant {
		close(p.started)
		<-p.release
	}
	return nil, nil
}

func (p *blockingCommitPersister) CommitAssistantToolUnit(store.MessageInput, ...store.MessageInput) (*store.ContextSnapshot, error) {
	return nil, nil
}
func (p *blockingCommitPersister) CommitRuntime(*store.Runtime, string) (*store.ContextSnapshot, error) {
	return nil, nil
}
func (p *blockingCommitPersister) AppendDiagnostic(string, jsontext.Value) error {
	return nil
}

func TestEscAfterCommitDisplaysResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &blockingCommitPersister{started: make(chan struct{}), release: make(chan struct{})}
		events := newToolEventQueue()
		a := newInferenceAgent(t, http.HandlerFunc(answerHandler), &agent.Params{Persister: p, Sink: (&EventSink{queue: events}).Publish})
		m := newOwnedTestModel(t, a, events, "sess", "", Params{})
		t.Cleanup(p.unblock)
		m.input.SetValue("hello")
		next, cmd := m.submit()
		started := next.(model)

		done := make(chan responseMsg, 1)
		go func() { done <- turnResponseFromEvents(events) }()
		started = foldChatStart(t, started, cmd)
		<-p.started
		next, escCmd := started.Update(tea.KeyMsg{Type: tea.KeyEsc})
		waiting := next.(model)
		p.unblock()
		if escCmd == nil || !waiting.cancelPending || !waiting.busy {
			t.Fatal("ESC did not enter cancellation while the committed response was pending")
		}

		escDone := make(chan commandResult, 1)
		go func() { escDone <- runNativeCommand(t.Context(), escCmd) }()
		response := <-done
		next, render := waiting.Update(response)
		settled := next.(model)
		if settled.busy || settled.cancelPending || render == nil {
			t.Fatal("committed response was not settled and rendered")
		}
		if flat := strings.Join(*settled.scrollback, "\n"); !strings.Contains(flat, "ok") {
			t.Fatalf("scrollback = %q, want committed response", flat)
		}
		for _, msg := range (<-escDone).messages(t) {
			if ack, ok := msg.(cancellationAskMsg); ok {
				settled, _ = updateModel(settled, ack)
			}
		}
	})
}

type cancelThenAnswerHandler struct {
	calls        atomic.Int32
	releaseFirst chan struct{}
	releaseOnce  sync.Once
	started      chan struct{}
}

func (h *cancelThenAnswerHandler) release() {
	if h.releaseFirst != nil {
		h.releaseOnce.Do(func() { close(h.releaseFirst) })
	}
}

func (h *cancelThenAnswerHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.calls.Add(1) == 1 {
		if h.started != nil {
			close(h.started)
		}
		if h.releaseFirst == nil {
			<-r.Context().Done()
		} else {
			select {
			case <-r.Context().Done():
			case <-h.releaseFirst:
			}
		}
		return
	}
	writeTestCompletion(w, "ok")
}

func TestEscQueuedWaitsForCancellationThenContinues(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		handler := &cancelThenAnswerHandler{releaseFirst: make(chan struct{}), started: make(chan struct{})}
		requests := make(chan inferenceRequest, 3)
		events := newToolEventQueue()
		a := newInferenceAgent(t, captureInference(t, requests, handler), &agent.Params{Sink: (&EventSink{queue: events}).Publish})
		defer handler.release()
		m := newOwnedTestModel(t, a, events, "sess", "", Params{})
		m.scrollback = &[]string{}
		m.queuedMessages = queuedItems("follow-up")
		m.prepareChat()
		firstCmd := m.send("original")

		first := make(chan responseMsg, 1)
		go func() { first <- turnResponseFromEvents(events) }()
		m = foldChatStart(t, m, firstCmd)
		<-handler.started
		firstRequest := <-requests

		next, cancelCmd := m.Update(tea.KeyMsg{Type: tea.KeyEsc})
		canceling := next.(model)
		cancelDone := make(chan commandResult, 1)
		go func() { cancelDone <- runNativeCommand(t.Context(), cancelCmd) }()
		second, secondCmd := canceling.Update(tea.KeyMsg{Type: tea.KeyEsc})
		if secondCmd != nil || !second.(model).cancelPending {
			t.Fatal("second ESC was not idempotent")
		}

		canceled := <-first
		if !errors.Is(canceled.err, context.Canceled) {
			t.Errorf("first turn result = %#v, want context.Canceled response", canceled)
		}
		for _, msg := range (<-cancelDone).messages(t) {
			if ack, ok := msg.(cancellationAskMsg); ok {
				canceling, _ = updateModel(canceling, ack)
			}
		}
		handler.release()
		synctest.Wait()
		if got, want := len(requests), 0; got != want {
			t.Errorf("follow-up requests before handling cancellation = %d, want %d", got, want)
		}
		next, cmd := canceling.Update(canceled)
		continuedModel := next.(model)
		if !continuedModel.busy {
			t.Fatal("queued turn did not start after cancellation acknowledgment")
		}
		continuedModel = foldChatStart(t, continuedModel, queuedRunner(t, cmd, "follow-up"))
		continued := turnResponseFromEvents(events)
		if continued.err != nil {
			t.Fatalf("queued turn result = %#v, want successful response", continued)
		}
		const probe = "inspect retained conversation"
		observeNextConversation(t, a, probe)
		transcript := []inferenceMessage{
			{Role: llm.RoleUser, Content: "original"},
			{Role: llm.RoleUser, Content: "follow-up"},
			{Role: llm.RoleAssistant, Content: "ok"},
			{Role: llm.RoleUser, Content: probe},
		}
		firstRequest.checkConversation(t, transcript[:1])
		(<-requests).checkConversation(t, transcript[:2])
		(<-requests).checkConversation(t, transcript)
	})
}

func TestVisualHeight(t *testing.T) {
	tests := []struct {
		name  string
		s     string
		width int
		want  int
	}{
		{"single line fits", "hello", 80, 1},
		{"single line wraps", "hello world", 5, 3},
		{"multi line no wrap", "line1\nline2\nline3", 80, 3},
		{"multi line with wrap", "hello world\nhi", 5, 4},
		{"empty string", "", 80, 1},
		{"trailing newline", "hello\n", 80, 2},
		{"zero width", "hello", 0, 1},
		{"ansi escapes ignored", "\x1b[31mred text\x1b[0m", 80, 1},
	}
	for _, tt := range tests {
		if got := visualHeight(tt.s, tt.width); got != tt.want {
			t.Errorf("%s: visualHeight(%q, %d) = %d, want %d", tt.name, tt.s, tt.width, got, tt.want)
		}
	}
}

func TestCompleteSlashCommand(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "UniqueSystemPrefix",
			input: "/sys",
			want:  "/system",
		},
		{
			name:  "UniqueFastPrefix",
			input: "/fa",
			want:  "/faster",
		},
		{
			name:  "RemovedUltraFastPrefix",
			input: "/ul",
			want:  "/ul",
		},
		{
			name:  "UniquePrefix",
			input: "/rew",
			want:  "/rewind",
		},
		{
			name:  "Exact",
			input: "/rewind",
			want:  "/rewind",
		},
		{
			name:  "Suffix",
			input: "/us 7d",
			want:  "/usage 7d",
		},
		{
			name:  "ZeroMatches",
			input: "/unknown argument",
			want:  "/unknown argument",
		},
		{
			name:  "UniqueAutocompactPrefix",
			input: "/au 250k",
			want:  "/autocompact 250k",
		},
		{
			name:  "Ambiguous",
			input: "/f argument",
			want:  "/f argument",
		},
		{
			name:  "PlainText",
			input: "hello",
			want:  "hello",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := completeSlashCommand(tt.input); got != tt.want {
				t.Errorf("completeSlashCommand(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestSlashHintsWrap(t *testing.T) {
	m := newTestModel(t)
	m.width = 30
	m.input.SetValue("/")
	hints := ansi.Strip(m.workingLine())
	if !slices.Equal(strings.Fields(hints), SlashCommands) {
		t.Fatalf("wrapped hints lost commands: %q", hints)
	}
	for line := range strings.SplitSeq(hints, "\n") {
		if len(line) > m.width {
			t.Fatalf("hint exceeds width %d: %q", m.width, line)
		}
	}
}

func TestMatchCommands(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		// Slash commands.
		{"/", "/rewind  /fork  /model  /system  /faster  /autocompact  /effort  /budget  /variant  /usage  /feedback  /bug  /glean  /btw  /doctor  /exit"},
		{"/re", "/rewind"},
		{"/rewind", "/rewind"},
		{"/model", "/model"},
		{"/compaction", ""},
		{"/socratic", ""},
		{"/fast", "/faster"},
		{"/effort", "/effort"},
		{"/usage", "/usage"},
		{"/help", ""},
		{"/nonexistent", ""},

		// Neither prefix.
		{":", ""},
		{":s", ""},
		{"hello", ""},
		{"", ""},
		{"  ", ""},
	}
	for _, tt := range tests {
		if got := strings.Join(matchingCommands(tt.input), "  "); got != tt.want {
			t.Errorf("matchCommands(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestHelpSlashCommandIsUnknown(t *testing.T) {
	m := newTestModel(t)
	cmd := m.handleSlash("/help")
	if got, want := cmd != nil, true; got != want {
		t.Errorf("command returned = %t, want %t", got, want)
	}
	blocks := *m.scrollbackBlocks
	if len(blocks) != 1 {
		t.Fatalf("block count = %d, want 1", len(blocks))
	}
	hint, ok := blocks[0].(hintBlock)
	if !ok {
		t.Fatalf("block = %T, want hintBlock", blocks[0])
	}
	if got, want := hint.text, "unknown command /help"; got != want {
		t.Errorf("hint = %q, want %q", got, want)
	}
}

func TestSubmitCompletesSlashCommand(t *testing.T) {
	for _, busy := range []bool{false, true} {
		m := newOwnedTestModel(t, nil, nil, "", "", Params{})
		m.busy = busy
		m.input.SetWidth(40)
		m.loader = diskLoader{}
		m.input.SetValue("/us 7d")

		next, cmd := m.submit()
		got := next.(model)

		if got.overlay != overlayUsage {
			t.Errorf("overlay = %v, want %v", got.overlay, overlayUsage)
		}
		history := got.history
		if len(history) == 0 {
			t.Fatalf("history length = %d, want > 0", len(history))
		}
		if got, want := history[len(history)-1], "/usage 7d"; got != want {
			t.Errorf("history tail = %q, want %q", got, want)
		}
		if got := strings.Contains(outputText(captureCommand(t, cmd)), "/usage 7d"); !got {
			t.Errorf("canonical command body present = %t, want true", got)
		}
	}
}

func TestBackpressure(t *testing.T) {
	t.Run("ToolEventsReliable", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			events := newToolEventQueue()
			const count = 130
			go func() {
				for i := range count {
					events.enqueue(agent.ToolEvent{OriginalBytes: i})
				}
			}()
			synctest.Wait()
			for i := range count {
				if got, want := events.nextOrDone(nil).(agent.ToolEvent).OriginalBytes, i; got != want {
					t.Errorf("event %d = %d, want %d", i, got, want)
				}
			}
		})
	})

	t.Run("ProgressCoalesced", func(t *testing.T) {
		events := newToolEventQueue()
		events.enqueue(agent.ToolEvent{
			Phase:   agent.ToolProgress,
			CallID:  "exec",
			Name:    "tool",
			AgentID: "a",
			Output:  "first",
		})
		<-events.ready
		events.enqueue(agent.ToolEvent{
			Phase:   agent.ToolProgress,
			CallID:  "exec",
			Name:    "tool",
			AgentID: "a",
			Output:  "latest",
		})
		if got, want := len(events.ready), 0; got != want {
			t.Errorf("queued wakeups = %d, want %d", got, want)
		}
		events.wake()

		if got, want := len(events.pending), 1; got != want {
			t.Fatalf("pending events = %d, want %d", got, want)
		}
		if got, want := events.nextOrDone(nil).(agent.ToolEvent).Output, "latest"; got != want {
			t.Errorf("progress output = %q, want %q", got, want)
		}
	})

	t.Run("ProgressLifecycleBoundary", func(t *testing.T) {
		events := newToolEventQueue()
		events.enqueue(agent.ToolEvent{
			Phase:   agent.ToolProgress,
			CallID:  "exec",
			Name:    "tool",
			AgentID: "a",
			Output:  "first",
		})
		events.enqueue(agent.ToolEvent{
			Phase:   agent.ToolDone,
			Name:    "tool",
			AgentID: "a",
		})
		events.enqueue(agent.ToolEvent{
			Phase:   agent.ToolStart,
			Name:    "tool",
			AgentID: "a",
		})
		events.enqueue(agent.ToolEvent{
			Phase:   agent.ToolProgress,
			CallID:  "exec",
			Name:    "tool",
			AgentID: "a",
			Output:  "latest",
		})

		if got, want := len(events.pending), 4; got != want {
			t.Fatalf("pending events = %d, want %d", got, want)
		}
		if got, want := events.pending[0].(agent.ToolEvent).Output, "first"; got != want {
			t.Errorf("first progress = %q, want %q", got, want)
		}
		if got, want := events.pending[3].(agent.ToolEvent).Output, "latest"; got != want {
			t.Errorf("latest progress = %q, want %q", got, want)
		}
	})

	t.Run("ProgressBounded", func(t *testing.T) {
		events := newToolEventQueue()
		for i := range maxQueuedProgress + 10 {
			events.enqueue(agent.ToolEvent{
				Phase:   agent.ToolProgress,
				CallID:  string(string(rune(i + 1))),
				Name:    "tool",
				AgentID: string(string(rune(i + 1))),
			})
		}
		events.enqueue(agent.ToolEvent{
			Phase:   agent.ToolDone,
			Name:    "tool",
			AgentID: "terminal",
		})

		if got, want := events.progress, maxQueuedProgress; got != want {
			t.Errorf("queued progress = %d, want %d", got, want)
		}
		if got, want := len(events.pending), maxQueuedProgress+1; got != want {
			t.Fatalf("pending events = %d, want %d", got, want)
		}
		for range maxQueuedProgress {
			events.nextOrDone(nil)
		}
		if got, want := events.nextOrDone(nil).(agent.ToolEvent).Phase, agent.ToolDone; got != want {
			t.Errorf("terminal phase = %q, want %q", got, want)
		}
	})

}

func TestCancelKeepsPartialInScrollback(t *testing.T) {
	m := newTestModel(t)
	m.busy = true
	m.turnID = 1

	m, _ = updateModel(m, agent.TurnEvent{
		TurnID: 1,
		Phase:  agent.TurnDelta,
		Delta:  "hello ",
	})
	m, _ = updateModel(m, agent.TurnEvent{
		TurnID: 1,
		Phase:  agent.TurnDelta,
		Delta:  "world",
	})
	if got, want := m.liveResponse, "hello world"; got != want {
		t.Fatalf("liveResponse = %q, want %q", got, want)
	}

	_, cmd := updateModel(m, responseMsg{err: context.Canceled, turnID: 1})
	output := captureCommand(t, cmd)

	if strings.Contains(outputText(output), "context canceled") {
		t.Fatal("bare 'context canceled' errorBlock present; partial should be promoted instead")
	}
	if !strings.Contains(outputText(output), "hello world") {
		t.Fatal("partial text not promoted to scrollback as agentBlock")
	}
	if !strings.Contains(outputText(output), "partial reply") {
		t.Fatal("hintBlock about partial not in history is missing")
	}
}

func TestCancelEmptyPartialShowsError(t *testing.T) {
	m := newTestModel(t)
	m.busy = true
	m.turnID = 1

	_, cmd := updateModel(m, responseMsg{err: context.Canceled, turnID: 1})
	output := captureCommand(t, cmd)

	if !strings.Contains(outputText(output), "context canceled") {
		t.Fatal("empty-partial cancel did not produce an errorBlock")
	}
}

func accountingModel(t *testing.T, usage *supermarket.UsageResponse) model {
	t.Helper()
	a := newTestAgent(t, &agent.Params{})
	m := newOwnedTestModel(t, a, nil, "status-session", "", Params{})
	m.width = 140
	if usage != nil {
		sessionUsage := usage.Session
		lifetimeUsage := usage.Lifetime
		m.sessionUsage = &sessionUsage
		m.lifetimeUsage = &lifetimeUsage
	}
	return m
}

func TestStatusBarCacheRateColor(t *testing.T) {
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(termenv.Ascii) })

	for _, tc := range []struct {
		name   string
		input  *int64
		cached *int64
		warn   bool
	}{
		{"below", usageInt64(1_000), usageInt64(799), true},
		{"boundary", usageInt64(1_000), usageInt64(800), false},
		{"above", usageInt64(1_000), usageInt64(801), false},
		{"uncached", usageInt64(1_000), usageInt64(0), true},
		{"empty", usageInt64(0), usageInt64(0), false},
		{"unknown input", nil, usageInt64(799), false},
		{"unknown cached", usageInt64(1_000), nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := accountingModel(t, &supermarket.UsageResponse{Session: supermarket.UsageTotals{
				InputTokens: tc.input, CachedInputTokens: tc.cached, OutputTokens: usageInt64(50),
			}})
			bar := strings.Split(m.statusBar(), "\n")[2]
			_, after, ok := strings.Cut(bar, "cache ")
			if !ok {
				t.Fatalf("statusBar() = %q, want cached token segment", bar)
			}
			cached, rest, ok := strings.Cut(after, " / ")
			if !ok {
				t.Fatalf("statusBar() = %q, want output separator", bar)
			}
			style := stylePrimary
			if tc.warn {
				style = style.Foreground(working)
			}
			if want := style.Render(ansi.Strip(cached)); !strings.Contains(cached, want) {
				t.Errorf("cached segment = %q, want %q", cached, want)
			}
			if !strings.Contains(ansi.Strip(rest), "out 50") {
				t.Errorf("statusBar() = %q, want output tokens preserved", bar)
			}
		})
	}
}

func TestStatusBarRendersUnknownAccounting(t *testing.T) {
	bar := ansi.Strip(accountingModel(t, nil).statusBar())
	if !strings.Contains(bar, "in — / cache — / out —") {
		t.Errorf("statusBar() = %q, want unknown accounting values", bar)
	}
}

func TestStatusBarCtxLabelStyle(t *testing.T) {
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(termenv.Ascii) })

	m := accountingModel(t, nil)
	rows := strings.Split(m.statusBar(), "\n")
	if got, want := len(rows), 3; got != want {
		t.Fatalf("status rows = %d, want %d", got, want)
	}
	row := rows[1]
	before, _, ok := strings.Cut(row, "ctx ")
	if !ok {
		t.Fatalf("row = %q, want ctx segment", row)
	}
	styled := styleStatus.Render("x")
	want := styled[:strings.Index(styled, "x")]
	if got := lastSGR(before); got != want {
		t.Errorf("sequence before ctx = %q, want %q", got, want)
	}
}

func lastSGR(s string) string {
	last := ""
	for i := 0; i < len(s); {
		j := strings.Index(s[i:], "\x1b[")
		if j < 0 {
			break
		}
		start := i + j
		end := strings.IndexByte(s[start:], 'm')
		if end < 0 {
			break
		}
		last = s[start : start+end+1]
		i = start + end + 1
	}
	return last
}

func ctrlK() tea.KeyMsg { return tea.KeyMsg{Type: tea.KeyCtrlK} }
func ctrlU() tea.KeyMsg { return tea.KeyMsg{Type: tea.KeyCtrlU} }
func ctrlY() tea.KeyMsg { return tea.KeyMsg{Type: tea.KeyCtrlY} }

func TestKillYankRoundTrip(t *testing.T) {
	t.Run("CtrlK", func(t *testing.T) {
		m := newTestModel(t)
		m.input.SetValue("hello world")
		// Place cursor after "hello " (column 5 = after 5 chars).
		m.input.SetCursor(5)

		m, _ = updateModel(m, ctrlK())
		if got, want := m.killBuf, " world"; got != want {
			t.Fatalf("killBuf = %q, want %q", got, want)
		}
		// Textarea should have deleted the text too.
		if got, want := m.input.Value(), "hello"; got != want {
			t.Fatalf("value after ctrl+k = %q, want %q", got, want)
		}

		// Move to end, yank.
		m.input.SetCursor(len(m.input.Value()))
		m, _ = updateModel(m, ctrlY())
		if got, want := m.input.Value(), "hello world"; got != want {
			t.Errorf("value after ctrl+y = %q, want %q", got, want)
		}
	})

	t.Run("CtrlU", func(t *testing.T) {
		m := newTestModel(t)
		m.input.SetValue("hello world")
		m.input.SetCursor(5)

		m, _ = updateModel(m, ctrlU())
		if got, want := m.killBuf, "hello"; got != want {
			t.Fatalf("killBuf = %q, want %q", got, want)
		}
		if got, want := m.input.Value(), " world"; got != want {
			t.Fatalf("value after ctrl+u = %q, want %q", got, want)
		}

		// Yank at current position (beginning of line).
		m, _ = updateModel(m, ctrlY())
		if got, want := m.input.Value(), "hello world"; got != want {
			t.Errorf("value after ctrl+y = %q, want %q", got, want)
		}
	})
}

func TestYankEmptyBufNoop(t *testing.T) {
	m := newTestModel(t)
	m.input.SetValue("untouched")

	m, _ = updateModel(m, ctrlY())
	if got, want := m.input.Value(), "untouched"; got != want {
		t.Errorf("value = %q, want %q", got, want)
	}
}

func TestStatusBarTurnMetrics(t *testing.T) {
	a := newTestAgent(t, &agent.Params{})
	m := newOwnedTestModel(t, a, nil, "status", "/tmp/work", Params{})
	m.width = 100

	lines := strings.Split(ansi.Strip(m.statusBar()), "\n")
	if got, want := len(lines), 3; got != want {
		t.Fatalf("status rows = %d, want %d", got, want)
	}
	wants := []string{
		"test-model",
		"compact 0",
		"in ",
	}
	for i, want := range wants {
		if !strings.Contains(lines[i], want) {
			t.Errorf("status row %d = %q, want substring %q", i+1, lines[i], want)
		}
	}
}

func TestBusListenerNilAgent(t *testing.T) {
	m := newTestModel(t)
	if cmd := m.listenBus(); cmd != nil {
		t.Errorf("command = %T, want nil", cmd)
	}
}

func TestBusListenerStopsWithAgent(t *testing.T) {
	a := newTestAgent(t, &agent.Params{})
	m := newOwnedTestModel(t, a, nil, "", "", Params{})
	if err := shutdownTestAgent(context.WithoutCancel(t.Context()), a); err != nil {
		t.Fatalf("agent shutdown: %v", err)
	}
	if msg := m.listenBus()(); msg != nil {
		t.Errorf("listenBus message = %T, want nil", msg)
	}
}

func TestBusContinuationShowsPendingSenders(t *testing.T) {
	a := newTestAgent(t, &agent.Params{})
	for _, tc := range []struct {
		name  string
		input agent.PendingInput
		want  string
	}{
		{"drained", agent.PendingInput{}, ""},
		{"unattributed", agent.PendingInput{Count: 1}, "notification received"},
		{"one sender", agent.PendingInput{Count: 1, SenderSlugs: []string{"handoff"}}, "message received from handoff"},
		{"multiple senders", agent.PendingInput{Count: 3, SenderSlugs: []string{"handoff", "review"}}, "message received from handoff, review"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newOwnedTestModel(t, a, nil, "", "", Params{})
			m.width = 80
			m, cmd := updateModel(m, tc.input)
			if got := strings.TrimSpace(ansi.Strip(strings.Join(*m.scrollback, ""))); got != tc.want {
				t.Errorf("notification = %q, want %q", got, tc.want)
			}
			if got, want := cmd != nil, tc.input.Count != 0; got != want {
				t.Errorf("continuation scheduled = %t, want %t", got, want)
			}
		})
	}
}

func TestFailedTurnsBackOffBusContinuation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := newOwnedTestModel(t, newTestAgent(t, &agent.Params{}), nil, "sess", "", Params{})
		failed := errors.New("store: journal poisoned by prior I/O error")
		fail := func() tea.Cmd {
			var cmd tea.Cmd
			m.busy = true
			m, cmd = updateModel(m, responseMsg{err: failed})
			return cmd
		}
		var got []time.Duration
		for cmd := fail(); ; cmd = fail() {
			start := time.Now()
			retry, ok := busRetryFrom(cmd)
			if !ok {
				break
			}
			got = append(got, time.Since(start))
			if _, deposit := m.handleBusPending(); deposit != nil {
				t.Fatalf("deposit after %d failures started a command, want it held for the backoff", m.busFailures)
			}
			if _, stale := updateModel(m, busRetryMsg{gen: retry.gen - 1}); stale != nil {
				t.Fatalf("stale retry after %d failures rechecked the bus", m.busFailures)
			}
			if m, cmd = updateModel(m, retry); cmd == nil {
				t.Fatalf("retry after %d failures did not recheck the bus", m.busFailures)
			}
		}
		if want := []time.Duration{time.Second, 5 * time.Second}; !slices.Equal(got, want) {
			t.Errorf("backoff = %v, want %v", got, want)
		}
		paused := func() int {
			return strings.Count(strings.Join(*m.scrollback, "\n"), "auto-continue paused")
		}
		if got := paused(); got != 0 {
			t.Errorf("paused hints with no held input = %d, want 0", got)
		}
		for range 2 {
			m, _ = updateModel(m, busPendingMsg{})
		}
		if got := paused(); got != 1 {
			t.Errorf("paused hints after held deposits = %d, want 1", got)
		}

		m.busy = true
		m, _ = updateModel(m, responseMsg{text: "ok"})
		if _, cmd := m.handleBusPending(); cmd == nil {
			t.Error("deposit after a successful turn did not start a pending check")
		}
	})
}

func busRetryFrom(cmd tea.Cmd) (busRetryMsg, bool) {
	if cmd == nil {
		return busRetryMsg{}, false
	}
	msg := cmd()
	if batch, ok := msg.(tea.BatchMsg); ok {
		for _, child := range batch {
			if retry, ok := busRetryFrom(child); ok {
				return retry, true
			}
		}
	}
	retry, ok := msg.(busRetryMsg)
	return retry, ok
}

func newOwnedTestModel(t *testing.T, a *agent.Agent, events *toolEventQueue, session, cwd string, p Params) model {
	t.Helper()
	if a != nil {
		status, err := requestRuntimeStatus(t.Context(), a)
		if err != nil {
			t.Fatalf("runtime status: %v", err)
		}
		p.InitialStatus = status
	}
	m := newModel(a, events, session, cwd, p)
	m.lifecycle = newTestSessionLifecycle(t)
	return m
}

func newTestModel(t *testing.T) model {
	t.Helper()
	ta := textarea.New()
	ta.SetWidth(80)
	ta.Focus()
	return model{
		input:            ta,
		historyIdx:       -1,
		scrollback:       &[]string{},
		scrollbackBlocks: &[]block{},
		registry:         newRegistry(),
		panelFocus:       -1,
		loader:           diskLoader{},
		lifecycle:        newTestSessionLifecycle(t),
	}
}

func updateModel(m model, msg tea.Msg) (model, tea.Cmd) {
	next, cmd := m.Update(msg)
	got, ok := next.(model)
	if !ok {
		panic("unexpected model")
	}
	return got, cmd
}

func TestBackpressurePreservesLifecycleReducerTransitions(t *testing.T) {
	events := newToolEventQueue()
	dispatchID := string("dispatch")
	explicitID := string("explicit")
	events.enqueue(agent.SubagentEvent{
		Phase: agent.SubagentStarted,
		ID:    dispatchID,
		Slug:  "child",
	})
	for i := range maxQueuedProgress {
		events.enqueue(agent.ToolEvent{
			Phase:   agent.ToolProgress,
			CallID:  string(fmt.Sprintf("progress-%d", i)),
			AgentID: "progress",
			Name:    "tool_bash",
			Output:  "progress",
		})
	}
	events.enqueue(agent.ToolEvent{
		Phase:    agent.ToolStart,
		CallID:   explicitID,
		AgentID:  dispatchID,
		TaskSlug: "explicit",
		Name:     "tool_bash",
	})
	events.enqueue(agent.ToolEvent{
		Phase:    agent.ToolDone,
		CallID:   explicitID,
		AgentID:  dispatchID,
		TaskSlug: "explicit",
		Name:     "tool_bash",
		Terminal: agent.Terminal{Outcome: agent.OutcomeOK},
	})
	events.enqueue(agent.SubagentEvent{
		Phase: agent.SubagentFinished,
		ID:    dispatchID,
		Slug:  "child",
	})

	seen := make(map[string]int)
	m := newTestModel(t)
	for range maxQueuedProgress + 4 {
		msg := events.nextOrDone(nil)
		switch ev := msg.(type) {
		case agent.ToolEvent:
			if ev.Phase == agent.ToolStart || ev.Phase == agent.ToolDone {
				seen[string(ev.Phase)]++
			}
		case agent.SubagentEvent:
			seen[fmt.Sprintf("subagent-%d", ev.Phase)]++
		}
		m, _ = updateModel(m, msg)
	}
	for key, want := range map[string]int{"start": 1, "done": 1, "subagent-1": 1, "subagent-2": 1} {
		if got := seen[key]; got != want {
			t.Errorf("%s events = %d, want %d", key, got, want)
		}
	}
	if got, want := len(m.registry.rows), 1; got != want {
		t.Errorf("live rows after drain = %d, want %d", got, want)
	}
	if got, want := m.registry.byID[mainAgentID] != nil, true; got != want {
		t.Errorf("main row present = %t, want %t", got, want)
	}
}

func TestRecordHistory(t *testing.T) {
	t.Run("Appends", func(t *testing.T) {
		var m model
		m.historyIdx = 7
		m.recordHistory("a")
		m.recordHistory("b")
		if got, want := len(m.history), 2; got != want {
			t.Errorf("len(history) = %d, want %d", got, want)
		}
		if got, want := m.history[1], "b"; got != want {
			t.Errorf("history[1] = %q, want %q", got, want)
		}
		if got, want := m.historyIdx, -1; got != want {
			t.Errorf("historyIdx = %d, want %d", got, want)
		}
	})

	t.Run("DupOfLastNoOp", func(t *testing.T) {
		m := model{history: []string{"a"}, historyIdx: 3}
		m.recordHistory("a")
		if got, want := len(m.history), 1; got != want {
			t.Errorf("len(history) = %d, want %d", got, want)
		}
		if got, want := m.historyIdx, -1; got != want {
			t.Errorf("historyIdx = %d, want %d", got, want)
		}
	})

	t.Run("EmptyNotSkipped", func(t *testing.T) {
		m := model{history: []string{"a"}}
		m.recordHistory("")
		if got, want := len(m.history), 2; got != want {
			t.Errorf("len(history) = %d, want %d", got, want)
		}
		if got, want := m.history[1], ""; got != want {
			t.Errorf("history[1] = %q, want %q", got, want)
		}
	})

	t.Run("TrimsToMax", func(t *testing.T) {
		var m model
		for i := range historyMax + 5 {
			m.recordHistory(string(rune('a' + i%26)))
		}
		if got, want := len(m.history), historyMax; got != want {
			t.Errorf("len(history) = %d, want %d", got, want)
		}
	})
}

func TestHistoryPrev(t *testing.T) {
	t.Run("EmptyHistory", func(t *testing.T) {
		m := newTestModel(t)
		if got, want := m.historyPrev(), false; got != want {
			t.Errorf("historyPrev() = %v, want %v", got, want)
		}
	})

	t.Run("MidEdit", func(t *testing.T) {
		m := newTestModel(t)
		m.history = []string{"one"}
		m.input.SetValue("typing")
		if got, want := m.historyPrev(), false; got != want {
			t.Errorf("historyPrev() = %v, want %v", got, want)
		}
		if got, want := m.input.Value(), "typing"; got != want {
			t.Errorf("input = %q, want %q", got, want)
		}
	})

	t.Run("WalksBackAndSwallowsAtOldest", func(t *testing.T) {
		m := newTestModel(t)
		m.history = []string{"one", "two", "three"}
		steps := []struct {
			wantIdx   int
			wantInput string
		}{
			{2, "three"}, // live line jumps to newest
			{1, "two"},   // step back
			{0, "one"},   // step back to oldest
			{0, "one"},   // at oldest: swallow, do not move
		}
		for i, s := range steps {
			if got, want := m.historyPrev(), true; got != want {
				t.Errorf("step %d: historyPrev() = %v, want %v", i, got, want)
			}
			if got, want := m.historyIdx, s.wantIdx; got != want {
				t.Errorf("step %d: historyIdx = %d, want %d", i, got, want)
			}
			if got, want := m.input.Value(), s.wantInput; got != want {
				t.Errorf("step %d: input = %q, want %q", i, got, want)
			}
		}
	})
}

func TestHistoryNext(t *testing.T) {
	t.Run("NotBrowsing", func(t *testing.T) {
		m := newTestModel(t)
		m.history = []string{"one"}
		if got, want := m.historyNext(), false; got != want {
			t.Errorf("historyNext() = %v, want %v", got, want)
		}
	})

	t.Run("WalksForwardAndExitClears", func(t *testing.T) {
		m := newTestModel(t)
		m.history = []string{"one", "two", "three"}
		m.historyIdx = 0
		m.input.SetValue("one")
		steps := []struct {
			wantIdx   int
			wantInput string
		}{
			{1, "two"},   // step forward
			{2, "three"}, // step forward to newest
			{-1, ""},     // past newest: exit recall, clear line
		}
		for i, s := range steps {
			if got, want := m.historyNext(), true; got != want {
				t.Errorf("step %d: historyNext() = %v, want %v", i, got, want)
			}
			if got, want := m.historyIdx, s.wantIdx; got != want {
				t.Errorf("step %d: historyIdx = %d, want %d", i, got, want)
			}
			if got, want := m.input.Value(), s.wantInput; got != want {
				t.Errorf("step %d: input = %q, want %q", i, got, want)
			}
		}
	})
}

func TestToolHeader(t *testing.T) {
	tests := []struct {
		verb string
	}{
		{"%"},
		{"read"},
		{"write"},
		{"edit"},
		{"search"},
		{"fetch"},
		{"custom"},
	}
	for _, tt := range tests {
		if got, want := toolHeader(tt.verb, ""), styleToolHead.Render(tt.verb); got != want {
			t.Errorf("toolHeader(%q) = %q, want %q", tt.verb, got, want)
		}
	}

	t.Run("Detail", func(t *testing.T) {
		want := styleToolHead.Render("read") +
			styleToolHead.Render("(") + styleToolDetail.Render("foo.go") + styleToolHead.Render(")")
		if got := toolHeader("read", "foo.go"); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
	t.Run("BashDetailNoParens", func(t *testing.T) {
		want := styleToolHead.Render("%") + " " + styleToolDetail.Render("echo hi")
		if got := toolHeader("%", "echo hi"); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
}

func TestShortenHome(t *testing.T) {
	t.Setenv("HOME", "/home/test")
	tests := []struct {
		p    string
		want string
	}{
		{"/home/test/p/yah", "~/p/yah"},
		{"/home/test", "~"},
		{"/etc/passwd", "/etc/passwd"},         // no home prefix: unchanged
		{"/home/testx/foo", "/home/testx/foo"}, // sibling dir: no prefix match
	}
	for _, tt := range tests {
		if got := shortenHome(tt.p); got != tt.want {
			t.Errorf("shortenHome(%q) = %q, want %q", tt.p, got, tt.want)
		}
	}
}

type commandModel struct {
	cmd  tea.Cmd
	msgs *[]tea.Msg
}

func (m commandModel) Init() tea.Cmd { return tea.Sequence(m.cmd, tea.Quit) }
func (m commandModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	*m.msgs = append(*m.msgs, msg)
	return m, nil
}
func (commandModel) View() string { return "" }

type commandResult struct {
	output string
	msgs   []tea.Msg
	err    error
}

func runNativeCommand(ctx context.Context, cmd tea.Cmd) commandResult {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var (
		out  bytes.Buffer
		msgs []tea.Msg
	)
	p := tea.NewProgram(commandModel{cmd: cmd, msgs: &msgs},
		tea.WithInput(nil), tea.WithOutput(&out), tea.WithoutSignalHandler(), tea.WithContext(ctx))
	_, err := p.Run()
	return commandResult{
		output: out.String(),
		msgs:   msgs,
		err:    err,
	}
}

func (r commandResult) messages(t *testing.T) []tea.Msg {
	t.Helper()
	if r.err != nil {
		t.Fatalf("run native command: %v", r.err)
	}
	return r.msgs
}

func collectMsgs(t *testing.T, cmd tea.Cmd) []tea.Msg {
	t.Helper()
	return runNativeCommand(t.Context(), cmd).messages(t)
}

func captureCommand(t *testing.T, cmd tea.Cmd) string {
	t.Helper()
	if cmd == nil {
		t.Fatalf("missing output command")
	}
	r := runNativeCommand(t.Context(), cmd)
	r.messages(t)
	return r.output
}

func outputText(output string) string {
	return strings.ReplaceAll(ansi.Strip(output), "\r\n", "\n")
}

func assertReplay(t *testing.T, output string, payloads ...string) {
	t.Helper()
	if got, want := strings.Count(output, "\x1b[2J"), 1; got != want {
		t.Fatalf("clear-screen count = %d, want %d", got, want)
	}
	pos := strings.Index(output, "\x1b[2J")
	for _, payload := range payloads {
		next := strings.Index(output[pos:], payload)
		if next < 0 {
			t.Fatalf("missing ordered replay payload %q", payload)
		}
		pos += next + len(payload)
	}
}

func TestResizeRepaintsHistory(t *testing.T) {
	m := newTestModel(t)
	m.ready = true
	m.width = 220
	m.height = 24
	*m.scrollback = []string{"first block\n", "second block\n"}
	_, cmd := updateModel(m, tea.WindowSizeMsg{Width: 110, Height: 24})
	assertReplay(t, captureCommand(t, cmd), "first block", "second block")
	control := captureCommand(t, m.repaint())
	if !strings.Contains(control, "first block") || !strings.Contains(control, "second block") {
		t.Errorf("control output = %q, want history payloads", control)
	}
	if got, want := strings.Contains(control, "\x1b[2J"), false; got != want {
		t.Errorf("control clears = %t, want %t", got, want)
	}
}

func TestRepaintGuards(t *testing.T) {
	for _, tt := range []struct {
		name   string
		ready  bool
		height int
		msg    tea.Msg
		banner bool
	}{
		{"UnchangedResize", true, 24, tea.WindowSizeMsg{Width: 80, Height: 24}, false},
		{"PreReadyResize", false, 24, tea.WindowSizeMsg{Width: 80, Height: 24}, true},
		{"NoHeightResize", true, 24, tea.WindowSizeMsg{Width: 90, Height: 0}, false},
		{"NoHeightCtrlL", false, 0, tea.KeyMsg{Type: tea.KeyCtrlL}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := newTestModel(t)
			m.ready, m.width, m.height = tt.ready, 80, tt.height
			*m.scrollback = []string{"prior history\n"}
			_, cmd := updateModel(m, tt.msg)
			if !tt.banner {
				if cmd != nil {
					t.Errorf("command = %T, want nil", cmd)
				}
				return
			}
			output := captureCommand(t, cmd)
			if got, want := strings.Contains(output, "\x1b[2J"), false; got != want {
				t.Errorf("pre-ready clear = %t, want %t", got, want)
			}
			if got, want := strings.Contains(output, "prior history"), false; got != want {
				t.Errorf("pre-ready replay = %t, want %t", got, want)
			}
		})
	}
	m := newTestModel(t)
	if cmd := m.repaint(); cmd != nil {
		t.Errorf("no-height repaint = %T, want nil", cmd)
	}
}

func TestResizeRerendersUserBlock(t *testing.T) {
	m := newTestModel(t)
	m.ready = true
	m.width = 80
	m.height = 24
	m.printBlock(userBlock{strings.Repeat("word ", 8)})

	next, _ := updateModel(m, tea.WindowSizeMsg{Width: 18, Height: 24})
	if got, want := next.scrollback != nil, true; got != want {
		t.Fatalf("scrollback non-nil = %t, want %t", got, want)
	}
	if got, want := len(*next.scrollback), 1; got < want {
		t.Fatalf("scrollback length = %d, want >= %d", got, want)
	}
	contentLines := 0
	for i, line := range strings.Split(ansi.Strip((*next.scrollback)[0]), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		contentLines++
		if got, want := line, "  │ "; !strings.HasPrefix(got, want) {
			t.Errorf("resized user line %d = %q, want prefix %q", i, got, want)
		}
		if got, want := ansi.StringWidth(line), next.width; got > want {
			t.Errorf("resized user line %d width = %d, want <= %d", i, got, want)
		}
	}
	if got, want := contentLines > 1, true; got != want {
		t.Errorf("resized user block has multiple content lines = %t, want %t", got, want)
	}
}

func TestRepaintGrounding(t *testing.T) {
	for _, tt := range []struct {
		name          string
		blocks        []string
		width, height int
		want          string
	}{
		{"Empty", nil, 80, 3, "\n\n\n"},
		{"Short", []string{"one\n", "two\n"}, 80, 4, "\n\none\ntwo\n"},
		{"Tail", []string{"old\n", "one\n", "two\n"}, 80, 2, "one\ntwo\n"},
		{"Wrapped", []string{"old\n", "123456789\n"}, 4, 3, "123456789\n"},
		{"WholeBlockOvershoot", []string{"old\n", "one\ntwo\nthree\n"}, 80, 2, "one\ntwo\nthree\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := model{
				height:     tt.height,
				width:      tt.width,
				scrollback: &tt.blocks,
			}
			raw := captureCommand(t, m.repaint())
			if got, want := strings.Count(raw, "\r\n"), strings.Count(tt.want, "\n"); got != want {
				t.Errorf("printed rows = %d, want %d", got, want)
			}
			output := outputText(raw)
			if got, want := strings.Contains(output, tt.want), true; got != want {
				t.Errorf("output = %q, want payload %q", output, tt.want)
			}
			if strings.Contains(output, "old") {
				t.Errorf("recent output = %q, want old block omitted", output)
			}
		})
	}
}

func TestCtrlLReplaysBlocks(t *testing.T) {
	m := newTestModel(t)
	m.height = 24
	*m.scrollback = []string{"first block\n", "second block\n"}
	_, cmd := updateModel(m, tea.KeyMsg{Type: tea.KeyCtrlL})
	assertReplay(t, captureCommand(t, cmd), "first block", "second block")
}

func TestChatEditorRepaintsAfterExit(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "chat.md")
	if err := os.WriteFile(path, []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := newTestModel(t)
	m.height = 24
	m.chatEditPath = path

	next, cmd := m.Update(editorFinishedMsg{kind: editorChat})
	if got := next.(*model); got.chatEditPath != "" {
		t.Fatal("chatEditPath not cleared after finish")
	}

	assertReplay(t, captureCommand(t, cmd), strings.Repeat("\r\n", 24))
}

func TestEditorExitSnapshotsReplayBeforeHint(t *testing.T) {
	for _, height := range []int{0, 4} {
		t.Run(fmt.Sprintf("Height%d", height), func(t *testing.T) {
			m := newTestModel(t)
			m.height = height
			*m.scrollback = []string{"first history\n", "second history\n"}
			_, cmd := m.Update(editorFinishedMsg{kind: editorChat, err: errors.New("editor stopped")})
			output := captureCommand(t, cmd)
			if height > 0 {
				assertReplay(t, output, "first history", "second history", "edit: editor exited without saving")
			} else {
				assertReplay(t, output, "edit: editor exited without saving")
				if strings.Contains(output, "history") {
					t.Errorf("no-height output = %q, want no history", output)
				}
			}
			if got, want := strings.Count(output, "edit: editor exited without saving"), 1; got != want {
				t.Errorf("hint count = %d, want %d", got, want)
			}
		})
	}
}

func TestToolStartFlushesIntermediateResponse(t *testing.T) {
	for _, tc := range []struct {
		name string
		ev   agent.ToolEvent
	}{
		{"plain", agent.ToolEvent{
			Phase:  agent.ToolStart,
			Name:   "tool_bash",
			Detail: "ls",
		}},
		{"task", agent.ToolEvent{
			Phase:    agent.ToolStart,
			Name:     "tool_subagent",
			TaskSlug: "child",
			CallID:   "child",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestModel(t)
			m.width = 80
			m.busy = true
			m.liveResponse = "intermediate generation"

			got, cmd := updateModel(m, tc.ev)

			if cmd == nil {
				t.Fatal("nil cmd after ToolStart, want listen and flush")
			}
			if got.liveResponse != "" {
				t.Errorf("liveResponse = %q, want empty after flush", got.liveResponse)
			}
			flat := ansi.Strip(strings.Join(*got.scrollback, "\n"))
			if !strings.Contains(flat, "intermediate generation") {
				t.Errorf("scrollback = %q, want the intermediate generation flushed ahead of the tool (#818)", flat)
			}
			if got, want := len(*got.scrollbackBlocks), 1; got != want {
				t.Fatalf("scrollbackBlocks = %d, want %d", got, want)
			}
			if _, ok := (*got.scrollbackBlocks)[0].(agentBlock); !ok {
				t.Errorf("flushed block = %T, want agentBlock", (*got.scrollbackBlocks)[0])
			}
		})
	}
}

func TestToolStartWithoutVisibleResponsePrintsNothing(t *testing.T) {
	for name, response := range map[string]string{"empty": "", "whitespace": "\n\n"} {
		t.Run(name, func(t *testing.T) {
			m := newTestModel(t)
			m.width = 80
			m.busy = true
			m.liveResponse = response

			got, _ := updateModel(m, agent.ToolEvent{Phase: agent.ToolStart, Name: "tool_yield"})

			if n := len(*got.scrollback); n != 0 {
				t.Errorf("scrollback = %q, want empty without visible text", *got.scrollback)
			}
			if got.liveResponse != "" {
				t.Errorf("liveResponse = %q, want empty after tool start", got.liveResponse)
			}
		})
	}
}

func TestEventSinkFiltersChildTurnsAndCoalescesRootDeltas(t *testing.T) {
	sink := NewEventSink()
	sink.Publish(agent.Event{Kind: agent.EventTurn, Turn: agent.TurnEvent{
		AgentID: "child",
		TurnID:  3,
		Phase:   agent.TurnDelta,
		Delta:   "child",
	}})
	select {
	case <-sink.queue.ready:
		t.Fatal("child turn queued, want filtered")
	default:
	}

	sink.Publish(agent.Event{Kind: agent.EventTurn, Turn: agent.TurnEvent{TurnID: 4, Phase: agent.TurnQueued}})
	sink.Publish(agent.Event{Kind: agent.EventTurn, Turn: agent.TurnEvent{
		TurnID: 4,
		Phase:  agent.TurnDelta,
		Delta:  "one",
	}})
	sink.Publish(agent.Event{Kind: agent.EventTurn, Turn: agent.TurnEvent{
		TurnID: 4,
		Phase:  agent.TurnDelta,
		Delta:  " two",
	}})

	queued, ok := sink.queue.nextOrDone(nil).(agent.TurnEvent)
	if !ok {
		t.Fatalf("queued message type = %T, want agent.TurnEvent", queued)
	}
	if got, want := queued.Phase, agent.TurnQueued; got != want {
		t.Errorf("phase = %v, want %v", got, want)
	}
	msg, ok := sink.queue.nextOrDone(nil).(agent.TurnEvent)
	if !ok {
		t.Fatalf("delta message type = %T, want agent.TurnEvent", msg)
	}
	if got, want := msg.Delta, "one two"; got != want {
		t.Errorf("delta = %q, want %q", got, want)
	}
}

func TestTurnEventsBeforeAdmissionAreReplayedForAdmittedID(t *testing.T) {
	lifecycle := newSessionLifecycle()
	m := model{
		lifecycle: &lifecycle, busy: true, admissionPending: true,
		earlyTurnEvents: make(map[agent.TurnID][]agent.TurnEvent),
		scrollback:      &[]string{}, scrollbackBlocks: &[]block{},
	}
	result := &agent.TurnResult{Outcome: agent.TurnFinal, Text: "answer"}
	for _, event := range []agent.TurnEvent{
		{TurnID: 7, Phase: agent.TurnQueued},
		{TurnID: 7, Phase: agent.TurnStarted},
		{
			TurnID: 7,
			Phase:  agent.TurnDelta,
			Delta:  "answer",
		},
		{
			TurnID: 7,
			Phase:  agent.TurnFinished,
			Result: result,
		},
	} {
		next, _ := m.Update(event)
		m = next.(model)
	}

	next, _ := m.Update(turnAdmissionMsg{id: 7})
	m = next.(model)
	if m.busy {
		t.Errorf("busy = true, want false")
	}
	if m.earlyTurnEvents != nil {
		t.Errorf("early events = %v, want nil", m.earlyTurnEvents)
	}
	if got, want := strings.Count(strings.Join(*m.scrollback, "\n"), "answer"), 1; got != want {
		t.Errorf("answer count = %d, want %d", got, want)
	}
	next, cmd := m.Update(turnAdmissionMsg{id: 7})
	m = next.(model)
	if cmd != nil || len(*m.scrollbackBlocks) != 1 {
		t.Errorf("duplicate admission command = %v, blocks = %d; want nil, 1", cmd, len(*m.scrollbackBlocks))
	}
}

func TestTurnAdmissionErrorClearsPendingLifecycle(t *testing.T) {
	lifecycle := newSessionLifecycle()
	m := model{
		lifecycle: &lifecycle, busy: true, admissionPending: true, cancelPending: true,
		earlyTurnEvents: map[agent.TurnID][]agent.TurnEvent{7: {{TurnID: 7, Phase: agent.TurnQueued}}},
		scrollback:      &[]string{}, scrollbackBlocks: &[]block{},
	}
	next, _ := m.Update(turnAdmissionMsg{err: context.Canceled})
	m = next.(model)
	if m.busy || m.cancelPending || m.admissionPending || m.earlyTurnEvents != nil {
		t.Errorf("state = busy %t, cancel %t, admission %t, early %v", m.busy, m.cancelPending, m.admissionPending, m.earlyTurnEvents)
	}
}

func TestTurnEventRejectsStaleTurnID(t *testing.T) {
	m := model{
		busy:         true,
		turnID:       9,
		liveResponse: "current",
	}
	next, _ := m.Update(agent.TurnEvent{
		TurnID: 8,
		Phase:  agent.TurnDelta,
		Delta:  " stale",
	})
	m = next.(model)
	if got, want := m.liveResponse, "current"; got != want {
		t.Errorf("live response = %q, want %q", got, want)
	}
}

func TestStatusBarLayout(t *testing.T) {
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(termenv.Ascii) })
	m := accountingModel(t, &supermarket.UsageResponse{Session: supermarket.UsageTotals{
		InputTokens: usageInt64(120_000), CachedInputTokens: usageInt64(100_000), OutputTokens: usageInt64(8_000),
	}})
	m.runtimeStatus.Model = *lookupBoundTestModel(t, "gpt-6.1-sol")
	m.runtimeStatus.Effort = llm.EffortHigh
	m.runtimeStatus.ThinkingBudget = 16_000
	m.runtimeStatus.SpeedMode = llm.Fast
	m.runtimeStatus.ContextFill = 0.36
	m.runtimeStatus.Compactions = 2
	m.runtimeStatus.TokPerSec = 42
	m.cwd = "/tmp/项目/yah"
	now := time.Unix(1_700_000_000, 0)
	m.codexSelectedAccount = "account"
	m.codexQuotas = map[string]proxy.CodexQuotaSnapshot{"account": {
		ObservedAt: &now, Primary: &proxy.CodexQuotaWindow{UsedPercent: quotaInt(24), WindowMinutes: usageInt64(300)},
	}}
	for _, tt := range []struct {
		name    string
		profile string
		suffix  string
	}{
		{name: "Default", profile: "default"},
		{
			name:    "Custom",
			profile: "review",
			suffix:  " (review)",
		},
	} {
		for _, width := range []int{160, 100, 80, 60, 40, 20, 5, 1, 0} {
			t.Run(fmt.Sprintf("%sWidth%d", tt.name, width), func(t *testing.T) {
				m.width = width
				m.runtimeStatus.SystemProfile = tt.profile
				bar := m.statusBar()
				rows := strings.Split(bar, "\n")
				if got, want := len(rows), 3; got != want {
					t.Fatalf("rows = %d, want %d", got, want)
				}
				for _, row := range rows {
					if width > 0 && !strings.HasSuffix(row, " ") {
						t.Errorf("row = %q, want right padding", row)
					}
					if got := lipgloss.Width(row); got > width {
						t.Errorf("row width = %d, want <= %d", got, width)
					}
				}
				plain := ansi.Strip(bar)
				for _, absent := range []string{"dangerous", "compacts[", "auto", "route", "temperature", " · ", "quota: "} {
					if strings.Contains(plain, absent) {
						t.Errorf("status = %q, want no %q", plain, absent)
					}
				}
				if width >= 80 {
					for _, want := range []string{"gpt-6.1-sol", "fast", "ctx", "36%", "cdx 24%", "rate 42 tok/s"} {
						if !strings.Contains(plain, want) {
							t.Errorf("status = %q, want %q", plain, want)
						}
					}
					plainRows := strings.Split(plain, "\n")
					if !strings.HasSuffix(plainRows[2], "cdx 24% ") {
						t.Errorf("third row = %q, want quota on right", plainRows[2])
					}
					if !strings.HasSuffix(plainRows[1], "fast   rate 42 tok/s ") {
						t.Errorf("second row = %q, want fast before rate on right", plainRows[1])
					}
				}
				if width >= 80 {
					want := "(" + m.cwd + ")" + tt.suffix + " "
					if !strings.HasSuffix(ansi.Strip(rows[0]), want) {
						t.Errorf("first row = %q, want suffix %q", rows[0], want)
					}
					styled := "(" + stylePrimary.Render(m.cwd) + ")" + tt.suffix + " "
					if !strings.HasSuffix(rows[0], styled) {
						t.Errorf("first row = %q, want styled suffix %q", rows[0], styled)
					}
				}
				if width == 160 {
					for _, want := range []string{"gpt-6.1-sol (high)   think 16k", "compact 2", "in 120k / cache 100k / out 8k", "ctx ▰▰▰▱▱▱▱▱ 36%   compact 2"} {
						if !strings.Contains(plain, want) {
							t.Errorf("status = %q, want %q", plain, want)
						}
					}
					if !strings.Contains(bar, stylePrimaryBold.Render("gpt-6.1-sol")) {
						t.Errorf("status = %q, want bright bold model", bar)
					}
					if !strings.Contains(bar, stylePrimary.Foreground(accent).Render("▰▰▰▱▱▱▱▱")) {
						t.Errorf("status = %q, want teal meter", bar)
					}
				}
				if width <= 40 && strings.Contains(plain, "▰") {
					t.Errorf("status = %q, want meter omitted", plain)
				}
			})
		}
	}
}

func TestStatusBarAbsentTelemetry(t *testing.T) {
	m := accountingModel(t, nil)
	m.runtimeStatus.Effort = ""
	m.runtimeStatus.ThinkingBudget = 0
	m.runtimeStatus.TokPerSec = 0
	bar := ansi.Strip(m.statusBar())
	for _, label := range []string{"quota", "rate", "think", "default", "()", "fast"} {
		if strings.Contains(bar, label) {
			t.Errorf("status = %q, want no unavailable %q", bar, label)
		}
	}
}

func TestStatusBarFastWithoutRate(t *testing.T) {
	m := accountingModel(t, nil)
	for _, tc := range []struct {
		name      string
		mode      llm.SpeedMode
		recursive bool
		want      string
	}{
		{"Fast", llm.Fast, false, "fast "},
		{"UltraFast", llm.UltraFast, false, "ultrafast "},
		{"RecursiveFast", llm.Fast, true, "fast* "},
		{"RecursiveUltraFast", llm.UltraFast, true, "ultrafast* "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m.runtimeStatus.SpeedMode = tc.mode
			m.runtimeStatus.SpeedRecursive = tc.recursive
			m.runtimeStatus.TokPerSec = 0
			rows := strings.Split(ansi.Strip(m.statusBar()), "\n")
			if strings.Contains(rows[0], "fast") {
				t.Errorf("first row = %q, want speed absent", rows[0])
			}
			if !strings.HasSuffix(rows[1], tc.want) || strings.Contains(rows[1], "rate") {
				t.Errorf("second row = %q, want speed %q without rate", rows[1], tc.want)
			}
		})
	}
}

func TestLiveSpacingMatchesReplay(t *testing.T) {
	m := newTestModel(t)
	m.width, m.height = 80, 24
	var cmds []tea.Cmd
	for _, b := range []block{
		toolBlock{verb: "read", detail: "first"},
		toolBlock{verb: "read", detail: "second"},
		agentBlock{text: "model response"},
	} {
		cmds = append(cmds, m.printBlock(b))
	}
	want := ansi.Strip(strings.Join(*m.scrollback, ""))
	for _, cmd := range []tea.Cmd{tea.Sequence(cmds...), m.repaint()} {
		got := outputText(captureCommand(t, cmd))
		if !strings.Contains(got, want) {
			t.Errorf("output = %q, want spacing %q", got, want)
		}
	}
	agentText := ansi.Strip((*m.scrollback)[2])
	if !strings.HasPrefix(agentText, "\n") || !strings.HasSuffix(agentText, "\n\n") {
		t.Errorf("agent block = %q, want surrounding blank lines", agentText)
	}
	if strings.Contains(ansi.Strip(strings.Join((*m.scrollback)[:2], "")), "\n\n") {
		t.Errorf("tool rows = %q, want tightly stacked rows", (*m.scrollback)[:2])
	}
}

func TestForegroundBashPromotion(t *testing.T) {
	m := newTestModel(t)
	ev := agent.ToolEvent{
		Phase:     agent.ToolStart,
		CallID:    "call",
		Name:      tools.BashName,
		Detail:    "generate report",
		StartedAt: time.Unix(100, 0),
		Timeout:   time.Minute,
	}
	m, _ = updateModel(m, ev)
	if m.liveTool == nil {
		t.Fatal("foreground tool after start = nil, want live header")
	}
	main := m.registry.byID[mainAgentID]
	ev.Phase, ev.TaskSlug = agent.ToolPromoted, "report"
	m, _ = updateModel(m, ev)
	if m.liveTool != nil || len(main.activity) != 0 {
		t.Error("foreground activity still visible after promotion")
	}
	task := m.registry.byID["task:call"]
	if task == nil || task.label != ev.TaskSlug || !task.startedAt.Equal(ev.StartedAt) || task.timeout != ev.Timeout {
		t.Fatalf("promoted task = %+v, want original timing and task slug", task)
	}

	ev.Phase, ev.Output = agent.ToolProgress, "report ready\n"
	m, _ = updateModel(m, ev)
	rows := m.live().Rows
	if len(rows) != 2 {
		t.Fatal("want main and task rows after progress")
	}
	if got, want := rows[1].Preview, "→ bash generate report\nreport ready"; got != want {
		t.Errorf("task preview after progress = %q, want %q", got, want)
	}

	m, _ = updateModel(m, agent.ToolEvent{
		Phase:  agent.ToolStart,
		CallID: "next",
		Name:   tools.ReadName,
	})
	ev.Phase, ev.Terminal.Outcome = agent.ToolDone, agent.OutcomeOK
	m, _ = updateModel(m, ev)
	if got, want := len(m.live().Rows), 1; got != want {
		t.Errorf("live rows after task completion = %d, want %d", got, want)
	}
	if got, want := m.liveTool != nil, true; got != want {
		t.Errorf("unrelated foreground header kept after task completion = %t, want %t", got, want)
	}
	if got, want := len(*m.scrollback), 0; got != want {
		t.Errorf("scrollback blocks after task completion = %d, want %d", got, want)
	}
}

func TestToolDoneResizesSummary(t *testing.T) {
	m := newTestModel(t)
	m.ready, m.width, m.height = true, 24, 24
	m.tools = map[string]tools.Display{tools.ReadName: displayFor(t, tools.ReadTool())}
	path := "a/long/path/that/needs/space.txt"
	ev := agent.ToolEvent{
		Name:   tools.ReadName,
		Detail: path,
		Input:  jsontext.Value(`{"path":"` + path + `"}`),
	}
	ev.Phase = agent.ToolStart
	m, _ = updateModel(m, ev)
	live := ansi.Strip(m.liveTool.render(m.width))
	ev.Phase, ev.Output, ev.Terminal.Outcome = agent.ToolDone, "first\nsecond\n", agent.OutcomeOK
	m, _ = updateModel(m, ev)
	if got, want := m.liveTool == nil, true; got != want {
		t.Errorf("live tool cleared = %t, want %t", got, want)
	}
	if got, want := ansi.Strip((*m.scrollback)[0]), live+"\n"; got != want {
		t.Errorf("completed header = %q, want %q", got, want)
	}
	m, _ = updateModel(m, tea.WindowSizeMsg{Width: 120, Height: 24})
	if got, want := ansi.Strip((*m.scrollback)[0]), "  read("+path+" · 13 B · 2 lines)\n"; got != want {
		t.Errorf("resized header = %q, want %q", got, want)
	}
	m, _ = updateModel(m, tea.WindowSizeMsg{Width: 24, Height: 24})
	if got, want := ansi.Strip((*m.scrollback)[0]), live+"\n"; got != want {
		t.Errorf("narrow header = %q, want %q", got, want)
	}
}

func TestUnregisteredToolLabelInLiveViewAndScrollback(t *testing.T) {
	m := newTestModel(t)
	m.ready, m.width, m.height = true, 80, 24
	ev := agent.ToolEvent{
		Phase:        agent.ToolStart,
		CallID:       "call",
		Name:         "toolash",
		Unregistered: true,
	}
	const label = `  unregistered tool: "toolash"`
	m, _ = updateModel(m, ev)
	if got, want := strings.Contains(ansi.Strip(m.View()), "\n"+label+"\n"), true; got != want {
		t.Errorf("live view contains %q = %t, want %t", label, got, want)
	}
	ev.Phase, ev.Terminal.Outcome = agent.ToolDone, agent.OutcomeError
	m, _ = updateModel(m, ev)
	m, _ = updateModel(m, tea.WindowSizeMsg{Width: 120, Height: 24})
	if got, want := ansi.Strip(strings.Join(*m.scrollback, "")), label+"\n"; got != want {
		t.Errorf("resized scrollback = %q, want %q", got, want)
	}
}

func TestToolDoneSummaryFallback(t *testing.T) {
	for _, tt := range []struct {
		name    string
		display tools.Display
		input   string
		want    string
	}{
		{name: "NoFormatter", want: "  custom(fallback)\n"},
		{
			name:    "EmptySummary",
			display: displayFor(t, tools.OpenAlexTool(nil, "")),
			input:   `{`,
			want:    "  openalex(fallback)\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := newTestModel(t)
			m.width = 80
			m.tools = map[string]tools.Display{"tool_custom": tt.display}
			m, _ = updateModel(m, agent.ToolEvent{
				Phase:    agent.ToolDone,
				Name:     "tool_custom",
				Detail:   "fallback",
				Input:    jsontext.Value(tt.input),
				Output:   "hidden",
				Terminal: agent.Terminal{Outcome: agent.OutcomeOK},
			})
			if got := ansi.Strip((*m.scrollback)[0]); got != tt.want {
				t.Errorf("header = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestToolDoneSubagentRecursiveSummary(t *testing.T) {
	for _, recursive := range []bool{false, true} {
		t.Run(fmt.Sprintf("Recursive%t", recursive), func(t *testing.T) {
			m := newTestModel(t)
			m.width = 160
			m.tools = map[string]tools.Display{"tool_subagent": {Verb: "subagent", Formatter: tools.SubagentFormatter{}}}
			m, _ = updateModel(m, agent.ToolEvent{
				Phase:             agent.ToolDone,
				Name:              "tool_subagent",
				Input:             jsontext.Value(`{"slug":"child","effort":"high","recursive":true}`),
				SubagentRecursive: &recursive,
				Terminal:          agent.Terminal{Outcome: agent.OutcomeOK},
			})
			if got, want := strings.Contains(ansi.Strip((*m.scrollback)[0]), " · recursive"), recursive; got != want {
				t.Errorf("recursive metadata = %t, want %t", got, want)
			}
		})
	}
}

func TestUnsuccessfulToolDonePrintsOnlyErrorHeader(t *testing.T) {
	profile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(profile) })
	redVerb := lipgloss.NewStyle().Foreground(danger).Bold(true).Render("read")
	for _, outcome := range []agent.Outcome{agent.OutcomeError, agent.OutcomeCancelled, agent.OutcomeTimeout} {
		t.Run(fmt.Sprintf("Outcome%d", outcome), func(t *testing.T) {
			m := newTestModel(t)
			m.width = 80
			m.tools = map[string]tools.Display{tools.ReadName: displayFor(t, tools.ReadTool())}
			m, _ = updateModel(m, agent.ToolEvent{
				Phase:    agent.ToolDone,
				Name:     tools.ReadName,
				Input:    jsontext.Value(`{"path":"x"}`),
				Output:   "first diagnostic line\nsecond diagnostic line\n",
				Terminal: agent.Terminal{Outcome: outcome, Err: errors.New("tool failed")},
			})
			got := strings.Join(*m.scrollback, "")
			if plain, want := ansi.Strip(got), "  read(x)\n"; plain != want {
				t.Errorf("scrollback = %q, want %q", plain, want)
			}
			if !strings.HasPrefix(got, "  "+redVerb) {
				t.Errorf("scrollback = %q, want red verb %q", got, redVerb)
			}
		})
	}
}
