package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/coder/websocket"

	"patel.codes/llm/internal/codex"
	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
	"patel.codes/llm/internal/yfs"
)

type codexAgentRequest struct {
	Model        string `json:"model"`
	Instructions string `json:"-"`
	Input        []struct {
		Role    string `json:"role"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	} `json:"input"`
	Tools []struct {
		Name string `json:"name"`
	} `json:"tools"`
	Reasoning struct {
		Effort llm.Effort `json:"effort"`
	} `json:"reasoning"`
}

func readCodexAgentRequest(t *testing.T, r *http.Request) codexAgentRequest {
	t.Helper()
	var request codexAgentRequest
	if err := json.UnmarshalRead(r.Body, &request); err != nil {
		t.Errorf("decode Codex request: %v", err)
	}
	if len(request.Input) > 0 && request.Input[0].Role == "developer" && len(request.Input[0].Content) == 1 {
		request.Instructions = request.Input[0].Content[0].Text
		request.Input = request.Input[1:]
	}
	return request
}

func writeCodexAgentResponse(t *testing.T, w http.ResponseWriter, text string) {
	t.Helper()
	item, err := json.Marshal(map[string]any{"item": map[string]any{"type": "message", "role": "assistant", "content": []map[string]any{{"type": "output_text", "text": text}}}})
	if err != nil {
		t.Errorf("marshal Codex response: %v", err)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	if _, err := fmt.Fprintf(w, "event: response.output_item.done\ndata: %s\n\nevent: response.completed\ndata: {\"response\":{\"status\":\"completed\"}}\n\n", item); err != nil {
		t.Errorf("write Codex response: %v", err)
	}
}

type codexCacheIdentity struct {
	key          string
	present      bool
	session      string
	conversation string
}

func newCodexKeyServer(t *testing.T) (*httptest.Server, <-chan codexCacheIdentity) {
	t.Helper()
	keys := make(chan codexCacheIdentity, 16)
	server := httptest.NewTestServer(t, sseOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request map[string]jsontext.Value
		if err := json.UnmarshalRead(r.Body, &request); err != nil {
			t.Errorf("decode Codex request: %v", err)
		}
		raw, present := request["prompt_cache_key"]
		var key string
		if present {
			if err := json.Unmarshal(raw, &key); err != nil {
				t.Errorf("decode Codex prompt cache key: %v", err)
			}
		}
		keys <- codexCacheIdentity{
			key:          key,
			present:      present,
			session:      r.Header.Get("X-Session"),
			conversation: r.Header.Get(codex.SessionIDHeader),
		}
		item, err := json.Marshal(map[string]any{"item": map[string]any{"type": "message", "content": []map[string]any{{"type": "output_text", "text": laneCompactionSeed}}}})
		if err != nil {
			t.Errorf("marshal Codex item: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if _, err := fmt.Fprintf(w, "event: response.output_item.done\ndata: %s\n\nevent: response.completed\ndata: {\"response\":{\"status\":\"completed\",\"usage\":{\"input_tokens\":10,\"output_tokens\":20}}}\n\n", item); err != nil {
			t.Errorf("write Codex response: %v", err)
		}
	})))
	return server, keys
}

func codexAgentInference(baseURL, modelID string) *store.InferenceSettings {
	model := *llm.CodexGPT61Sol
	model.URI = baseURL
	model.ModelID = modelID
	return testInference(&model, "system")
}

func completeAgentProvider(t *testing.T, a *Agent) {
	t.Helper()
	if _, err := a.provider.Complete(t.Context(), &llm.Request{}); err != nil {
		t.Fatalf("provider Complete: %v", err)
	}
}

func TestInferenceReasoningOverridesReachRequest(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		effort     llm.Effort
		budget     int
		wantEffort llm.Effort
		wantBudget int
	}{
		{
			name:       "override",
			effort:     llm.EffortLow,
			budget:     8192,
			wantEffort: llm.EffortLow,
			wantBudget: 8192,
		},
		{
			name:       "model defaults",
			wantEffort: llm.EffortHigh,
			wantBudget: 16384,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type reasoning struct {
				Effort    llm.Effort `json:"effort"`
				MaxTokens int        `json:"max_tokens"`
			}
			requests := make(chan reasoning, 1)
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Reasoning reasoning `json:"reasoning"`
				}
				if err := json.UnmarshalRead(r.Body, &request); err != nil {
					t.Errorf("decode request: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				requests <- request.Reasoning
				w.Header().Set("Content-Type", "application/json")
				if _, err := w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)); err != nil {
					t.Errorf("write response: %v", err)
				}
			}))
			model := *testModel
			model.ModelID = "deepseek/deepseek-v4.1-flash"
			model.URI = "http://inference.test"
			model.Effort = llm.EffortHigh
			model.ThinkingBudget = 16384
			inference := testInference(&model, "sys")
			inference.Effort = tc.effort
			inference.ThinkingBudget = tc.budget
			params := testParams
			params.Settings = &store.Runtime{Inference: *inference}
			params.HTTPClient = server.Client()
			params.Catalog = llm.NewFrozenCatalog(map[string]llm.Caps{
				model.ModelID: {Supported: []llm.Effort{llm.EffortLow, llm.EffortHigh}, SupportsBudget: true},
			})
			a := mustNew(t, &params)
			if _, err := a.Chat(t.Context(), "finish"); err != nil {
				t.Fatalf("Chat: %v", err)
			}
			got := <-requests
			if got.Effort != tc.wantEffort {
				t.Errorf("outbound effort = %q, want %q", got.Effort, tc.wantEffort)
			}
			if got.MaxTokens != tc.wantBudget {
				t.Errorf("outbound reasoning budget = %d, want %d", got.MaxTokens, tc.wantBudget)
			}
		})
	}
}

func TestIgnoredProvidersReachRequest(t *testing.T) {
	t.Parallel()
	requests := make(chan []string, 1)
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Provider struct {
				Ignore []string `json:"ignore"`
			} `json:"provider"`
		}
		if err := json.UnmarshalRead(r.Body, &request); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests <- request.Provider.Ignore
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	model := *testModel
	model.ModelID = "deepseek/deepseek-v4.1-flash"
	model.URI = testModelURI
	inference := testInference(&model, "sys")
	params := testParams
	params.Settings = &store.Runtime{Inference: *inference}
	params.HTTPClient = server.Client()
	params.IgnoredProviders = []string{"makora", "open-inference"}
	params.Catalog = llm.NewFrozenCatalog(map[string]llm.Caps{model.ModelID: {}})
	a := mustNew(t, &params)
	if _, err := a.Chat(t.Context(), "finish"); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if got, want := <-requests, params.IgnoredProviders; !slices.Equal(got, want) {
		t.Errorf("provider ignore = %v, want %v", got, want)
	}
}

func TestCodexPromptCacheIdentityRouting(t *testing.T) {
	t.Parallel()
	server, keys := newCodexKeyServer(t)
	client := server.Client()
	inference := codexAgentInference(server.URL, llm.DefaultModelID)
	construct := func(id, cacheDispatch string) codexCacheIdentity {
		a, err := New(t.Context(), &Params{
			SessionID:     "session",
			CacheDispatch: cacheDispatch,
			Models:        testModels(t),
			Settings:      &store.Runtime{Inference: *inference},
			ID:            id,
			HTTPClient:    client,
			Catalog:       stubCatalog(),
		})
		if err != nil {
			t.Fatalf("New(%q, %q): %v", id, cacheDispatch, err)
		}
		completeAgentProvider(t, a)
		return <-keys
	}

	omitted := construct("", "")
	main := construct("", "main")
	subagent := construct("dispatch-a", "agent:dispatch-a")
	resumed := construct("dispatch-a", "agent:dispatch-a")
	if omitted.present {
		t.Errorf("empty cache identity present = %t, want %t", omitted.present, false)
	}
	if !main.present || main.key == "" {
		t.Errorf("main cache identity = (%q, %t), want nonempty and present", main.key, main.present)
	}
	if !subagent.present || subagent.key == "" {
		t.Errorf("subagent cache identity = (%q, %t), want nonempty and present", subagent.key, subagent.present)
	}
	if got, want := subagent.key != main.key, true; got != want {
		t.Errorf("subagent key differs from main = %t, want %t", got, want)
	}
	if got, want := resumed, subagent; got != want {
		t.Errorf("resumed subagent identity = %v, want %v", got, want)
	}
}

func TestResumeRebindsCurrentPolicyWithoutMutatingReplay(t *testing.T) {
	t.Parallel()
	for _, headless := range []bool{false, true} {
		t.Run(fmt.Sprintf("Headless%t", headless), func(t *testing.T) {
			ordinary := *laneModel()
			ordinary.URI = "http://current.example"
			ordinary.Personality = "current personality"
			ordinary.Temperature = 0.9
			models, err := llm.NewRegistry(ordinary.URI)
			if err != nil {
				t.Fatalf("NewRegistry: %v", err)
			}

			historicalModel := ordinary
			historicalModel.URI = "http://historical.example"
			historicalModel.Personality = "historical personality"
			historicalModel.Temperature = 0.1
			inference := *laneInference("historical system prompt")
			inference.Model = historicalModel
			inference.Effort = llm.EffortHigh
			inference.ThinkingBudget = 123
			replay := &store.Replay{Runtime: &store.Runtime{Inference: inference}}

			got, parts, err := Resume(ResumeParams{
				Replay:         replay,
				StandingPolicy: "Resumed rider marker\n\nCLI marker",
				Models:         models,
				Headless:       headless,
			})
			if err != nil {
				t.Fatalf("Resume: %v", err)
			}
			if got, want := parts.SystemRider, "\n\nResumed rider marker\n\nCLI marker"; got != want {
				t.Errorf("resumed rider = %q, want %q", got, want)
			}
			if got.Inference.Model.ModelID != ordinary.ModelID {
				t.Errorf("inference model ID = %q, want %q", got.Inference.Model.ModelID, ordinary.ModelID)
			}
			if got.Inference.Model.URI != ordinary.URI {
				t.Errorf("inference model URI = %q, want %q", got.Inference.Model.URI, ordinary.URI)
			}
			if got.Inference.SystemPrompt != parts.String() {
				t.Errorf("system prompt = %q, want parts.String()", got.Inference.SystemPrompt)
			}
			if !reflect.DeepEqual(replay.Runtime.Inference, inference) {
				t.Errorf("replay runtime changed = %#v, want %#v", replay.Runtime.Inference, inference)
			}
			if got, want := strings.Contains(parts.String(), "This is a finite headless invocation."), headless; got != want {
				t.Errorf("headless prompt guidance = %v, want %v", got, want)
			}
			if got, want := got.Inference.Effort, inference.Effort; got != want {
				t.Errorf("resumed effort = %q, want %q", got, want)
			}
			if got, want := got.Inference.ThinkingBudget, inference.ThinkingBudget; got != want {
				t.Errorf("resumed thinking budget = %d, want %d", got, want)
			}
		})
	}
}

func TestModelSwapUsesFrozenCapabilities(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		data := make([]map[string]any, 0, len(llm.Models))
		for _, model := range llm.Models {
			data = append(data, map[string]any{"id": model.ModelID, "reasoning": map[string]any{"supported_efforts": []string{"low", "medium", "high", "max", "xhigh"}}})
		}
		if err := json.MarshalWrite(w, map[string]any{"data": data}); err != nil {
			t.Errorf("encode catalog: %v", err)
		}

	}))
	client := server.Client()
	initial := *testModel
	initial.URI = server.URL
	swap := initial
	swap.ModelID = llm.ORDeepSeekV4Pro0813.ModelID
	models, err := llm.NewRegistry(testModelURI)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	capabilities, err := llm.LoadCatalog(t.Context(), models, client)
	if err != nil {
		t.Fatalf("LoadCatalog: %v", err)
	}
	loadedRequests := requests.Load()
	params := testParams
	params.Settings = &store.Runtime{Inference: *testInference(&initial, "sys")}
	params.Models = models
	params.Catalog = capabilities
	params.StandingPolicy = ""
	params.HTTPClient = testClient(t, scriptHandler{complete: (&fakeProvider{}).respond})
	a := mustNewRunError(t, &params, nil)

	response := make(chan error, 1)
	if err := a.Ask(t.Context(), &ModelSwapRequest{Model: &swap, Response: response}); err != nil {
		t.Fatalf("Ask ModelSwapRequest: %v", err)
	}
	if err := <-response; err != nil {
		t.Fatalf("model swap: %v", err)
	}
	if got, want := requests.Load(), loadedRequests; got != want {
		t.Errorf("catalog requests after model swap = %d, want %d", got, want)
	}
}

func TestModelSwapChatUsesNewRuntimeAfterPreflight(t *testing.T) {
	t.Parallel()
	type wireRequest struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	requests := make(chan wireRequest, 1)
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request wireRequest
		if err := json.UnmarshalRead(r.Body, &request); err != nil {
			t.Errorf("decode completion request: %v", err)
			return
		}
		requests <- request
		if err := json.MarshalWrite(w, map[string]any{
			"choices": []map[string]any{{
				"message":       map[string]any{"role": "assistant", "content": "swapped answer"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 1},
		}); err != nil {
			t.Errorf("encode completion response: %v", err)
		}
	}))

	client := server.Client()
	initial := *testModel
	initial.ModelID = llm.ORDeepSeekV41Flash.ModelID
	swap := llm.Model{ModelID: llm.ORDeepSeekV4Pro0813.ModelID, OpenRouterVariant: "nitro"}

	models, err := llm.NewRegistry(testModelURI)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	standingPolicy := "Main rider marker\n\nruntime {{literal}}"
	parts, err := MainPromptParts(swap.Personality, nil, standingPolicy, false, "")
	if err != nil {
		t.Fatalf("MainPromptParts: %v", err)
	}
	for _, tc := range []struct {
		name        string
		fresh       bool
		over        bool
		compactions int
	}{
		{
			name:        "AboveThreshold",
			over:        true,
			compactions: 1,
		},
		{name: "BelowThreshold"},
		{name: "FreshSession", fresh: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initialProvider := &fakeProvider{}
			curator := &lifecycleProvider{response: lifecycleCompactionResponse()}
			persister := newLifecycleContextPersister()
			if tc.fresh {
				persister.snapshot.Projection = store.ContextProjection{}
			} else if tc.over {
				persister.snapshot.Projection.Suffix[0].Message = llm.UserMessage(strings.Repeat("~^", 200000))
			}
			curatorModel := initial
			curatorModel.ModelID = "curator-model"
			curatorModel.ContextWindow = 1 << 20
			params := testParams
			params.Settings = &store.Runtime{Inference: *testInference(&initial, "initial prompt")}
			params.Curator = testInference(&curatorModel, "curator prompt")
			params.Models = models
			params.Catalog = stubCatalog()
			params.StandingPolicy = standingPolicy
			params.HTTPClient = testClient(t, &fixtureRouter{
				primary:  scriptHandler{complete: initialProvider.respond},
				upstream: client,
				model:    initial.ModelID,
			})
			setRoleClient(t, &params, scriptHandler{complete: curator.respond}, "curator")
			params.Persister = persister
			a := mustNewRunError(t, &params, nil)

			response := make(chan error, 1)
			if err := a.Ask(t.Context(), &ModelSwapRequest{Model: &swap, Response: response}); err != nil {
				t.Fatalf("Ask ModelSwapRequest: %v", err)
			}
			if err := <-response; err != nil {
				t.Fatalf("model swap: %v", err)
			}
			if got, want := runtimeStatusForTest(t, a).CompactionSetting, llm.ORDeepSeekV4Pro0813.Compaction; got == nil || *got != want {
				t.Errorf("swapped compaction setting = %v, want token count %d", got, want)
			}
			result, err := a.Chat(t.Context(), "use the swapped model")
			if err != nil {
				t.Fatalf("Chat: %v", err)
			}
			if got, want := result.Text, "swapped answer"; got != want {
				t.Errorf("answer = %q, want %q", got, want)
			}
			request := <-requests
			if got, want := request.Model, swap.ModelID+":nitro"; got != want {
				t.Errorf("wire model = %q, want %q", got, want)
			}
			if len(request.Messages) == 0 {
				t.Fatalf("wire messages = 0, want system prompt")
			}
			if got, want := request.Messages[0].Role, string(llm.RoleSystem); got != want {
				t.Errorf("first wire role = %q, want %q", got, want)
			}
			if got, want := request.Messages[0].Content, parts.String(); got != want {
				t.Errorf("wire system prompt = %q, want %q", got, want)
			}
			if got, want := initialProvider.calls, 0; got != want {
				t.Errorf("initial provider calls = %d, want %d", got, want)
			}
			if got, want := curator.calls, tc.compactions; got != want {
				t.Errorf("preflight curator calls = %d, want %d", got, want)
			}
			if got, want := persister.beginCalls, tc.compactions; got != want {
				t.Errorf("preflight begin calls = %d, want %d", got, want)
			}
			if got, want := persister.endCalls, tc.compactions; got != want {
				t.Errorf("preflight end calls = %d, want %d", got, want)
			}
		})
	}
}

func receiveTestMessage(t testing.TB, a *Agent) BusMessage {
	t.Helper()
	request := &busTakeRequest{response: make(chan busBatch, 1)}
	if err := a.Ask(t.Context(), request); err != nil {
		t.Fatalf("Ask: %v", err)
	}
	messages := (<-request.response).messages
	if len(messages) == 0 {
		t.Fatalf("bus empty")
	}
	ack := &busAckRequest{count: 1, response: make(chan struct{})}
	if err := a.Ask(t.Context(), ack); err != nil {
		t.Fatalf("ack bus: %v", err)
	}
	<-ack.response
	return messages[0]
}

func TestYieldCommitKeepsChildOpenForContinuation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		parentParams := testParams
		parentParams.HTTPClient = testClient(t, scriptHandler{complete: (&fakeProvider{}).respond})
		parent := mustNewRunError(t, &parentParams, nil)

		yield := llm.ToolCall{
			ID:    "yield",
			Name:  yieldName,
			Input: jsontext.Value(`{}`),
		}
		provider := &fakeProvider{responses: []*llm.Response{{
			ToolCalls: []llm.ToolCall{yield},
			Message:   llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{yield}},
		}, textResp("continued")}}
		waiting := make(chan struct{}, 1)
		params := testParams
		params.ID = "yielding-child"
		params.Models = testModels(t)
		params.Parent = parent
		params.HTTPClient = testClient(t, scriptHandler{complete: provider.respond})
		params.Tools = []tools.Tool{echoTool(), namedYieldTestTool(tools.TaskName)}
		params.Sink = func(event Event) {
			if event.Kind == EventSubagent && event.Subagent.Stats.State == SubagentWaiting {
				select {
				case waiting <- struct{}{}:
				default:
				}
			}
		}
		child := mustNewRunError(t, &params, nil)
		depositTestMessage(t, child, BusMessage{Role: llm.RoleUser, Content: "start"})

		done := make(chan childRunResult, 1)
		go func() {
			done <- runSubagentTurns(t.Context(), childSpec{
				parent:    parent,
				slug:      "worker",
				spawn:     time.Now(),
				modelName: testModel.ModelID,
			}, child)
		}()
		select {
		case <-waiting:
		case <-child.Done():
			t.Fatalf("child closed before accepting continuation")
		}
		depositTestMessage(t, child, BusMessage{Role: llm.RoleUser, Content: "continue"})

		outcome := <-done
		if outcome.err != nil || outcome.cause != nil {
			t.Fatalf("continued run: error = %v, cause = %v", outcome.err, outcome.cause)
		}
		if !outcome.accepted || outcome.result == nil {
			t.Fatalf("continued run accepted = %t, result = %#v", outcome.accepted, outcome.result)
		}
		if got, want := outcome.result.Text, "continued"; got != want {
			t.Errorf("continuation = %q, want %q", got, want)
		}
		if got, want := provider.calls, 2; got != want {
			t.Errorf("provider calls = %d, want %d", got, want)
		}
	})
}

type drainGateProvider struct {
	started chan struct{}
	release chan struct{}
}

func (p *drainGateProvider) respond(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
	close(p.started)
	select {
	case <-p.release:
		return textResp("joined"), nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func TestDrainJoinsAdmittedTurnAndRejectsLateAdmission(t *testing.T) {
	t.Parallel()
	provider := &drainGateProvider{started: make(chan struct{}), release: make(chan struct{})}
	persisted := &recordingPersister{}
	a := newTestAgent(t, scriptHandler{complete: provider.respond}, nil, persisted)
	type turnOutcome struct {
		result *TurnResult
		err    error
	}
	turnDone := make(chan turnOutcome, 1)
	go func() {
		result, err := a.Chat(t.Context(), "admitted")
		turnDone <- turnOutcome{result: result, err: err}
	}()
	<-provider.started
	configuration := &SystemPromptRequest{Prompt: "drained prompt", Response: make(chan error, 1)}
	if err := a.Ask(t.Context(), configuration); err != nil {
		t.Fatalf("configuration: %v", err)
	}

	shutdown := &ShutdownRequest{Response: make(chan error, 1)}
	if err := a.Ask(t.Context(), shutdown); err != nil {
		t.Fatalf("ShutdownRequest: %v", err)
	}
	if _, err := a.Chat(t.Context(), "late"); !errors.Is(err, ErrClosed) {
		t.Errorf("late Chat error = %v, want %v", err, ErrClosed)
	}
	started := make(chan struct{})
	admission := &childAdmission{
		id: "late-child", child: a, response: make(chan error, 1),
		start: func(context.Context) { close(started) },
	}
	if err := a.Ask(t.Context(), admission); err != nil {
		t.Fatalf("late child admission: %v", err)
	}
	if err := <-admission.response; !errors.Is(err, ErrClosed) {
		t.Errorf("late child admission error = %v, want %v", err, ErrClosed)
	}
	select {
	case <-started:
		t.Errorf("rejected child started, want no start")
	default:
	}
	select {
	case err := <-shutdown.Response:
		t.Fatalf("ShutdownRequest completed before admitted turn: %v", err)
	default:
	}
	close(provider.release)
	turn := <-turnDone
	if turn.err != nil {
		t.Fatalf("admitted Chat: %v", turn.err)
	}
	if got, want := turn.result.Text, "joined"; got != want {
		t.Errorf("result text = %q, want %q", got, want)
	}
	if err := <-configuration.Response; !errors.Is(err, ErrClosed) {
		t.Errorf("configuration error = %v, want %v", err, ErrClosed)
	}
	if err := <-shutdown.Response; err != nil {
		t.Errorf("ShutdownRequest response = %v, want nil", err)
	}
	if got := len(persisted.runtimes); got != 0 {
		t.Errorf("persisted prompts = %d, want 0", got)
	}
}

func TestLifecycleYieldWaitsForCompactionCompletion(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		call := llm.ToolCall{
			ID:    "yield",
			Name:  yieldName,
			Input: jsontext.Value(`{}`),
		}
		ordinary := &fakeProvider{responses: []*llm.Response{{
			ToolCalls: []llm.ToolCall{call},
			Message:   llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}},
		}}}
		curator := &lifecycleProvider{
			response: lifecycleCompactionResponse(), started: make(chan struct{}), release: make(chan struct{}),
		}
		params := lifecycleOwnerParams(t, scriptHandler{complete: ordinary.respond}, scriptHandler{complete: curator.respond}, newLifecycleContextPersister())
		params.Tools = []tools.Tool{namedYieldTestTool(tools.TaskName)}
		a := mustNew(t, &params)
		compaction := admitLifecycleCompaction(t, a)
		<-curator.started
		result, err := a.Chat(t.Context(), "wait")
		if err != nil {
			t.Fatalf("Chat: %v", err)
		}
		if got, want := result.Outcome, TurnYielded; got != want {
			t.Errorf("turn outcome = %v, want %v", got, want)
		}
		if got, want := lifecycleForTest(t, a), (LifecycleSnapshot{PendingWork: true, TurnsCompleted: 1}); got != want {
			t.Errorf("compacting lifecycle = %+v, want %+v", got, want)
		}
		close(curator.release)
		awaitLifecycleCompaction(t, compaction)
		if got, want := lifecycleForTest(t, a), (LifecycleSnapshot{
			PendingWork:        true,
			YieldedWithoutWork: true,
			TurnsCompleted:     1,
		}); got != want {
			t.Errorf("completed lifecycle = %+v, want %+v", got, want)
		}
	})
}

var errTestParentCanceled = errors.New("test parent canceled")

func TestParentCancellationInterruptsGracefulDrain(t *testing.T) {
	t.Parallel()
	provider := &drainGateProvider{started: make(chan struct{}), release: make(chan struct{})}
	params := testParams
	params.HTTPClient = testClient(t, scriptHandler{complete: provider.respond})
	params.Catalog = stubCatalog()
	a, err := New(t.Context(), &params)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	runCtx, cancelRun := context.WithCancelCause(t.Context())
	runDone := make(chan error, 1)
	go func() { runDone <- a.Run(runCtx) }()
	chatDone := make(chan error, 1)
	go func() {
		_, err := a.Chat(t.Context(), "work")
		chatDone <- err
	}()
	<-provider.started
	shutdown := &ShutdownRequest{Response: make(chan error, 1)}
	if err := a.Ask(t.Context(), shutdown); err != nil {
		t.Fatalf("ShutdownRequest: %v", err)
	}
	cancelRun(errTestParentCanceled)

	if err := <-chatDone; !errors.Is(err, errTestParentCanceled) {
		t.Errorf("Chat error = %v, want %v", err, errTestParentCanceled)
	}
	if err := <-shutdown.Response; err != nil {
		t.Errorf("ShutdownRequest response = %v, want nil", err)
	}
	if err := <-runDone; err != nil {
		t.Errorf("Run error = %v, want nil", err)
	}
}

func TestParentCancellationSettlesQueuedConfiguration(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	provider := &laneCompactionProvider{gates: []<-chan struct{}{release}, started: make(chan int, 1)}
	params := testParams
	params.HTTPClient = testClient(t, scriptHandler{complete: provider.respond})
	params.Catalog = stubCatalog()
	a, err := New(t.Context(), &params)
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	runCtx, cancel := context.WithCancelCause(t.Context())
	runDone := make(chan error, 1)
	go func() { runDone <- a.Run(runCtx) }()
	go a.Chat(t.Context(), "work")
	<-provider.started

	configuration := &SystemPromptRequest{Prompt: "queued prompt", Response: make(chan error, 1)}
	if err := a.Ask(t.Context(), configuration); err != nil {
		t.Fatalf("configuration: %v", err)
	}
	cause := errors.New("cancel owner")
	cancel(cause)
	if err := <-configuration.Response; !errors.Is(err, cause) {
		t.Errorf("configuration error = %v, want %v", err, cause)
	}
	if err := <-runDone; err != nil {
		t.Errorf("Run error = %v, want nil", err)
	}
}

var errTestDiskFull = errors.New("test disk full")

type blockingFinalPersister struct {
	recordingPersister
	entered chan struct{}
	release chan struct{}
}

func (p *blockingFinalPersister) CommitMessage(message store.MessageInput) (*store.ContextSnapshot, error) {
	if message.Role == llm.RoleAssistant {
		close(p.entered)
		<-p.release
	}
	return p.recordingPersister.CommitMessage(message)
}

func TestFinalCommitRejectsLateCancellation(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		persister := &blockingFinalPersister{entered: make(chan struct{}), release: make(chan struct{})}
		provider := &fakeProvider{responses: []*llm.Response{textResp("committed answer")}}
		a := newTestAgent(t, scriptHandler{complete: provider.respond}, nil, persister)
		chatDone := make(chan foregroundResult, 1)
		go func() {
			result, err := a.Chat(t.Context(), "finish")
			chatDone <- foregroundResult{turn: result, err: err}
		}()
		<-persister.entered

		cancelStarted := make(chan struct{})
		cancelDone := make(chan bool, 1)
		go func() {
			close(cancelStarted)
			cancelDone <- cancelTurnForTest(t, a)
		}()
		<-cancelStarted
		synctest.Wait()
		close(persister.release)

		if got, want := <-cancelDone, false; got != want {
			t.Errorf("late cancellation accepted = %t, want %t", got, want)
		}
		outcome := <-chatDone
		if outcome.err != nil {
			t.Fatalf("Chat: %v", outcome.err)
		}
		if outcome.turn == nil {
			t.Fatalf("turn = nil, want committed final")
		}
		if got, want := outcome.turn.Text, "committed answer"; got != want {
			t.Errorf("answer = %q, want %q", got, want)
		}
		if got, want := persister.roles, []llm.Role{llm.RoleUser, llm.RoleAssistant}; !reflect.DeepEqual(got, want) {
			t.Errorf("persisted roles = %v, want %v", got, want)
		}
	})
}

func TestJournalFailureDoesNotPoisonAgent(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		persisted := &recordingPersister{fail: true}
		a := newTestAgent(t, scriptHandler{complete: toolLoopProvider().respond}, []tools.Tool{echoTool()}, persisted)

		for _, prompt := range []string{"first", "later"} {
			if _, err := a.Chat(t.Context(), prompt); !errors.Is(err, errTestDiskFull) {
				t.Errorf("Chat(%q) error = %v, want %v", prompt, err, errTestDiskFull)
			}
		}
		synctest.Wait()
		if got := a.history; len(got) != 0 {
			t.Errorf("history length = %d, want 0", len(got))
		}
	})
}

func TestBusCommitRejectionRetainsOrderedMessages(t *testing.T) {
	t.Parallel()
	persister := &rejectOncePersister{}
	a := newTestAgent(t, scriptHandler{complete: (&fakeProvider{}).respond}, nil, persister)
	deposit := func(content string) {
		request := &depositRequest{message: BusMessage{Role: llm.RoleUser, Content: content}, response: make(chan error, 1)}
		if err := a.Ask(t.Context(), request); err != nil {
			t.Fatalf("deposit: %v", err)
		}
		if err := <-request.response; err != nil {
			t.Fatalf("deposit response: %v", err)
		}
	}
	deposit("first")
	if err := drainBus(t.Context(), a, activeNudgeTestTurn()); !errors.Is(err, store.ErrInvalid) {
		t.Errorf("first drain error = %v, want ErrInvalid", err)
	}
	deposit("second")
	peek := &busTakeRequest{response: make(chan busBatch, 1)}
	if err := a.Ask(t.Context(), peek); err != nil {
		t.Fatalf("peek bus: %v", err)
	}
	if got, want := (<-peek.response).messages, []BusMessage{{Role: llm.RoleUser, Content: "first"}, {Role: llm.RoleUser, Content: "second"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("queued messages = %#v, want %#v", got, want)
	}
	if err := drainBus(t.Context(), a, activeNudgeTestTurn()); err != nil {
		t.Fatalf("retry drain: %v", err)
	}
	var committed llm.Message
	if err := json.Unmarshal(persister.msgs[0], &committed); err != nil {
		t.Fatalf("unmarshal committed message: %v", err)
	}
	if got, want := committed.Text, "first\n\nsecond"; got != want {
		t.Errorf("committed text = %q, want %q", got, want)
	}
	peek = &busTakeRequest{response: make(chan busBatch, 1)}
	if err := a.Ask(t.Context(), peek); err != nil {
		t.Fatalf("peek drained bus: %v", err)
	}
	if got := len((<-peek.response).messages); got != 0 {
		t.Errorf("queued messages after commit = %d, want 0", got)
	}
}

func TestRejectedJournalMutationDoesNotStopAgent(t *testing.T) {
	t.Parallel()
	persister := &rejectOncePersister{}
	a := newTestAgent(t, scriptHandler{complete: (&fakeProvider{responses: []*llm.Response{textResp("accepted")}}).respond}, nil, persister)

	if _, err := a.Chat(t.Context(), "rejected"); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("first Chat error = %v, want %v", err, store.ErrInvalid)
	}
	result, err := a.Chat(t.Context(), "accepted")
	if err != nil {
		t.Fatalf("second Chat: %v", err)
	}
	if got, want := result.Text, "accepted"; got != want {
		t.Errorf("second Chat text = %q, want %q", got, want)
	}
}

type rejectOncePersister struct {
	recordingPersister
	rejected bool
}

func (p *rejectOncePersister) CommitMessage(message store.MessageInput) (*store.ContextSnapshot, error) {
	if !p.rejected {
		p.rejected = true
		return nil, store.ErrInvalid
	}
	return p.recordingPersister.CommitMessage(message)
}

type recordingPersister struct {
	roles          []llm.Role
	msgs           []jsontext.Value
	reasonings     []string
	provenances    []*llm.Provenance
	runtimes       []*store.Runtime
	nudgeEmissions []store.NudgeEmission
	diagNames      []string
	diagData       []jsontext.Value
	fail           bool
}

func (p *recordingPersister) CommitMessage(message store.MessageInput) (*store.ContextSnapshot, error) {
	p.roles = append(p.roles, message.Role)
	p.msgs = append(p.msgs, message.Msg)
	p.reasonings = append(p.reasonings, message.Reasoning)
	p.provenances = append(p.provenances, message.Provenance)
	if message.NudgeEmission != nil {
		p.nudgeEmissions = append(p.nudgeEmissions, *message.NudgeEmission)
	}
	if p.fail {
		return nil, errTestDiskFull
	}
	return nil, nil
}

func (p *recordingPersister) CommitAssistantToolUnit(assistant store.MessageInput, results ...store.MessageInput) (*store.ContextSnapshot, error) {
	if p.fail {
		return nil, errTestDiskFull
	}
	for _, message := range append([]store.MessageInput{assistant}, results...) {
		if _, err := p.CommitMessage(message); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func (p *recordingPersister) CommitRuntime(runtime *store.Runtime, _ string) (*store.ContextSnapshot, error) {
	if p.fail {
		return nil, errTestDiskFull
	}
	p.runtimes = append(p.runtimes, runtime)
	return nil, nil
}

func (p *recordingPersister) AppendDiagnostic(name string, data jsontext.Value) error {
	p.diagNames = append(p.diagNames, name)
	p.diagData = append(p.diagData, data)
	if p.fail {
		return errTestDiskFull
	}
	return nil
}

func toolLoopProvider() *fakeProvider {
	call := llm.ToolCall{
		ID:    "t1",
		Name:  "echo",
		Input: jsontext.Value(`{"x":1}`),
	}
	return &fakeProvider{responses: []*llm.Response{
		{
			ToolCalls:  []llm.ToolCall{call},
			Message:    llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}},
			StopReason: llm.StopToolUse,
		},
		{
			Text:       "all done",
			Message:    assistantMsg("all done"),
			StopReason: llm.StopEndTurn,
		},
	}}
}

func echoTool() tools.Tool {
	return &testTool{
		Name:        "echo",
		Description: "echoes input",
		Verb:        "echo",
		Schema:      tools.Parameters{},
		RunFunc: func(context.Context, jsontext.Value) tools.Result {
			return tools.Result{Output: "echoed"}
		},
	}
}

func TestLatestConfigurationAppliesBetweenQueuedTurns(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		provider := &laneCompactionProvider{
			gates:    []<-chan struct{}{release},
			started:  make(chan int, 2),
			requests: make(chan llm.Request, 2),
			response: textResp("done"),
		}
		persisted := &recordingPersister{}
		params := testParams
		params.HTTPClient = testClient(t, scriptHandler{complete: provider.respond})
		params.Persister = persisted
		params.Settings = &store.Runtime{Inference: params.Settings.Inference, PromptPolicy: store.PromptLiteral}
		params.Models = testModels(t)
		a := mustNew(t, &params)
		first := &SubmitTurnRequest{
			Input:    []BusMessage{{Role: llm.RoleUser, Content: "first"}},
			Response: make(chan SubmitTurnResponse, 1),
			Done:     make(chan TurnCompletion, 1),
		}
		if err := a.Ask(t.Context(), first); err != nil {
			t.Fatalf("Ask first turn: %v", err)
		}
		if response := <-first.Response; response.Err != nil {
			t.Fatalf("first admission: %v", response.Err)
		}
		<-provider.started
		second := &SubmitTurnRequest{
			Input:    []BusMessage{{Role: llm.RoleUser, Content: "second"}},
			Response: make(chan SubmitTurnResponse, 1),
			Done:     make(chan TurnCompletion, 1),
		}
		if err := a.Ask(t.Context(), second); err != nil {
			t.Fatalf("Ask second turn: %v", err)
		}
		if response := <-second.Response; response.Err != nil {
			t.Fatalf("second admission: %v", response.Err)
		}

		promptA := &SystemPromptRequest{Prompt: "prompt A", Response: make(chan error, 1)}
		promptB := &SystemPromptRequest{Prompt: "prompt B", Response: make(chan error, 1)}
		for _, request := range []any{promptA, promptB} {
			if err := a.Ask(t.Context(), request); err != nil {
				t.Fatalf("Ask configuration %T: %v", request, err)
			}
		}
		status := &RuntimeStatusRequest{Response: make(chan RuntimeStatus, 1)}
		if err := a.Ask(t.Context(), status); err != nil {
			t.Fatalf("Ask status barrier: %v", err)
		}
		<-status.Response
		if err := <-promptA.Response; !errors.Is(err, ErrConfigurationSuperseded) {
			t.Errorf("superseded prompt error = %v, want %v", err, ErrConfigurationSuperseded)
		}
		if got := len(persisted.runtimes); got != 0 {
			t.Errorf("persisted configurations during first turn = %d, want 0", got)
		}

		close(release)
		if completion := <-first.Done; completion.Err != nil {
			t.Fatalf("first turn: %v", completion.Err)
		}
		if err := <-promptB.Response; err != nil {
			t.Errorf("prompt B: %v", err)
		}
		if completion := <-second.Done; completion.Err != nil {
			t.Fatalf("second turn: %v", completion.Err)
		}
		if got, want := len(persisted.runtimes), 1; got != want {
			t.Fatalf("persisted configurations = %d, want %d", got, want)
		}
		if got, want := persisted.runtimes[0].Inference.SystemPrompt, "prompt B"; got != want {
			t.Errorf("persisted prompt = %q, want %q", got, want)
		}
		<-provider.started
		firstRequest, secondRequest := <-provider.requests, <-provider.requests
		if slices.ContainsFunc(firstRequest.Messages, func(message llm.Message) bool { return message.Text == "second" }) {
			firstRequest, secondRequest = secondRequest, firstRequest
		}
		if got, want := secondRequest.SystemPrompt, "prompt B"; got != want {
			t.Errorf("second system prompt = %q, want %q", got, want)
		}
		response := make(chan error, 1)
		if err := a.Ask(t.Context(), &ModelSwapRequest{Model: llm.ORDeepSeekV4Pro0813, Response: response}); err != nil {
			t.Fatalf("Ask model swap after editor: %v", err)
		}
		if err := <-response; err != nil {
			t.Fatalf("model swap after editor: %v", err)
		}
		if got, want := runtimeStatusForTest(t, a).SystemPrompt, "prompt B"; got != want {
			t.Errorf("swapped edited literal = %q, want %q", got, want)
		}
	})
}

func TestProductionCacheConvention(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		server, keys := newCodexKeyServer(t)
		inference := codexAgentInference("https://proxy.example", llm.DefaultModelID)
		main := Params{
			Models:     testModels(t),
			SessionID:  "session",
			Settings:   &store.Runtime{Inference: *inference},
			HTTPClient: server.Client(),
			Catalog:    stubCatalog(),
		}
		parent := mustNew(t, &main)
		identities := make(map[string]string)
		for _, dispatch := range []string{"", "dispatch-child", "dispatch-background", "dispatch-child"} {
			params := &main
			if dispatch != "" {
				params = parent.childParams(childParamsInput{
					baseline:  &store.DispatchBaseline{Inference: *inference},
					id:        dispatch,
					sessionID: "session",
				})
				params.Persister = &recordingPersister{}
			}
			a := mustNew(t, params)
			if _, err := a.Chat(t.Context(), "finish"); err != nil {
				t.Fatalf("Chat: %v", err)
			}
			identity := <-keys
			if got, want := identity.present, false; got != want {
				t.Errorf("prompt cache key present = %t, want %t", got, want)
			}
			if got, want := identity.session, "session"; got != want {
				t.Errorf("X-Session = %q, want %q", got, want)
			}
			if dispatch == "" {
				if got, want := identity.conversation, "session"; got != want {
					t.Errorf("session-id = %q, want %q", got, want)
				}
			}
			if previous, ok := identities[dispatch]; ok {
				if got, want := identity.conversation, previous; got != want {
					t.Errorf("reconstructed child session-id = %q, want %q", got, want)
				}
			}
			for other, previous := range identities {
				if other != dispatch && previous == identity.conversation {
					t.Errorf("isolated session-id = %q, want different from %q", identity.conversation, other)
				}
			}
			identities[dispatch] = identity.conversation
		}
	})
}

func assertHarnessRequest(t *testing.T, request *llm.Request, context string) {
	t.Helper()
	count := 0
	for _, message := range request.Messages {
		if message.Text == context && message.Role == llm.RoleUser {
			count++
		}
	}
	if got, want := count, 1; got != want {
		t.Errorf("harness context count = %d, want %d", got, want)
	}
	if len(request.Messages) == 0 {
		t.Fatal("missing harness context")
	}
	if got, want := request.Messages[0].Text, context; got != want {
		t.Errorf("first message = %q, want %q", got, want)
	}
}

func TestHarnessContextRequestAssembly(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	project := filepath.Join(home, "a", "project")
	root := filepath.Join(project, "sub")
	scratch := filepath.Join(home, "s")
	location := yfs.ProjectLocation{
		Enrolled:      true,
		Directory:     project,
		GerritProject: "gerrit-project",
	}
	const runtime = "/session"
	synctest.Test(t, func(t *testing.T) {
		provider := &laneProvider{}
		running := startLaneAgent(t, Params{
			SessionID:       testSessionID,
			Runtime:         runtime,
			Root:            root,
			ProjectLocation: location,
			HTTPClient:      testClient(t, &fixtureRouter{primary: scriptHandler{complete: provider.respond}}),
		})
		workerProvider := &laneProvider{}
		workerParams := Params{
			SessionID:       testSessionID,
			Runtime:         runtime,
			Root:            scratch,
			ProjectLocation: yfs.ProjectLocation{Enrolled: true},
			Parent:          running.agent,
			HTTPClient:      testClient(t, &fixtureRouter{primary: scriptHandler{complete: workerProvider.respond}}),
		}
		worker := startLaneAgent(t, workerParams)
		messages := []llm.Message{llm.UserMessage("user-authored input")}
		if _, err := worker.agent.Complete(t.Context(), messages); err != nil {
			t.Fatalf("enrolled worker Complete: %v", err)
		}
		if _, err := running.agent.Complete(t.Context(), messages); err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if _, err := running.agent.Chat(t.Context(), "ordinary conversation"); err != nil {
			t.Fatalf("Chat: %v", err)
		}
		workerParams.ProjectLocation = yfs.ProjectLocation{}
		unenrolled := startLaneAgent(t, workerParams)
		if _, err := unenrolled.agent.Complete(t.Context(), messages); err != nil {
			t.Fatalf("unenrolled worker Complete: %v", err)
		}

		mapped, err := cortex.HarnessContext(runtime, root, location, true)
		if err != nil {
			t.Fatalf("render mapped context: %v", err)
		}
		requests := provider.Requests()
		if len(requests) != 2 {
			t.Fatalf("main request count = %d, want 2", len(requests))
		}
		for _, request := range requests {
			assertHarnessRequest(t, request, mapped)
		}
		unmapped, err := cortex.HarnessContext(runtime, scratch, yfs.ProjectLocation{Enrolled: true}, false)
		if err != nil {
			t.Fatalf("render enrolled unmapped context: %v", err)
		}
		workerRequests := workerProvider.Requests()
		if len(workerRequests) != 2 {
			t.Fatalf("worker request count = %d, want 2", len(workerRequests))
		}
		assertHarnessRequest(t, workerRequests[0], unmapped)
		old := fmt.Sprintf("<yah type=\"harness\">Your session directory is `%s`.\nYour tools start in `%s`.\n</yah>", runtime, scratch)
		assertHarnessRequest(t, workerRequests[1], old)
		if got, want := messages[0].Text, "user-authored input"; got != want {
			t.Errorf("caller message = %q, want %q", got, want)
		}
		synctest.Wait()
		for _, message := range running.agent.history {
			if got, want := message.Text == mapped, false; got != want {
				t.Errorf("harness context in history = %t, want %t", got, want)
			}
		}
	})
}

func TestParseFastMode(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		value     string
		mode      llm.SpeedMode
		recursive bool
	}{
		{value: ""},
		{value: "fast:main", mode: llm.Fast},
		{
			value:     "fast:all",
			mode:      llm.Fast,
			recursive: true,
		},
		{value: "ultrafast:main", mode: llm.UltraFast},
		{
			value:     "ultrafast:all",
			mode:      llm.UltraFast,
			recursive: true,
		},
	} {
		t.Run(test.value, func(t *testing.T) {
			mode, recursive, err := ParseFastMode(test.value)
			if err != nil {
				t.Fatal(err)
			}
			if mode != test.mode || recursive != test.recursive {
				t.Errorf("ParseFastMode(%q) = (%v, %t), want (%v, %t)", test.value, mode, recursive, test.mode, test.recursive)
			}
		})
	}
	if _, _, err := ParseFastMode("fast"); err == nil {
		t.Error("ParseFastMode(fast) error = nil, want invalid value error")
	}
}

func requestSpeedMode(t *testing.T, a *Agent, mode llm.SpeedMode, recursive bool) SpeedModeResult {
	t.Helper()
	request := &SpeedModeRequest{
		SpeedMode: mode,
		Recursive: recursive,
		Response:  make(chan SpeedModeResult, 1),
	}
	if err := a.Ask(t.Context(), request); err != nil {
		t.Fatalf("Ask speed mode: %v", err)
	}
	return <-request.Response
}

func TestSpeedModeOwner(t *testing.T) {
	t.Parallel()
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { writeCodexAgentResponse(t, w, "done") }))
	inference := codexAgentInference("https://proxy.example", llm.CodexGPT61Sol.ModelID)
	models, err := llm.NewRegistry("https://proxy.example")
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	a := mustNew(t, &Params{
		SessionID:      "session",
		Settings:       &store.Runtime{Inference: *inference},
		HTTPClient:     server.Client(),
		Catalog:        llm.NewFrozenCatalog(map[string]llm.Caps{llm.CodexGPT61Sol.ModelID: {}}),
		Models:         models,
		StandingPolicy: "",
		Persister:      &recordingPersister{},
	})
	for _, tc := range []struct {
		requested, want          llm.SpeedMode
		recursive, wantRecursive bool
	}{
		{llm.Fast, llm.Fast, false, false},
		{llm.Fast, llm.Fast, true, true},
		{llm.Fast, llm.Fast, false, false},
		{llm.UltraFast, llm.UltraFast, true, true},
		{llm.UltraFast, llm.Standard, true, false},
		{llm.Fast, llm.Fast, false, false},
	} {
		result := requestSpeedMode(t, a, tc.requested, tc.recursive)
		if result.Err != nil {
			t.Fatalf("toggle: %v", result.Err)
		}
		if got, want := result.SpeedMode, tc.want; got != want {
			t.Errorf("mode got %v, want %v", got, want)
		}
		if got, want := result.Recursive, tc.wantRecursive; got != want {
			t.Errorf("scope got %t, want %t", got, want)
		}
	}
	invocation := &invocationRequest{response: make(chan turnInput, 1)}
	if err := a.Ask(t.Context(), invocation); err != nil {
		t.Fatalf("invocation: %v", err)
	}
	input := <-invocation.response
	child := a.childParams(childParamsInput{
		baseline:           &store.DispatchBaseline{Inference: *inference},
		recursiveSpeedMode: input.recursiveSpeedMode,
		id:                 "child",
		sessionID:          "session",
	})
	child.Persister = &recordingPersister{}
	childAgent := mustNew(t, child)
	status := &RuntimeStatusRequest{Response: make(chan RuntimeStatus, 1)}
	if err := childAgent.Ask(t.Context(), status); err != nil {
		t.Fatalf("Ask child status: %v", err)
	}
	if got, want := (<-status.Response).SpeedMode, llm.Standard; got != want {
		t.Errorf("child mode got %v, want %v", got, want)
	}
	if result := requestSpeedMode(t, a, llm.Fast, true); result.Err != nil {
		t.Fatalf("recursive toggle: %v", result.Err)
	}
	response := make(chan error, 1)
	if err := a.Ask(t.Context(), &ModelSwapRequest{Model: &inference.Model, Response: response}); err != nil {
		t.Fatalf("Ask swap: %v", err)
	}
	if err := <-response; err != nil {
		t.Fatalf("swap: %v", err)
	}
	status = &RuntimeStatusRequest{Response: make(chan RuntimeStatus, 1)}
	if err := a.Ask(t.Context(), status); err != nil {
		t.Fatalf("Ask status: %v", err)
	}
	swapped := <-status.Response
	if got, want := swapped.SpeedMode, llm.Standard; got != want {
		t.Errorf("swapped mode got %v, want %v", got, want)
	}
	if got, want := swapped.SpeedRecursive, false; got != want {
		t.Errorf("swapped scope got %t, want %t", got, want)
	}
	unsupported := newTestAgent(t, scriptHandler{complete: (&fakeProvider{}).respond}, nil)
	for _, mode := range []llm.SpeedMode{llm.Standard, llm.Fast, llm.UltraFast} {
		result := requestSpeedMode(t, unsupported, mode, true)
		if !errors.Is(result.Err, ErrFastUnavailable) {
			t.Errorf("non-Codex %v got %v, want %v", mode, result.Err, ErrFastUnavailable)
		}
		if got, want := result.SpeedMode, llm.Standard; got != want {
			t.Errorf("non-Codex %v mode got %v, want %v", mode, got, want)
		}
	}
}

func TestSpeedReachesFirstResumedRequest(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tiers := make(chan string, 1)
		server := httptest.NewTestServer(t, sseOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var wire struct {
				ServiceTier string `json:"service_tier"`
			}
			if err := json.UnmarshalRead(r.Body, &wire); err != nil {
				t.Errorf("decode: %v", err)
			}
			tiers <- wire.ServiceTier
			writeCodexAgentResponse(t, w, "done")
		})))
		inference := codexAgentInference("https://proxy.example", llm.CodexGPT61Sol.ModelID)
		models, err := llm.NewRegistry("https://proxy.example")
		if err != nil {
			t.Fatalf("registry: %v", err)
		}
		journals, err := store.NewStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		journal, err := journals.CreateMain(testSessionID, store.Runtime{Inference: *inference})
		if err != nil {
			t.Fatalf("CreateMain: %v", err)
		}
		params := Params{
			SessionID:  testSessionID,
			Settings:   &store.Runtime{Inference: *inference},
			HTTPClient: server.Client(),
			Catalog:    llm.NewFrozenCatalog(map[string]llm.Caps{llm.CodexGPT61Sol.ModelID: {}}),
			Models:     models,
			Persister:  journal,
		}
		reopen := func(stage, tier string, recursive bool) *Agent {
			t.Helper()
			synctest.Wait()
			replay, err := journal.Replay()
			if err != nil {
				t.Fatalf("%s Replay: %v", stage, err)
			}
			if params.Settings, _, err = Resume(ResumeParams{Replay: replay, Models: models}); err != nil {
				t.Fatalf("%s Resume: %v", stage, err)
			}
			a := mustNewConfigured(t, &params, nil, func(a *Agent) {
				status := a.InitialRuntimeStatus()
				if status.SpeedMode != params.Settings.Speed || status.SpeedRecursive != recursive {
					t.Errorf("%s initial speed = %v (recursive %t), want %v (recursive %t)", stage, status.SpeedMode, status.SpeedRecursive, params.Settings.Speed, recursive)
				}
			})
			if _, err := a.Chat(t.Context(), stage); err != nil {
				t.Fatalf("%s Chat: %v", stage, err)
			}
			if got := <-tiers; got != tier {
				t.Errorf("%s first resumed request tier = %q, want %q", stage, got, tier)
			}
			if got := runtimeStatusForTest(t, a).SpeedRecursive; got != recursive {
				t.Errorf("%s resumed recursive speed = %t, want %t", stage, got, recursive)
			}
			return a
		}
		a := mustNew(t, &params)
		if result := requestSpeedMode(t, a, llm.Fast, true); result.Err != nil {
			t.Fatalf("enable recursive speed: %v", result.Err)
		}
		a = reopen("Recursive", "priority", true)
		if result := requestSpeedMode(t, a, llm.Fast, true); result.Err != nil {
			t.Fatalf("turn speed off: %v", result.Err)
		}
		a = reopen("Off", "", false)
		if result := requestSpeedMode(t, a, llm.UltraFast, false); result.Err != nil {
			t.Fatalf("enable speed: %v", result.Err)
		}
		a = reopen("Enabled", "ultrafast", false)
		response := make(chan error, 1)
		if err := a.Ask(t.Context(), &ModelSwapRequest{Model: &inference.Model, Response: response}); err != nil {
			t.Fatalf("Ask swap: %v", err)
		}
		if err := <-response; err != nil {
			t.Fatalf("swap: %v", err)
		}
		reopen("AfterSwap", "", false)
	})
}

func TestRuntimeWriteFailureKeepsLiveSettings(t *testing.T) {
	t.Parallel()
	inference := codexAgentInference("https://proxy.example", llm.CodexGPT61Sol.ModelID)
	models, err := llm.NewRegistry("https://proxy.example")
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	a := mustNew(t, &Params{
		SessionID: testSessionID,
		Settings:  &store.Runtime{Inference: *inference},
		Catalog:   llm.NewFrozenCatalog(map[string]llm.Caps{llm.CodexGPT61Sol.ModelID: {}}),
		Models:    models,
		Persister: &recordingPersister{fail: true},
	})
	before := runtimeStatusForTest(t, a)
	response := make(chan error, 1)
	for _, request := range []any{
		&EffortRequest{Effort: llm.EffortMax, Response: response},
		&ThinkingBudgetRequest{Budget: 1234, Response: response},
		&CompactionSettingRequest{Setting: 1, Response: response},
		&SystemPromptRequest{Prompt: "edited", Response: response},
		&ModelSwapRequest{Model: &inference.Model, Response: response},
	} {
		if err := a.Ask(t.Context(), request); err != nil {
			t.Fatalf("Ask %T: %v", request, err)
		}
		if err := <-response; !errors.Is(err, errTestDiskFull) {
			t.Errorf("%T error = %v, want %v", request, err, errTestDiskFull)
		}
	}
	if result := requestSpeedMode(t, a, llm.Fast, true); !errors.Is(result.Err, errTestDiskFull) {
		t.Errorf("speed error = %v, want %v", result.Err, errTestDiskFull)
	}
	if after := runtimeStatusForTest(t, a); !reflect.DeepEqual(after, before) {
		t.Errorf("status after failed writes = %+v, want %+v", after, before)
	}
}

func TestModelSwitchRendersAndRestoresPrompt(t *testing.T) {
	t.Parallel()
	models := laneModels(t)
	registered, err := models.Lookup(llm.ORDeepSeekV41Flash.ModelID)
	if err != nil {
		t.Fatalf("Lookup launch: %v", err)
	}
	launch := *registered
	launch.Personality = "launch personality"
	swapped, err := models.Lookup(llm.ORDeepSeekV4Pro0813.ModelID)
	if err != nil {
		t.Fatalf("Lookup swapped: %v", err)
	}
	render := func(model *llm.Model) string {
		t.Helper()
		parts, err := MainPromptParts(model.Personality, nil, "", false, "")
		if err != nil {
			t.Fatalf("MainPromptParts: %v", err)
		}
		return parts.String()
	}
	if render(&launch) == render(swapped) {
		t.Fatalf("launch and swapped models render the same prompt")
	}
	for _, tt := range []struct {
		name   string
		policy store.PromptPolicy
	}{
		{name: "Guided"},
		{name: "Captured", policy: store.PromptCaptured},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			runtime := &store.Runtime{
				Inference:    inferenceSettings(&launch, render(&launch)),
				PromptPolicy: tt.policy,
			}
			journals, err := store.NewStore(t.TempDir())
			if err != nil {
				t.Fatalf("NewStore: %v", err)
			}
			journal, err := journals.CreateMain(testSessionID, *runtime)
			if err != nil {
				t.Fatalf("CreateMain: %v", err)
			}
			a := mustNew(t, &Params{
				SessionID: testSessionID,
				Settings:  runtime,
				Persister: journal,
				Models:    models,
			})
			response := make(chan error, 1)
			for _, request := range []any{
				&ModelSwapRequest{Model: swapped, Response: response},
				&EffortRequest{Effort: llm.EffortHigh, Response: response},
			} {
				if err := a.Ask(t.Context(), request); err != nil {
					t.Fatalf("Ask %T: %v", request, err)
				}
				if err := <-response; err != nil {
					t.Fatalf("%T: %v", request, err)
				}
			}
			if got, want := runtimeStatusForTest(t, a).SystemPrompt, render(swapped); got != want {
				t.Errorf("live prompt = %q, want the swapped model's guidance", got)
			}
			replay, err := journal.Replay()
			if err != nil {
				t.Fatalf("Replay: %v", err)
			}
			// The switch is one record: a rewind through it keeps the
			// model with its prompt and drops the later effort.
			if err := journal.Rewind(replay.Records[1].Seq); err != nil {
				t.Fatalf("Rewind through switch: %v", err)
			}
			if replay, err = journal.Replay(); err != nil {
				t.Fatalf("Replay after rewind: %v", err)
			}
			restored, _, err := Resume(ResumeParams{
				Replay:           replay,
				Models:           models,
				SkipPromptRender: true,
			})
			if err != nil {
				t.Fatalf("Resume: %v", err)
			}
			if got, want := restored.Inference.Model.ModelID, swapped.ModelID; got != want {
				t.Errorf("restored model = %q, want %q", got, want)
			}
			if got, want := restored.Inference.SystemPrompt, render(swapped); got != want {
				t.Errorf("restored prompt = %q, want the swapped model's guidance", got)
			}
			if got, want := restored.Inference.Effort, swapped.Effort; got != want {
				t.Errorf("restored effort = %q, want %q", got, want)
			}
			if got, want := restored.PromptPolicy, tt.policy; got != want {
				t.Errorf("restored policy = %q, want %q", got, want)
			}
		})
	}
}

func TestConfigurationDuringTurn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		requests := make(chan string, 16)
		started := make(chan struct{}, 1)
		release := make(chan struct{})
		var toolRequested atomic.Bool
		server := httptest.NewTestServer(t, sseOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var wire struct {
				ServiceTier string `json:"service_tier"`
				Input       []struct {
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"input"`
			}
			if err := json.UnmarshalRead(r.Body, &wire); err != nil {
				t.Errorf("decode: %v", err)
				return
			}
			requests <- wire.ServiceTier
			for _, input := range wire.Input {
				for _, content := range input.Content {
					if content.Text == "blocked" && toolRequested.CompareAndSwap(false, true) {
						started <- struct{}{}
						<-release
						w.Header().Set("Content-Type", "text/event-stream")
						if _, err := fmt.Fprint(w, "event: response.output_item.done\ndata: {\"item\":{\"type\":\"function_call\",\"id\":\"fc1\",\"call_id\":\"call1\",\"name\":\"echo\",\"arguments\":\"{}\"}}\n\nevent: response.completed\ndata: {\"response\":{\"status\":\"completed\"}}\n\n"); err != nil {
							t.Errorf("write tool response: %v", err)
						}
						return
					}
				}
			}
			writeCodexAgentResponse(t, w, "done")
		})))
		params := &Params{
			SessionID:  "session",
			Settings:   &store.Runtime{Inference: *codexAgentInference("https://proxy.example", "unlisted-subscription-model")},
			HTTPClient: server.Client(),
			Catalog:    llm.NewFrozenCatalog(map[string]llm.Caps{"unlisted-subscription-model": {}}),
			Persister:  &recordingPersister{},
			Tools:      []tools.Tool{echoTool()},
		}
		a := mustNew(t, params)
		if result := requestSpeedMode(t, a, llm.UltraFast, true); result.Err != nil {
			t.Fatalf("toggle: %v", result.Err)
		}
		if _, err := a.Complete(t.Context(), []llm.Message{llm.UserMessage("invoke")}); err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if got, want := <-requests, "ultrafast"; got != want {
			t.Errorf("invoke tier got %q, want %q", got, want)
		}
		turn := &SubmitTurnRequest{
			Input:    []BusMessage{{Role: llm.RoleUser, Content: "blocked"}},
			Response: make(chan SubmitTurnResponse, 1),
			Done:     make(chan TurnCompletion, 1),
		}
		if err := a.Ask(t.Context(), turn); err != nil {
			t.Fatalf("Ask turn: %v", err)
		}
		if admission := <-turn.Response; admission.Err != nil {
			t.Fatalf("admit: %v", admission.Err)
		}
		<-started
		result := requestSpeedMode(t, a, llm.Fast, false)
		if result.Err != nil || result.SpeedMode != llm.Fast || result.Recursive {
			t.Errorf("speed change during turn = %+v, want Fast for this agent", result)
		}
		response := make(chan error, 1)
		if err := a.Ask(t.Context(), &ModelSwapRequest{Model: llm.CodexGPT61Sol, Response: response}); err != nil {
			t.Fatal(err)
		}
		if err := <-response; !errors.Is(err, ErrAdmissionBusy) {
			t.Errorf("swap during turn = %v, want %v", err, ErrAdmissionBusy)
		}
		close(release)
		if completion := <-turn.Done; completion.Err != nil {
			t.Fatalf("turn: %v", completion.Err)
		}
		if got, want := <-requests, "ultrafast"; got != want {
			t.Errorf("turn tier got %q, want %q", got, want)
		}
		if got, want := <-requests, "ultrafast"; got != want {
			t.Errorf("continuation tier got %q, want %q", got, want)
		}
		if _, err := a.Chat(t.Context(), "next"); err != nil {
			t.Fatal(err)
		}
		if got := <-requests; got != "priority" {
			t.Errorf("next turn tier = %q, want priority", got)
		}
	})
}

func TestAntSpeedMode(t *testing.T) {
	t.Parallel()
	requests := make(chan string, 1)
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var wire struct {
			Speed string `json:"speed"`
		}
		if err := json.UnmarshalRead(r.Body, &wire); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		requests <- wire.Speed
		fmt.Fprint(w, "event: message_start\ndata: {\"message\":{\"id\":\"ant-fast\",\"usage\":{\"speed\":\"fast\"}}}\n\n",
			"event: content_block_start\ndata: {\"content_block\":{\"type\":\"text\",\"text\":\"ready\"}}\n\n",
			"event: content_block_stop\ndata: {}\n\n",
			"event: message_delta\ndata: {\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n",
			"event: message_stop\ndata: {}\n\n")
	}))
	model := llm.Model{
		Backend:         llm.Ant,
		ModelID:         "claude-opus-5-5",
		URI:             "http://example.test",
		Temperature:     1,
		MaxOutputTokens: 128,
		ContextWindow:   1000,
	}
	models, err := llm.NewRegistry("http://example.test")
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	a := mustNew(t, &Params{
		SessionID: "session", Settings: &store.Runtime{Inference: *testInference(&model, "system")}, HTTPClient: srv.Client(),
		Catalog: llm.NewFrozenCatalog(map[string]llm.Caps{model.ModelID: {}, llm.CodexGPT61Sol.ModelID: {}}), Models: models, StandingPolicy: "", Persister: &recordingPersister{},
	})
	if result := requestSpeedMode(t, a, llm.Fast, true); result.Err != nil || result.SpeedMode != llm.Fast || !result.Recursive {
		t.Fatalf("fast result = %+v, want Fast recursive", result)
	}
	out, err := a.Complete(t.Context(), []llm.Message{llm.UserMessage("go")})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if got, want := <-requests, "fast"; got != want {
		t.Errorf("request speed = %q, want %q", got, want)
	}
	if got, want := out.ServiceTier, "fast"; got != want {
		t.Errorf("service tier = %q, want %q", got, want)
	}
	if result := requestSpeedMode(t, a, llm.Fast, true); result.Err != nil || result.SpeedMode != llm.Standard || result.Recursive {
		t.Errorf("toggle result = %+v, want Standard non-recursive", result)
	}
	if result := requestSpeedMode(t, a, llm.UltraFast, false); !errors.Is(result.Err, ErrFastUnavailable) {
		t.Errorf("Ultra Fast error = %v, want %v", result.Err, ErrFastUnavailable)
	}
	if result := requestSpeedMode(t, a, llm.Fast, false); result.Err != nil {
		t.Fatalf("enable before swap: %v", result.Err)
	}
	swap := &ModelSwapRequest{Model: llm.CodexGPT61Sol, Response: make(chan error, 1)}
	if err := a.Ask(t.Context(), swap); err != nil {
		t.Fatalf("Ask swap: %v", err)
	}
	if err := <-swap.Response; err != nil {
		t.Fatalf("swap: %v", err)
	}
	status := &RuntimeStatusRequest{Response: make(chan RuntimeStatus, 1)}
	if err := a.Ask(t.Context(), status); err != nil {
		t.Fatalf("Ask status: %v", err)
	}
	if got := <-status.Response; got.SpeedMode != llm.Standard || got.SpeedRecursive {
		t.Errorf("swapped speed = %v recursive %t, want Standard false", got.SpeedMode, got.SpeedRecursive)
	}
}

func TestAntProvider(t *testing.T) {
	t.Parallel()
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.Header.Get("X-Backend"), "ant"; got != want {
			t.Errorf("backend = %q, want %q", got, want)
		}
		if got, want := r.Header.Get("X-Session"), "claude-session"; got != want {
			t.Errorf("session = %q, want %q", got, want)
		}
		var body map[string]any
		if err := json.UnmarshalRead(r.Body, &body); err != nil {
			t.Errorf("decode body: %v", err)
			return
		}
		for _, key := range []string{"temperature", "top_p", "top_k"} {
			if got := body[key]; got != nil {
				t.Errorf("%s = %v, want nil", key, got)
			}
		}
		if got, want := body["output_config"], any(map[string]any{"effort": "medium"}); !reflect.DeepEqual(got, want) {
			t.Errorf("output_config = %v, want %v", got, want)
		}
		fmt.Fprint(w, "event: message_start\ndata: {\"message\":{\"id\":\"ant-agent\"}}\n\nevent: content_block_start\ndata: {\"content_block\":{\"type\":\"text\",\"text\":\"ready\"}}\n\nevent: content_block_stop\ndata: {}\n\nevent: message_delta\ndata: {\"delta\":{\"stop_reason\":\"end_turn\"}}\n\nevent: message_stop\ndata: {}\n\n")
	}))
	provider, err := buildProvider(store.InferenceSettings{Model: llm.Model{
		Backend:     llm.Ant,
		ModelID:     "claude-opus-5-5",
		URI:         srv.URL,
		Effort:      llm.EffortMedium,
		Temperature: 1,
	}}, "claude-session", "dispatch", "conversation", srv.Client(), nil)
	if err != nil {
		t.Fatalf("buildProvider: %v", err)
	}
	if got, want := provider.Sampling(), (llm.Sampling{}); !reflect.DeepEqual(got, want) {
		t.Errorf("sampling = %v, want %v", got, want)
	}
	out, err := provider.Complete(t.Context(), &llm.Request{MaxTokens: 128, Messages: []llm.Message{llm.UserMessage("go")}})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if got, want := out.Text, "ready"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
}

func TestAntTurnContinuity(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "event: message_start\ndata: {\"message\":{\"id\":\"ant-agent\"}}\n\n",
			"event: content_block_start\ndata: {\"content_block\":{\"type\":\"thinking\",\"thinking\":\"plan\",\"signature\":\"signed\"}}\n\n",
			"event: content_block_stop\ndata: {}\n\n")
		if calls.Add(1) == 1 {
			fmt.Fprint(w, "event: content_block_start\ndata: {\"content_block\":{\"type\":\"tool_use\",\"id\":\"call_echo\",\"name\":\"echo\",\"input\":{}}}\n\nevent: content_block_stop\ndata: {}\n\nevent: message_delta\ndata: {\"delta\":{\"stop_reason\":\"tool_use\"}}\n\n")
		} else {
			fmt.Fprint(w, "event: content_block_start\ndata: {\"content_block\":{\"type\":\"text\",\"text\":\"ready\"}}\n\nevent: content_block_stop\ndata: {}\n\nevent: message_delta\ndata: {\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n")
		}
		fmt.Fprint(w, "event: message_stop\ndata: {}\n\n")
	}))
	model := *testModel
	model.Backend, model.ModelID, model.URI, model.Effort = llm.Ant, "claude-opus-5-5", "http://proxy.example", llm.EffortMedium
	inference := testInference(&model, "system")
	st, err := store.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	journal, err := st.CreateMain(testSessionID, store.Runtime{Inference: *inference})
	if err != nil {
		t.Fatalf("CreateMain: %v", err)
	}
	records, err := journal.Records()
	if err != nil {
		t.Fatalf("Records: %v", err)
	}
	params := testParams
	params.Settings, params.HTTPClient, params.Persister, params.InitialRecords = &store.Runtime{Inference: *inference}, srv.Client(), journal, records
	params.Tools = []tools.Tool{echoTool()}
	params.Catalog = llm.NewFrozenCatalog(map[string]llm.Caps{model.ModelID: {}})
	a := mustNew(t, &params)
	result, err := a.Chat(t.Context(), "go")
	if err != nil {
		t.Fatalf("Chat: %v", err)
	}
	if result == nil {
		t.Fatalf("result = nil, want final result")
	}
	if got, want := result.Text, "ready"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
	if got, want := calls.Load(), int32(2); got != want {
		t.Errorf("calls = %d, want %d", got, want)
	}
	shutdownTestAgent(t, a)
	<-a.Done()
	reopened, err := st.OpenMain(testSessionID)
	if err != nil {
		t.Fatalf("OpenMain: %v", err)
	}
	snapshot, err := reopened.SnapshotContext()
	if err != nil {
		t.Fatalf("SnapshotContext: %v", err)
	}
	var assistants []llm.Message
	for _, entry := range snapshot.Projection.Suffix {
		if entry.Message.Role == llm.RoleAssistant {
			assistants = append(assistants, entry.Message)
		}
	}
	if got, want := len(assistants), 2; got != want {
		t.Fatalf("assistants = %d, want %d", got, want)
	}
	for _, message := range assistants {
		if message.AntOutput == nil || len(message.Reasoning) != 1 {
			t.Fatalf("message = %#v, want signed layout", message)
		}
		if !slices.ContainsFunc(a.history, func(m llm.Message) bool { return reflect.DeepEqual(m, message) }) {
			t.Errorf("history contains message = false, want true")
		}
	}
	if got, want := len(assistants[0].ToolCalls), 1; got != want {
		t.Errorf("tool calls = %d, want %d", got, want)
	}
}

func TestRecursiveSpeedInheritance(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		mode llm.SpeedMode
	}{{"Fast", llm.Fast}, {"UltraFast", llm.UltraFast}} {
		t.Run(tc.name, func(t *testing.T) {
			mode := tc.mode
			inference := codexAgentInference("https://proxy.example", llm.CodexGPT61Sol.ModelID)
			opus := *testModel
			opus.Backend, opus.ModelID = llm.Ant, "claude-opus-5-5"
			opusInference := testInference(&opus, "system")
			root := mustNew(t, &Params{
				SessionID: "session",
				Settings:  &store.Runtime{Inference: *inference},
				Catalog:   llm.NewFrozenCatalog(map[string]llm.Caps{llm.CodexGPT61Sol.ModelID: {}, laneModel().ModelID: {}, opus.ModelID: {}}),
				Persister: &recordingPersister{},
			})
			if result := requestSpeedMode(t, root, mode, true); result.Err != nil {
				t.Fatalf("toggle: %v", result.Err)
			}
			parent := root
			for _, settings := range []*store.InferenceSettings{opusInference, laneInference("intermediate"), inference} {
				request := &invocationRequest{response: make(chan turnInput, 1)}
				if err := parent.Ask(t.Context(), request); err != nil {
					t.Fatalf("invocation: %v", err)
				}
				input := <-request.response
				params := parent.childParams(childParamsInput{
					baseline:           &store.DispatchBaseline{Inference: *settings},
					recursiveSpeedMode: input.recursiveSpeedMode,
					sessionID:          "session",
				})
				params.Persister = &recordingPersister{}
				child := mustNew(t, params)
				statusRequest := &RuntimeStatusRequest{Response: make(chan RuntimeStatus, 1)}
				if err := child.Ask(t.Context(), statusRequest); err != nil {
					t.Fatalf("status: %v", err)
				}
				status := <-statusRequest.Response
				wantMode := mode
				wantRecursive := settings.Model.SupportsSpeedMode(mode)
				if !wantRecursive {
					wantMode = llm.Standard
				}
				if got, want := status.SpeedMode, wantMode; got != want {
					t.Errorf("status mode got %v, want %v", got, want)
				}
				if got, want := status.SpeedRecursive, wantRecursive; got != want {
					t.Errorf("status scope got %t, want %t", got, want)
				}
				request = &invocationRequest{response: make(chan turnInput, 1)}
				if err := child.Ask(t.Context(), request); err != nil {
					t.Fatalf("child invocation: %v", err)
				}
				input = <-request.response
				if got, want := input.speedMode, wantMode; got != want {
					t.Errorf("request mode got %v, want %v", got, want)
				}
				if got, want := input.recursiveSpeedMode, mode; got != want {
					t.Errorf("descendant preference got %v, want %v", got, want)
				}
				parent = child
			}
		})
	}
}

func TestCodexWebSocketTurnState(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		states   []string
		upgrades int
	)
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.Error(w, "websocket only", http.StatusMethodNotAllowed)
			return
		}
		mu.Lock()
		upgrades++
		mu.Unlock()
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer conn.CloseNow()
		for {
			_, data, err := conn.Read(r.Context())
			if err != nil {
				return
			}
			var create struct {
				ClientMetadata map[string]string `json:"client_metadata"`
				Input          []struct {
					Type string `json:"type"`
				} `json:"input"`
			}
			if err := json.Unmarshal(data, &create); err != nil {
				t.Errorf("decode response.create: %v", err)
				return
			}
			mu.Lock()
			states = append(states, create.ClientMetadata[codex.TurnStateHeader])
			call := len(states)
			mu.Unlock()
			events := []string{
				fmt.Sprintf(`{"type":"response.metadata","headers":{"x-codex-turn-state":"ts-%d"}}`, call),
				`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc","call_id":"call","name":"echo","arguments":"{}"}}`,
			}
			if create.Input[len(create.Input)-1].Type == "function_call_output" {
				events[1] = `{"type":"response.output_item.done","output_index":0,"item":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}}`
			}
			events = append(events, fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_%d","status":"completed"}}`, call))
			for _, e := range events {
				if conn.Write(r.Context(), websocket.MessageText, []byte(e)) != nil {
					return
				}
			}
		}
	}))
	a := mustNew(t, &Params{
		SessionID:  "session",
		Settings:   &store.Runtime{Inference: *codexAgentInference("https://proxy.example", "unlisted-subscription-model")},
		HTTPClient: server.Client(),
		Catalog:    llm.NewFrozenCatalog(map[string]llm.Caps{"unlisted-subscription-model": {}}),
		Persister:  &recordingPersister{},
		Tools:      []tools.Tool{echoTool()},
	})
	for _, text := range []string{"one", "two"} {
		turn := &SubmitTurnRequest{
			Input:    []BusMessage{{Role: llm.RoleUser, Content: text}},
			Response: make(chan SubmitTurnResponse, 1),
			Done:     make(chan TurnCompletion, 1),
		}
		if err := a.Ask(t.Context(), turn); err != nil {
			t.Fatalf("Ask turn: %v", err)
		}
		if admission := <-turn.Response; admission.Err != nil {
			t.Fatalf("admit: %v", admission.Err)
		}
		if completion := <-turn.Done; completion.Err != nil {
			t.Fatalf("turn %q: %v", text, completion.Err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"", "ts-1", "", "ts-3"}; !slices.Equal(states, want) {
		t.Errorf("turn states = %q, want %q", states, want)
	}
	if upgrades != 1 {
		t.Errorf("upgrades = %d, want 1", upgrades)
	}
}

func TestResumeLiteralJournalProjection(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		text       string
		transition bool
	}{
		{name: "Baseline", text: "literal\n\n# exact rider"},
		{name: "EmptyBaseline"},
		{
			name:       "Transition",
			text:       "replacement",
			transition: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			journals, err := store.NewStore(t.TempDir())
			if err != nil {
				t.Fatalf("NewStore: %v", err)
			}
			literal := store.Runtime{Inference: *laneInference("composed launch"), PromptPolicy: store.PromptLiteral}
			literal.Inference.SystemPrompt = tt.text
			baseline := literal
			if tt.transition {
				baseline = store.Runtime{Inference: *laneInference("composed launch"), SystemProfile: "custom"}
			}
			journal, err := journals.CreateMain(testSessionID, baseline)
			if err != nil {
				t.Fatalf("CreateMain: %v", err)
			}
			if tt.transition {
				if _, err := journal.CommitRuntime(&literal, ""); err != nil {
					t.Fatalf("CommitRuntime: %v", err)
				}
			}
			check := func(journal *store.Journal, want string) {
				t.Helper()
				replay, err := journal.Replay()
				if err != nil {
					t.Fatalf("Replay: %v", err)
				}
				got, parts, err := Resume(ResumeParams{
					Replay:         replay,
					Models:         laneModels(t),
					StandingPolicy: "must not append",
				})
				if err != nil {
					t.Fatalf("Resume: %v", err)
				}
				if got, want := got.PromptPolicy, store.PromptLiteral; got != want {
					t.Errorf("policy = %q, want %q", got, want)
				}
				if got := got.Inference.SystemPrompt; got != want {
					t.Errorf("prompt = %q, want %q", got, want)
				}
				if got := parts.String(); got != want {
					t.Errorf("parts = %q, want %q", got, want)
				}
			}
			check(journal, tt.text)
			edited := literal
			edited.Inference.SystemPrompt = "editor text"
			if _, err := journal.CommitRuntime(&edited, ""); err != nil {
				t.Fatalf("CommitRuntime edit: %v", err)
			}
			current, err := journal.Replay()
			if err != nil || len(current.RewindCuts) == 0 {
				t.Fatalf("Replay = %+v, error = %v", current, err)
			}
			fork, err := journal.PublishRewind(current.RewindCuts[len(current.RewindCuts)-1], uuid.NewV7().String())
			if err != nil {
				t.Fatalf("PublishRewind: %v", err)
			}
			check(fork, "editor text")
		})
	}
}

func requestSystemProfile(t testing.TB, a *Agent, name string) SystemProfileResult {
	t.Helper()
	request := &SystemProfileRequest{Name: name, Response: make(chan SystemProfileResult, 1)}
	if err := a.Ask(t.Context(), request); err != nil {
		t.Fatalf("Ask SystemProfileRequest: %v", err)
	}
	return <-request.Response
}

func profileNoticeForTest(name string) llm.Message {
	return llm.Message{Role: llm.RoleSystem, Text: llm.YahHarness(fmt.Sprintf("System prompt profile %q is now active for subsequent replies. This announcement records a historical transition; follow the current system prompt rather than historical prompt guidance.", name))}
}

func TestSystemProfileLifecycle(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, "y", "lib", "internal", "cortex", "templates", "profiles")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	const (
		profile = "concise"
		initial = "\n# Custom guidance\n\n  Preserve spacing.  \n"
		marked  = "# Changed on disk (headless: {{.Headless}})\n"
	)
	if err := os.WriteFile(filepath.Join(dir, "default.md"), []byte("Default behavior."), 0o600); err != nil {
		t.Fatalf("write default profile: %v", err)
	}
	path := filepath.Join(dir, profile+".md")
	if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
		t.Fatalf("write profile: %v", err)
	}
	if err := cortex.LoadPrompts(home); err != nil {
		t.Fatal(err)
	}
	empty := t.TempDir()
	t.Cleanup(func() {
		if err := cortex.LoadPrompts(empty); err != nil {
			t.Error(err)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		journals, err := store.NewStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		inference := laneInference("original prompt")
		inference.Model.Personality = "original personality"
		journal, err := journals.CreateMain(testSessionID, store.Runtime{Inference: *inference})
		if err != nil {
			t.Fatalf("CreateMain: %v", err)
		}
		provider := &laneProvider{}
		running := startLaneAgent(t, Params{
			SessionID:      testSessionID,
			Settings:       &store.Runtime{Inference: *inference},
			Persister:      journal,
			Tools:          []tools.Tool{tools.TaskTool()},
			StandingPolicy: "standing policy",
			HTTPClient:     testClient(t, scriptHandler{complete: provider.respond}),
		})
		a := running.agent
		if _, err := a.Chat(t.Context(), "establish history"); err != nil {
			t.Fatalf("initial Chat: %v", err)
		}
		synctest.Wait()
		customNotice := profileNoticeForTest(profile)
		defaultNotice := profileNoticeForTest(cortex.SystemProfileDefault)
		if result := requestSystemProfile(t, a, profile); result.Err != nil || result.Status.SystemProfile != profile {
			t.Fatalf("select custom = %+v, want custom without error", result)
		}
		status := runtimeStatusForTest(t, a)
		if got, want := status.SystemProfile, profile; got != want {
			t.Errorf("custom runtime system profile = %q, want %q", got, want)
		}
		for _, want := range []string{
			"else they need.\n\n" + initial + "\n\n**Interact directly.**",
			"## the `yah` harness runtime",
			"### `tool_task`",
			"original personality\n\nstanding policy",
		} {
			if !strings.Contains(status.SystemPrompt, want) {
				t.Errorf("selected prompt = %q, want it to contain %q", status.SystemPrompt, want)
			}
		}
		synctest.Wait()
		if got, want := len(provider.Requests()), 1; got != want {
			t.Fatalf("requests after selecting custom = %d, want %d", got, want)
		}
		if _, err := a.Chat(t.Context(), "help me reason"); err != nil {
			t.Fatalf("Chat: %v", err)
		}
		requests := provider.Requests()
		if got, want := requests[1].SystemPrompt, status.SystemPrompt; got != want {
			t.Errorf("inference prompt = %q, want %q", got, want)
		}
		wantCustomMessages := []llm.Message{llm.UserMessage(a.harnessContext), llm.UserMessage("establish history"), {Role: llm.RoleAssistant, Text: "done"}, llm.UserMessage(customNotice.Text), llm.UserMessage("help me reason")}
		if got, want := requests[1].Messages, wantCustomMessages; !reflect.DeepEqual(got, want) {
			t.Errorf("custom request messages = %#v, want %#v", got, want)
		}
		synctest.Wait()
		forkID, err := a.Fork(t.Context())
		if err != nil {
			t.Fatalf("Fork: %v", err)
		}
		if result := requestSystemProfile(t, a, cortex.SystemProfileDefault); result.Err != nil || result.Status.SystemProfile != cortex.SystemProfileDefault {
			t.Fatalf("select default = %+v, want default without error", result)
		}
		if got := runtimeStatusForTest(t, a); got.SystemProfile != cortex.SystemProfileDefault || !strings.Contains(got.SystemPrompt, "Default behavior.") || strings.Contains(got.SystemPrompt, initial) {
			t.Errorf("runtime after selecting default = (%q, %q), want %q with default rather than custom guidance", got.SystemProfile, got.SystemPrompt, cortex.SystemProfileDefault)
		}
		synctest.Wait()
		if got, want := len(provider.Requests()), 2; got != want {
			t.Fatalf("requests after selecting default = %d, want %d", got, want)
		}
		if _, err := a.Chat(t.Context(), "answer normally"); err != nil {
			t.Fatalf("default Chat: %v", err)
		}
		requests = provider.Requests()
		if got, want := requests[2].SystemPrompt, runtimeStatusForTest(t, a).SystemPrompt; got != want {
			t.Errorf("default request prompt = %q, want %q", got, want)
		}
		wantDefaultMessages := append(slices.Clone(wantCustomMessages), llm.Message{Role: llm.RoleAssistant, Text: "done"}, llm.UserMessage(defaultNotice.Text), llm.UserMessage("answer normally"))
		if got, want := requests[2].Messages, wantDefaultMessages; !reflect.DeepEqual(got, want) {
			t.Errorf("default request messages = %#v, want %#v", got, want)
		}
		running.stop(t, false)
		check := func(id, name, policy string, notices ...llm.Message) *store.Runtime {
			t.Helper()
			journal, err := journals.OpenMain(id)
			if err != nil {
				t.Fatalf("OpenMain: %v", err)
			}
			replay, err := journal.Replay()
			if err != nil {
				t.Fatalf("Replay: %v", err)
			}
			var announcements []llm.Message
			for _, message := range replay.Messages {
				if message.Role == llm.RoleSystem {
					announcements = append(announcements, message.Message)
				}
			}
			if got, want := announcements, notices; !reflect.DeepEqual(got, want) {
				t.Errorf("replayed announcements = %#v, want %#v", got, want)
			}
			baseline, parts, err := Resume(ResumeParams{
				Replay:         replay,
				Models:         laneModels(t),
				StandingPolicy: policy,
			})
			if err != nil {
				t.Fatalf("Resume: %v", err)
			}
			if got, want := baseline.SystemProfile, name; got != want {
				t.Errorf("resumed system profile = %q, want %q", got, want)
			}
			if got, want := parts.String(), baseline.Inference.SystemPrompt; got != want {
				t.Errorf("resumed parts = %q, want %q", got, want)
			}
			if name != profile && !strings.Contains(baseline.Inference.SystemPrompt, "Default behavior.") {
				t.Errorf("resumed prompt = %q, want default guidance", baseline.Inference.SystemPrompt)
			}
			restored, err := New(t.Context(), &Params{
				SessionID: id,
				Settings:  baseline,
				Catalog:   stubCatalog(),
			})
			if err != nil {
				t.Fatalf("New resumed agent: %v", err)
			}
			if name == "" {
				name = cortex.SystemProfileDefault
			}
			if got, want := restored.InitialRuntimeStatus().SystemProfile, name; got != want {
				t.Errorf("initial resumed system profile = %q, want %q", got, want)
			}
			return baseline
		}
		if err := os.WriteFile(path, []byte(marked), 0o600); err != nil {
			t.Fatalf("update profile: %v", err)
		}
		check(testSessionID, cortex.SystemProfileDefault, "current policy", customNotice, defaultNotice)
		forkNotice := llm.Message{Role: llm.RoleSystem, Text: llm.YahHarness("This session is a fork. Conversation and dispatch journals were copied, but live operations and the contents of caller directories were not. Tools are rebuilt on resume. Explicitly resuming a hosted child uses its recorded directory on this host.")}
		forkBaseline := check(forkID, profile, "must not replace captured policy", customNotice, forkNotice)
		if got, want := forkBaseline.Inference.SystemPrompt, status.SystemPrompt; got != want {
			t.Errorf("fork prompt = %q, want captured %q", got, want)
		}
		for _, cut := range []uint64{3, 4} {
			rewound, err := journal.PublishRewind(cut, uuid.NewV7().String())
			if err != nil {
				t.Fatalf("PublishRewind(%d): %v", cut, err)
			}
			var (
				name    string
				notices []llm.Message
			)
			if cut == 4 {
				name = profile
				notices = []llm.Message{customNotice}
			}
			baseline := check(rewound.Session(), name, "current policy", notices...)
			if got, want := strings.HasSuffix(baseline.Inference.SystemPrompt, "original personality\n\ncurrent policy"), true; got != want {
				t.Errorf("rewound prompt = %q, want current policy after personality", baseline.Inference.SystemPrompt)
			}
			if cut == 4 && !strings.Contains(baseline.Inference.SystemPrompt, initial) {
				t.Errorf("rewound custom prompt = %q, want it to contain current profile %q", baseline.Inference.SystemPrompt, initial)
			}
		}
		forkJournal, err := journals.OpenMain(forkID)
		if err != nil {
			t.Fatalf("OpenMain fork: %v", err)
		}
		resumed := startLaneAgent(t, Params{
			SessionID:      forkID,
			Settings:       forkBaseline,
			Persister:      forkJournal,
			StandingPolicy: "rebuilt policy",
		}).agent
		response := make(chan error, 1)
		if err := resumed.Ask(t.Context(), &ModelSwapRequest{Model: llm.ORDeepSeekV4Pro0813, Response: response}); err != nil {
			t.Fatalf("Ask ModelSwapRequest: %v", err)
		}
		if err := <-response; err != nil {
			t.Fatalf("swap model: %v", err)
		}
		swapped := runtimeStatusForTest(t, resumed)
		if got, want := swapped.SystemProfile, profile; got != want {
			t.Errorf("resumed system profile after model swap = %q, want %q", got, want)
		}
		if !strings.Contains(swapped.SystemPrompt, initial) || !strings.HasSuffix(swapped.SystemPrompt, "\n\nrebuilt policy") || strings.Contains(swapped.SystemPrompt, "original personality") {
			t.Errorf("swapped prompt = %q, want current custom guidance and rebuilt policy without previous personality", swapped.SystemPrompt)
		}
		if got, want := check(forkID, profile, "ignored for captured prompt", customNotice, forkNotice).Inference.SystemPrompt, swapped.SystemPrompt; got != want {
			t.Errorf("resumed swapped prompt = %q, want captured %q", got, want)
		}
		edited := swapped.SystemPrompt + "\neditor addition"
		edit := &SystemPromptRequest{Prompt: edited, Response: make(chan error, 1)}
		if err := resumed.Ask(t.Context(), edit); err != nil {
			t.Fatalf("Ask SystemPromptRequest: %v", err)
		}
		if err := <-edit.Response; err != nil {
			t.Fatalf("edit prompt: %v", err)
		}
		if got, want := check(forkID, profile, "ignored for captured prompt", customNotice, forkNotice).Inference.SystemPrompt, edited; got != want {
			t.Errorf("edited fork prompt = %q, want %q", got, want)
		}
		if result := requestSystemProfile(t, resumed, profile); result.Err != nil || result.Status.SystemProfile != profile {
			t.Fatalf("reselect custom = %+v, want %q without error", result, profile)
		}
		reselected := runtimeStatusForTest(t, resumed)
		if !strings.Contains(reselected.SystemPrompt, initial) || strings.Contains(reselected.SystemPrompt, "editor addition") {
			t.Errorf("reselected prompt = %q, want current custom guidance %q without editor addition", reselected.SystemPrompt, initial)
		}
		synctest.Wait()
		beforeHistory := slices.Clone(resumed.history)
		beforeJournal, err := os.ReadFile(forkJournal.Path())
		if err != nil {
			t.Fatalf("Raw fork journal: %v", err)
		}
		if result := requestSystemProfile(t, resumed, profile); result.Err != nil || result.Status.SystemProfile != profile {
			t.Fatalf("reselect unchanged custom = %+v, want %q without error", result, profile)
		}
		if result := requestSystemProfile(t, resumed, "missing"); !errors.Is(result.Err, cortex.ErrUnknownSystemProfile) || result.Status.SystemProfile != profile {
			t.Errorf("missing profile result = %+v, want current %q and %v", result, profile, cortex.ErrUnknownSystemProfile)
		}
		if got := runtimeStatusForTest(t, resumed); got.SystemPrompt != reselected.SystemPrompt || got.SystemProfile != profile {
			t.Errorf("prompt and profile after failed reload = (%q, %q), want (%q, %q)", got.SystemPrompt, got.SystemProfile, reselected.SystemPrompt, profile)
		}
		synctest.Wait()
		if got := resumed.history; !reflect.DeepEqual(got, beforeHistory) {
			t.Errorf("history after unchanged and failed selections = %#v, want %#v", got, beforeHistory)
		}
		afterJournal, err := os.ReadFile(forkJournal.Path())
		if err != nil {
			t.Fatalf("Raw fork journal: %v", err)
		}
		if !slices.Equal(afterJournal, beforeJournal) {
			t.Errorf("journal changed after unchanged and failed selections: got %d bytes, want %d", len(afterJournal), len(beforeJournal))
		}
		if result := requestSystemProfile(t, resumed, cortex.SystemProfileDefault); result.Err != nil || result.Status.SystemProfile != cortex.SystemProfileDefault {
			t.Fatalf("fork select default = %+v, want default without error", result)
		}
		check(forkID, cortex.SystemProfileDefault, "ignored for captured prompt", customNotice, forkNotice, customNotice, defaultNotice)
	})
}

func TestSystemProfileNoticeWithoutPersister(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		provider := &laneProvider{}
		a := startLaneAgent(t, Params{
			InitialHistory: []llm.Message{llm.UserMessage("prior question"), {Role: llm.RoleAssistant, Text: "prior answer"}},
			HTTPClient:     testClient(t, scriptHandler{complete: provider.respond}),
		}).agent
		if result := requestSystemProfile(t, a, "socratic"); result.Err != nil || result.Status.SystemProfile != "socratic" {
			t.Fatalf("select socratic = %+v, want socratic without error", result)
		}
		if _, err := a.Chat(t.Context(), "continue"); err != nil {
			t.Fatalf("Chat after selecting profile: %v", err)
		}
		requests := provider.Requests()
		if got, want := len(requests), 1; got != want {
			t.Fatalf("request count = %d, want %d", got, want)
		}
		if got := requests[0].SystemPrompt; !strings.Contains(got, "**Socratic mode.**") {
			t.Errorf("request prompt = %q, want Socratic guidance", got)
		}
		wantMessages := []llm.Message{
			llm.UserMessage(a.harnessContext),
			llm.UserMessage("prior question"),
			{Role: llm.RoleAssistant, Text: "prior answer"},
			llm.UserMessage(profileNoticeForTest("socratic").Text),
			llm.UserMessage("continue"),
		}
		if got, want := requests[0].Messages, wantMessages; !reflect.DeepEqual(got, want) {
			t.Errorf("request messages = %#v, want %#v", got, want)
		}
	})
}

func TestSystemProfileRejection(t *testing.T) {
	t.Parallel()
	t.Run("Busy", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			provider := &drainGateProvider{started: make(chan struct{}), release: make(chan struct{})}
			persister := &recordingPersister{}
			a := newTestAgent(t, scriptHandler{complete: provider.respond}, nil, persister)
			done := make(chan error, 1)
			ctx, cancel := context.WithCancel(t.Context())
			defer func() { cancel(); <-done }()
			go func() {
				defer close(done)
				_, err := a.Chat(ctx, "complete")
				done <- err
			}()
			<-provider.started
			assertSystemProfileRejection(t, a, ErrAdmissionBusy)
			close(provider.release)
			if err := <-done; err != nil {
				t.Fatalf("Chat: %v", err)
			}
			synctest.Wait()
			depositTestMessage(t, a, BusMessage{Content: "pending"})
			assertSystemProfileRejection(t, a, ErrAdmissionBusy)
			if got, want := len(persister.runtimes), 0; got != want {
				t.Errorf("prompt records after rejected selections = %d, want %d", got, want)
			}
		})
	})
	for _, tt := range []struct {
		name   string
		params Params
		err    error
	}{
		{
			name:   "Literal",
			params: Params{Settings: &store.Runtime{Inference: *laneInference(""), PromptPolicy: store.PromptLiteral}},
			err:    ErrSystemProfileLiteral,
		},
		{
			name:   "Render",
			params: Params{Tools: []tools.Tool{&testTool{Name: "unknown"}}},
			err:    cortex.ErrUnknownToolTemplate,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				persister := &recordingPersister{}
				tt.params.Persister = persister
				a := startLaneAgent(t, tt.params).agent
				assertSystemProfileRejection(t, a, tt.err)
				if got, want := len(persister.runtimes), 0; got != want {
					t.Errorf("prompt records after rejected selection = %d, want %d", got, want)
				}
			})
		})
	}
}

func assertSystemProfileRejection(t *testing.T, a *Agent, wantErr error) {
	t.Helper()
	before := runtimeStatusForTest(t, a)
	synctest.Wait()
	beforeHistory := slices.Clone(a.history)
	result := requestSystemProfile(t, a, "socratic")
	if got, want := result.Status.SystemProfile, cortex.SystemProfileDefault; got != want {
		t.Errorf("rejected selection profile = %q, want %q", got, want)
	}
	if !errors.Is(result.Err, wantErr) {
		t.Errorf("selection error = %v, want %v", result.Err, wantErr)
	}
	if got, want := runtimeStatusForTest(t, a), before; got.SystemProfile != want.SystemProfile || got.SystemPrompt != want.SystemPrompt {
		t.Errorf("remaining profile and prompt = (%q, %q), want (%q, %q)", got.SystemProfile, got.SystemPrompt, want.SystemProfile, want.SystemPrompt)
	}
	synctest.Wait()
	if got, want := a.history, beforeHistory; !reflect.DeepEqual(got, want) {
		t.Errorf("history after rejected selection = %#v, want %#v", got, want)
	}
}

func TestSystemProfileJournalFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a := startLaneAgent(t, Params{Persister: &recordingPersister{fail: true}}).agent
		assertSystemProfileRejection(t, a, errTestDiskFull)
	})
}

func TestAgentRuntimeDirectories(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		directories := []string{"/runtime/harness", "/runtime/selector"}
		var (
			agents    []*Agent
			providers []*laneProvider
		)
		for _, directory := range directories {
			provider := &laneProvider{}
			a := startLaneAgent(t, Params{
				SessionID:  testSessionID,
				Runtime:    directory,
				HTTPClient: testClient(t, scriptHandler{complete: provider.respond}),
			}).agent
			child := a.childParams(childParamsInput{baseline: &store.DispatchBaseline{}, sessionID: testSessionID})
			if got, want := child.Runtime, directory; got != want {
				t.Errorf("subagent runtime directory = %q, want %q", got, want)
			}
			agents = append(agents, a)
			providers = append(providers, provider)
		}
		done := make(chan error, len(agents))
		for _, a := range agents {
			go func() {
				if _, err := a.Complete(t.Context(), []llm.Message{llm.UserMessage("direct")}); err != nil {
					done <- err
					return
				}
				_, err := a.Chat(t.Context(), "turn")
				done <- err
			}()
		}
		for range agents {
			if err := <-done; err != nil {
				t.Fatalf("inference: %v", err)
			}
		}
		for i, provider := range providers {
			requests := provider.Requests()
			if got, want := len(requests), 2; got != want {
				t.Fatalf("Agent %d requests = %d, want %d", i, got, want)
			}
			for _, request := range requests {
				context := request.Messages[0].Text
				if got, want := strings.Contains(context, "Your session directory is `"+directories[i]+"`"), true; got != want {
					t.Errorf("Agent %d runtime directory present = %t, want %t: %q", i, got, want, context)
				}
				if got, want := strings.Contains(context, directories[1-i]), false; got != want {
					t.Errorf("Agent %d other runtime present = %t, want %t", i, got, want)
				}
			}
		}
	})
}

func TestToolDisplaysIncludeComposedYield(t *testing.T) {
	params := testParams
	params.Catalog = stubCatalog()
	params.Tools = []tools.Tool{tools.TaskTool()}
	a, err := New(t.Context(), &params)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got, want := a.ToolDisplays()[yieldName].Verb, "yield"; got != want {
		t.Errorf("yield verb = %q, want %q", got, want)
	}
}

func TestRegisteredToolNamesYieldRequiresWakeTool(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		configured []tools.Tool
		wantYield  bool
	}{
		{name: "Ordinary", configured: []tools.Tool{namedYieldTestTool("ordinary")}},
		{
			name:       "Task",
			configured: []tools.Tool{namedYieldTestTool(tools.TaskName)},
			wantYield:  true,
		},
		{
			name:       "Subagent",
			configured: []tools.Tool{namedYieldTestTool(subagentName)},
			wantYield:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			names, err := RegisteredToolNames(tc.configured)
			if err != nil {
				t.Fatalf("RegisteredToolNames: %v", err)
			}
			if got := slices.Contains(names, yieldName); got != tc.wantYield {
				t.Errorf("names contain %q = %t, want %t", yieldName, got, tc.wantYield)
			}
		})
	}
}

func TestRegisteredToolNames(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		configured []tools.Tool
		want       []string
	}{
		{name: "Empty"},
		{
			name:       "Sorted",
			configured: []tools.Tool{&testTool{Name: tools.WriteName}, &testTool{Name: tools.ReadName}, &testTool{Name: tools.BashName}},
			want:       []string{tools.BashName, tools.ReadName, tools.WriteName},
		},
		{
			name:       "Composed",
			configured: []tools.Tool{tools.TaskTool()},
			want:       []string{tools.TaskName, yieldName},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := RegisteredToolNames(test.configured)
			if err != nil {
				t.Fatalf("RegisteredToolNames: %v", err)
			}
			if !slices.Equal(got, test.want) {
				t.Errorf("names = %v, want %v", got, test.want)
			}
		})
	}
}

func TestRegisteredToolNamesRejectsInvalidTools(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		configured []tools.Tool
	}{
		{name: "Nil", configured: []tools.Tool{nil}},
		{name: "Duplicate", configured: []tools.Tool{tools.TaskTool(), tools.TaskTool()}},
		{name: "ComposedDuplicate", configured: []tools.Tool{tools.TaskTool(), yieldTool()}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := RegisteredToolNames(test.configured)
			if !errors.Is(err, errSubagentDuplicateTool) {
				t.Errorf("error = %v, want %v", err, errSubagentDuplicateTool)
			}
		})
	}
}
