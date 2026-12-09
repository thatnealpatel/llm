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
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	tea "github.com/charmbracelet/bubbletea"
	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

func TestHeadlessFinal(t *testing.T) {
	t.Parallel()
	answer := "# Result\n\nA complete answer.\n"
	synctest.Test(t, func(t *testing.T) {
		events := NewEventSink()
		requests := make(chan inferenceRequest, 2)
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeTestCompletion(w, answer)
		})
		a := newInferenceAgent(t, captureInference(t, requests, handler), &agent.Params{
			Sink: events.Publish, InitialHistory: []llm.Message{llm.UserMessage("previous input"), {Role: llm.RoleAssistant, Text: "previous answer"}},
		})
		s := newSession(a, "session", "", Params{Headless: true, Events: events}, tea.WithoutSignalHandler())
		var stdout bytes.Buffer
		input := "/quit\n\nThis is literal input.\n"
		if err := s.RunHeadless(t.Context(), input, &stdout); err != nil {
			t.Fatalf("RunHeadless: %v", err)
		}
		if got, want := stdout.String(), answer; got != want {
			t.Errorf("stdout = %q, want %q", got, want)
		}
		const probe = "inspect retained conversation"
		observeNextConversation(t, a, probe)
		transcript := []inferenceMessage{
			{Role: llm.RoleUser, Content: "previous input"},
			{Role: llm.RoleAssistant, Content: "previous answer"},
			{Role: llm.RoleUser, Content: input},
			{Role: llm.RoleAssistant, Content: answer},
			{Role: llm.RoleUser, Content: probe},
		}
		(<-requests).checkConversation(t, transcript[:3])
		(<-requests).checkConversation(t, transcript)
	})
}

type headlessTaskTool struct {
	started  chan struct{}
	release  chan struct{}
	finished chan struct{}
}

func (p *headlessTaskTool) Definition() *tools.Definition {
	return &tools.Definition{
		Name:       "work",
		Verb:       "work",
		Background: true,
		Schema:     tools.Parameters{Properties: map[string]tools.Property{}},
	}
}

func (p *headlessTaskTool) Run(ctx context.Context, _ jsontext.Value) tools.Result {
	close(p.started)
	defer close(p.finished)
	select {
	case <-p.release:
		return tools.Result{Output: "background result"}
	case <-ctx.Done():
		return tools.Result{Error: context.Cause(ctx)}
	}
}

type headlessTaskProvider struct {
	calls        atomic.Int32
	yield        bool
	continuation chan string
	release      chan struct{}
}

func (p *headlessTaskProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read fixture request", http.StatusBadRequest)
		return
	}
	switch p.calls.Add(1) {
	case 1:
		writeHeadlessTool(w, tools.TaskName, `{"op":"start","tool":"work","input":{},"slug":"work"}`)
	case 2:
		if p.yield {
			writeHeadlessTool(w, "tool_yield", `{}`)
		} else {
			writeTestCompletion(w, "Interim answer before the task finishes.")
		}
	case 3:
		p.continuation <- string(body)
		select {
		case <-p.release:
			writeTestCompletion(w, "# Finished\n\nThe background result is incorporated.")
		case <-r.Context().Done():
		}
	default:
		http.Error(w, "unexpected inference", http.StatusBadRequest)
	}
}

func writeHeadlessTool(w http.ResponseWriter, name, input string) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, "data: {\"id\":\"headless\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call\",\"type\":\"function\",\"function\":{\"name\":%q,\"arguments\":%q}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n", name, input)
}

func TestHeadlessYieldWithoutPendingWork(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		events := NewEventSink()
		a := newInferenceAgent(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			writeHeadlessTool(w, "tool_yield", `{}`)
		}), &agent.Params{Tools: []tools.Tool{tools.TaskTool()}, Sink: events.Publish})
		s := newSession(a, "session", "", Params{Headless: true, Events: events}, tea.WithoutSignalHandler())
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		var stdout bytes.Buffer
		if err := s.RunHeadless(ctx, "Complete the work.", &stdout); !errors.Is(err, errHeadlessYielded) {
			t.Errorf("RunHeadless error = %v, want %v", err, errHeadlessYielded)
		}
		if got, want := stdout.String(), ""; got != want {
			t.Errorf("stdout = %q, want %q", got, want)
		}
		if got, want := calls.Load(), int32(1); got != want {
			t.Errorf("inference calls = %d, want %d", got, want)
		}
	})
}

func TestHeadlessYieldStatusPreservesContinuations(t *testing.T) {
	for _, test := range []struct {
		name       string
		generation uint64
		busy       bool
		queued     []queuedItem
	}{
		{name: "StaleGeneration", generation: 1},
		{
			name:       "Busy",
			generation: 2,
			busy:       true,
		},
		{
			name:       "QueuedInput",
			generation: 2,
			queued:     []queuedItem{{text: "continue"}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				m := model{
					lifecycle: newTestSessionLifecycle(t), invocationInput: "prompt", invocationGeneration: 2,
					busy: test.busy, queuedMessages: test.queued,
				}
				m, _ = updateModel(m, headlessStatusMsg{
					generation: test.generation,
					status:     agent.LifecycleSnapshot{PendingWork: true, YieldedWithoutWork: true},
				})
				if got := m.invocationErr; got != nil {
					t.Errorf("invocation error = %v, want nil", got)
				}
				select {
				case <-m.lifecycle.admission:
					t.Errorf("session admission closed = %t, want %t", true, false)
				default:
				}
			})
		})
	}
}

func TestHeadlessWaitsForBackgroundCompletion(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		yield bool
	}{{"Yield", true}, {"InterimFinal", false}} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				worker := &headlessTaskTool{
					started:  make(chan struct{}),
					release:  make(chan struct{}),
					finished: make(chan struct{}),
				}
				provider := &headlessTaskProvider{
					yield:        test.yield,
					continuation: make(chan string, 1),
					release:      make(chan struct{}),
				}
				events := NewEventSink()
				finished := make(chan agent.TurnEvent, 4)
				a := newInferenceAgent(t, provider, &agent.Params{
					Tools: []tools.Tool{worker, tools.TaskTool()},
					Sink: func(event agent.Event) {
						events.Publish(event)
						if event.Kind == agent.EventTurn && event.Turn.Phase == agent.TurnFinished {
							finished <- event.Turn
						}
					},
				})
				s := newSession(a, "session", "", Params{Headless: true, Events: events}, tea.WithoutSignalHandler())
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var stdout bytes.Buffer
				done := make(chan error, 1)
				go func() { done <- s.RunHeadless(ctx, "Complete the work.", &stdout) }()
				<-worker.started
				first := <-finished
				if first.Err != nil {
					t.Fatalf("first turn: %v", first.Err)
				}
				synctest.Wait()
				select {
				case err := <-done:
					t.Fatalf("invocation returned before task completion: %v", err)
				default:
				}
				close(worker.release)
				<-worker.finished
				request := <-provider.continuation
				if got, want := strings.Contains(request, "background result"), true; got != want {
					t.Errorf("continuation contains task result = %t, want %t", got, want)
				}
				synctest.Wait()
				select {
				case err := <-done:
					t.Fatalf("invocation returned before continuation completed: %v", err)
				default:
				}
				close(provider.release)
				if err := <-done; err != nil {
					t.Fatalf("RunHeadless: %v", err)
				}
				if got, want := stdout.String(), "# Finished\n\nThe background result is incorporated."; got != want {
					t.Errorf("stdout = %q, want %q", got, want)
				}
				if got, want := provider.calls.Load(), int32(3); got != want {
					t.Errorf("inference calls = %d, want %d", got, want)
				}
			})
		})
	}
}

type headlessErrorWriter struct{ err error }

func (w headlessErrorWriter) Write([]byte) (int, error) { return 0, w.err }

func TestHeadlessOutputFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		events := NewEventSink()
		a := newInferenceAgent(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeTestCompletion(w, "answer") }), &agent.Params{Sink: events.Publish})
		s := newSession(a, "session", "", Params{Headless: true, Events: events}, tea.WithoutSignalHandler())
		errWrite := errors.New("stdout failed")
		if err := s.RunHeadless(t.Context(), "prompt", headlessErrorWriter{errWrite}); !errors.Is(err, errWrite) {
			t.Errorf("RunHeadless error = %v, want %v", err, errWrite)
		}
	})
}

type headlessCancelProvider struct {
	entered  chan struct{}
	canceled chan struct{}
}

func (p *headlessCancelProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		http.Error(w, "read fixture request", http.StatusBadRequest)
		return
	}
	close(p.entered)
	<-r.Context().Done()
	close(p.canceled)
}

func TestHeadlessCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		provider := &headlessCancelProvider{entered: make(chan struct{}), canceled: make(chan struct{})}
		events := NewEventSink()
		a := newInferenceAgent(t, provider, &agent.Params{Sink: events.Publish})
		s := newSession(a, "session", "", Params{Headless: true, Events: events}, tea.WithoutSignalHandler())
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var stdout bytes.Buffer
		done := make(chan error, 1)
		go func() { done <- s.RunHeadless(ctx, "prompt", &stdout) }()
		<-provider.entered
		cancel()
		<-provider.canceled
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("RunHeadless error = %v, want %v", err, context.Canceled)
		}
		if got, want := stdout.String(), ""; got != want {
			t.Errorf("stdout = %q, want %q", got, want)
		}
	})
}

func TestHeadlessInferenceFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		events := NewEventSink()
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Content-Length", "1000")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"partial response\"}}]}\n\n")
		})
		a := newInferenceAgent(t, handler, &agent.Params{Sink: events.Publish})
		s := newSession(a, "session", "", Params{Headless: true, Events: events}, tea.WithoutSignalHandler())
		var stdout bytes.Buffer
		if err := s.RunHeadless(t.Context(), "attempt the task", &stdout); !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Errorf("RunHeadless error = %v, want %v", err, io.ErrUnexpectedEOF)
		}
		if got, want := stdout.String(), ""; got != want {
			t.Errorf("stdout = %q, want %q", got, want)
		}
	})
}

func newHeadlessChildAgent(t *testing.T, provider *headlessChildProvider, events *EventSink) (*agent.Agent, *store.Store, *store.Journal) {
	t.Helper()
	session := uuid.NewString()
	disk, err := store.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	journal, err := disk.CreateMain(session, store.RuntimeBaseline{
		Inference: *testInference(nil),
	})
	if err != nil {
		t.Fatalf("CreateMain: %v", err)
	}
	spawn := agent.SubagentTool(&agent.SubagentConfig{Store: disk})
	model := testInference(nil).Model
	model.ModelID = llm.ORDeepSeekV41Flash.ModelID
	models, err := llm.NewRegistry(model.URI)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	server := httptest.NewTestServer(t, provider)
	a, err := agent.New(t.Context(), &agent.Params{
		HTTPClient: server.Client(),
		Dispatch:   childSelector{},
		Inference:  testInference(&model),
		Models:     models,
		Catalog:    stubCatalog(),
		SessionID:  session,
		Persister:  journal,
		Root:       t.TempDir(),
		Tools:      []tools.Tool{spawn},
		Sink:       events.Publish,
		Headless:   true,
	})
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
	return a, disk, journal
}

type headlessChildProvider struct {
	calls        atomic.Int32
	started      chan struct{}
	release      chan struct{}
	continuation chan string
	finish       chan struct{}
}

func (p *headlessChildProvider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read fixture request", http.StatusBadRequest)
		return
	}
	var request struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    llm.Role `json:"role"`
			Content string   `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		http.Error(w, "decode fixture request", http.StatusBadRequest)
		return
	}
	if len(request.Messages) == 0 || request.Messages[0].Content != "test system prompt" {
		close(p.started)
		select {
		case <-p.release:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"child result"},"finish_reason":"stop"}]}`)
		case <-r.Context().Done():
		}
		return
	}
	switch p.calls.Add(1) {
	case 1:
		writeHeadlessTool(w, "tool_subagent", `{"directory":".","slug":"child","intent":"Complete the assignment","message":"child prompt"}`)
	case 2:
		writeHeadlessTool(w, "tool_yield", `{}`)
	case 3:
		p.continuation <- string(body)
		select {
		case <-p.finish:
			writeTestCompletion(w, "The child result is incorporated.")
		case <-r.Context().Done():
		}
	default:
		http.Error(w, "unexpected inference", http.StatusBadRequest)
	}
}

func TestHeadlessWaitsForChildDelivery(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		provider := &headlessChildProvider{
			started:      make(chan struct{}),
			release:      make(chan struct{}),
			continuation: make(chan string, 1),
			finish:       make(chan struct{}),
		}
		events := NewEventSink()
		a, disk, journal := newHeadlessChildAgent(t, provider, events)
		s := newSession(a, "session", "", Params{Headless: true, Events: events}, tea.WithoutSignalHandler())
		var stdout bytes.Buffer
		done := make(chan error, 1)
		go func() { done <- s.RunHeadless(t.Context(), "Complete the work using a child.", &stdout) }()
		<-provider.started
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("RunHeadless ended before child completion: %v", err)
		default:
		}
		close(provider.release)
		request := <-provider.continuation
		if !strings.Contains(request, "child result") {
			t.Errorf("continuation request = %q, want child result", request)
		}
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("RunHeadless ended before result consumption: %v", err)
		default:
		}
		close(provider.finish)
		if err := <-done; err != nil {
			t.Fatalf("RunHeadless: %v", err)
		}
		if got, want := stdout.String(), "The child result is incorporated."; got != want {
			t.Errorf("stdout = %q, want %q", got, want)
		}
		child, lease, err := disk.LeaseChild(journal, "child")
		if err != nil {
			t.Fatalf("lease completed child: %v", err)
		}
		defer lease.Close()
		replay, err := child.ReplayDispatch()
		if err != nil {
			t.Fatalf("replay completed child: %v", err)
		}
		if replay.Terminal == nil {
			t.Fatalf("child terminal = nil, want persisted terminal outcome")
		}
		if got, want := replay.Terminal.Outcome, store.DispatchOK; got != want {
			t.Errorf("child outcome = %q, want %q", got, want)
		}
	})
}

func TestLiteralHeadlessToolRounds(t *testing.T) {
	for _, text := range []string{"", "Return only the final result. {{verbatim}}\n"} {
		t.Run(fmt.Sprintf("Bytes%d", len(text)), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				root := t.TempDir()
				paths := []string{filepath.Join(root, "first"), filepath.Join(root, "second")}
				contents := []string{"first observation", "second observation"}
				for i, path := range paths {
					if err := os.WriteFile(path, []byte(contents[i]), 0o600); err != nil {
						t.Fatalf("WriteFile: %v", err)
					}
				}
				var calls atomic.Int32
				sessionID, err := uuid.NewV7()
				if err != nil {
					t.Fatalf("NewV7: %v", err)
				}
				id := sessionID.String()
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var request struct {
						Messages []struct {
							Role    string `json:"role"`
							Content string `json:"content"`
						} `json:"messages"`
						Tools []struct {
							Function struct {
								Name string `json:"name"`
							} `json:"function"`
						} `json:"tools"`
					}
					if err := json.UnmarshalRead(r.Body, &request); err != nil {
						t.Errorf("decode request: %v", err)
						http.Error(w, "invalid request", http.StatusBadRequest)
						return
					}
					step := int(calls.Add(1))
					if got, want := len(request.Tools), 1; got != want {
						t.Errorf("tool count = %d, want %d", got, want)
					} else if got, want := request.Tools[0].Function.Name, tools.ReadName; got != want {
						t.Errorf("tool name = %q, want %q", got, want)
					}
					if text != "" {
						if len(request.Messages) == 0 {
							t.Errorf("message count = %d, want > 0", len(request.Messages))
							http.Error(w, "missing prompt", http.StatusBadRequest)
							return
						}
						if got, want := request.Messages[0].Content, text; got != want {
							t.Errorf("literal prompt = %q, want %q", got, want)
						}
					}
					var harness, results []string
					for _, message := range request.Messages {
						if message.Role == "user" && strings.HasPrefix(message.Content, `<yah type="harness">`) {
							harness = append(harness, message.Content)
						}
						if message.Role == "tool" {
							results = append(results, message.Content)
						}
					}
					if got, want := strings.Contains(strings.Join(harness, "\n"), id), true; got != want {
						t.Errorf("runtime identity retained = %t, want %t", got, want)
					}
					if got, want := len(results), step-1; got != want {
						t.Errorf("tool result count = %d, want %d", got, want)
					}
					for i, result := range results {
						if i < len(contents) && !strings.Contains(result, contents[i]) {
							t.Errorf("tool result = %q, want containing %q", result, contents[i])
						}
					}
					w.Header().Set("Content-Type", "text/event-stream")
					if step <= len(paths) {
						input, err := json.Marshal(map[string]string{"path": paths[step-1]})
						if err != nil {
							t.Errorf("marshal tool input: %v", err)
							return
						}
						fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"read%d\",\"type\":\"function\",\"function\":{\"name\":%q,\"arguments\":%q}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n", step, tools.ReadName, string(input))
					} else {
						fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"Final result.\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
					}
				}))
				httpClient := server.Client()
				baseline := store.RuntimeBaseline{
					Inference:    *testInference(nil),
					PromptPolicy: store.PromptLiteral,
				}
				baseline.Inference.SystemPrompt = text
				baseline.Inference.Model.URI = server.URL
				baseline.Inference.Model.ContextWindow = 32000
				baseline.Inference.Model.MaxOutputTokens = 1024
				st, err := store.NewStore(filepath.Join(root, "sessions"))
				if err != nil {
					t.Fatalf("NewStore: %v", err)
				}
				journal, err := st.CreateMain(id, baseline)
				if err != nil {
					t.Fatalf("CreateMain: %v", err)
				}
				events := NewEventSink()
				configured := []tools.Tool{tools.ReadTool()}
				a := newTestAgent(t, &agent.Params{
					SessionID: id, Inference: &baseline.Inference, PromptPolicy: baseline.PromptPolicy,
					Runtime:    filepath.Dir(journal.Path()),
					HTTPClient: httpClient, Catalog: stubCatalog(),
					Persister: journal, Tools: configured, Sink: events.Publish,
				})
				session := newSession(a, id, root, Params{Headless: true, Events: events}, tea.WithoutSignalHandler())
				var stdout bytes.Buffer
				if err := session.RunHeadless(t.Context(), "Read both files and finish.", &stdout); err != nil {
					t.Fatalf("RunHeadless: %v", err)
				}
				if got, want := stdout.String(), "Final result."; got != want {
					t.Errorf("stdout = %q, want %q", got, want)
				}
				if got, want := calls.Load(), int32(3); got != want {
					t.Errorf("inference calls = %d, want %d", got, want)
				}
				replay, err := journal.Replay()
				if err != nil {
					t.Fatalf("Replay: %v", err)
				}
				if got, want := len(replay.Messages), 6; got != want {
					t.Errorf("paired history messages = %d, want %d", got, want)
				}
				if got, want := replay.Baseline.Inference.SystemPrompt, text; got != want {
					t.Errorf("stored prompt = %q, want %q", got, want)
				}
			})
		})
	}
}
