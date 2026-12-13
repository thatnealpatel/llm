package tools

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"
	"testing"
)

func TestTaskMessageValidation(t *testing.T) {
	for _, test := range []struct {
		name    string
		input   string
		wantErr error
	}{
		{"MissingTarget", `{"op":"message","body":"hi"}`, errEmptyMessageTarget},
		{"EmptyTarget", `{"op":"message","target":"   ","body":"hi"}`, errEmptyMessageTarget},
		{"UnknownField", `{"op":"message","target":"x","body":"hi","unknown":false}`, errUnknownInputField},
		{"MissingBody", `{"op":"message","target":"x"}`, errEmptyMessageBody},
		{"EmptyBody", `{"op":"message","target":"x","body":""}`, errEmptyMessageBody},
	} {
		t.Run(test.name, func(t *testing.T) {
			called := false
			handler := func(context.Context, MessageRequest) (MessageResponse, error) {
				called = true
				return MessageResponse{Delivered: 1}, nil
			}
			result := TaskTool().Run(WithMessageHandler(t.Context(), handler), jsontext.Value(test.input))
			if !errors.Is(result.Error, test.wantErr) {
				t.Errorf("error = %v, want %v", result.Error, test.wantErr)
			}
			if called {
				t.Errorf("deliver called = %v, want false", called)
			}
		})
	}
}

func TestTaskMessageOutcomes(t *testing.T) {
	errDeadTarget := errors.New("dead target")
	for _, test := range []struct {
		name      string
		delivered int
		err       error
		wantText  string
	}{
		{"DeadTarget", 0, errDeadTarget, ""},
		{"One", 1, nil, "delivered to"},
		{"Many", 3, nil, "3 subagents"},
	} {
		t.Run(test.name, func(t *testing.T) {
			handler := func(_ context.Context, request MessageRequest) (MessageResponse, error) {
				if got, want := request.Target, "x"; got != want {
					t.Errorf("target = %q, want %q", got, want)
				}
				if got, want := request.Body, "go"; got != want {
					t.Errorf("body = %q, want %q", got, want)
				}
				return MessageResponse{Delivered: test.delivered}, test.err
			}
			result := TaskTool().Run(WithMessageHandler(t.Context(), handler), jsontext.Value(`{"op":"message","target":"x","body":"go"}`))
			if test.err != nil {
				if !errors.Is(result.Error, test.err) {
					t.Errorf("error = %v, want %v", result.Error, test.err)
				}
				return
			}
			if result.Error != nil {
				t.Fatalf("got error %v, want nil", result.Error)
			}
			if !strings.Contains(strings.ToLower(result.Output), test.wantText) {
				t.Errorf("output = %q, want it to contain %q", result.Output, test.wantText)
			}
		})
	}
}

func TestTaskMessageReportsPartialDelivery(t *testing.T) {
	errStopped := errors.New("second recipient stopped")
	handler := func(context.Context, MessageRequest) (MessageResponse, error) {
		return MessageResponse{Delivered: 1}, errStopped
	}
	result := TaskTool().Run(WithMessageHandler(t.Context(), handler), jsontext.Value(`{"op":"message","target":"x","body":"go"}`))
	if !errors.Is(result.Error, errStopped) || !errors.Is(result.Error, errPartialDelivery) {
		t.Errorf("error = %v, want partial delivery wrapping %v", result.Error, errStopped)
	}
}

func TestTaskMessageRoutesReservedTargets(t *testing.T) {
	errDenied := errors.New("role denied")
	for _, test := range []struct {
		target string
		output string
		err    error
	}{
		{target: "parent", output: "parent accepted"},
		{target: "yah:feedback", output: "Agent feedback durably recorded."},
		{target: "yah:feedback", err: errDenied},
	} {
		t.Run(test.target, func(t *testing.T) {
			calls := 0
			ctx := WithTaskHandler(t.Context(), func(context.Context, TaskRequest) TaskResponse {
				t.Fatal("message routed to task handler")
				return TaskResponse{}
			})
			ctx = WithMessageHandler(ctx, func(_ context.Context, request MessageRequest) (MessageResponse, error) {
				calls++
				if got, want := request.Target, test.target; got != want {
					t.Errorf("target = %q, want %q", got, want)
				}
				if got, want := request.Body, "report\nwith details"; got != want {
					t.Errorf("body = %q, want %q", got, want)
				}
				return MessageResponse{Output: test.output}, test.err
			})
			input, err := json.Marshal(map[string]string{"op": "message", "target": test.target, "body": "report\nwith details"})
			if err != nil {
				t.Fatalf("marshal input: %v", err)
			}
			result := TaskTool().Run(ctx, input)
			if got, want := calls, 1; got != want {
				t.Errorf("handler calls = %d, want %d", got, want)
			}
			if !errors.Is(result.Error, test.err) {
				t.Errorf("error = %v, want %v", result.Error, test.err)
			}
			if got, want := result.Output, test.output; got != want {
				t.Errorf("output = %q, want %q", got, want)
			}
		})
	}
}
