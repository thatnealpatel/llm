package agent

import (
	"context"

	"patel.codes/llm/internal/llm"
)

// Ask delivers request to the owner. The context governs
// delivery only: once delivered, the lifetime of admitted
// work belongs to the Agent. Delivery failure returns
// [context.Cause] of ctx or [ErrClosed]; a nil error means
// the owner owes exactly one value on the request's own
// reply channel, which the caller then receives.
func (a *Agent) Ask(ctx context.Context, request any) error {
	select {
	case a.inbox <- request:
		return nil
	case <-a.done:
		return ErrClosed
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// Lifecycle returns one snapshot serialized by the Agent owner.
func (a *Agent) Lifecycle(ctx context.Context) (LifecycleSnapshot, error) {
	response := make(chan LifecycleSnapshot, 1)
	if err := a.Ask(ctx, &lifecycleSnapshotRequest{Response: response}); err != nil {
		return LifecycleSnapshot{}, err
	}
	return <-response, nil
}

// drain closes admission and waits for the owner to
// finish servicing the work it already admitted.
// The ctx governs delivery only; once admitted, the
// caller waits for owner completion.
func (a *Agent) drain(ctx context.Context) error {
	response := make(chan error, 1)
	request := &ShutdownRequest{
		Response: response,
	}
	if err := a.Ask(ctx, request); err != nil {
		select {
		case <-a.done:
			return nil
		default:
			return err
		}
	}
	return <-response
}

// InitialRuntimeStatus reports the status [New] seeded,
// so callers may use it before [Agent.Run] starts. Once
// Run is running, only [RuntimeStatusRequest] is safe.
func (a *Agent) InitialRuntimeStatus() RuntimeStatus {
	model := *a.model
	caps := cloneCaps(a.caps)
	return RuntimeStatus{
		Model:              model,
		Sampling:           a.provider.Sampling(),
		SystemProfile:      a.systemProfile,
		ReasoningCaps:      caps,
		Effort:             llm.Clamp(model.Effort, caps),
		ThinkingBudget:     model.ThinkingBudget,
		CompactionSetting:  a.compactionThreshold(),
		SystemPrompt:       a.systemPrompt,
		SystemPromptTokens: a.provider.EstimateTokens(a.systemPrompt),
		agent:              a.status,
	}
}

// chatParams configures one foreground turn.
type chatParams struct {
	policy turnPolicy
}

func (a *Agent) chat(ctx context.Context, params chatParams) foregroundResult {
	request := &chatRequest{
		response:  make(chan foregroundResult, 1),
		cancelled: make(chan struct{}),
		policy:    params.policy,
		state:     turnRunning,
	}
	if err := a.Ask(ctx, request); err != nil {
		return foregroundResult{err: err}
	}
	return <-request.response
}

func (a *Agent) Ready() <-chan struct{} { return a.busReady }
func (a *Agent) Done() <-chan struct{}  { return a.done }

func (a *Agent) publishEvent(event Event) {
	if a.sink != nil {
		a.sink(event)
	}
}
