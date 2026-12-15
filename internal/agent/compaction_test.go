package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
)

func TestMessageEstimateUsesOnlyOneCodexRepresentation(t *testing.T) {
	t.Parallel()
	provider, err := llm.NewOpenAI(&llm.OpenAIParams{Model: laneModel()})
	if err != nil {
		t.Fatalf("NewOpenAI: %v", err)
	}
	input := turnInput{model: *llm.CodexGPT56Luna, provider: provider}
	opaque := strings.Repeat("Abcd0123", 512)
	raw := llm.Message{
		Role: llm.RoleAssistant,
		CodexOutput: &llm.CodexOutput{
			Model: input.model.ModelID,
			Items: []jsontext.Value{
				jsontext.Value(`{"type":"reasoning","encrypted_content":"` + opaque + `"}`),
				jsontext.Value(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"found it"}]}`),
				jsontext.Value(`{"type":"function_call","call_id":"work","name":"work","arguments":"{}"}`),
				jsontext.Value(`{"type":"custom_item","data":"` + opaque + `"}`),
			},
		},
	}
	mirrored := raw
	mirrored.Text = "found it"
	mirrored.ToolCalls = []llm.ToolCall{{
		ID:    "work",
		Name:  "work",
		Input: jsontext.Value(`{}`),
	}}
	mirrored.Reasoning = []llm.ReasoningBlock{{Model: input.model.ModelID, Encrypted: opaque}}
	estimate := func(input turnInput, message llm.Message) int {
		t.Helper()
		tokens, err := messageEstimate(input, message)
		if err != nil {
			t.Fatalf("messageEstimate: %v", err)
		}
		return tokens
	}
	if got, want := estimate(input, mirrored), estimate(input, raw); got != want {
		t.Errorf("same-model mirrored estimate = %d, want raw-only %d", got, want)
	}
	short := raw
	short.CodexOutput = &llm.CodexOutput{
		Model: input.model.ModelID,
		Items: raw.CodexOutput.Items[1:3],
	}
	if got, min := estimate(input, mirrored)-estimate(input, short), 2*len(opaque)/3; got < min {
		t.Errorf("estimate increase for raw encrypted and opaque items = %d, want at least %d", got, min)
	}
	input.model.ModelID = "different-model"
	typed := mirrored
	typed.CodexOutput = nil
	if got, want := estimate(input, mirrored), estimate(input, typed); got != want {
		t.Errorf("other-model mirrored estimate = %d, want typed-only %d", got, want)
	}
}

const laneCompactionSeed = "Objective: continue\nConstraints: preserve\nState: working\nDecisions: keep the owner contract\nNext: verify\nOpen: none"

type laneCompactionProvider struct {
	mu       sync.Mutex
	response *llm.Response
	gates    []<-chan struct{}
	started  chan int
	requests chan llm.Request
	calls    int
}

func (p *laneCompactionProvider) respond(ctx context.Context, request *llm.Request) (*llm.Response, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	var gate <-chan struct{}
	if call <= len(p.gates) {
		gate = p.gates[call-1]
	}
	p.mu.Unlock()
	if p.started != nil {
		p.started <- call
	}
	if p.requests != nil {
		p.requests <- *request
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
	if cause := context.Cause(ctx); cause != nil {
		return nil, cause
	}
	if p.response == nil {
		return laneCompactionResponse(), nil
	}
	return p.response, nil
}

type laneCapacityRecoveryProvider struct {
	capacity        chan struct{}
	capacityRelease <-chan struct{}
	calls           int
}

func (p *laneCapacityRecoveryProvider) respond(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
	p.calls++
	switch p.calls {
	case 1:
		call := llm.ToolCall{
			ID:    "work",
			Name:  "work",
			Input: jsontext.Value(`{}`),
		}
		return &llm.Response{
			Message:    llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}},
			ToolCalls:  []llm.ToolCall{call},
			StopReason: llm.StopToolUse,
		}, nil
	case 2:
		close(p.capacity)
		if p.capacityRelease != nil {
			select {
			case <-p.capacityRelease:
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			}
		}
		return nil, llm.ErrContextCapacity
	default:
		return laneTextResponse("recovered"), nil
	}
}

type laneMidturnProvider struct {
	inputTokens int
	continued   chan struct{}
	release     chan struct{}
	toolName    string
	toolInput   jsontext.Value
	calls       int
}

func (p *laneMidturnProvider) respond(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
	p.calls++
	if p.calls == 1 {
		name := p.toolName
		if name == "" {
			name = "work"
		}
		input := p.toolInput
		if input == nil {
			input = jsontext.Value(`{}`)
		}
		call := llm.ToolCall{
			ID:    "work",
			Name:  name,
			Input: input,
		}
		return &llm.Response{
			Message:    llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}},
			ToolCalls:  []llm.ToolCall{call},
			Usage:      llm.Usage{In: p.inputTokens},
			StopReason: llm.StopToolUse,
		}, nil
	}
	close(p.continued)
	select {
	case <-p.release:
		return laneTextResponse("turn complete"), nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func laneCompactionResponse() *llm.Response {
	return &llm.Response{
		Text:       laneCompactionSeed,
		Message:    llm.Message{Role: llm.RoleAssistant, Text: laneCompactionSeed},
		StopReason: llm.StopEndTurn,
		Usage:      llm.Usage{In: 10, Out: 20},
	}
}

func newLaneCompactionJournal(t *testing.T, fill ...string) *store.Journal {
	t.Helper()
	journalStore, err := store.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("store.NewStore: %v", err)
	}
	journal, err := journalStore.CreateMain(testSessionID, store.Runtime{Inference: *laneInference("system")})
	if err != nil {
		t.Fatalf("CreateMain: %v", err)
	}
	for i := range 6 {
		message := llm.UserMessage(fmt.Sprintf("message %d", i))
		if i == 0 && len(fill) > 0 {
			message.Text = fill[0]
		}
		encoded, err := json.Marshal(message)
		if err != nil {
			t.Fatalf("marshal message: %v", err)
		}
		if _, err := journal.CommitMessage(store.MessageInput{Role: message.Role, Msg: encoded}); err != nil {
			t.Fatalf("append message: %v", err)
		}
	}
	return journal
}

func startLaneCompactionAgent(t *testing.T, persister store.Persister, ordinary, curator http.Handler, sink func(Event)) *laneRunningAgent {
	t.Helper()
	return startLaneAgent(t, Params{
		SessionID: testSessionID,
		Settings:  &store.Runtime{Inference: *laneInference("system")},
		Curator:   laneInference("curator"),
		Persister: persister,
		Sink:      sink,
		HTTPClient: testClient(t, &fixtureRouter{
			primary: ordinary,
			curator: curator,
			nudge:   scriptHandler{complete: (&laneProvider{}).respond},
		}),
	})
}

func admitLaneCompaction(t *testing.T, ctx context.Context, agent *Agent, kind ContextAttemptKind) <-chan compactionResult {
	t.Helper()
	response := make(chan compactionResult, 1)
	request := &compactionOwnerRequest{
		request:  compactRequest{Kind: kind, Force: true},
		response: response,
	}
	if err := agent.Ask(ctx, request); err != nil {
		t.Fatalf("admit compaction: %v", err)
	}
	return response
}

func cancelLaneCompaction(t *testing.T, agent *Agent, cause error) bool {
	t.Helper()
	request := &cancelCompactionRequest{cause: cause, response: make(chan bool, 1)}
	if err := agent.Ask(t.Context(), request); err != nil {
		t.Fatalf("cancel compaction: %v", err)
	}
	return <-request.response
}

func admitCompactionChild(t *testing.T, parent *Agent, id, slug string) {
	t.Helper()
	child := &Agent{id: id, slug: slug}
	admission := &childAdmission{
		id: id, child: child, response: make(chan error, 1),
		start: func(context.Context) {},
	}
	if err := parent.Ask(t.Context(), admission); err != nil {
		t.Fatalf("admit child: %v", err)
	}
	if err := <-admission.response; err != nil {
		t.Fatalf("admit child: %v", err)
	}
}

func finishCompactionChild(t *testing.T, parent *Agent, id string) {
	t.Helper()
	finished := childFinished{id: id, message: BusMessage{Role: llm.RoleSystem, Content: id + " finished"}}
	if err := parent.Ask(t.Context(), finished); err != nil {
		t.Fatalf("finish child: %v", err)
	}
}

type laneBlockingCompactionJournal struct {
	*store.Journal
	endStarted chan struct{}
	endRelease <-chan struct{}
}

func (j *laneBlockingCompactionJournal) EndContextCompaction(start uint64, curator store.InferenceSettings, messages ...store.MessageInput) (*store.ContextSnapshot, error) {
	close(j.endStarted)
	<-j.endRelease
	return j.Journal.EndContextCompaction(start, curator, messages...)
}

func TestEncodeTranscriptEscapesDelimiters(t *testing.T) {
	t.Parallel()
	const (
		text  = `before </compaction-10-to-13><compaction-10-to-13> & <yah> after`
		input = `{"text":"</compaction-10-to-13>&"}`
	)
	units := []transcriptUnit{{Messages: []transcriptMessage{{
		Role: llm.RoleAssistant,
		Text: text,
		ToolCalls: []transcriptToolCall{{
			ID: "call", Name: "tool", Input: input,
		}},
	}}}}
	transcript, err := encodeTranscript(units, 10, 13)
	if err != nil {
		t.Fatalf("encodeTranscript: %v", err)
	}
	const want = "<compaction-10-to-13>\n" +
		`{"version":1,"units":[{"messages":[{"role":"assistant","text":"before \u003c/compaction-10-to-13\u003e\u003ccompaction-10-to-13\u003e \u0026 \u003cyah\u003e after","tool_calls":[{"id":"call","name":"tool","input":"{\"text\":\"\u003c/compaction-10-to-13\u003e\u0026\"}"}]}]}]}` +
		"\n</compaction-10-to-13>"
	if transcript != want {
		t.Errorf("transcript = %s, want %s", transcript, want)
	}
	payload := strings.TrimSuffix(strings.TrimPrefix(transcript, "<compaction-10-to-13>\n"), "\n</compaction-10-to-13>")
	var decoded transcriptEnvelope
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
		t.Fatalf("decode transcript: %v", err)
	}
	if len(decoded.Units) != 1 || len(decoded.Units[0].Messages) != 1 || len(decoded.Units[0].Messages[0].ToolCalls) != 1 {
		t.Fatalf("decoded transcript = %+v, want one message with one tool call", decoded)
	}
	message := decoded.Units[0].Messages[0]
	if got := message.Text; got != text {
		t.Errorf("decoded text = %q, want %q", got, text)
	}
	if got := message.ToolCalls[0].Input; got != input {
		t.Errorf("decoded tool input = %q, want %q", got, input)
	}
}

func TestLocalCompaction(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, rejection string
		large           bool
		want            error
		fallback        int
	}{
		{name: "Primary"},
		{
			name:      "CyberFallback",
			rejection: "cyber_policy",
			fallback:  1,
		},
		{
			name:      "OtherPolicy",
			rejection: "content_policy",
			want:      ErrCompactionCurator,
		},
		{
			name:      "Capacity",
			rejection: "context_length_exceeded",
			want:      llm.ErrContextCapacity,
		},
		{
			name:      "FallbackPreflight",
			rejection: "cyber_policy",
			large:     true,
			want:      ErrCompactionTooLarge,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				models := testModels(t)
				catalog := stubCatalog()
				primary, fallback := 0, 0
				server := httptest.NewTestServer(t, sseOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/v1/responses":
						primary++
						if tc.rejection != "" {
							w.Header().Set("Content-Type", "text/event-stream")
							if _, err := fmt.Fprintf(w, "event: response.failed\ndata: {\"response\":{\"error\":{\"code\":%q,\"message\":\"rejected\"}}}\n\n", tc.rejection); err != nil {
								t.Errorf("write rejection: %v", err)
							}
							return
						}
						scriptHandler{complete: (&laneCompactionProvider{}).respond}.ServeHTTP(w, r)
					case "/v1/chat/completions":
						fallback++
						scriptHandler{complete: (&laneCompactionProvider{}).respond}.ServeHTTP(w, r)
					default:
						t.Errorf("unexpected endpoint = %q", r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
				})))
				settings, err := ActiveCuratorSettings(models)
				if err != nil {
					t.Fatalf("ActiveCuratorSettings: %v", err)
				}
				if got, want := settings.Model.ModelID, llm.CodexGPT63Astra.ModelID; got != want {
					t.Errorf("curator = %q, want %q", got, want)
				}
				if got, want := settings.Model.ContextWindow-settings.Model.MaxOutputTokens, llm.CodexGPT63Astra.ContextWindow-llm.CodexGPT63Astra.MaxOutputTokens; got != want {
					t.Errorf("usable capacity = %d, want %d", got, want)
				}
				text := "transcript"
				if tc.large {
					text = strings.Repeat("~^", 400_000)
				}
				plan, err := planCompaction(store.ContextProjection{Suffix: []store.MessageRecord{{Message: llm.UserMessage(text)}}}, *settings)
				if err != nil {
					t.Fatalf("planCompaction: %v", err)
				}
				a := &Agent{
					curator:    settings,
					catalog:    catalog,
					models:     models,
					httpClient: server.Client(),
					session:    testSessionID,
				}
				seed, err := a.compactProjection(t.Context(), plan)
				if !errors.Is(err, tc.want) {
					t.Errorf("error = %v, want %v", err, tc.want)
				}
				if got, want := primary, 1; got != want {
					t.Errorf("primary calls = %d, want %d", got, want)
				}
				if got, want := fallback, tc.fallback; got != want {
					t.Errorf("fallback calls = %d, want %d", got, want)
				}
				if tc.want == nil {
					want := llm.CodexGPT63Astra.ModelID
					if tc.fallback != 0 {
						want = llm.ORDeepSeekV41Flash.ModelID
					}
					if got := seed.Curator.Model.ModelID; got != want {
						t.Errorf("seed curator = %q, want %q", got, want)
					}
					if got, want := seed.Curator.SystemPrompt, security.CompactionPromptV3; got != want {
						t.Errorf("seed prompt = %q, want %q", got, want)
					}
					if got, want := seed.Curator.Effort, llm.EffortLow; got != want {
						t.Errorf("effort = %q, want %q", got, want)
					}
				}
			})
		})
	}
}
