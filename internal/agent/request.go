package agent

import (
	"context"
	"encoding/json/jsontext"

	"patel.codes/llm/internal/llm"

	"patel.codes/llm/internal/tools"
)

// taskChildren answers one
// [taskListRequest]: the task rows the
// owner already holds plus the direct
// children the caller interrogates
// outside the owner loop.
type taskChildren struct {
	children   []*Agent
	background []*backgroundChild
	entries    []tools.TaskListEntry
	tasks      int
}

type RuntimeStatus struct {
	Model              llm.Model
	Sampling           llm.Sampling
	SystemProfile      string
	ReasoningCaps      llm.Caps
	SpeedMode          llm.SpeedMode
	SpeedRecursive     bool
	Effort             llm.Effort
	ThinkingBudget     int
	ContextFill        float64
	TokPerSec          float64
	Compactions        int
	Compaction         CompactionStatus
	CompactionSetting  *int
	SystemPrompt       string
	SystemPromptTokens int
	agent              agentStatus
}

// RuntimeStatusRequest asks the owner
// for its [RuntimeStatus]. Response is
// caller-owned: capacity one, empty at
// delivery, never closed, and receiving
// exactly one value.
type RuntimeStatusRequest struct {
	Response chan RuntimeStatus
}

// LifecycleSnapshot is owner-serialized
// session lifecycle state.
type LifecycleSnapshot struct {
	Working            bool
	PendingWork        bool
	YieldedWithoutWork bool
	LatestFinal        bool
	TurnsCompleted     uint64
}

type lifecycleSnapshotRequest struct {
	Response chan LifecycleSnapshot
}

// TurnID identifies a foreground turn
// admitted by one Agent.
type TurnID uint64

// TurnCompletion is the immutable
// terminal result of an admitted turn.
type TurnCompletion struct {
	ID     TurnID
	Result *TurnResult
	Err    error
}

// SubmitTurnResponse reports the result of admission.
type SubmitTurnResponse struct {
	ID  TurnID
	Err error
}

// SubmitTurnRequest asks the owner to
// admit one ordinary foreground turn.
// Response is caller-owned: capacity
// one, empty at delivery, never closed,
// and receives exactly one admission
// result. Streaming selects streaming
// inference for ordinary attempts and
// publishes TurnDelta events through
// the Agent sink. Done, when non-nil,
// has the same channel contract and
// receives exactly one terminal result.
type SubmitTurnRequest struct {
	Input     []BusMessage
	Streaming bool
	Response  chan SubmitTurnResponse
	Done      chan TurnCompletion
}

// CancelTurnRequest asks the owner
// to cancel the identified queued or
// running turn. ID zero is reserved for
// supervisor shutdown and targets the
// current turn only.
type CancelTurnRequest struct {
	ID       TurnID
	Response chan bool
}

// PendingInputRequest asks the owner for
// undrained turn input metadata.
type PendingInputRequest struct {
	Response chan PendingInput
}

type PendingInput struct {
	Count       int
	SenderSlugs []string
}

// EffortRequest asks the owner to journal
// Effort as the live reasoning effort.
// The reply reports the commit error, or
// an invalid-effort error when Effort is
// not a valid [llm.Effort].
type EffortRequest struct {
	Effort   llm.Effort
	Response chan error
}

// ThinkingBudgetRequest asks the owner
// to journal Budget as the live thinking
// budget. The reply reports the commit
// error, or an invalid-budget error when
// Budget is out of range.
type ThinkingBudgetRequest struct {
	Budget   int
	Response chan error
}

// DiagnosticRequest asks the owner to
// journal Data as the diagnostic Name.
// The reply reports the commit error.
type DiagnosticRequest struct {
	Name     string
	Data     jsontext.Value
	Response chan error
}

// SystemPromptRequest asks the owner to
// apply Prompt as live prompt guidance at
// the next normal turn boundary. A newer
// pending prompt request supersedes it.
type SystemPromptRequest struct {
	Prompt   string
	Response chan error
}

type invocationRequest struct {
	response chan turnInput
}

type cancelScopeRequest struct {
	response chan bulkOwnerResponse
	scope    CancellationScope
}

type cancelTaskRequest struct {
	response chan bool
	id       string
}

type cancelingRequest struct {
	response chan bool
	cause    error
}

type startBashRequest struct {
	attachment *bashAttachment
	response   chan error
	call       toolCall
}

type taskTailRequest struct {
	response chan tools.TaskResponse
	task     tools.TaskRequest
}

// taskListRequest carries a tool_task op
// whose answer depends on the owner's
// direct children.
type taskListRequest struct {
	response chan taskChildren
	task     tools.TaskRequest
}

type childrenRequest struct {
	response chan []*Agent
	slug     string
}

func requestCanceling(ctx context.Context, child *Agent, cause error) bool {
	request := &cancelingRequest{
		response: make(chan bool, 1),
		cause:    cause,
	}
	if err := child.Ask(ctx, request); err != nil {
		return false
	}
	return <-request.response
}

type SystemProfileRequest struct {
	Name     string
	Response chan SystemProfileResult
}

type SystemProfileResult struct {
	Status RuntimeStatus
	Err    error
}
