package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
)

type Outcome uint8

const (
	OutcomeOK Outcome = iota + 1
	OutcomeError
	OutcomeTimeout
	OutcomeCancelled
)

type Terminal struct {
	Outcome    Outcome
	Err        error
	NotStarted bool
}

var (
	errTaskTimeout       = fmt.Errorf("task timeout: %w", context.DeadlineExceeded)
	errTaskCancelled     = errors.New("task cancelled")
	errSubagentTimeout   = fmt.Errorf("subagent timeout: %w", context.DeadlineExceeded)
	errTurnCancelled     = fmt.Errorf("turn cancelled: %w", context.Canceled)
	errTurnTimeout       = fmt.Errorf("turn timeout: %w", context.DeadlineExceeded)
	errSubagentCancelled = errors.New("subagent cancelled")
)

func classifyTerminal(cause, runErr error) Terminal {
	switch {
	case errors.Is(cause, context.DeadlineExceeded):
		return Terminal{Outcome: OutcomeTimeout, Err: cause}
	case cause != nil:
		return Terminal{Outcome: OutcomeCancelled, Err: cause}
	case runErr != nil:
		return Terminal{Outcome: OutcomeError, Err: runErr}
	default:
		return Terminal{Outcome: OutcomeOK}
	}
}

type SubagentPhase uint8

const (
	SubagentStarted SubagentPhase = iota + 1
	SubagentFinished
	SubagentUpdated
	SubagentCompacted
)

type SubagentEvent struct {
	Recursive bool
	Phase     SubagentPhase
	ID        string
	ParentID  string
	Slug      string

	EffectiveEffort llm.Effort
	StartedAt       time.Time

	Stats       SubagentStats
	Compactions int
}

type TurnPhase uint8

const (
	TurnQueued TurnPhase = iota + 1
	TurnStarted
	TurnDelta
	TurnFinished
)

type TurnEvent struct {
	AgentID  string
	TurnID   TurnID
	Phase    TurnPhase
	Delta    string
	Result   *TurnResult
	Err      error
	Duration time.Duration
}

type EventKind uint8

const (
	EventTool EventKind = iota + 1
	EventSubagent
	EventContext
	EventTurn
)

type Event struct {
	Kind     EventKind
	Tool     ToolEvent
	Subagent SubagentEvent
	Context  ContextEvent
	Turn     TurnEvent
}

// chatRequest is one foreground turn
// the owner admitted. The owner is
// the only reader and writer of state
// and cancelRequested. It writes
// cancelCause before closing cancelled;
// turn goroutines read the cause after
// that close. The turn goroutine reads
// the configuration fields and copies
// them at entry.
type chatRequest struct {
	id        TurnID
	streaming bool
	response  chan foregroundResult
	done      chan TurnCompletion
	cancelled chan struct{}
	initial   []BusMessage

	policy turnPolicy

	state           turnState
	cancelRequested bool
	cancelCause     error
}

// ModelSwapRequest asks the owner to
// resolve Model, rebuild the prompt,
// prepare the runtime and journal the
// swap. Inbox order is selection order,
// so the last selection wins.
type ModelSwapRequest struct {
	Model    *llm.Model
	Response chan error
}

type foregroundResult struct {
	duration    time.Duration
	interrupted *completionAnomaly
	turn        *TurnResult
	err         error
}

type childStatusEvent struct {
	state       SubagentState
	phase       SubagentPhase
	compactions int
	telemetry   bool
	contextPct  float64
	tokPerSec   float64
	reply       chan agentStatus
}

type completionTelemetryEvent struct {
	usage          llm.Usage
	inferElapsed   time.Duration
	decodeElapsed  time.Duration
	completed      bool
	contextConfig  uint64
	contextFill    float64
	hasContextFill bool
	provider       string
	reply          chan struct{}
}

type childAdmission struct {
	prepared   bool
	cancelled  <-chan struct{}
	id         string
	child      *Agent
	background *backgroundChild
	start      func(context.Context)
	response   chan error
}

type childFinished struct {
	id      string
	message BusMessage
}

type backgroundCompactionRequest struct {
	measurement compactionMeasurement
	done        chan struct{}
}

type depositRequest struct {
	message  BusMessage
	response chan error
}

type busTakeRequest struct {
	response chan busBatch
}

type busBatch struct {
	messages []BusMessage
	nudges   []*nudgeResult
}

type busAckRequest struct {
	count    int
	response chan struct{}
}

type nudgeAckRequest struct {
	result   *nudgeResult
	response chan struct{}
}

type workRequest struct {
	response chan work
}

type work struct {
	tasks        int
	pendingInput int
	children     []*Agent
	background   []*backgroundChild
}

// SpeedModeRequest toggles the requested
// mode inside the owner.
type SpeedModeRequest struct {
	Recursive bool
	SpeedMode llm.SpeedMode
	Response  chan SpeedModeResult
}

// SpeedModeResult reports the committed
// mode and any rejection.
type SpeedModeResult struct {
	Recursive bool
	SpeedMode llm.SpeedMode
	Err       error
}

type journalMutation struct {
	turn           *chatRequest
	messages       []store.MessageInput
	history        []llm.Message
	final          bool
	diagnostic     string
	data           []byte
	effort         *llm.Effort
	thinkingBudget *int
	// A model swap sets model, provider,
	// caps and systemPrompt together;
	// systemPrompt alone replaces only the
	// prompt guidance.
	systemPrompt      *string
	systemProfile     *string
	announcement      string
	model             *llm.Model
	provider          llm.Provider
	caps              llm.Caps
	compactionSetting *int
	cause             error
	response          chan journalCommit
}

type journalCommit struct {
	err  error
	view contextView
}

type commitTurnRequest struct {
	turn     *chatRequest
	cause    error
	response chan bool
}

type toolEventRequest struct {
	event    ToolEvent
	elapsed  time.Duration
	response chan agentStatus
}

// ShutdownRequest closes admission and
// asks the owner to finish the work it
// already admitted. Cancel additionally
// cancels the work context once, with
// Cause; the owner keeps servicing until
// its task and child maps are empty. The
// reply reports owner completion.
type ShutdownRequest struct {
	Cancel   bool
	Cause    error
	Response chan error
}

func boundedTaskProgress(text string) string {
	originalBytes := len(text)
	text = strings.ToValidUTF8(text, "�")
	if len(text) <= taskProgressEntryByteCap {
		return text
	}
	marker := fmt.Sprintf("...(progress truncated from %d bytes; showing tail)\n", originalBytes)
	start := len(text) - (taskProgressEntryByteCap - len(marker))
	for !utf8.ValidString(text[start:]) {
		start++
	}
	return marker + text[start:]
}

func boundedTaskCompletion(text string) string {
	originalBytes := len(text)
	text = strings.ToValidUTF8(text, "�")
	if len(text) <= taskCompletionByteCap {
		return text
	}
	marker := fmt.Sprintf("\n...(task completion truncated from %d bytes)...\n", originalBytes)
	headEnd := (taskCompletionByteCap - len(marker)) / 2
	for !utf8.ValidString(text[:headEnd]) {
		headEnd--
	}
	tailStart := len(text) - (taskCompletionByteCap - len(marker) - headEnd)
	for !utf8.ValidString(text[tailStart:]) {
		tailStart++
	}
	return text[:headEnd] + marker + text[tailStart:]
}

const maxActiveSubagents = 32

var errSubagentCapacity = errors.New("harness at capacity, wait before spawning more work")

type subagentSlotRequest struct {
	cancelled <-chan struct{}
	release   bool
	response  chan error
}

func (a *Agent) treeOwner() *Agent {
	for a.parent != nil {
		a = a.parent
	}
	return a
}

func (a *Agent) childDepth() int {
	depth := 1
	for a.parent != nil {
		depth++
		a = a.parent
	}
	return depth
}

func (a *Agent) reserveSubagent(ctx context.Context) (func(), error) {
	root := a.treeOwner()
	request := &subagentSlotRequest{cancelled: ctx.Done(), response: make(chan error, 1)}
	if err := root.Ask(ctx, request); err != nil {
		return nil, err
	}
	if err := <-request.response; err != nil {
		return nil, err
	}
	return root.releaseSubagent, nil
}

func (a *Agent) releaseSubagent() {
	root := a.treeOwner()
	request := &subagentSlotRequest{release: true, response: make(chan error, 1)}
	if root.Ask(context.Background(), request) == nil {
		<-request.response
	}
}
