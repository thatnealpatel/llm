package agent

import (
	"context"
	"errors"
	"fmt"

	"patel.codes/llm/internal/debug"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/tools"
)

var (
	errSubagentUnavailable = errors.New("subagent unavailable")
	errFeedbackAccess      = errors.New("feedback requires the main agent")
)

type messageRequest struct {
	slug     string
	message  BusMessage
	response chan messageRoute
}

type messageRoute struct {
	recipients []*Agent
	queued     int
	err        error
}

func (a *Agent) routeMessage(request *messageRequest) messageRoute {
	background := a.backgroundChildrenBySlug(request.slug)
	for _, child := range background {
		if child.steer == nil && (child.native || !child.preparing) {
			return messageRoute{err: errClaudeMessage}
		}
	}
	if len(background) != 0 {
		if err := a.canAdmit(); err != nil {
			return messageRoute{err: err}
		}
	}
	for _, child := range background {
		if child.steer == nil {
			child.messages = append(child.messages, request.message)
		} else if err := child.steer(request.message); err != nil {
			return messageRoute{err: err}
		}
	}
	return messageRoute{recipients: a.childrenBySlug(request.slug), queued: len(background)}
}

func (a *Agent) askMessage(ctx context.Context, target, body string) (int, error) {
	relation := "parent"
	if target == tools.MessageParentTarget && a.parent != nil {
		relation = "child"
	}
	source := "main"
	header := "Steering message from parent (main agent):"
	if a.id != "" {
		source = "agent:" + a.id
		header = fmt.Sprintf("Steering message from %s %q (agent %s):", relation, a.slug, a.id)
	}
	message := BusMessage{Role: llm.RoleSystem, Content: llm.YahHarness(header) + "\n\n" + llm.YahExternal(source, body)}
	if target == tools.MessageParentTarget && a.parent != nil {
		message.SenderSlug = a.slug
		return deliverSteering(ctx, []*Agent{a.parent}, message)
	}
	request := &messageRequest{
		slug:     target,
		message:  message,
		response: make(chan messageRoute, 1),
	}
	if err := a.Ask(ctx, request); err != nil {
		return 0, err
	}
	route := <-request.response
	if route.err != nil {
		return 0, route.err
	}
	if route.queued == 0 && len(route.recipients) == 0 {
		return 0, fmt.Errorf("%w: %q is not running", errSubagentUnavailable, target)
	}
	n, err := deliverSteering(ctx, route.recipients, message)
	return route.queued + n, err
}

func deliverSteering(ctx context.Context, recipients []*Agent, message BusMessage) (int, error) {
	for i, recipient := range recipients {
		response := make(chan error, 1)
		request := &depositRequest{
			message:  message,
			response: response,
		}
		if err := recipient.Ask(ctx, request); err != nil {
			return i, err
		}
		if err := <-response; err != nil {
			return i, err
		}
	}
	return len(recipients), nil
}

func (a *Agent) handleMessage(ctx context.Context, request tools.MessageRequest) (tools.MessageResponse, error) {
	if request.Target == "yah:feedback" {
		if a.parent != nil || a.id != "" {
			return tools.MessageResponse{}, errFeedbackAccess
		}
		if err := debug.PostFeedback(ctx, a.httpClient, a.feedbackURL, debug.Feedback{SessionID: a.session, Feedback: request.Body}); err != nil {
			return tools.MessageResponse{}, err
		}
		return tools.MessageResponse{Output: "Agent feedback durably recorded."}, nil
	}
	n, err := a.askMessage(ctx, request.Target, request.Body)
	return tools.MessageResponse{Delivered: n}, err
}

func conversationMessage(message llm.Message) llm.Message {
	if message.Role == llm.RoleSystem {
		message.Role = llm.RoleUser
	}
	return message
}
