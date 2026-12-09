package agent

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/tools"
)

func TestTrackerRingWraps(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tr := newTracker(4)
		for i := range 10 {
			tr.Record(float64(i))
		}
		s, ok := tr.Last()
		if !ok {
			t.Fatalf("Last returned %v, want %v", ok, true)
		}
		if got, want := s.V, 9.0; got != want {
			t.Errorf("last = %v, want %v", got, want)
		}
		if got, want := s.T, time.Now(); !got.Equal(want) {
			t.Errorf("last timestamp = %v, want %v", got, want)
		}
		if got, want := tr.Mean(time.Minute), 7.5; got != want {
			t.Errorf("mean = %v, want %v", got, want)
		}
	})
}

type timedTelemetryProvider struct {
	delay     time.Duration
	responses []*llm.Response
	errors    []error
	calls     int
}

func (p *timedTelemetryProvider) respond(ctx context.Context, _ *llm.Request) (*llm.Response, error) {
	select {
	case <-time.After(p.delay):
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
	response := p.responses[p.calls]
	var err error
	if len(p.errors) > p.calls {
		err = p.errors[p.calls]
	}
	p.calls++
	return response, err
}

type timedStreamingTelemetryProvider struct {
	responses []*llm.Response
	calls     int
}

func (p *timedStreamingTelemetryProvider) respond(context.Context, *llm.Request) (*llm.Response, error) {
	panic("unexpected non-streaming completion")
}

func (p *timedStreamingTelemetryProvider) streamRespond(ctx context.Context, _ *llm.Request, cb llm.StreamCallback) (*llm.Response, error) {
	response := p.responses[p.calls]
	p.calls++
	for _, delta := range []string{"", response.Text} {
		select {
		case <-time.After(time.Second):
			cb(delta)
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
	select {
	case <-time.After(time.Second):
		return response, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func submitStreamingTelemetryTurn(t *testing.T, a *Agent) {
	t.Helper()
	done := make(chan TurnCompletion, 1)
	request := &SubmitTurnRequest{
		Input:     []BusMessage{{Role: llm.RoleUser, Content: "measure"}},
		Streaming: true,
		Response:  make(chan SubmitTurnResponse, 1),
		Done:      done,
	}
	if err := a.Ask(t.Context(), request); err != nil {
		t.Fatalf("SubmitTurnRequest: %v", err)
	}
	if response := <-request.Response; response.Err != nil {
		t.Fatalf("admission error = %v, want nil", response.Err)
	}
	if completion := <-done; completion.Err != nil {
		t.Fatalf("completion error = %v, want nil", completion.Err) //yah:exempt leafatal: callers require completed turn telemetry for TokPerSec assertions
	}
}

func TestRuntimeTelemetryStatus(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		usage := llm.Usage{In: 80, Out: 20}
		call := llm.ToolCall{
			ID:    "timed",
			Name:  "timed",
			Input: jsontext.Value(`{}`),
		}
		provider := &timedTelemetryProvider{
			delay: 200 * time.Millisecond,
			responses: []*llm.Response{
				{
					ToolCalls:  []llm.ToolCall{call},
					Message:    llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}},
					StopReason: llm.StopToolUse,
					Usage:      usage,
				},
				{
					Text:       "done",
					Message:    assistantMsg("done"),
					StopReason: llm.StopEndTurn,
					Usage:      usage,
				},
				{},
			},
			errors: []error{nil, nil, llm.ErrProviderResponse},
		}
		tool := &testTool{
			Name:   "timed",
			Schema: tools.Parameters{},
			RunFunc: func(ctx context.Context, _ jsontext.Value) tools.Result {
				select {
				case <-time.After(300 * time.Millisecond):
					return tools.Result{Output: "done"}
				case <-ctx.Done():
					return tools.Result{Error: context.Cause(ctx)}
				}
			},
		}
		a := newTestAgent(t, scriptHandler{complete: provider.respond}, []tools.Tool{tool})
		defer shutdownTestAgent(t, a)

		if _, err := a.Chat(t.Context(), "measure"); err != nil {
			t.Fatalf("Chat: %v", err)
		}
		status := runtimeStatusForTest(t, a)
		if got, want := a.telemetry.inferTime, 400*time.Millisecond; got != want {
			t.Errorf("InferTime = %v, want %v", got, want)
		}
		if got, want := a.telemetry.toolTime, 300*time.Millisecond; got != want {
			t.Errorf("ToolTime = %v, want %v", got, want)
		}
		if got, want := a.telemetry.toolCalls, 1; got != want {
			t.Errorf("ToolCalls = %d, want %d", got, want)
		}
		if got, want := status.ContextFill, float64(usage.In)/float64(status.Model.ContextWindow-status.Model.MaxOutputTokens); got != want {
			t.Errorf("ContextFill = %v, want %v", got, want)
		}
		if _, err := a.Chat(t.Context(), "rejected without reported input"); !errors.Is(err, llm.ErrProviderResponse) {
			t.Errorf("Chat error = %v, want %v", err, llm.ErrProviderResponse)
		}
		if got, want := runtimeStatusForTest(t, a).ContextFill, status.ContextFill; got != want {
			t.Errorf("ContextFill after failed completion = %v, want %v", got, want)
		}
	})
}

func TestRuntimeTelemetryCompleteDecodeRateFallback(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		response := &llm.Response{Usage: llm.Usage{Out: 20}}
		provider := &timedTelemetryProvider{
			delay:     4 * time.Second,
			responses: []*llm.Response{response},
		}
		a := newTestAgent(t, scriptHandler{complete: provider.respond}, nil)
		defer shutdownTestAgent(t, a)

		if _, err := a.Complete(t.Context(), nil); err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if got, want := runtimeStatusForTest(t, a).TokPerSec, 5.0; got != want {
			t.Errorf("TokPerSec = %v, want %v", got, want)
		}
	})
}

func TestRuntimeTelemetryFailedCompleteDoesNotRecordRate(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		response := &llm.Response{Usage: llm.Usage{Out: 20}}
		provider := &timedTelemetryProvider{
			delay:     4 * time.Second,
			responses: []*llm.Response{response},
			errors:    []error{llm.ErrProviderResponse},
		}
		a := newTestAgent(t, scriptHandler{complete: provider.respond}, nil)
		defer shutdownTestAgent(t, a)

		if got, err := a.Complete(t.Context(), nil); got == nil || got.Usage.Out != response.Usage.Out || !errors.Is(err, llm.ErrProviderResponse) {
			t.Errorf("Complete = (%p, %v), want (%p, %v)", got, err, response, llm.ErrProviderResponse)
		}
		if got, want := runtimeStatusForTest(t, a).TokPerSec, 0.0; got != want {
			t.Errorf("TokPerSec = %v, want %v", got, want)
		}
	})
}

func TestRuntimeTelemetryDecodeRateFallback(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		reasoning string
		usage     llm.Usage
		want      float64
	}{
		{
			name:  "visible output uses streaming window",
			usage: llm.Usage{Out: 20},
			want:  20,
		},
		{
			name:  "reasoning tokens use full inference",
			usage: llm.Usage{Out: 20, ReasoningTokens: 10},
			want:  20.0 / 3,
		},
		{
			name:      "reasoning response uses full inference",
			reasoning: "hidden",
			usage:     llm.Usage{Out: 20},
			want:      20.0 / 3,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				response := &llm.Response{
					Text:       "done",
					Reasoning:  tt.reasoning,
					Message:    assistantMsg("done"),
					StopReason: llm.StopEndTurn,
					Usage:      tt.usage,
				}
				a := newTestAgent(t, scriptHandler{complete: (&timedStreamingTelemetryProvider{responses: []*llm.Response{response}}).respond, stream: (&timedStreamingTelemetryProvider{responses: []*llm.Response{response}}).streamRespond}, nil)
				defer shutdownTestAgent(t, a)

				submitStreamingTelemetryTurn(t, a)
				if got := runtimeStatusForTest(t, a).TokPerSec; got != tt.want {
					t.Errorf("TokPerSec = %v, want %v", got, tt.want)
				}
			})
		})
	}
}

type delayedDiagnosticPersister struct {
	recordingPersister
	delay time.Duration
}

func (p *delayedDiagnosticPersister) AppendDiagnostic(name string, data jsontext.Value) error {
	<-time.After(p.delay)
	return p.recordingPersister.AppendDiagnostic(name, data)
}

func TestRuntimeTelemetryExcludesProviderTransitionPersistence(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		call := llm.ToolCall{
			ID:    "timed",
			Name:  "timed",
			Input: jsontext.Value(`{}`),
		}
		provider := &timedStreamingTelemetryProvider{responses: []*llm.Response{
			{
				ToolCalls:  []llm.ToolCall{call},
				Message:    llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{call}},
				StopReason: llm.StopToolUse,
				Provenance: &llm.Provenance{Provider: "first"},
			},
			{
				Text:       "done",
				Message:    assistantMsg("done"),
				StopReason: llm.StopEndTurn,
				Usage:      llm.Usage{Out: 20},
				Provenance: &llm.Provenance{Provider: "second"},
			},
		}}
		tool := &testTool{Name: "timed", Schema: tools.Parameters{}, RunFunc: func(context.Context, jsontext.Value) tools.Result {
			return tools.Result{Output: "done"}
		}}
		a := newTestAgent(t, scriptHandler{complete: provider.respond, stream: provider.streamRespond}, []tools.Tool{tool}, &delayedDiagnosticPersister{delay: 5 * time.Second})
		defer shutdownTestAgent(t, a)

		submitStreamingTelemetryTurn(t, a)
		if got, want := runtimeStatusForTest(t, a).TokPerSec, 20.0; got != want {
			t.Errorf("TokPerSec = %v, want %v", got, want)
		}
	})
}
