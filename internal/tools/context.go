package tools

import (
	"context"
	"errors"
	"path/filepath"
)

var (
	ErrNoInvocationAuthority = errors.New("tools: invocation authority is required")
	ErrNoScope               = errors.New("tools: invocation scope is required")
)

type TaskHandler func(context.Context, TaskRequest) TaskResponse

type taskHandlerKey struct{}

func WithTaskHandler(ctx context.Context, handler TaskHandler) context.Context {
	return context.WithValue(ctx, taskHandlerKey{}, handler)
}

func taskHandler(ctx context.Context) TaskHandler {
	handler, _ := ctx.Value(taskHandlerKey{}).(TaskHandler)
	return handler
}

type MessageRequest struct {
	Target string `json:"target"`
	Body   string `json:"body"`
}

type MessageResponse struct {
	Delivered int
	Output    string
}

type MessageHandler func(context.Context, MessageRequest) (MessageResponse, error)

type messageHandlerKey struct{}

func WithMessageHandler(ctx context.Context, handler MessageHandler) context.Context {
	return context.WithValue(ctx, messageHandlerKey{}, handler)
}

func messageHandler(ctx context.Context) MessageHandler {
	handler, _ := ctx.Value(messageHandlerKey{}).(MessageHandler)
	return handler
}

type InvocationMetadata struct {
	Model        string
	Effort       string
	SystemPrompt string
	Slug         string
	AgentID      string
}

type invocationMetadataKey struct{}

func WithInvocationMetadata(ctx context.Context, metadata InvocationMetadata) context.Context {
	return context.WithValue(ctx, invocationMetadataKey{}, metadata)
}

func invocationMetadata(ctx context.Context) InvocationMetadata {
	metadata, _ := ctx.Value(invocationMetadataKey{}).(InvocationMetadata)
	return metadata
}

type BugReportAuthority struct {
	SessionID string
	Deposit   DepositFunc
}

type BugReportHandler func(context.Context) (BugReportAuthority, error)

type bugReportHandlerKey struct{}

func WithBugReportHandler(ctx context.Context, handler BugReportHandler) context.Context {
	return context.WithValue(ctx, bugReportHandlerKey{}, handler)
}

func bugReportAuthority(ctx context.Context) (BugReportAuthority, error) {
	if _, err := scopeFromContext(ctx); err != nil {
		return BugReportAuthority{}, err
	}
	handler, _ := ctx.Value(bugReportHandlerKey{}).(BugReportHandler)
	if handler == nil {
		return BugReportAuthority{}, ErrNoInvocationAuthority
	}
	authority, err := handler(ctx)
	if err != nil {
		return BugReportAuthority{}, err
	}
	if authority.SessionID == "" {
		return BugReportAuthority{}, ErrNoInvocationAuthority
	}
	return authority, nil
}

type Scope struct {
	root string
}

func NewScope(root string) *Scope {
	absolute, err := filepath.Abs(root)
	if err != nil {
		panic(err)
	}
	return &Scope{root: absolute}
}

type scopeKey struct{}

func WithScope(ctx context.Context, scope *Scope) context.Context {
	return context.WithValue(ctx, scopeKey{}, scope)
}

func scopeFromContext(ctx context.Context) (*Scope, error) {
	scope, _ := ctx.Value(scopeKey{}).(*Scope)
	if scope == nil || !filepath.IsAbs(scope.root) {
		return nil, ErrNoScope
	}
	return scope, nil
}
