package agent

import (
	"context"
	"fmt"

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

// Fork copies an idle session. The context governs
// delivery only.
func (a *Agent) Fork(ctx context.Context) (string, error) {
	request := &forkRequest{
		response: make(chan forkResult, 1),
	}
	if err := a.askIdle(ctx, request); err != nil {
		return "", err
	}
	result := <-request.response
	return result.session, result.err
}

// Wait behind a status poll, not behind an active turn. The owner
// checks again on delivery.
func (a *Agent) askIdle(ctx context.Context, request any) error {
	if err := ctx.Err(); err != nil {
		return context.Cause(ctx)
	}
	select {
	case <-a.done:
		return ErrClosed
	case a.inbox <- request:
		return nil
	default:
		if !a.idleDeliveryMayWait.Load() {
			return ErrAdmissionBusy
		}
		return a.Ask(ctx, request)
	}
}

func (a *Agent) idle() bool {
	return a.phase == ownerAccepting && !a.operationalRunning() && a.pendingInputCount() == 0 && a.activeSubagents == 0
}

func (a *Agent) handleFork(request *forkRequest, deferred bool) {
	if deferred || !a.idle() || a.latestOutcome == TurnYielded {
		request.response <- forkResult{err: ErrAdmissionBusy}
		return
	}
	journal := a.persister.(*store.Journal)
	announcement := llm.YahHarness("This session is a fork. Conversation and dispatch journals were copied, but live operations and the contents of caller directories were not. Tools are rebuilt on resume. Explicitly resuming a hosted child uses its recorded directory on this host.")
	runtime := *a.settings
	if runtime.PromptPolicy == "" {
		runtime.PromptPolicy = store.PromptCaptured
	}
	id, err := journal.PublishFork(&runtime, announcement)
	request.response <- forkResult{session: id, err: err}
}

type rewindRequest struct {
	through  uint64
	response chan error
}

// Rewind closes the idle owner on success. Reopen the session to
// continue.
func (a *Agent) Rewind(ctx context.Context, through uint64) error {
	request := &rewindRequest{
		through:  through,
		response: make(chan error, 1),
	}
	if err := a.askIdle(ctx, request); err != nil {
		return err
	}
	return <-request.response
}

func (a *Agent) handleRewind(request *rewindRequest, deferred bool, cancelNudges context.CancelFunc) {
	if deferred || !a.idle() {
		err := ErrAdmissionBusy
		if a.pendingInputCount() != 0 {
			err = fmt.Errorf("%w: pending messages await delivery; send a message to deliver them first", err)
		}
		request.response <- err
		return
	}
	if err := a.persister.(*store.Journal).Rewind(request.through); err != nil {
		request.response <- err
		return
	}
	a.enterDraining(cancelNudges)
	request.response <- nil
}
