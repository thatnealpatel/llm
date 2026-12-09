package tools

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strings"
)

const (
	MessageName = "tool_message"

	// MessageParentTarget is the reserved
	// target a subagent uses to message the
	// agent that spawned it.
	MessageParentTarget = "parent"

	messageDescription = `Send a message to a destination available to this agent role.`
)

var messageSchema = Parameters{
	Properties: map[string]Property{
		"target": {Type: "string", Description: `Recipient selector described in the role-specific tool guidance.`},
		"body":   {Type: "string", Description: "Message text."},
	},
	Required: []string{"target", "body"},
}

func MessageTool() *Function {
	return NewFunction(&Definition{
		Name:        MessageName,
		Description: messageDescription,
		Schema:      messageSchema,
		Verb:        "message",
	}, runMessage)
}

var (
	errInvalidMessageInput = errors.New("invalid message input")
	errEmptyMessageTarget  = errors.New("message target is empty")
	errEmptyMessageBody    = errors.New("message body is empty")
	errPartialDelivery     = errors.New("partial message delivery")
)

type partialDeliveryError struct {
	delivered int
	err       error
}

func (e *partialDeliveryError) Error() string {
	return fmt.Sprintf("%d recipient accepted the message before delivery failed: %v", e.delivered, e.err)
}

func (e *partialDeliveryError) Unwrap() []error {
	return []error{errPartialDelivery, e.err}
}

func runMessage(ctx context.Context, input jsontext.Value) Result {
	in, err := Unmarshal[MessageRequest](messageSchema, input)
	if err != nil {
		return Result{Error: fmt.Errorf("%w: %w", errInvalidMessageInput, err)}
	}
	if strings.TrimSpace(in.Target) == "" {
		return Result{Error: errEmptyMessageTarget}
	}
	if strings.TrimSpace(in.Body) == "" {
		return Result{Error: errEmptyMessageBody}
	}
	response, err := messageHandler(ctx)(ctx, in)
	if err != nil {
		return messageDeliveryResult(in.Target, response.Delivered, err)
	}
	if response.Output != "" {
		return Result{Output: response.Output}
	}
	return messageDeliveryResult(in.Target, response.Delivered, nil)
}

func messageDeliveryResult(target string, n int, err error) Result {
	if err != nil {
		if n > 0 {
			return Result{Error: &partialDeliveryError{delivered: n, err: err}}
		}
		return Result{Error: err}
	}
	if n == 1 {
		return Result{Output: fmt.Sprintf("Message delivered to %q; it will be read at the next step.", target)}
	}
	return Result{Output: fmt.Sprintf("Message delivered to %d subagents named %q; each will read it at its next step.", n, target)}
}
