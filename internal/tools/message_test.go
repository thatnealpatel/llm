package tools

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"strings"
	"testing"
)

func TestMessageToolShape(t *testing.T) {
	def := MessageTool().Definition()
	if got, want := def.Name, MessageName; got != want {
		t.Errorf("Name = %q, want %q", got, want)
	}
}

func TestMessageToolValidation(t *testing.T) {
	for _, test := range []struct {
		name    string
		input   string
		wantErr error
	}{
		{"BadJSON", `{`, errInvalidMessageInput},
		{"EmptyTarget", `{"target":"   ","body":"hi"}`, errEmptyMessageTarget},
		{"UnknownField", `{"target":"x","body":"hi","unknown":false}`, errInvalidMessageInput},
		{"MissingBody", `{"target":"x"}`, errInvalidMessageInput},
		{"EmptyBody", `{"target":"x","body":""}`, errEmptyMessageBody},
	} {
		t.Run(test.name, func(t *testing.T) {
			called := false
			handler := func(context.Context, MessageRequest) (MessageResponse, error) {
				called = true
				return MessageResponse{Delivered: 1}, nil
			}
			result := MessageTool().Run(WithMessageHandler(testContext(t), handler), jsontext.Value(test.input))
			if !errors.Is(result.Error, test.wantErr) {
				t.Errorf("error = %v, want %v", result.Error, test.wantErr)
			}
			if called {
				t.Errorf("deliver called = %v, want false", called)
			}
		})
	}
}

func TestMessageToolOutcomes(t *testing.T) {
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
			result := MessageTool().Run(WithMessageHandler(testContext(t), handler), jsontext.Value(`{"target":"x","body":"go"}`))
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

func TestMessageToolReportsPartialDelivery(t *testing.T) {
	errStopped := errors.New("second recipient stopped")
	handler := func(context.Context, MessageRequest) (MessageResponse, error) {
		return MessageResponse{Delivered: 1}, errStopped
	}
	result := MessageTool().Run(WithMessageHandler(testContext(t), handler), jsontext.Value(`{"target":"x","body":"go"}`))
	if !errors.Is(result.Error, errStopped) || !errors.Is(result.Error, errPartialDelivery) {
		t.Errorf("error = %v, want partial delivery wrapping %v", result.Error, errStopped)
	}
}
