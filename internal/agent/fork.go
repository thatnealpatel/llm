package agent

import (
	"context"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
)

type forkResult struct {
	session string
	err     error
}
type forkRequest struct {
	response chan forkResult
}

// Fork copies an idle session. Submissions the owner has
// not yet admitted stay with the source session.
//
// An idle owner answering a status poll cannot receive
// on its unbuffered inbox at the same time. A send that
// cannot go through immediately does not by itself mean
// the owner is doing active work.
//
// If the send cannot go through immediately, Fork waits
// for delivery only if the owner was ready to fork
// before handling its current event. Otherwise, Fork
// returns busy rather than waiting behind active work
// such as saving a turn.
//
// The owner checks again when it receives the request.
// The context ctx governs delivery only, not the owner's
// decision or the copy.
func (a *Agent) Fork(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", context.Cause(ctx)
	}
	request := &forkRequest{
		response: make(chan forkResult, 1),
	}
	select {
	case <-a.done:
		return "", ErrClosed
	case a.inbox <- request:
	default:
		if !a.forkDeliveryMayWait.Load() {
			return "", ErrAdmissionBusy
		}
		if err := a.Ask(ctx, request); err != nil {
			return "", err
		}
	}
	result := <-request.response
	return result.session, result.err
}

func (a *Agent) forkIdle() bool {
	return a.phase == ownerAccepting && !a.operationalRunning() && a.pendingInputCount() == 0 && a.activeSubagents == 0 && a.latestOutcome != TurnYielded
}

func (a *Agent) handleFork(request *forkRequest, deferred bool) {
	if deferred || !a.forkIdle() {
		request.response <- forkResult{err: ErrAdmissionBusy}
		return
	}
	journal := a.persister.(*store.Journal)
	runtime := store.ForkRuntime{
		Inference: store.InferenceSettings{
			Model:          *a.model,
			Sampling:       store.Sampling(a.provider.Sampling()),
			Effort:         a.effectiveEffort(),
			ThinkingBudget: a.effectiveBudget(),
			SystemPrompt:   a.systemPrompt,
		},
		Announcement:       llm.YahHarness("This session is a fork. Conversation and dispatch journals were copied, but live operations and the contents of caller directories were not. Tools are rebuilt on resume. Explicitly resuming a hosted child uses its recorded directory on this host."),
		SystemProfile:      a.systemProfile,
		PromptPolicy:       a.promptPolicy,
		CompactionOverride: a.compactionOverride,
		Speed:              a.sessSpeedMode,
		SpeedRecursive:     a.sessSpeedRecursive,
	}
	id, err := journal.PublishFork(runtime)
	request.response <- forkResult{session: id, err: err}
}

func forkRuntime(replay *store.Replay) (*store.ForkRuntime, bool) {
	runtime := &store.ForkRuntime{}
	if replay.Baseline != nil {
		runtime.Inference = replay.Baseline.Inference
		runtime.PromptPolicy = replay.Baseline.PromptPolicy
		runtime.SystemProfile = replay.Baseline.SystemProfile
	}
	captured := false
	for _, record := range replay.Records {
		if record.Type == store.RecordForkRuntime && replay.Origin != nil && replay.Origin.Cause == store.CauseFork {
			copied := *record.ForkRuntime
			runtime = &copied
			captured = true
			continue
		}
		if record.Type == store.RecordSystemPrompt {
			runtime.SystemProfile = record.SystemProfile
			if record.PromptPolicy != "" {
				runtime.PromptPolicy = record.PromptPolicy
			}
			if captured || runtime.PromptPolicy == store.PromptLiteral {
				runtime.Inference.SystemPrompt = record.SystemPrompt
			}
			continue
		}
		if !captured {
			if record.Type == store.RecordModelResolved && runtime.PromptPolicy == store.PromptLiteral {
				runtime.Inference.SystemPrompt = record.SystemPrompt
			}
			continue
		}
		switch record.Type {
		case store.RecordModelResolved:
			model := *record.Model
			runtime.Inference = store.InferenceSettings{
				Model: model,
				Sampling: store.Sampling{
					Temperature: new(model.Temperature),
					TopP:        model.TopP,
					TopK:        model.TopK,
					MinP:        model.MinP,
				},
				Effort:         model.Effort,
				ThinkingBudget: model.ThinkingBudget,
				SystemPrompt:   record.SystemPrompt,
			}
			runtime.Speed = llm.Standard
			runtime.SpeedRecursive = false
		case store.RecordEffort:
			runtime.Inference.Effort = record.Effort
		case store.RecordThinkingBudget:
			runtime.Inference.ThinkingBudget = record.ThinkingBudget
		case store.RecordForkSpeed:
			runtime.Speed = record.ForkSpeed
			runtime.SpeedRecursive = record.ForkSpeedRecursive
		}
	}
	return runtime, captured
}
