package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/synctest"

	"patel.codes/llm/internal/debug"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

func steeringBlock(source, header, body string) string {
	return llm.YahHarness(header) + "\n\n" + llm.YahExternal(source, body)
}

func TestMessageToolInvocationSteersTarget(t *testing.T) {
	t.Parallel()
	messageTool := tools.TaskTool()
	call := llm.ToolCall{
		ID:    "message",
		Name:  messageTool.Definition().Name,
		Input: jsontext.Value(`{"op":"message","target":"worker","body":"focus on the failing test"}`),
	}
	provider := &fakeProvider{responses: []*llm.Response{
		{ToolCalls: []llm.ToolCall{call}, Message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}}},
		textResp("sent"),
	}}
	owner := newTestAgent(t, scriptHandler{complete: provider.respond}, []tools.Tool{messageTool})
	target := admitMessageChild(t, owner, "worker-id", "worker")
	defer target.close(t)
	target.provider.responses = []*llm.Response{textResp("acknowledged")}

	if _, err := owner.Chat(t.Context(), "steer the worker"); err != nil {
		t.Fatalf("Chat: %v", err)
	}
	var found, failed bool
	for _, request := range provider.requests {
		for _, message := range request.Messages {
			if message.Role == llm.RoleTool && message.ToolID == call.ID {
				found, failed = true, message.IsError
			}
		}
	}
	if got, want := found, true; got != want {
		t.Errorf("message tool result found = %t, want %t", got, want)
	}
	if got, want := failed, false; got != want {
		t.Errorf("message tool result failed = %t, want %t", got, want)
	}

	if _, err := target.agent.submitAndWait(t.Context(), nil); err != nil {
		t.Fatalf("target submitAndWait: %v", err)
	}
	if got, want := slices.ContainsFunc(target.provider.requests[0].Messages, func(message llm.Message) bool {
		return message.Role == llm.RoleUser && message.Text == steeringBlock("main", "Steering message from parent (main agent):", "focus on the failing test")
	}), true; got != want {
		t.Errorf("target provider received steering = %t, want %t", got, want)
	}
}

func TestDeliverSteeringClosedTarget(t *testing.T) {
	t.Parallel()
	a := newTestAgent(t, scriptHandler{complete: (&fakeProvider{}).respond}, nil)
	shutdownTestAgent(t, a)

	if _, err := deliverSteering(t.Context(), []*Agent{a}, BusMessage{Content: "blocked"}); !errors.Is(err, ErrClosed) {
		t.Errorf("deliverSteering error = %v, want %v", err, ErrClosed)
	}
}

func TestMessageDeadAndParentTargets(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		parentProvider := &fakeProvider{responses: []*llm.Response{textResp("acknowledged")}}
		parent := newTestAgent(t, scriptHandler{complete: parentProvider.respond}, nil)
		childParams := testParams
		childParams.Parent = parent
		childParams.ID = "auth-id"
		childParams.Models = testModels(t)
		childParams.Slug = "auth"
		childParams.HTTPClient = testClient(t, scriptHandler{complete: (&fakeProvider{}).respond})
		child := mustNew(t, &childParams)

		if got, err := parent.askMessage(t.Context(), "ghost", "are you there?"); !errors.Is(err, errSubagentUnavailable) || got != 0 {
			t.Errorf("ghost delivery = (%d, %v), want (0, %v)", got, err, errSubagentUnavailable)
		}
		orphan := newTestAgent(t, scriptHandler{complete: (&fakeProvider{}).respond}, nil)
		if got, err := orphan.askMessage(t.Context(), tools.MessageParentTarget, "are you there?"); !errors.Is(err, errSubagentUnavailable) || got != 0 {
			t.Errorf("orphan parent delivery = (%d, %v), want (0, %v)", got, err, errSubagentUnavailable)
		}

		if got, err := child.askMessage(t.Context(), tools.MessageParentTarget, "I am stuck on the auth flow"); err != nil {
			t.Fatalf("deliver to parent: %v", err)
		} else if want := 1; got != want {
			t.Errorf("delivered = %d, want %d", got, want)
		}
		if got := pendingInputForTest(t, parent); got.Count != 1 || !slices.Equal(got.SenderSlugs, []string{"auth"}) {
			t.Errorf("pending input after delivery = %+v, want one message from auth", got)
		}
		if _, err := parent.submitAndWait(t.Context(), nil); err != nil {
			t.Fatalf("parent submitAndWait: %v", err)
		}
		if got := pendingInputForTest(t, parent); got.Count != 0 || len(got.SenderSlugs) != 0 {
			t.Errorf("pending input after turn = %+v, want none", got)
		}
		synctest.Wait()
		var texts []string
		for _, message := range parent.history {
			if message.Role == llm.RoleSystem {
				texts = append(texts, message.Text)
			}
		}
		if got, want := texts, []string{steeringBlock("agent:auth-id", "Steering message from child \"auth\" (agent auth-id):", "I am stuck on the auth flow")}; !slices.Equal(got, want) {
			t.Errorf("parent system history = %q, want %q", got, want)
		}
	})
}

type messageChild struct {
	agent    *Agent
	parent   *Agent
	provider *fakeProvider
	id       string
	done     chan error
}

func admitMessageChild(t *testing.T, parent *Agent, id, slug string) *messageChild {
	t.Helper()
	provider := &fakeProvider{}
	child, err := New(t.Context(), &Params{
		SessionID:  testSessionID,
		Settings:   &store.Runtime{Inference: *testInference(testModel, "child")},
		Models:     testModels(t),
		Catalog:    stubCatalog(),
		Tools:      []tools.Tool{tools.TaskTool()},
		ID:         id,
		Slug:       slug,
		Parent:     parent,
		HTTPClient: testClient(t, &fixtureRouter{primary: scriptHandler{complete: provider.respond}}),
	})
	if err != nil {
		t.Fatalf("new child %q: %v", id, err)
	}
	running := &messageChild{
		agent:    child,
		parent:   parent,
		provider: provider,
		id:       id,
		done:     make(chan error, 1),
	}
	admission := &childAdmission{
		id: id, child: child, response: make(chan error, 1),
		start: func(ctx context.Context) { running.done <- child.Run(ctx) },
	}
	if err := parent.Ask(t.Context(), admission); err != nil {
		t.Fatalf("admit child %q: %v", id, err)
	}
	if err := <-admission.response; err != nil {
		t.Fatalf("admit child %q: %v", id, err)
	}
	return running
}

func (c *messageChild) close(t *testing.T) {
	t.Helper()
	requestCanceling(context.WithoutCancel(t.Context()), c.agent, ErrClosed)
	if err := c.agent.drain(context.WithoutCancel(t.Context())); err != nil {
		t.Errorf("drain child %q: %v", c.id, err)
	}
	if err := <-c.done; err != nil {
		t.Errorf("run child %q: %v", c.id, err)
	}
	request := childFinished{id: c.id, message: BusMessage{Content: c.id + " finished"}}
	if err := c.parent.Ask(context.WithoutCancel(t.Context()), request); err != nil {
		t.Errorf("finish child %q: %v", c.id, err)
	}
}

func busPendingForTest(t *testing.T, a *Agent) int {
	t.Helper()
	return pendingInputForTest(t, a).Count
}

func pendingInputForTest(t *testing.T, a *Agent) PendingInput {
	t.Helper()
	request := &PendingInputRequest{Response: make(chan PendingInput, 1)}
	if err := a.Ask(t.Context(), request); err != nil {
		t.Fatalf("PendingInputRequest: %v", err)
	}
	return <-request.Response
}

func TestMessageRoutesOnlyToMatchingDirectChildren(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		owner := newTestAgent(t, scriptHandler{complete: (&fakeProvider{}).respond}, nil)
		stranger := newTestAgent(t, scriptHandler{complete: (&fakeProvider{}).respond}, nil)
		first := admitMessageChild(t, owner, "first-id", "dup")
		defer first.close(t)
		second := admitMessageChild(t, owner, "second-id", "dup")
		defer second.close(t)

		if got, err := stranger.askMessage(t.Context(), "dup", "leak it up"); !errors.Is(err, errSubagentUnavailable) || got != 0 {
			t.Errorf("stranger delivery = (%d, %v), want (0, %v)", got, err, errSubagentUnavailable)
		}
		if got, want := busPendingForTest(t, first.agent), 0; got != want {
			t.Errorf("first pending after foreign delivery = %d, want %d", got, want)
		}
		if got, want := busPendingForTest(t, second.agent), 0; got != want {
			t.Errorf("second pending after foreign delivery = %d, want %d", got, want)
		}

		if got, err := owner.askMessage(t.Context(), "dup", "both of you, stop"); err != nil {
			t.Fatalf("deliver to matching children: %v", err)
		} else if want := 2; got != want {
			t.Errorf("delivered = %d, want %d", got, want)
		}
		if got, want := receiveTestMessage(t, first.agent), (BusMessage{Role: llm.RoleSystem, Content: steeringBlock("main", "Steering message from parent (main agent):", "both of you, stop")}); got != want {
			t.Errorf("first message = %#v, want %#v", got, want)
		}
		if got, want := receiveTestMessage(t, second.agent), (BusMessage{Role: llm.RoleSystem, Content: steeringBlock("main", "Steering message from parent (main agent):", "both of you, stop")}); got != want {
			t.Errorf("second message = %#v, want %#v", got, want)
		}
	})
}

func TestMessageChildReportsBatchWithSenderIdentity(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		main := newTestAgent(t, scriptHandler{complete: (&fakeProvider{}).respond}, nil)
		parent := admitMessageChild(t, main, "coordinator-id", "coordinator")
		defer parent.close(t)
		first := admitMessageChild(t, parent.agent, "first-id", "worker")
		defer first.close(t)
		second := admitMessageChild(t, parent.agent, "second-id", "worker")
		defer second.close(t)
		parent.provider.responses = []*llm.Response{textResp("reports received")}
		first.provider.responses = []*llm.Response{textResp("steering received")}

		firstExecutor := newToolExecutor(first.agent, first.agent.newTurnInput())
		_, firstResult, _ := firstExecutor.runTool(t.Context(), toolRequest{Tool: tools.TaskName, Input: jsontext.Value(`{"op":"message","target":"parent","body":"first report\nwith details"}`)})
		if firstResult.Error != nil {
			t.Fatalf("first report: %v", firstResult.Error)
		}
		secondExecutor := newToolExecutor(second.agent, second.agent.newTurnInput())
		_, secondResult, _ := secondExecutor.runTool(t.Context(), toolRequest{Tool: tools.TaskName, Input: jsontext.Value(`{"op":"message","target":"parent","body":"second report"}`)})
		if secondResult.Error != nil {
			t.Fatalf("second report: %v", secondResult.Error)
		}
		if got := pendingInputForTest(t, parent.agent); got.Count != 2 || !slices.Equal(got.SenderSlugs, []string{"worker"}) {
			t.Errorf("pending input after reports = %+v, want two messages from worker", got)
		}
		if _, err := parent.agent.submitAndWait(t.Context(), nil); err != nil {
			t.Fatalf("parent submitAndWait: %v", err)
		}
		wantBatch := steeringBlock("agent:first-id", "Steering message from child \"worker\" (agent first-id):", "first report\nwith details") + "\n\n" + steeringBlock("agent:second-id", "Steering message from child \"worker\" (agent second-id):", "second report")
		if got, want := slices.ContainsFunc(parent.provider.requests[0].Messages, func(message llm.Message) bool {
			return message.Role == llm.RoleUser && message.Text == wantBatch
		}), true; got != want {
			t.Errorf("parent provider received annotated batch = %t, want %t", got, want)
		}

		parentExecutor := newToolExecutor(parent.agent, parent.agent.newTurnInput())
		_, steeringResult, _ := parentExecutor.runTool(t.Context(), toolRequest{Tool: tools.TaskName, Input: jsontext.Value(`{"op":"message","target":"worker","body":"follow up"}`)})
		if steeringResult.Error != nil {
			t.Fatalf("nested parent steering: %v", steeringResult.Error)
		}
		if _, err := first.agent.submitAndWait(t.Context(), nil); err != nil {
			t.Fatalf("first submitAndWait: %v", err)
		}
		if got, want := slices.ContainsFunc(first.provider.requests[0].Messages, func(message llm.Message) bool {
			return message.Role == llm.RoleUser && message.Text == steeringBlock("agent:coordinator-id", "Steering message from parent \"coordinator\" (agent coordinator-id):", "follow up")
		}), true; got != want {
			t.Errorf("child provider received annotated steering = %t, want %t", got, want)
		}
	})
}

func TestMessageChildCannotSendFeedback(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		main := newTestAgent(t, scriptHandler{complete: (&fakeProvider{}).respond}, nil)
		child := admitMessageChild(t, main, "sender", "sender")
		defer child.close(t)
		executor := newToolExecutor(child.agent, child.agent.newTurnInput())
		_, result, _ := executor.runTool(t.Context(), toolRequest{
			Tool:  tools.TaskName,
			Input: jsontext.Value(`{"op":"message","target":"yah:feedback","body":"bypass parent"}`),
		})
		if !errors.Is(result.Error, errFeedbackAccess) {
			t.Errorf("feedback error = %v, want %v", result.Error, errFeedbackAccess)
		}
	})
}

func TestMessageFeedbackEndpoint(t *testing.T) {
	const body = "Selected guidance was too broad.\nUse the assignment's concrete scope."
	requests := make(chan debug.Feedback, 1)
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.Method, http.MethodPost; got != want {
			t.Errorf("request method = %q, want %q", got, want)
		}
		var feedback debug.Feedback
		if err := json.UnmarshalRead(r.Body, &feedback); err != nil {
			t.Errorf("decode feedback: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests <- feedback
		w.WriteHeader(http.StatusAccepted)
	}))
	main := mustNewConfigured(t, &Params{
		Settings:    &store.Runtime{Inference: *laneInference("main")},
		SessionID:   testSessionID,
		HTTPClient:  server.Client(),
		FeedbackURL: server.URL + "/feedback",
	}, nil, nil)
	result, err := main.handleMessage(t.Context(), tools.MessageRequest{Target: "yah:feedback", Body: body})
	if err != nil || result.Output == "" {
		t.Fatalf("feedback result = (%+v, %v), want acknowledgement", result, err)
	}
	if got, want := <-requests, (debug.Feedback{SessionID: testSessionID, Feedback: body}); got != want {
		t.Errorf("recorded feedback = %+v, want %+v", got, want)
	}
}
