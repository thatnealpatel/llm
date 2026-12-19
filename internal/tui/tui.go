// Package tui is the local terminal
// client for yah. It drives the agent
// core, rendered in the terminal.
//
// The render model is inline, not
// alt-screen: conversation blocks are
// printed straight into the terminal's
// regular scrollback via tea.Println, so
// the terminal handles wheel scrolling,
// text selection, and URL clicking
// natively. Only the live region at
// the bottom (input, status, streaming
// response) is managed by Bubble Tea.
package tui

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/charmbracelet/bubbles/cursor"
	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/proxy"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/supermarket"
	"patel.codes/llm/internal/tools"
	"patel.codes/llm/internal/yetwork"
)

func requestRuntimeStatus(ctx context.Context, a *agent.Agent) (agent.RuntimeStatus, error) {
	request := &agent.RuntimeStatusRequest{Response: make(chan agent.RuntimeStatus, 1)}
	if err := a.Ask(ctx, request); err != nil {
		return agent.RuntimeStatus{}, err
	}
	return <-request.Response, nil
}

func requestTurnCancellation(ctx context.Context, a *agent.Agent, id agent.TurnID) (bool, error) {
	request := &agent.CancelTurnRequest{ID: id, Response: make(chan bool, 1)}
	if err := a.Ask(ctx, request); err != nil {
		return false, err
	}
	return <-request.Response, nil
}

// InteractiveExit identifies an explicit
// quit of a non-headless session, not a
// signal or Terminate.
type InteractiveExit uint8

const (
	ExitOrderly   InteractiveExit = iota + 1 // /exit from terminal or browser
	ExitEmergency                            // Ctrl-C key
)

// Params carries the optional wiring [NewSession] needs.
type Params struct {
	Headless        bool
	Tools           map[string]tools.Display
	PromptBreakdown cortex.TokenBreakdown
	Prefill         string
	QuotaURL        string
	ClaudeQuotaURL  string
	UsageURL        string
	Events          *EventSink
	InitialStatus   agent.RuntimeStatus
	Feedback        func(context.Context, string) (string, error)
	// OnInteractiveExit runs after Bubble
	// Tea's terminal teardown and after
	// session admission closes and operation
	// cancellation is requested. It runs
	// before joining operations or asking
	// the agent to cancel the turn. If it
	// returns, Run continues to own and join
	// its operations.
	OnInteractiveExit func(InteractiveExit)
}

// Rewind reports that the agent rewound
// the session journal and closed. The
// caller reopens the session from the
// journal and prefills the input.
type Rewind struct {
	Through uint64
	Prefill string
}

// Session owns one terminal program and
// its external submission lifecycle.
type Session struct {
	agent *agent.Agent

	program           *tea.Program
	initial           model
	options           []tea.ProgramOption
	headless          bool
	onInteractiveExit func(InteractiveExit)
	started           atomic.Bool
	lifecycle         sessionState
}

type sessionState struct {
	ready atomic.Bool
	// currentTurn is published at admission
	// before reducer delivery so shutdown
	// can cancel the TUI-owned turn.
	currentTurn atomic.Uint64
	// working mirrors foreground state for
	// internal/chat's lock-free poller.
	working atomic.Bool
	live    atomic.Pointer[Live]
	done    chan struct{}

	mu          sync.Mutex
	admitting   bool
	configuring int
	queued      bool

	admission     chan struct{}
	admissionOnce sync.Once
	operations    chan operationRequest

	promptAdmission chan struct{}
}

type operationRequest struct {
	run    func(context.Context) tea.Msg
	result chan tea.Msg
}

func (l *sessionState) command(run func(context.Context) tea.Msg) tea.Cmd {
	return func() tea.Msg {
		request := operationRequest{run: run, result: make(chan tea.Msg, 1)}
		select {
		case l.operations <- request:
		case <-l.admission:
			return nil
		case <-l.done:
			return nil
		}
		select {
		case result := <-request.result:
			return result
		case <-l.done:
			return nil
		}
	}
}

type configurationAdmission struct {
	previous <-chan struct{}
	admitted chan struct{}
}

func nextConfigurationAdmission(tail *chan struct{}) configurationAdmission {
	admission := configurationAdmission{previous: *tail, admitted: make(chan struct{})}
	*tail = admission.admitted
	return admission
}

func (c configurationAdmission) ask(ctx context.Context, a *agent.Agent, request any, response <-chan error) error {
	if c.previous != nil {
		select {
		case <-c.previous:
		case <-ctx.Done():
			close(c.admitted)
			return context.Cause(ctx)
		}
	}
	err := a.Ask(ctx, request)
	close(c.admitted)
	if err != nil {
		return err
	}
	select {
	case err = <-response:
		return err
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

type chatRequest struct {
	text         string
	deposit      []agent.BusMessage
	continuation bool
}

// NewSession constructs a terminal session. Call [Session.Run] to
// start it.
func NewSession(a *agent.Agent, session, cwd string, p Params) *Session {
	return newSession(a, session, cwd, p, tea.WithReportFocus())
}

type continuationMsg struct {
	accepted chan<- bool
}

func newSession(a *agent.Agent, session, cwd string, p Params, opts ...tea.ProgramOption) *Session {
	if p.Headless {
		opts = append(opts, tea.WithInput(nil), tea.WithOutput(io.Discard), tea.WithoutRenderer())
	} else {
		// After resuming, input may remain line-buffered instead of reaching the UI
		// one keystroke at a time. Once foregrounded, restore raw input and display
		// modes without replacing Bubble Tea's reader or saved terminal state. Before
		// inlining, Bash PTY tests verified stop/resume, background-to-foreground
		// recovery, redirected stdin, stable descriptor counts, and paste
		// restoration. Race-enabled tests also passed.
		opts = append(opts, tea.WithFilter(func(_ tea.Model, message tea.Msg) tea.Msg {
			msg, ok := message.(continuationMsg)
			if !ok {
				return message
			}
			foreground, err := func() (foreground bool, err error) {
				terminal := os.Stdin
				owned := false
				if !term.IsTerminal(int(terminal.Fd())) {
					terminal, err = os.OpenFile("/dev/tty", os.O_RDWR, 0)
					if err != nil {
						return false, fmt.Errorf("open controlling terminal: %w", err)
					}
					owned = true
				}
				if owned {
					defer func() {
						if closeErr := terminal.Close(); closeErr != nil && err == nil {
							err = fmt.Errorf("close controlling terminal: %w", closeErr)
						}
					}()
				}

				pgrp, err := unix.IoctlGetInt(int(terminal.Fd()), unix.TIOCGPGRP)
				if err != nil {
					return false, fmt.Errorf("read foreground process group: %w", err)
				}
				processGroup, err := unix.Getpgid(0)
				if err != nil {
					return false, fmt.Errorf("read process group: %w", err)
				}
				if pgrp != processGroup {
					return false, nil
				}
				if _, err := term.MakeRaw(int(terminal.Fd())); err != nil {
					return false, fmt.Errorf("make terminal raw: %w", err)
				}
				return true, nil
			}()
			if err != nil {
				msg.accepted <- true
				return noticeMsg{block: errorBlock{"terminal continuation: " + err.Error()}}
			}
			if !foreground {
				msg.accepted <- false
				return nil
			}
			msg.accepted <- true
			return tea.Sequence(tea.EnableBracketedPaste, tea.EnableReportFocus, tea.HideCursor, tea.WindowSize())()
		}))
	}
	events := newToolEventQueue()
	if p.Events != nil {
		events = p.Events.queue
	}
	s := &Session{
		agent:             a,
		headless:          p.Headless,
		onInteractiveExit: p.OnInteractiveExit,
		lifecycle:         newSessionLifecycle(),
	}
	m := newModel(a, events, session, cwd, p)
	m.lifecycle = &s.lifecycle
	s.initial = m
	s.options = opts
	s.program = tea.NewProgram(m, opts...)
	return s
}

// SetWebURL sets the browser chat URL
// displayed alongside the session ID.
func (s *Session) SetWebURL(webURL string) {
	if !s.started.Load() {
		s.initial.webURL = webURL
		return
	}
	s.program.Send(webURLMsg(webURL))
}

// Status returns one coherent session lifecycle snapshot.
func (s *Session) Status(ctx context.Context) (yetwork.Status, error) {
	s.lifecycle.mu.Lock()
	defer s.lifecycle.mu.Unlock()
	owner, err := s.agent.Lifecycle(ctx)
	if err != nil {
		return yetwork.Status{}, err
	}
	working := owner.Working || s.lifecycle.admitting
	pending := owner.PendingWork || s.lifecycle.queued
	return yetwork.Status{
		Working:        working,
		PendingWork:    pending,
		Terminal:       owner.LatestFinal && !working && !pending,
		TurnsCompleted: owner.TurnsCompleted,
	}, nil
}

// Terminate closes the session to new
// work. Run performs shutdown.
func (s *Session) Terminate() {
	s.lifecycle.closeAdmission()
}

func (s *Session) Directory() string { return shortenHome(s.initial.cwd) }

// Working reports whether the session has foreground work in flight.
func (s *Session) Working() bool { return s.lifecycle.working.Load() }

// Live is the reducer state that the journal does not hold.
type Live struct {
	Response       string
	PrivatePending string
	Queued         []string
	// Notice is the progress of a cancellation.
	Notice string
	// Overlay names the open overlay. Picker
	// holds its choices when it has any, and
	// Text its body when it is read-only.
	Overlay string
	Picker  *Picker
	Text    string
	// Rows is the subagent panel, and
	// Terminal its last terminal notice.
	Rows     []Row
	Terminal string
	// Status holds the status bar fields.
	Status []string
}

// Row is one agent or task in the subagent panel.
type Row struct {
	// Key identifies a child row; Preview
	// contains its recent activity. Both
	// are empty for the main agent.
	Key     string
	Preview string
	Depth   int
	Label   string
	Task    bool
	Status  string
	Meta    []string
}

// Picker is an open list of choices.
type Picker struct {
	Title   string
	Rows    []Choice
	Current int
}

// Choice is one row of a Picker.
type Choice struct {
	Label    string
	Disabled bool
}

// Live returns the state most recently
// published by the reducer.
func (s *Session) Live() Live {
	if live := s.lifecycle.live.Load(); live != nil {
		return *live
	}
	return Live{}
}

// Pick chooses row index of the open picker.
func (s *Session) Pick(index int) { s.send(pickMsg{index}) }

// Dismiss closes the open overlay as Esc does.
func (s *Session) Dismiss() { s.send(dismissMsg{}) }

// CancelWork opens the picker that cancels tasks and
// subagents, as ctrl+x does.
func (s *Session) CancelWork() { s.send(cancelWorkMsg{}) }

func (s *Session) send(msg tea.Msg) {
	if s.lifecycle.ready.Load() {
		go s.program.Send(msg)
	}
}

// Cancel interrupts the turn in flight as Esc does.
func (s *Session) Cancel() { s.send(cancelMsg{}) }

var (
	errSessionAlreadyRun = errors.New("tui: session already run")
	errSessionClosed     = errors.New("tui: session closed")
)

// sessionCancelTimeout bounds the shutdown
// cancellation request while the session
// context is being torn down.
const sessionCancelTimeout = 5 * time.Second

// cancelTurn asks the agent to cancel the exact turn
// admitted by this session.
func (s *Session) cancelTurn(ctx context.Context) {
	id := agent.TurnID(s.lifecycle.currentTurn.Load())
	if id == 0 {
		return
	}
	cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sessionCancelTimeout)
	defer cancel()
	requestTurnCancellation(cancelCtx, s.agent, id)
}

// Run blocks until the user quits or Terminate is called.
// Terminate may be called before Run. Run may be called once.
// If the process continues after any OnInteractiveExit hook,
// Run closes admission, waits for accepted operations, and
// requests and awaits acknowledgment of cancellation of the
// exact TUI-admitted turn when one exists. It neither waits
// for the turn's terminal completion nor shuts down the
// Agent; the caller owns bounded Agent shutdown and draining.
// A non-nil *Rewind means the caller must reopen the session.
func (s *Session) Run(ctx context.Context) (*Rewind, error) {
	rewind, _, err := s.run(ctx)
	return rewind, err
}

func (s *Session) run(ctx context.Context) (*Rewind, string, error) {
	if !s.started.CompareAndSwap(false, true) {
		return nil, "", errSessionAlreadyRun
	}
	dtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	options := append([]tea.ProgramOption{}, s.options...)
	s.program = tea.NewProgram(s.initial, append(options, tea.WithContext(dtx))...)
	var (
		continuations    chan os.Signal
		continuationDone chan struct{}
	)
	if !s.headless {
		continuations = make(chan os.Signal, 1)
		continuationDone = make(chan struct{})
		signal.Notify(continuations, syscall.SIGCONT)
		go func() {
			defer close(continuationDone)
			pending := false
			for {
				if !pending {
					select {
					case <-dtx.Done():
						return
					case <-continuations:
						pending = true
					}
				}

				accepted := make(chan bool, 1)
				s.program.Send(continuationMsg{accepted: accepted})
				select {
				case <-dtx.Done():
					return
				case handled := <-accepted:
					if handled {
						pending = false
						continue
					}
				}

				retry := time.NewTimer(100 * time.Millisecond)
				select {
				case <-dtx.Done():
					retry.Stop()
					return
				case <-continuations:
				case <-retry.C:
				}
				retry.Stop()
			}
		}()
	}
	type programResult struct {
		model tea.Model
		err   error
	}
	programDone := make(chan programResult, 1)
	go func() {
		final, err := s.program.Run()
		programDone <- programResult{model: final, err: err}
	}()
	admission := s.lifecycle.admission
	var work sync.WaitGroup
	for {
		select {
		case <-admission:
			s.program.Quit()
			admission = nil
		case request := <-s.lifecycle.operations:
			work.Go(func() { request.result <- request.run(dtx) })
		case result := <-programDone:
			s.lifecycle.closeAdmission()
			cancel(errSessionClosed)
			m, _ := result.model.(model)
			if !s.headless && result.err == nil && m.interactiveExit != 0 && s.onInteractiveExit != nil {
				s.onInteractiveExit(m.interactiveExit)
			}
			if !s.headless {
				signal.Stop(continuations)
				<-continuationDone
			}
			work.Wait()
			s.cancelTurn(ctx)
			s.lifecycle.stopWorking()
			close(s.lifecycle.done)
			if m.rewind != nil {
				return m.rewind, "", result.err
			}
			if m.invocationInput != "" {
				err := errors.Join(result.err, m.invocationErr, context.Cause(ctx))
				if err == nil && !m.invocationComplete {
					err = errHeadlessIncomplete
				}
				return nil, m.invocationFinal, err
			}
			return nil, "", result.err
		}
	}
}

// Submit admits text to the session reducer without waiting for
// inference.
func (s *Session) Submit(ctx context.Context, text string) SubmitKind {
	return s.submit(ctx, submission{source: submitBrowser, text: text})
}

// SubmitFeedback admits an explicit browser send to the open feedback form.
func (s *Session) SubmitFeedback(ctx context.Context, text string) SubmitKind {
	return s.submit(ctx, submission{source: submitBrowserFeedback, text: text})
}

func (s *Session) submit(ctx context.Context, in submission) SubmitKind {
	if ctx.Err() != nil {
		return SubmitCanceled
	}
	if !s.lifecycle.ready.Load() {
		return SubmitUnavailable
	}
	select {
	case <-s.lifecycle.admission:
		return SubmitUnavailable
	case <-s.lifecycle.done:
		return SubmitUnavailable
	default:
	}

	ack := make(chan SubmitKind, 1)
	state := new(atomic.Uint32)
	message := submitMsg{
		submission: in,
		ack:        ack,
		state:      state,
	}
	delivered := make(chan struct{})
	go func() {
		s.program.Send(message)
		close(delivered)
	}()
	select {
	case <-delivered:
	case <-ctx.Done():
		if state.CompareAndSwap(submitPending, submitCanceled) {
			return SubmitCanceled
		}
		return <-ack
	case <-s.lifecycle.done:
		if state.CompareAndSwap(submitPending, submitCanceled) {
			return SubmitUnavailable
		}
		return <-ack
	}

	select {
	case result := <-ack:
		return result
	case <-ctx.Done():
		if state.CompareAndSwap(submitPending, submitCanceled) {
			return SubmitCanceled
		}
		return <-ack
	case <-s.lifecycle.done:
		if state.CompareAndSwap(submitPending, submitCanceled) {
			return SubmitUnavailable
		}
		return <-ack
	}
}

func newSessionLifecycle() sessionState {
	return sessionState{
		done:       make(chan struct{}),
		admission:  make(chan struct{}),
		operations: make(chan operationRequest),
	}
}

func (l *sessionState) startAdmission() {
	l.mu.Lock()
	l.admitting = true
	l.working.Store(true)
	l.mu.Unlock()
}

func (l *sessionState) finishAdmission() {
	l.mu.Lock()
	l.admitting = false
	l.mu.Unlock()
}

func (l *sessionState) queueTurn() {
	l.setQueued(true)
}

func (l *sessionState) setQueued(queued bool) {
	l.mu.Lock()
	l.queued = queued
	l.mu.Unlock()
}

func (l *sessionState) promoteQueued() {
	l.mu.Lock()
	l.queued = false
	l.admitting = true
	l.working.Store(true)
	l.mu.Unlock()
}

func (l *sessionState) stopWorking() {
	l.mu.Lock()
	l.admitting = false
	l.working.Store(false)
	l.mu.Unlock()
}

func (l *sessionState) acceptsWork() bool {
	select {
	case <-l.admission:
		return false
	case <-l.done:
		return false
	default:
		return true
	}
}

func (l *sessionState) closeAdmission() {
	l.admissionOnce.Do(l.closeAdmissionOnce)
}

func (l *sessionState) closeAdmissionOnce() {
	l.ready.Store(false)
	close(l.admission)
}

// responseMsg carries a finished turn and
// its producer identity.
type responseMsg struct {
	duration time.Duration
	text     string
	outcome  agent.TurnOutcome
	err      error
	turnID   agent.TurnID
}

const maxQueuedProgress = 64

type EventSink struct {
	queue *toolEventQueue
}

func NewEventSink() *EventSink {
	return &EventSink{queue: newToolEventQueue()}
}

func (s *EventSink) Publish(event agent.Event) {
	switch event.Kind {
	case agent.EventTool:
		s.queue.enqueue(event.Tool)
	case agent.EventSubagent:
		s.queue.enqueue(event.Subagent)
	case agent.EventContext:
		if event.Context.AgentID == "" {
			s.queue.enqueue(event.Context)
		}
	case agent.EventTurn:
		if event.Turn.AgentID == "" {
			s.queue.enqueue(event.Turn)
		}
	}
}

type toolEventQueue struct {
	mu             sync.Mutex
	pending        []tea.Msg
	progress       int
	contextPending bool
	ready          chan struct{}
}

func newToolEventQueue() *toolEventQueue { return &toolEventQueue{ready: make(chan struct{}, 1)} }

func (q *toolEventQueue) enqueue(msg tea.Msg) {
	q.mu.Lock()
	wasEmpty := len(q.pending) == 0
	if _, ok := msg.(agent.ContextEvent); ok {
		if q.contextPending {
			q.mu.Unlock()
			return
		}
		q.contextPending = true
	}
	if ev, ok := msg.(agent.TurnEvent); ok && ev.Phase == agent.TurnDelta {
		if n := len(q.pending); n > 0 {
			if prior, ok := q.pending[n-1].(agent.TurnEvent); ok && prior.Phase == agent.TurnDelta && prior.AgentID == ev.AgentID && prior.TurnID == ev.TurnID {
				prior.Delta += ev.Delta
				q.pending[n-1] = prior
				q.mu.Unlock()
				return
			}
		}
	}
	if ev, ok := msg.(agent.ToolEvent); ok && ev.Phase == agent.ToolProgress {
		if n := len(q.pending); n > 0 {
			if prior, ok := q.pending[n-1].(agent.ToolEvent); ok && prior.Phase == agent.ToolProgress && prior.CallID == ev.CallID {
				q.pending[n-1] = ev
				q.mu.Unlock()
				return
			}
		}
		if q.progress == maxQueuedProgress {
			q.mu.Unlock()
			return
		}
		q.progress++
	}
	q.pending = append(q.pending, msg)
	q.mu.Unlock()
	if wasEmpty {
		q.wake()
	}
}

func (q *toolEventQueue) wake() {
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

func (q *toolEventQueue) nextOrDone(done <-chan struct{}) tea.Msg {
	select {
	case <-q.ready:
	case <-done:
		return nil
	}
	q.mu.Lock()
	msg := q.pending[0]
	if _, ok := msg.(agent.ContextEvent); ok {
		q.contextPending = false
	}
	if ev, ok := msg.(agent.ToolEvent); ok && ev.Phase == agent.ToolProgress {
		q.progress--
	}
	q.pending[0] = nil
	q.pending = q.pending[1:]
	more := len(q.pending) > 0
	q.mu.Unlock()
	if more {
		q.wake()
	}
	return msg
}

type turnAdmissionMsg struct {
	id  agent.TurnID
	err error
}

type webURLMsg string

type editorKind int

const (
	editorChat editorKind = iota + 1
	editorSystemPrompt
	editorNotes
)

type editorFinishedMsg struct {
	kind editorKind
	err  error
}

type busPendingMsg struct{}

// busRetryMsg rechecks the bus after a
// failed turn's backoff. gen discards
// ticks scheduled before the latest
// turn ended.
type busRetryMsg struct{ gen int }

// busRetryDelays paces continuations after consecutive failed
// turns so a persistent error, such as a sealed journal, cannot
// restart turns in a tight loop. See #1420.
var busRetryDelays = []time.Duration{time.Second, 5 * time.Second}

type sessionReadyMsg struct{}

type runtimeStatusMsg struct {
	status agent.RuntimeStatus
	err    error
}

type runtimeRefreshMsg struct{}

type cancellationAskMsg struct {
	turnID    agent.TurnID
	cancelled bool
	err       error
}

type noticeMsg struct{ block block }

type fastToggleMsg struct {
	recursive bool
	mode      llm.SpeedMode
	requested llm.SpeedMode
	err       error
}

type effortSetMsg struct {
	effort llm.Effort
	err    error
}

type budgetSetMsg struct {
	budget int
	err    error
}

type systemPromptSetMsg struct {
	status     agent.RuntimeStatus
	generation uint64
	err        error
}

type focusedCancellationMsg struct {
	label     string
	cancelled bool
}

type submitSource uint8

const (
	submitTerminal submitSource = iota + 1
	submitBrowser
	submitBrowserFeedback
)

type submission struct {
	source submitSource
	text   string
}

const (
	submitPending uint32 = iota
	submitCanceled
	submitAdmitted
)

type submitMsg struct {
	submission submission
	ack        chan<- SubmitKind
	state      *atomic.Uint32
}

type (
	cancelMsg     struct{}
	cancelWorkMsg struct{}
	dismissMsg    struct{}
	pickMsg       struct{ index int }
)

func (m submitMsg) admit() bool {
	return m.state.CompareAndSwap(submitPending, submitAdmitted)
}

// SubmitKind classifies a submission at
// the reducer boundary.
type SubmitKind uint8

const (
	SubmitAccepted SubmitKind = iota + 1
	SubmitQueued
	SubmitInvalid
	SubmitCommand
	SubmitModalBusy
	SubmitQuota
	SubmitUnavailable
	SubmitCanceled
)

type overlay int

const (
	overlayNone overlay = iota
	overlayRewind
	overlayPicker
	overlayUsage
	overlayCancellationPicker
	overlayFeedback
)

type model struct {
	interactiveExit      InteractiveExit
	invocationInput      string
	invocationFinal      string
	invocationErr        error
	invocationComplete   bool
	invocationGeneration uint64
	agent                *agent.Agent
	agentReady           <-chan struct{}
	agentDone            <-chan struct{}
	events               *toolEventQueue
	lifecycle            *sessionState
	session              string
	webURL               string
	cwd                  string
	busPending           bool
	busFailures          int
	busRetrying          bool
	busRetryGen          int
	busPaused            bool
	busyElapsed          time.Duration
	workedText           string
	turnID               agent.TurnID
	admissionPending     bool
	earlyTurnEvents      map[agent.TurnID][]agent.TurnEvent

	chatEditPath   string // temp file for ctrl+g chat-buffer editor
	promptEditPath string

	claudeQuota          *float64
	loader               diskLoader
	sessionUsage         *supermarket.UsageTotals
	lifetimeUsage        *supermarket.UsageTotals
	usageStale           bool
	codexSelectedAccount string
	codexQuotas          map[string]proxy.CodexQuotaSnapshot
	codexQuotasStale     bool

	input          textarea.Model
	feedback       func(context.Context, string) (string, error)
	reportBug      func(context.Context, string) (string, error)
	glean          func(context.Context, string) (string, bool, error)
	btw            func(context.Context, string) (string, error)
	privatePending string
	privateSpin    spinner.Model
	privateResult  *privatePopup
	feedbackInput  textarea.Model
	spin           spinner.Model
	pastePending   []pastePayload // #120: out-of-band paste payloads keyed by marker
	pasteSeq       int            // monotonic counter to uniquify paste markers

	// lastKeyAt is the monotonic timestamp
	// of the previous tea.KeyMsg, used to
	// suppress premature submit when a
	// non-bracketed paste delivers CR as a
	// regular "enter" at paste speed. (#120)
	lastKeyAt time.Time

	promptParts   cortex.TokenBreakdown
	runtimeStatus agent.RuntimeStatus
	promptPending *pendingEditorSave
	promptSaveSeq uint64
	busy          bool
	// busyStart is the working-line
	// stopwatch epoch; every turn start
	// restamps it, so elapsed never carries
	// across turn boundaries.
	busyStart     time.Time
	cancelPending bool

	width  int
	height int
	ready  bool

	// liveResponse accumulates streamed
	// text deltas across every completion
	// of the running turn for the ephemeral
	// live region. Presentation-only: each
	// completion's text is journaled as
	// its own assistant record and replays
	// in model history, so the discard at
	// turn end (only the final text enters
	// scrollback) loses nothing. The error
	// path prints it as the partial reply.
	liveResponse string

	// liveTool holds the foreground tool
	// header rendered inline.
	liveTool *toolBlock

	history    []string // submitted prompts, newest last
	historyIdx int      // -1 = not browsing
	killBuf    string   // ctrl+k / ctrl+u kill text; ctrl+y yanks

	// queuedMessages bounds follow-up work
	// admitted during an active turn.
	queuedMessages     []queuedItem
	queuedMessageBytes int

	scrollback       *[]string // rendered blocks for viewport replay on repaint
	scrollbackBlocks *[]block

	registry                 registry // main + live subagents
	panelFocus               int      // -1 = input focused
	subagentTelemetryTicking bool

	overlay overlay

	rw               rewindState
	rewindGeneration uint64
	rewinding        bool
	rewind           *Rewind

	picker *picker

	cancellationPicker       *cancellationPicker
	cancellationStatus       string
	cancellationPickerGen    uint64
	cancellationOperationGen uint64

	modelPickerInFlight bool
	modelPickerLatest   *llm.Model

	compactionExpiryScheduled int
	compactionExpiredThrough  int
	compactionInFlight        bool
	compactionLatest          *int

	tools map[string]tools.Display // tool name -> display metadata
}

type pendingEditorSave struct {
	id   uint64
	text string
}

type queuedItem struct {
	source submitSource
	text   string
	at     time.Time
}

const (
	maxQueuedMessages     = 32
	maxQueuedMessageBytes = 256 * 1024
)

func newModel(a *agent.Agent, events *toolEventQueue, session, cwd string, p Params) model {
	ta := textarea.New()
	ta.SetPromptFunc(3, func(line int) string {
		if line == 0 {
			return ">  "
		}
		return "   "
	})
	ta.ShowLineNumbers = false
	ta.SetHeight(1)
	ta.Focus()
	ta.Cursor.SetMode(cursor.CursorStatic)
	// Drop the default cursor-line background. It
	// reads as an ugly block.
	ta.FocusedStyle.CursorLine = lipgloss.NewStyle()
	ta.FocusedStyle.Prompt = stylePrimary
	ta.BlurredStyle.Prompt = stylePrimary

	sp := spinner.New()
	sp.Spinner = spinner.Dot
	sp.Style = styleSpin

	m := model{
		agent:            a,
		runtimeStatus:    p.InitialStatus,
		events:           events,
		session:          session,
		cwd:              cwd,
		input:            ta,
		spin:             sp,
		historyIdx:       -1,
		loader:           newDiskLoader(newAccountingHTTPClient(), p.QuotaURL, p.UsageURL),
		scrollback:       &[]string{},
		scrollbackBlocks: &[]block{},
		registry:         newRegistry(),
		panelFocus:       -1,
		promptParts:      p.PromptBreakdown,
		tools:            p.Tools,
		feedback:         p.Feedback,
	}
	m.loader.claudeQuotaURL = p.ClaudeQuotaURL
	if a != nil {
		m.agentReady = a.Ready()
		m.reportBug = a.ReportBug
		m.glean = a.Glean
		m.btw = a.BTW
		m.agentDone = a.Done()
	}

	if p.Prefill != "" {
		m.input.SetValue(p.Prefill)
		m.input.CursorEnd()
	}

	// Seed the recall ring from the cross-session
	// history file (#161).
	if recent, err := RecentHistory(25); err == nil {
		for _, e := range recent {
			m.recordHistory(e.Message)
		}
	}

	return m
}

func (m model) tickSpinner() tea.Msg {
	if m.invocationInput != "" {
		return nil
	}
	return m.spin.Tick()
}

func (m model) Init() tea.Cmd {
	cmds := []tea.Cmd{m.listen(), m.listenBus()}
	if m.invocationInput == "" {
		cmds = append(cmds, m.fetchCodexQuotas(), m.fetchUsage(), m.fetchRuntimeStatus(), m.pollClaudeQuota(0))
	}
	if m.lifecycle != nil {
		cmds = append(cmds, func() tea.Msg { return sessionReadyMsg{} })
	}
	return tea.Batch(cmds...)
}

func (m model) fetchRuntimeStatus() tea.Cmd {
	if m.agent == nil || m.lifecycle == nil {
		return nil
	}
	return m.lifecycle.command(func(ctx context.Context) tea.Msg {
		status, err := requestRuntimeStatus(ctx, m.agent)
		return runtimeStatusMsg{status: status, err: err}
	})
}

func (m model) listenBus() tea.Cmd {
	if m.agentReady == nil {
		return nil
	}
	return m.waitBus
}

func (m model) waitBus() tea.Msg {
	select {
	case <-m.agentReady:
		return busPendingMsg{}
	case <-m.agentDone:
		return nil
	case <-m.sessionDone():
		return nil
	}
}

func (m model) sessionDone() <-chan struct{} {
	if m.lifecycle == nil {
		return nil
	}
	return m.lifecycle.done
}

func (m model) listen() tea.Cmd {
	if m.events == nil {
		return nil
	}
	return m.waitToolEvent
}

func (m model) waitToolEvent() tea.Msg {
	return m.events.nextOrDone(m.sessionDone())
}

func (m *model) setBusy(busy bool) {
	m.busy = busy
	if !busy {
		m.busyElapsed = 0
	}
}

func (m *model) prepareChat() {
	m.invocationGeneration++
	m.invocationFinal = ""
	m.setBusy(true)
	m.workedText = ""
	if m.lifecycle != nil {
		m.lifecycle.startAdmission()
	}
	m.turnID = 0
	m.admissionPending = true
	m.earlyTurnEvents = make(map[agent.TurnID][]agent.TurnEvent)
	m.busyStart = time.Now()
	m.busyElapsed = 0
	m.cancelPending = false
	m.liveResponse = ""
}

func (m model) chatCommand(request chatRequest) tea.Cmd {
	if m.agent == nil || m.lifecycle == nil {
		return nil
	}
	input := slices.Clone(request.deposit)
	if !request.continuation {
		input = []agent.BusMessage{{Role: llm.RoleUser, Content: request.text}}
	}
	a := m.agent
	return m.lifecycle.command(func(ctx context.Context) tea.Msg {
		submit := &agent.SubmitTurnRequest{
			Input:     input,
			Streaming: true,
			Response:  make(chan agent.SubmitTurnResponse, 1),
		}
		if err := a.Ask(ctx, submit); err != nil {
			return turnAdmissionMsg{err: err}
		}
		response := <-submit.Response
		if response.Err == nil {
			m.lifecycle.currentTurn.Store(uint64(response.ID))
		}
		return turnAdmissionMsg{id: response.ID, err: response.Err}
	})
}

func (m *model) send(text string) tea.Cmd {
	return m.chatCommand(chatRequest{text: text})
}

func (m *model) run(deposit ...agent.BusMessage) tea.Cmd {
	return m.chatCommand(chatRequest{
		deposit:      deposit,
		continuation: true,
	})
}

// handleBusPending latches that a deposit landed and,
// when no turn is in flight, asks the agent how much of
// the bus is still undrained. A running turn drains the
// bus itself, so the latch alone would start a spurious
// continuation.
func (m model) handleBusPending() (tea.Model, tea.Cmd) {
	m.workedText = ""
	m.busPending = true
	if m.busy || m.agent == nil {
		return m, nil
	}
	cmd := tea.Batch(m.notePause(), m.continueBus())
	return m, cmd
}

// notePause reports once per pause that
// bus input is being held.
func (m *model) notePause() tea.Cmd {
	if m.busFailures <= len(busRetryDelays) || !m.busPending || m.busPaused {
		return nil
	}
	m.busPaused = true
	return m.printBlock(hintBlock{"auto-continue paused after repeated errors; send a message to resume"})
}

// continueBus checks pending bus input
// immediately while turns succeed. After
// each consecutive failure it waits
// out one backoff before rechecking,
// and once the backoff is exhausted it
// leaves input pending until a later
// turn succeeds.
func (m *model) continueBus() tea.Cmd {
	switch {
	case m.busFailures == 0:
		if !m.busPending {
			return nil
		}
		return m.busPendingCommand()
	case m.busRetrying || m.busFailures > len(busRetryDelays):
		return nil
	}
	m.busRetrying = true
	m.busRetryGen++
	gen := m.busRetryGen
	return tea.Tick(busRetryDelays[m.busFailures-1], func(time.Time) tea.Msg { return busRetryMsg{gen} })
}

func (m model) busPendingCommand() tea.Cmd {
	a := m.agent
	if a == nil || m.lifecycle == nil {
		return nil
	}
	return m.lifecycle.command(func(ctx context.Context) tea.Msg {
		request := &agent.PendingInputRequest{Response: make(chan agent.PendingInput, 1)}
		if err := a.Ask(ctx, request); err != nil {
			return agent.PendingInput{}
		}
		return <-request.Response
	})
}

// startBusTurn begins the continuation that drains the bus. The caller must
// have confirmed undrained content.
func (m model) startBusTurn(input agent.PendingInput) (tea.Model, tea.Cmd) {
	if m.busy || m.agent == nil {
		return m, nil
	}
	hint := "notification received"
	if len(input.SenderSlugs) > 0 {
		hint = "message received from " + strings.Join(input.SenderSlugs, ", ")
	}
	m.busPending = false
	m.prepareChat()
	cmd := m.run()

	return m, tea.Batch(
		m.printBlock(hintBlock{hint}),
		cmd,
		m.tickSpinner,
	)
}

const maxScrollback = 500

func (m model) pendingConfigurationView() string {
	var labels []string
	if m.promptPending != nil {
		labels = append(labels, "<systemprompt")
	}
	return styleMuted.Render(strings.Join(labels, "  "))
}

func (m model) printLocalBlock(b block) tea.Cmd {
	s := m.scrollbackBlock(b)
	sb := append(*m.scrollback, s)
	if len(sb) > maxScrollback {
		sb = sb[len(sb)-maxScrollback:]
	}
	*m.scrollback = sb
	if m.scrollbackBlocks != nil {
		blocks := append(*m.scrollbackBlocks, b)
		if len(blocks) > maxScrollback {
			blocks = blocks[len(blocks)-maxScrollback:]
		}
		*m.scrollbackBlocks = blocks
	}
	return tea.Println(strings.TrimSuffix(s, "\n"))
}

func (m model) printBlock(b block) tea.Cmd {
	print := m.printLocalBlock(b)
	switch b := b.(type) {
	case hintBlock:
		return m.journalNotice(print, "hint", b.text)
	case errorBlock:
		return m.journalNotice(print, "error", b.msg)
	}
	return print
}

// NoticeDiagnostic names the journal
// diagnostic that holds a [Notice].
const NoticeDiagnostic = "notice"

// Notice is a line the harness showed
// outside the conversation: a slash
// command, a hint, or an error.
type Notice struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

func (m model) journalNotice(print tea.Cmd, kind, text string) tea.Cmd {
	if m.agent == nil || m.lifecycle == nil {
		return print
	}
	a := m.agent
	return tea.Sequence(print, m.lifecycle.command(func(ctx context.Context) tea.Msg {
		data, _ := json.Marshal(Notice{Kind: kind, Text: text})
		request := &agent.DiagnosticRequest{
			Name:     NoticeDiagnostic,
			Data:     data,
			Response: make(chan error, 1),
		}
		if a.Ask(ctx, request) == nil {
			<-request.Response
		}
		return nil
	}))
}

func (m model) scrollbackBlock(b block) string {
	s := b.render(m.width)
	if _, ok := b.(agentBlock); ok {
		return "\n" + s + "\n\n"
	}
	return s + "\n"
}

func (m model) rerenderScrollbackBlocks() {
	if m.scrollbackBlocks == nil || len(*m.scrollbackBlocks) != len(*m.scrollback) {
		return
	}
	for i, b := range *m.scrollbackBlocks {
		(*m.scrollback)[i] = m.scrollbackBlock(b)
	}
}

func (m model) repaint() tea.Cmd {
	if m.height <= 0 {
		return nil
	}
	blocks := *m.scrollback
	if len(blocks) == 0 {
		return tea.Println(strings.Repeat("\n", m.height-1))
	}
	used := 0
	start := len(blocks)
	for start > 0 && used < m.height {
		start--
		used += visualHeight(strings.TrimSuffix(blocks[start], "\n"), m.width)
	}
	content := strings.Join(blocks[start:], "")
	if pad := m.height - used; pad > 0 {
		content = strings.Repeat("\n", pad) + content
	}
	return tea.Println(strings.TrimSuffix(content, "\n"))
}

func visualHeight(s string, width int) int {
	n := 0
	for line := range strings.SplitSeq(s, "\n") {
		w := ansi.StringWidth(line)
		if w <= width || width <= 0 {
			n++
		} else {
			n += (w + width - 1) / width
		}
	}
	return n
}

func (m *model) restorePanelFocus(id string) {
	if id == "" {
		return
	}
	for i, row := range m.registry.rows {
		if row.key == id {
			m.panelFocus = i
			return
		}
	}
	m.panelFocus = -1
}

func (m *model) applyTurnEvent(event agent.TurnEvent) *responseMsg {
	switch event.Phase {
	case agent.TurnQueued, agent.TurnStarted:
	case agent.TurnDelta:
		if m.busy && !m.cancelPending {
			m.liveResponse += event.Delta
		}
	case agent.TurnFinished:
		response := &responseMsg{
			err:      event.Err,
			turnID:   event.TurnID,
			duration: event.Duration,
		}
		if event.Result != nil {
			response.text = event.Result.Text
			response.outcome = event.Result.Outcome
		}
		return response
	}
	return nil
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	next, cmd := m.update(msg)
	if n, ok := next.(model); ok && n.lifecycle != nil {
		n.lifecycle.live.Store(n.live())
	}
	return next, cmd
}

func (m model) live() *Live {
	live := &Live{
		Response:       m.liveResponse,
		PrivatePending: m.privatePending,
	}
	for _, item := range m.queuedMessages {
		live.Queued = append(live.Queued, item.text)
	}
	live.Notice = m.cancellationStatus
	for _, row := range m.registry.rows {
		r := Row{
			Depth: row.depth,
			Label: row.label,
			Task:  row.kind == kindTask,
		}
		if row.key != mainAgentID {
			r.Key = row.key
			r.Preview = strings.Join(row.previewLines(false), "\n")
		}
		switch {
		case row.key == mainAgentID && m.session != "":
			r.Label = m.session
		case row.effort != "":
			r.Label = fmt.Sprintf("%s (%s)", row.label, row.effort)
		}
		switch row.status {
		case statusIdle:
			r.Status = "idle"
		case statusWorking:
			r.Status = "working"
		case statusError:
			r.Status = "error"
		case statusDone:
			r.Status = "done"
		}
		c := rowCells(row)
		for _, cell := range []string{c.elapsed, c.model, c.ctx, c.rate} {
			if cell != "" {
				r.Meta = append(r.Meta, cell)
			}
		}
		live.Rows = append(live.Rows, r)
	}
	if row := m.registry.lastTerminal; row != nil {
		live.Terminal = row.label
		if row.terminalReason != "" {
			live.Terminal += " · terminal " + string(row.terminalReason)
		}
	}
	live.Status = m.statusFields()
	switch m.overlay {
	case overlayNone:
	case overlayRewind:
		live.Overlay = "rewind"
	case overlayPicker:
		live.Overlay = "picker"
		if m.picker != nil {
			rows := make([]Choice, len(m.picker.rows))
			for i, row := range m.picker.rows {
				rows[i].Label = row
			}
			live.Picker = &Picker{
				Title:   m.picker.title,
				Rows:    rows,
				Current: m.picker.current,
			}
		}
	case overlayUsage:
		live.Overlay = "usage"
		live.Text = ansi.Strip(strings.Join(m.usageLines(), "\n"))
	case overlayCancellationPicker:
		live.Overlay = "cancellation"
		if m.cancellationPicker != nil {
			live.Picker = &Picker{
				Title:   cancellationPickerTitle,
				Rows:    m.cancellationPicker.rows()[1:],
				Current: -1,
			}
		}
	case overlayFeedback:
		live.Overlay = "feedback"
	}
	if m.privateResult != nil {
		live.Overlay = m.privateResult.name
		live.Picker = nil
		live.Text = m.privateResult.text
	}
	return live
}

func (m model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	// slog.Debug("tui: Update", "msgType",
	// fmt.Sprintf("%T", msg))
	switch msg := msg.(type) {
	case headlessStatusMsg:
		return m.updateHeadlessStatus(msg)
	case headlessRefreshMsg:
		if msg.generation != m.invocationGeneration {
			return m, nil
		}
		return m, m.checkHeadless()
	case turnAdmissionMsg:
		if !m.admissionPending {
			return m, nil
		}
		m.admissionPending = false
		if m.lifecycle != nil {
			m.lifecycle.finishAdmission()
		}
		if msg.err != nil {
			return m.update(responseMsg{err: msg.err})
		}
		m.turnID = msg.id
		if m.lifecycle != nil {
			m.lifecycle.currentTurn.Store(uint64(msg.id))
		}
		events := m.earlyTurnEvents[msg.id]
		m.earlyTurnEvents = nil
		for _, event := range events {
			if response := m.applyTurnEvent(event); response != nil {
				return m.update(*response)
			}
		}
		if m.cancelPending {
			cancel := m.lifecycle.command(func(ctx context.Context) tea.Msg {
				cancelled, err := requestTurnCancellation(ctx, m.agent, msg.id)
				return cancellationAskMsg{
					turnID:    msg.id,
					cancelled: cancelled,
					err:       err,
				}
			})
			return m, cancel
		}
		return m, nil

	case agent.TurnEvent:
		if msg.AgentID != "" {
			return m, m.listen()
		}
		if m.admissionPending {
			m.earlyTurnEvents[msg.TurnID] = append(m.earlyTurnEvents[msg.TurnID], msg)
			return m, m.listen()
		}
		if msg.TurnID != m.turnID {
			return m, m.listen()
		}
		if response := m.applyTurnEvent(msg); response != nil {
			next, cmd := m.update(*response)
			return next, tea.Batch(cmd, m.listen())
		}
		return m, m.listen()

	case runtimeStatusMsg:
		if msg.err == nil {
			m.runtimeStatus = msg.status
		}
		return m, tea.Tick(250*time.Millisecond, func(time.Time) tea.Msg { return runtimeRefreshMsg{} })

	case webURLMsg:
		m.webURL = string(msg)
		return m, nil

	case forkPublishedMsg:
		return m, m.forkResult(msg)
	case rewindLoadedMsg:
		return m, m.rewindLoaded(msg)
	case rewoundMsg:
		return m, m.rewound(msg)

	case runtimeRefreshMsg:
		return m, m.fetchRuntimeStatus()

	case cancellationAskMsg:
		if msg.turnID != m.turnID {
			return m, nil
		}
		if msg.err != nil {
			m.cancelPending = false
			return m, m.printBlock(errorBlock{"cancel: " + msg.err.Error()})
		}
		if !msg.cancelled {
			m.cancelPending = false
			return m, m.printBlock(hintBlock{"nothing to cancel"})
		}
		return m, nil

	case noticeMsg:
		return m, m.printBlock(msg.block)

	case privateResultMsg:
		name := m.privatePending
		m.privatePending = ""
		if errors.Is(msg.err, agent.ErrCommandPrompt) {
			m.showPrivate(name, name+": "+msg.err.Error())
		} else if msg.err != nil && name == "bug" {
			m.showPrivate(name, "bug: submission not confirmed; check thatnealpatel/yah issues before retrying")
		} else if msg.err != nil {
			m.showPrivate(name, name+": request failed; try again")
		} else {
			m.showPrivate(name, msg.text)
		}
		return m, nil

	case feedbackSentMsg:
		if msg.err != nil {
			return m, m.printBlock(errorBlock{"feedback: " + msg.err.Error()})
		}
		return m, m.printBlock(hintBlock{"feedback: submitted"})

	case effortSetMsg:
		if msg.err != nil {
			return m, m.printBlock(errorBlock{"effort: " + msg.err.Error()})
		}
		m.runtimeStatus.Effort = msg.effort
		return m, m.printBlock(hintBlock{"effort set to " + string(msg.effort) + " for subsequent turns"})

	case budgetSetMsg:
		if msg.err != nil {
			return m, m.printBlock(errorBlock{"budget: " + msg.err.Error()})
		}
		m.runtimeStatus.ThinkingBudget = msg.budget
		return m, m.printBlock(hintBlock{"budget set to " + budgetLabel(msg.budget) + " for subsequent turns"})

	case systemPromptSetMsg:
		if m.promptPending == nil || msg.generation != m.promptPending.id {
			return m, nil
		}
		m.promptPending = nil
		if msg.err != nil {
			return m, m.printBlock(errorBlock{"system prompt: persist edit: " + msg.err.Error()})
		}
		m.runtimeStatus = msg.status
		return m, m.printBlock(hintBlock{fmt.Sprintf("system prompt updated (%d tokens)", msg.status.SystemPromptTokens)})

	case focusedCancellationMsg:
		if msg.cancelled {
			return m, m.printBlock(hintBlock{"cancelling " + msg.label})
		}
		return m, m.printBlock(hintBlock{msg.label + " is no longer active"})

	case agent.SystemProfileResult:
		if msg.Err != nil {
			return m, m.printBlock(errorBlock{"system: " + sanitizePreviewLine(msg.Err.Error())})
		}
		m.runtimeStatus = msg.Status
		return m, m.printBlock(hintBlock{fmt.Sprintf("system prompt updated (%d tokens)", msg.Status.SystemPromptTokens)})

	case fastToggleMsg:
		switch {
		case errors.Is(msg.err, agent.ErrFastUnavailable):
			return m, m.printBlock(hintBlock{msg.requested.String() + " is unavailable for " + m.runtimeStatus.Model.ModelID + "."})
		case msg.err != nil:
			return m, m.printBlock(hintBlock{strings.ToLower(msg.requested.String()) + ": " + msg.err.Error()})
		}
		m.runtimeStatus.SpeedMode = msg.mode
		m.runtimeStatus.SpeedRecursive = msg.recursive
		if msg.mode != llm.Standard {
			return m, m.printBlock(hintBlock{msg.mode.String() + " enabled for subsequent turns."})
		}
		return m, m.printBlock(hintBlock{msg.requested.String() + " disabled for subsequent turns."})

	case sessionReadyMsg:
		if m.lifecycle != nil {
			select {
			case <-m.lifecycle.admission:
			default:
				m.lifecycle.ready.Store(true)
			}
		}
		if m.invocationInput != "" && m.lifecycle.acceptsWork() {
			m.prepareChat()
			return m, m.send(m.invocationInput)
		}
		return m, nil

	case claudeQuotaMsg:
		m.claudeQuota = msg.quota
		return m, m.pollClaudeQuota(claudeQuotaRefreshInterval)

	case codexQuotaMsg:
		if msg.response != nil {
			m.codexSelectedAccount = msg.response.SelectedAccount
			m.codexQuotas = msg.response.Accounts
			m.codexQuotasStale = false
		} else if m.codexQuotas != nil {
			m.codexQuotasStale = true
		}
		return m, m.waitForCodexQuotas()

	case usageMsg:
		if msg.snapshot != nil {
			sessionUsage := msg.snapshot.Session
			lifetimeUsage := msg.snapshot.Lifetime
			m.sessionUsage = &sessionUsage
			m.lifetimeUsage = &lifetimeUsage
			m.usageStale = false
		} else if m.sessionUsage != nil || m.lifetimeUsage != nil {
			m.usageStale = true
		}
		return m, m.waitForUsage()

	case submitMsg:
		result := SubmitUnavailable
		next := m
		var cmd tea.Cmd
		admissionOpen := true
		if m.lifecycle != nil {
			select {
			case <-m.lifecycle.admission:
				admissionOpen = false
			default:
			}
		}
		if admissionOpen {
			if !msg.admit() {
				msg.ack <- SubmitCanceled
				return m, nil
			}
			next, cmd, result = m.reduceSubmission(msg.submission)
		}
		msg.ack <- result
		return next, cmd

	case cancelMsg:
		if m.privateResult != nil {
			return m, nil
		}
		return m.escCancel()

	case dismissMsg:
		if m.privateResult != nil {
			m.privateResult = nil
			return m, nil
		}
		if m.overlay == overlayNone {
			return m, nil
		}
		return m.update(tea.KeyMsg{Type: tea.KeyEsc})

	case cancelWorkMsg:
		if m.privateResult != nil {
			return m, nil
		}
		if m.overlay != overlayNone {
			return m, nil
		}
		return m, m.enterCancellationPicker()

	case pickMsg:
		if m.privateResult != nil {
			return m, nil
		}
		switch {
		case m.overlay == overlayPicker && m.picker != nil && msg.index >= 0 && msg.index < len(m.picker.rows):
			m.picker.cursor = msg.index
		case m.overlay == overlayCancellationPicker && m.cancellationPicker != nil && m.cancellationPicker.enabled(msg.index+1):
			m.cancellationPicker.cursor = msg.index + 1
		default:
			return m, nil
		}
		return m.update(tea.KeyMsg{Type: tea.KeyEnter})

	case tea.FocusMsg:
		return m, m.input.Cursor.Focus()

	case tea.BlurMsg:
		m.input.Cursor.Blur()
		return m, nil

	case tea.WindowSizeMsg:
		resized := m.ready && (msg.Width != m.width || msg.Height != m.height)
		m.width, m.height = msg.Width, msg.Height
		m.resizePrivate()
		m.input.SetWidth(m.width - styleInput.GetHorizontalFrameSize() - 1)
		var cmd tea.Cmd
		if !m.ready {
			m.ready = true
			cmd = m.printBlock(bannerBlock{
				session:      m.session,
				promptTokens: m.runtimeStatus.SystemPromptTokens,
				breakdown:    m.promptParts,
			})
		} else if resized && m.height > 0 {
			// Re-render width-sensitive blocks
			// before replaying them so their own
			// continuation markers survive a
			// narrower terminal.
			m.rerenderScrollbackBlocks()
			// A resize reflows the terminal grid under the
			// live region (tmux rewraps or rejoins the
			// previous frame's rows), which the inline
			// renderer's in-place repaint cannot survive.
			// Re-anchor exactly like ctrl+l. See #843.
			cmd = tea.Sequence(tea.ClearScreen, m.repaint())
		}
		// Keep focus within the current row
		// count; the registry only grows, but
		// clamp defensively so a stale index
		// can never index out of range.
		if m.panelFocus >= len(m.registry.rows) {
			m.panelFocus = len(m.registry.rows) - 1
		}
		return m, cmd

	case tea.KeyMsg:
		// Record inter-key gap for
		// non-bracketed paste burst detection.
		// (#120)
		prevKeyAt := m.lastKeyAt
		m.lastKeyAt = time.Now()

		if msg.String() == "ctrl+c" {
			m.interactiveExit = ExitEmergency
			return m, m.quit()
		}
		if m.privateResult != nil {
			return m, m.updatePrivate(msg)
		}
		if msg.String() == "ctrl+x" && m.overlay == overlayNone {
			return m, m.enterCancellationPicker()
		}
		// ctrl+s focuses the sub-panel from any mode.
		if msg.String() == "ctrl+s" {
			m.overlay = overlayNone
			m.panelFocus = 0
			return m, nil
		}

		// tab returns to the chat bar from any overlay or sub-panel.
		if msg.String() == "tab" && (m.overlay != overlayNone || m.panelFocus >= 0) {
			m.overlay = overlayNone
			m.picker = nil
			m.cancellationPicker = nil
			m.panelFocus = -1
			return m, nil
		}
		// While any overlay is active it
		// swallows all keys and returns early.
		// The switch preserves the historical
		// priority order (highest first).
		switch m.overlay {
		case overlayRewind:
			cmd, _ := m.updateRewind(msg)
			return m, cmd
		case overlayPicker:
			if m.picker == nil {
				m.overlay = overlayNone
				return m, nil
			}
			cmd, keepOpen := m.picker.update(&m, msg)
			if !keepOpen {
				m.overlay = overlayNone
				m.picker = nil
			}
			return m, cmd
		case overlayUsage:
			cmd, _ := m.updateUsage(msg)
			return m, cmd
		case overlayCancellationPicker:
			if m.cancellationPicker == nil {
				m.overlay = overlayNone
				return m, nil
			}
			return m, m.updateCancellationPicker(msg)
		case overlayFeedback:
			cmd, _ := m.updateFeedback(msg)
			return m, cmd
		case overlayNone:
		}
		// 'x' cancels a task or subagent from the sub-panel.
		if msg.String() == "x" {
			if cmd := m.cancelFocusedCommand(); cmd != nil {
				return m, cmd
			}
		}
		// Bracketed paste: multi-line
		// pastes become a placeholder tile;
		// single-line pastes fall through to
		// the textarea for inline insertion.
		// (#120)
		if msg.Paste && m.handlePaste(msg) {
			return m, nil
		}
		switch msg.String() {
		case "backspace":
			// If the cursor is at the ']' boundary
			// of an intact paste marker, delete
			// the whole marker and its payload.
			// (#120)
			if m.handlePasteBackspace() {
				return m, nil
			}
		case "tab":
			// While paste placeholders are
			// active, TAB expands them all in
			// place. Otherwise fall through so
			// the textarea inserts 4 spaces as
			// usual. (#120)
			if m.handlePasteTab() {
				return m, nil
			}
		case "esc":
			if m.busy {
				return m.escCancel()
			}
			// Otherwise esc releases sub-panel
			// focus back to the input.
			m.panelFocus = -1

			return m, nil
		case "enter":
			if m.panelFocus >= 0 && m.panelFocus < len(m.registry.rows) {
				row := m.registry.rows[m.panelFocus]
				if row.kind == kindTask {
					return m, nil
				}
			}
			// Non-bracketed paste: CR arriving
			// at paste speed is a newline, not
			// submit. (#120)
			if m.isBurstEnter(prevKeyAt) {
				m.input.InsertString("\n")
				m.resizeInput()
				return m, nil
			}
			return m.submit()
		case "ctrl+j", "shift+enter":
			m.input.InsertString("\n")
			m.resizeInput()
			return m, nil
		case "ctrl+o":
			return m, m.openNotesEditor()
		case "ctrl+g":
			// Open the current input buffer in
			// $EDITOR for comfortable multi-line
			// composition. The buffer round-trips
			// through a temp file; on a clean exit
			// it replaces the input, on failure
			// the original buffer is left intact.
			return m, m.openChatEditor()
		case "ctrl+p":
			return m, m.openSystemPromptEditor()
		case "ctrl+l":
			// Global repaint: clear the viewport
			// and replay recent chat blocks so
			// the live region is re-anchored at
			// the bottom with context preserved.
			// Rewind views already returned above.
			if m.height <= 0 {
				return m, nil
			}
			return m, tea.Sequence(tea.ClearScreen, m.repaint())
		case "ctrl+k":
			cur := cursorOffset(&m)
			val := m.input.Value()
			eol := strings.IndexByte(val[cur:], '\n')
			if eol < 0 {
				eol = len(val) - cur
			}
			m.killBuf = val[cur : cur+eol]
		case "ctrl+u":
			cur := cursorOffset(&m)
			val := m.input.Value()
			bol := strings.LastIndexByte(val[:cur], '\n') + 1
			m.killBuf = val[bol:cur]
		case "ctrl+y":
			if m.killBuf != "" {
				m.input.InsertString(m.killBuf)
				m.resizeInput()
			}
			return m, nil
		case "k":
			if m.panelFocus >= 0 {
				m.focusUp()
				return m, nil
			}
		case "j":
			if m.panelFocus >= 0 {
				m.focusDown()
				return m, nil
			}
		case "up":
			// Inside the panel, up walks toward
			// the main line and releases focus
			// back to the input past the top.
			// History recall keeps priority when
			// the input is focused, so prompt
			// recall is never lost.
			if m.panelFocus >= 0 {
				m.focusUp()
				return m, nil
			}
			// Up on an empty, non-browsing input during a turn pulls the queued
			// messages back into the editor (#590). restoreQueued reports false when
			// nothing is queued, so history recall below still works and the keypress
			// is never lost.
			if m.busy && m.historyIdx == -1 && strings.TrimSpace(m.input.Value()) == "" && m.restoreQueued() {
				return m, nil
			}
			if m.historyPrev() {
				return m, nil
			}
		case "down":
			// Down in an empty input that is not
			// browsing history engages sub-panel
			// focus at the main line; subsequent
			// downs walk down the agent lines.
			// Otherwise down drives history
			// recall.
			if m.panelFocus >= 0 {
				m.focusDown()
				return m, nil
			}
			if m.historyIdx == -1 && strings.TrimSpace(m.input.Value()) == "" {
				m.panelFocus = 0
				return m, nil
			}
			if m.historyNext() {
				return m, nil
			}
		}

	case cancellationPickerTickMsg:
		if m.overlay != overlayCancellationPicker || m.cancellationPicker == nil || msg.generation != m.cancellationPickerGen {
			return m, nil
		}
		return m, m.lifecycle.command(cancellationSnapshot(m.cancellationPicker.work, msg.generation))

	case cancellationSnapshotMsg:
		if m.overlay != overlayCancellationPicker || m.cancellationPicker == nil || msg.generation != m.cancellationPickerGen {
			return m, nil
		}
		m.cancellationPicker.refresh(msg.counts)
		return m, cancellationPickerTickCmd(msg.generation)

	case cancellationResultMsg:
		if msg.generation != m.cancellationOperationGen {
			return m, nil
		}
		m.cancellationStatus = cancellationComplete(msg.result)
		return m, nil

	case compactionSettingResultMsg:
		cmd := m.compactionSettingResult(msg)
		return m, cmd

	case modelPickerResultMsg:
		m.modelPickerInFlight = false
		next := m.nextModelSwap()
		if msg.err != nil {
			return m, tea.Batch(m.printBlock(errorBlock{"model: " + msg.err.Error()}), next)
		}
		m.runtimeStatus.Model = msg.model
		live := m.runtimeStatus.Model
		tokens := m.runtimeStatus.SystemPromptTokens
		if live.OpenRouterVariant != "" {
			return m, tea.Batch(m.printBlock(hintBlock{fmt.Sprintf("swapped to %s (route %s)", live.ModelID, live.OpenRouterVariant)}), next)
		}
		return m, tea.Batch(m.printBlock(hintBlock{fmt.Sprintf("swapped to %s (system prompt %d tokens)", live.ModelID, tokens)}), next)

	case responseMsg:
		if msg.turnID != 0 && msg.turnID != m.turnID {
			return m, nil
		}
		cancelled := m.cancelPending
		m.turnID = 0
		m.admissionPending = false
		m.earlyTurnEvents = nil
		if m.lifecycle != nil {
			m.lifecycle.currentTurn.Store(0)
		}
		m.cancelPending = false
		partial := m.liveResponse
		m.liveResponse = ""
		if m.invocationInput != "" {
			if msg.err != nil {
				m.invocationErr = msg.err
				return m, m.quit()
			}
			if msg.outcome == agent.TurnFinal {
				m.invocationFinal = msg.text
			}
		}

		var block tea.Cmd
		switch {
		case msg.err == nil && msg.outcome != agent.TurnYielded:
			block = m.printBlock(agentBlock{msg.text})
		case cancelled:
			block = m.printBlock(hintBlock{"cancelled"})
		case msg.err != nil && partial != "":
			block = tea.Sequence(
				m.printBlock(agentBlock{partial}),
				m.printBlock(hintBlock{"interrupted (partial reply)"}),
			)
		case msg.err != nil:
			block = m.printBlock(errorBlock{msg.err.Error()})
		case msg.outcome == agent.TurnYielded:
			block = nil
		}

		m.busRetrying = false
		if msg.err != nil && !cancelled {
			m.busFailures++
		} else {
			m.busFailures = 0
			m.busPaused = false
		}
		if len(m.queuedMessages) == 0 {
			m.setBusy(false)
			if msg.err == nil && (msg.outcome == agent.TurnFinal || msg.outcome == agent.TurnYielded) {
				m.workedText = "Worked for " + msg.duration.Round(time.Second).String()
			}
			if m.lifecycle != nil {
				m.lifecycle.stopWorking()
			}
			if m.agent == nil {
				return m, block
			}
			cmd := tea.Batch(tea.Sequence(block, m.notePause()), m.continueBus(), m.checkHeadless())
			return m, cmd
		}

		queued := m.takeQueuedMessages()
		prints := []tea.Cmd{block}
		texts := make([]string, len(queued))
		for i, item := range queued {
			prints = append(prints, m.printBlock(userBlock{item.text}))
			texts[i] = item.text
		}
		deposit := agent.BusMessage{
			Role:    llm.RoleUser,
			Content: strings.Join(texts, "\n\n"),
		}
		m.prepareChat()
		cmd := m.run(deposit)
		return m, tea.Batch(tea.Sequence(prints...), cmd, m.tickSpinner)

	case editorFinishedMsg:

		// ExecProcess on the inline renderer
		// leaves the pre-editor chrome frozen
		// at the top of the screen (the
		// double-paint). Capture the repaint
		// before the switch so editor-exit
		// hints are not duplicated in the
		// replay; the shared tail clears the
		// stale chrome and replays recent
		// chat blocks before whatever block
		// the handler printed.
		repaint := m.repaint()
		var (
			next tea.Model
			cmd  tea.Cmd
		)
		switch msg.kind {
		case editorNotes:
			next = m
			if msg.err != nil {
				cmd = m.printBlock(errorBlock{"notes: " + msg.err.Error()})
			}
		case editorChat:
			next, cmd = m.finishChatEditor(msg)
		case editorSystemPrompt:
			next, cmd = m.finishSystemPromptEditor(msg)
		default:
			next = m
			cmd = m.printBlock(errorBlock{fmt.Sprintf("editor: unknown kind %d", msg.kind)})
		}
		return next, tea.Sequence(tea.ClearScreen, repaint, cmd)

	case agent.ToolEvent:
		ev := msg
		focused := ""
		if m.panelFocus >= 0 && m.panelFocus < len(m.registry.rows) {
			focused = m.registry.rows[m.panelFocus].key
		}
		m.registry.applyTool(ev)
		m.restorePanelFocus(focused)
		// Flush streamed text before the
		// tool header so scrollback keeps
		// chronological order (#818).
		var flush tea.Cmd
		if ev.Phase == agent.ToolStart && ev.AgentID == "" {
			if strings.TrimSpace(m.liveResponse) != "" {
				flush = m.printBlock(agentBlock{m.liveResponse})
			}
			m.liveResponse = ""
		}
		if ev.TaskSlug != "" {
			if ev.Phase == agent.ToolPromoted && ev.AgentID == "" {
				m.liveTool = nil
			}
			var taskTick tea.Cmd
			if m.invocationInput == "" && (ev.Phase == agent.ToolStart || ev.Phase == agent.ToolPromoted) && !m.subagentTelemetryTicking && m.registry.hasLiveTimedRow() {
				m.subagentTelemetryTicking = true
				taskTick = subagentTelemetryTickCmd()
			}
			return m, tea.Batch(flush, m.listen(), taskTick)
		}
		if ev.Phase == agent.ToolProgress {
			return m, m.listen()
		}
		if ev.AgentID != "" {
			return m, m.listen()
		}
		display := m.tools[ev.Name]
		if ev.Unregistered {
			display = tools.Display{Verb: unregisteredToolLabel(ev.Name)}
		} else if display.Verb == "" {
			display.Verb = strings.TrimPrefix(ev.Name, tools.NamePrefix)
		}
		switch ev.Phase {
		case agent.ToolStart:
			m.liveTool = &toolBlock{verb: display.Verb, detail: ev.Detail}
			return m, tea.Batch(flush, m.listen())
		case agent.ToolDone:
			m.liveTool = nil
			cmds := []tea.Cmd{m.listen()}
			if ev.SubagentRecursive != nil {
				display.Formatter = tools.SubagentFormatter{Recursive: ev.SubagentRecursive}
			}
			card := completedToolBlock(ev, display)
			cmds = append(cmds, m.printBlock(card))
			return m, tea.Batch(cmds...)
		}
		return m, m.listen()

	case agent.ContextEvent:
		return m, m.handleContextEvent(msg)

	case compactionExpiryMsg:
		m.handleCompactionExpiry(msg.compactions)
		return m, nil

	case agent.SubagentEvent:
		focused := ""
		if m.panelFocus >= 0 && m.panelFocus < len(m.registry.rows) {
			focused = m.registry.rows[m.panelFocus].key
		}
		m.registry.applySubagent(msg, time.Now())
		m.restorePanelFocus(focused)
		var tick tea.Cmd
		if m.invocationInput == "" && !m.subagentTelemetryTicking && m.registry.hasLiveTimedRow() {
			m.subagentTelemetryTicking = true
			tick = subagentTelemetryTickCmd()
		}
		return m, tea.Batch(m.listen(), tick)

	case subagentTelemetryTickMsg:
		if !m.registry.hasLiveTimedRow() {
			m.subagentTelemetryTicking = false
			return m, nil
		}
		m.registry.updateSubagentElapsed(time.Now())
		return m, subagentTelemetryTickCmd()

	case busPendingMsg:
		next, cmd := m.handleBusPending()
		return next, tea.Batch(cmd, m.listenBus())

	case busRetryMsg:
		if !m.busRetrying || msg.gen != m.busRetryGen {
			return m, nil
		}
		m.busRetrying = false
		if m.busy || m.agent == nil {
			return m, nil
		}
		return m, m.busPendingCommand()

	case agent.PendingInput:
		if msg.Count == 0 {
			m.busPending = false
			return m, nil
		}
		return m.startBusTurn(msg)

	case spinner.TickMsg:
		if msg.ID != 0 && msg.ID == m.privateSpin.ID() {
			if m.privatePending == "" {
				return m, nil
			}
			var cmd tea.Cmd
			m.privateSpin, cmd = m.privateSpin.Update(msg)
			return m, cmd
		}
		if !m.busy {
			return m, nil
		}
		m.busyElapsed = max(time.Since(m.busyStart), 0)
		var cmd tea.Cmd
		m.spin, cmd = m.spin.Update(msg)
		return m, cmd
	}

	if m.panelFocus >= 0 {
		return m, nil
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	m.resizeInput()
	return m, cmd
}

const inputMaxRows = 6

func (m *model) resizeInput() {
	rows := min(max(visualHeight(m.input.Value(), m.input.Width()), 1), inputMaxRows)
	m.input.SetHeight(rows)
}

const historyMax = 100

func (m *model) recordHistory(text string) {
	if n := len(m.history); n > 0 && m.history[n-1] == text {
		m.historyIdx = -1
		return
	}
	m.history = append(m.history, text)
	if len(m.history) > historyMax {
		m.history = m.history[len(m.history)-historyMax:]
	}
	m.historyIdx = -1
}

func (m *model) historyPrev() bool {
	if len(m.history) == 0 {
		return false
	}
	// Only intercept when the user is not mid-edit, so up-arrow inside
	// a long pasted prompt still moves the textarea cursor.
	if m.historyIdx == -1 && strings.TrimSpace(m.input.Value()) != "" {
		return false
	}
	next := m.historyIdx - 1
	if m.historyIdx == -1 {
		next = len(m.history) - 1
	}
	if next < 0 {
		return true // already at the oldest, swallow the keypress
	}
	m.historyIdx = next
	m.input.SetValue(m.history[next])
	m.input.CursorEnd()
	return true
}

func (m *model) historyNext() bool {
	if m.historyIdx == -1 {
		return false
	}
	next := m.historyIdx + 1
	if next >= len(m.history) {
		m.historyIdx = -1
		m.input.Reset()
		return true
	}
	m.historyIdx = next
	m.input.SetValue(m.history[next])
	m.input.CursorEnd()
	return true
}

func (m *model) focusUp() {
	if m.panelFocus <= 0 {
		m.panelFocus = -1
		return
	}
	m.panelFocus--
}

func (m *model) focusDown() {
	if m.panelFocus < len(m.registry.rows)-1 {
		m.panelFocus++
	}
}

func (m model) submit() (tea.Model, tea.Cmd) {
	next, cmd, _ := m.reduceSubmission(submission{source: submitTerminal, text: m.input.Value()})
	return next, cmd
}

func (m model) reduceSubmission(in submission) (model, tea.Cmd, SubmitKind) {
	text := strings.TrimSpace(in.text)
	if text == "" {
		return m, nil, SubmitInvalid
	}
	input := text
	if m.rewinding || m.privateResult != nil {
		return m, nil, SubmitModalBusy
	}
	if in.source == submitBrowserFeedback {
		if m.overlay != overlayFeedback {
			return m, nil, SubmitModalBusy
		}
		m.feedbackInput.SetValue(text)
		cmd, _ := m.updateFeedback(tea.KeyMsg{Type: tea.KeyEnter})
		return m, cmd, SubmitCommand
	}
	feedbackChat := m.overlay == overlayFeedback && !strings.HasPrefix(text, "/")
	if in.source != submitTerminal && m.overlay != overlayNone && !feedbackChat {
		return m, nil, SubmitModalBusy
	}
	privateInput := strings.TrimLeftFunc(in.text, unicode.IsSpace)
	if in.source == submitTerminal {
		privateInput = strings.TrimLeftFunc(m.expandPastePayloads(privateInput), unicode.IsSpace)
	}
	if strings.HasPrefix(privateInput, "/") {
		privateInput = completeSlashCommand(privateInput)
		switch command := strings.Fields(privateInput)[0]; command {
		case "/btw", "/bug", "/doctor", "/glean":
			if m.privatePending != "" {
				return m, nil, SubmitModalBusy
			}
			cmd := m.submitPrivate(in, command, privateInput)
			return m, cmd, SubmitCommand
		}
	}
	if strings.HasPrefix(text, "/") {
		text = completeSlashCommand(text)
		if in.source == submitTerminal {
			m.consumeTerminalInput(text)
		}
		var echo tea.Cmd
		switch word := strings.Fields(text)[0]; {
		case word == "/rewind":
			// A journaled /rewind would become the
			// latest record it offers to rewind.
			echo = m.printBlock(userBlock{text})
		case slices.Contains(SlashCommands, word):
			echo = m.journalNotice(m.printBlock(userBlock{text}), "command", text)
		}
		cmd := m.handleSlash(text)
		return m, tea.Sequence(echo, cmd), SubmitCommand
	}
	if in.source == submitTerminal {
		text = m.expandPastePayloads(text)
	}
	if m.busy && !m.queueHasCapacity(text) {
		return m, nil, SubmitQuota
	}
	if in.source == submitTerminal {
		m.consumeTerminalInput(input)
	}
	if m.busy {
		m.queuedMessages = append(m.queuedMessages, queuedItem{
			source: in.source,
			text:   text,
			at:     time.Now(),
		})
		m.queuedMessageBytes += len(text)
		if m.lifecycle != nil {
			m.lifecycle.queueTurn()
		}
		return m, nil, SubmitQueued
	}

	m.prepareChat()
	cmd := m.send(text)

	return m, tea.Batch(
		m.printBlock(userBlock{text}),
		cmd,
		m.tickSpinner,
	), SubmitAccepted
}

func (m *model) consumeTerminalInput(text string) {
	m.pastePending = nil
	m.input.Reset()
	m.recordHistory(text)
	if err := AppendHistory(m.session, text); err != nil {
		slog.Debug("tui: history append failed", "err", err)
	}
}

func (m model) queueHasCapacity(text string) bool {
	return len(m.queuedMessages) < maxQueuedMessages &&
		len(text) <= maxQueuedMessageBytes-m.queuedMessageBytes
}

func (m *model) takeQueuedMessages() []queuedItem {
	queued := m.queuedMessages
	m.queuedMessages = nil
	m.queuedMessageBytes = 0
	if m.lifecycle != nil {
		m.lifecycle.promoteQueued()
	}
	return queued
}

func (m *model) quit() tea.Cmd {
	if m.lifecycle != nil {
		m.lifecycle.closeAdmission()
	}
	return tea.Quit
}

// SlashCommands lists every command a submission may name.
var SlashCommands = []string{
	"/rewind", "/fork", "/model", "/system", "/faster", "/autocompact",
	"/effort", "/budget", "/variant", "/usage", "/feedback", "/bug", "/glean", "/btw", "/doctor", "/exit",
}

func completeSlashCommand(text string) string {
	word := strings.Fields(text)[0]
	if matches := matchingCommands(word); len(matches) == 1 {
		return matches[0] + text[len(word):]
	}
	return text
}

func (m *model) handleSlash(text string) tea.Cmd {
	fields := strings.Fields(text)
	cmd := fields[0]
	hasArgs := len(fields) > 1
	switch cmd {
	case "/exit":
		m.interactiveExit = ExitOrderly
		return m.quit()
	case "/fork":
		if hasArgs {
			return m.printBlock(hintBlock{"usage: /fork"})
		}
		return m.forkCommand()
	case "/rewind":
		return m.rewindSlash(fields[1:])
	case "/model":
		// A swap must never race an in-flight
		// turn, so the picker gates on idle.
		if m.busy {
			return m.printBlock(hintBlock{"model: finish the current turn before swapping"})
		}
		m.enterModelPicker()
		return nil
	case "/system":
		if hasArgs {
			return m.printBlock(hintBlock{"usage: /system"})
		}
		return m.enterSystemPicker()
	case "/faster":
		if hasArgs {
			return m.printBlock(hintBlock{"usage: /faster"})
		}
		m.enterSpeedPicker()
		return nil
	case "/autocompact":
		return m.autocompactCommand(fields[1:])
	case "/effort":
		if !m.enterEffortPicker() {
			return m.printBlock(hintBlock{"effort: model capabilities not yet known"})
		}
		return nil
	case "/budget":
		if !m.enterBudgetPicker() {
			return m.printBlock(hintBlock{"budget: this model does not support a reasoning-token budget"})
		}
		return nil
	case "/variant":
		// The variant rides in the live model,
		// so it changes only through the swap
		// path and only while idle.
		if m.busy {
			return m.printBlock(hintBlock{"variant: finish the current turn before changing"})
		}
		if !m.enterVariantPicker() {
			return m.printBlock(hintBlock{"variant: only OpenRouter models have routing variants"})
		}
		return nil
	case "/feedback":
		m.enterFeedback()
		return nil
	case "/usage":
		// Read-only token-ledger overlay, same
		// partial-overlay mould as /rewind.
		// Always enterable; an empty ledger
		// renders the empty state.
		m.enterUsage()
		return nil
	}
	return m.printBlock(hintBlock{"unknown command " + cmd})
}

func (m model) escCancel() (tea.Model, tea.Cmd) {
	if !m.busy || m.agent == nil || m.cancelPending || m.lifecycle == nil {
		return m, nil
	}
	if m.admissionPending {
		m.cancelPending = true
		m.liveResponse = ""
		return m, m.printBlock(hintBlock{"cancelling"})
	}
	cancel := m.lifecycle.command(func(ctx context.Context) tea.Msg {
		cancelled, err := requestTurnCancellation(ctx, m.agent, m.turnID)
		return cancellationAskMsg{
			turnID:    m.turnID,
			cancelled: cancelled,
			err:       err,
		}
	})
	m.cancelPending = true
	m.liveResponse = ""
	return m, tea.Batch(cancel, m.printBlock(hintBlock{"cancelling"}))
}

func (m *model) openNotesEditor() tea.Cmd {
	path := filepath.Join(security.SessionDir, "human.md")
	f, err := os.OpenFile(path, os.O_CREATE, 0o600)
	if err != nil {
		return m.printBlock(errorBlock{"notes: " + err.Error()})
	}
	f.Close()
	return openEditor(editorNotes, path)
}

func (m *model) openChatEditor() tea.Cmd {
	f, err := os.CreateTemp("", "yah-chat-*.md")
	if err != nil {
		return m.printBlock(errorBlock{"edit: create temp file: " + err.Error()})
	}
	if _, err := f.WriteString(m.input.Value()); err != nil {
		f.Close()
		os.Remove(f.Name())
		return m.printBlock(errorBlock{"edit: write temp file: " + err.Error()})
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return m.printBlock(errorBlock{"edit: close temp file: " + err.Error()})
	}
	m.chatEditPath = f.Name()
	return openEditor(editorChat, f.Name())
}

func (m *model) finishChatEditor(msg editorFinishedMsg) (tea.Model, tea.Cmd) {
	path := m.chatEditPath
	m.chatEditPath = ""
	if path != "" {
		defer os.Remove(path)
	}
	if msg.err != nil {
		return m, m.printBlock(hintBlock{"edit: editor exited without saving (" + msg.err.Error() + "); buffer unchanged"})
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return m, m.printBlock(errorBlock{"edit: read temp file: " + err.Error()})
	}
	m.input.SetValue(strings.TrimRight(string(data), "\n"))
	m.input.CursorEnd()
	m.resizeInput()
	return m, nil
}

func (m *model) openSystemPromptEditor() tea.Cmd {
	content := m.runtimeStatus.SystemPrompt
	if m.promptPending != nil {
		content = m.promptPending.text
	}
	return m.openConfigEditor(editorSystemPrompt, "yah-system-prompt-*.md", "system prompt", content, &m.promptEditPath)
}

func (m *model) finishSystemPromptEditor(msg editorFinishedMsg) (tea.Model, tea.Cmd) {
	return m.finishConfigEditor(msg, "system prompt", &m.promptEditPath, m.applySystemPromptEdit)
}

func (m *model) applySystemPromptEdit(data []byte) (tea.Model, tea.Cmd) {
	prompt := string(data)
	m.promptSaveSeq++
	generation := m.promptSaveSeq
	m.promptPending = &pendingEditorSave{id: generation, text: prompt}
	a := m.agent
	admission := nextConfigurationAdmission(&m.lifecycle.promptAdmission)
	command := m.lifecycle.configurationCommand(func(ctx context.Context) tea.Msg {
		request := &agent.SystemPromptRequest{Prompt: prompt, Response: make(chan error, 1)}
		err := admission.ask(ctx, a, request, request.Response)
		var status agent.RuntimeStatus
		if err == nil {
			status, err = requestRuntimeStatus(ctx, a)
		}
		return systemPromptSetMsg{
			status:     status,
			generation: generation,
			err:        err,
		}
	})
	return m, command
}

func (m *model) openConfigEditor(kind editorKind, pattern, label, content string, path *string) tea.Cmd {
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return m.printBlock(errorBlock{label + ": create temp file: " + err.Error()})
	}
	if _, err := f.WriteString(content); err != nil {
		closeErr := f.Close()
		removeErr := os.Remove(f.Name())
		err = errors.Join(err, closeErr, removeErr)
		return m.printBlock(errorBlock{label + ": write temp file: " + err.Error()})
	}
	if err := f.Close(); err != nil {
		err = errors.Join(err, os.Remove(f.Name()))
		return m.printBlock(errorBlock{label + ": close temp file: " + err.Error()})
	}
	*path = f.Name()
	return openEditor(kind, f.Name())
}

func (m *model) finishConfigEditor(msg editorFinishedMsg, label string, path *string, apply func([]byte) (tea.Model, tea.Cmd)) (tea.Model, tea.Cmd) {
	name := *path
	*path = ""
	var (
		data    []byte
		readErr error
	)
	if msg.err == nil {
		data, readErr = os.ReadFile(name)
	}
	var removeErr error
	if name != "" {
		removeErr = os.Remove(name)
		if errors.Is(removeErr, os.ErrNotExist) {
			removeErr = nil
		}
	}
	if removeErr != nil {
		return m, m.printBlock(errorBlock{label + ": remove temp file: " + removeErr.Error()})
	}
	if msg.err != nil {
		return m, m.printBlock(hintBlock{label + ": editor exited (" + msg.err.Error() + ")"})
	}
	if readErr != nil {
		return m, m.printBlock(errorBlock{label + ": read temp file: " + readErr.Error()})
	}
	return apply(data)
}

func openEditor(kind editorKind, path string) tea.Cmd {
	parts := strings.Fields(os.Getenv("EDITOR"))
	if len(parts) == 0 {
		parts = []string{"vi"}
	}
	args := append(parts[1:], path)
	c := exec.Command(parts[0], args...)
	return tea.ExecProcess(c, func(err error) tea.Msg {
		return editorFinishedMsg{kind: kind, err: err}
	})
}

func matchingCommands(input string) []string {
	input = strings.TrimSpace(input)
	if !strings.HasPrefix(input, "/") {
		return nil
	}
	word := strings.Fields(input)[0]
	var names []string
	for _, c := range SlashCommands {
		if strings.HasPrefix(c, word) {
			names = append(names, c)
		}
	}
	return names
}

func (m model) View() string {
	if !m.ready {
		return ""
	}
	// Hairline bar spans the full terminal
	// width. resizeInput keeps the height
	// honest after Reset/SetValue paths
	// that ran outside the keystroke loop.
	m.resizeInput()

	input := m.input.View()
	if m.privatePending != "" {
		input = lipgloss.JoinHorizontal(lipgloss.Bottom, input, m.privateSpin.View())
	}
	bottom := styleInput.Width(m.width).Render(input)

	// Leading blank row keeps the live
	// region from hugging the last printed
	// block in scrollback.
	parts := []string{""}
	if m.workedText != "" {
		// Agent replies already end with a blank row in scrollback.
		if sb := *m.scrollback; len(sb) > 0 && strings.HasSuffix(sb[len(sb)-1], "\n\n") {
			parts = parts[:0]
		}
		parts = append(parts, hintBlock{m.workedText}.render(m.width))
	}
	if m.privateResult == nil {
		switch m.overlay {
		case overlayRewind:
			parts = append(parts, m.rewindView())
		case overlayPicker:
			if m.picker != nil {
				parts = append(parts, m.picker.view())
			}
		case overlayUsage:
			parts = append(parts, m.usageView())
		case overlayFeedback:
			parts = append(parts, m.feedbackView())
		case overlayCancellationPicker:
			if m.cancellationPicker != nil {
				parts = append(parts, m.cancellationPicker.view())
			}
		case overlayNone:
		}
	}
	if m.cancellationStatus != "" {
		parts = append(parts, styleHint.Render(m.cancellationStatus))
	}
	if m.liveTool != nil {
		parts = append(parts, m.liveTool.render(m.width))
	}
	if strings.TrimSpace(m.liveResponse) != "" {
		parts = append(parts, agentBlock{m.liveResponse}.render(m.width))
	}
	if box := m.subagentBox(); box != "" {
		parts = append(parts, box, "")
	}
	if m.privateResult != nil {
		parts = append(parts, m.privateView())
	} else {
		parts = append(parts, m.workingLine())
	}
	// Pending queued messages sit last,
	// directly above the chat bar, so they
	// track with the live region instead of
	// freezing into scrollback (yah#66).
	if pq := m.pendingQueueView(); pq != "" {
		parts = append(parts, "", pq)
	}
	if pending := m.pendingConfigurationView(); pending != "" {
		parts = append(parts, pending)
	}
	parts = append(parts, bottom, m.statusBar(), m.subPanel())
	return strings.Join(parts, "\n")
}

func (m model) workingLine() string {
	if hint := strings.Join(matchingCommands(m.input.Value()), "  "); hint != "" {
		return styleHint.Width(m.width).PaddingLeft(1).Render(hint)
	}
	if m.busy {
		elapsed := shortDuration(m.busyElapsed)
		return " " + m.spin.View() + " " + styleHint.Render("working… ("+elapsed+")")
	}

	return ""
}

func (m model) pendingQueueView() string {
	if len(m.queuedMessages) == 0 {
		return ""
	}
	rows := make([]string, len(m.queuedMessages))
	for i, item := range m.queuedMessages {
		row := styleMuted.Render(rewindTimeHint(item.at)) + stylePrimary.Render(strings.ReplaceAll(item.text, "\n", " "))
		if w := m.width; w > 0 {
			row = lipgloss.NewStyle().MaxWidth(w).Render(row)
		}
		rows[i] = row
	}
	return strings.Join(rows, "\n")
}

func (m model) statusBar() string {
	status := m.runtimeStatus
	left := [3]string{
		" " + stylePrimaryBold.Render(status.Model.ModelID),
		" " + m.contextSegment(true) + "   " + m.compactionSegment(),
		" " + m.usageStatus(),
	}
	if status.Effort != "" {
		left[0] += " " + stylePrimary.Render("("+string(status.Effort)+")")
	}
	if status.ThinkingBudget > 0 {
		left[0] += "   " + statusField("think", humanCount(status.ThinkingBudget))
	}
	var right [3]string
	width := max(m.width, 0)
	profileSuffix := ""
	if profile := status.SystemProfile; profile != "" && profile != cortex.SystemProfileDefault {
		profileSuffix = " (" + sanitizePreviewLine(profile) + ")"
	}
	if room := width - lipgloss.Width(left[0]+right[0]+profileSuffix) - 6; room > 0 && m.cwd != "" {
		cwd := strings.ReplaceAll(shortenHome(m.cwd), "\n", " ")
		right[0] += "(" + stylePrimary.Render(ansi.TruncateLeft(cwd, max(0, lipgloss.Width(cwd)-room), "")) + ")"
	}
	right[0] += profileSuffix
	codexQuota := renderCodexQuotaStatus(m.selectedCodexQuota(), m.codexQuotasStale)
	if codexQuota != "" {
		right[2] = styleMuted.Render("cdx ") + codexQuota
	}
	if m.claudeQuota != nil {
		hint := formatClaudeQuota(*m.claudeQuota)
		combined := ""
		if codexQuota != "" {
			combined += styleMuted.Render("cdx ") + codexQuota + styleMuted.Render(" / ")
		}
		combined += statusField("ant", hint)
		if lipgloss.Width(left[2])+lipgloss.Width(combined)+4 <= width {
			right[2] = combined
		}
	}
	if status.TokPerSec > 0 {
		right[1] = statusField("rate", humanRate(status.TokPerSec))
	}
	if fast := renderFast(status.SpeedMode, status.SpeedRecursive); fast != "" {
		if right[1] != "" {
			right[1] = fast + "   " + right[1]
		} else {
			right[1] = fast
		}
	}
	if lipgloss.Width(left[1])+lipgloss.Width(right[1])+4 > width {
		left[1] = " " + m.contextSegment(false) + "   " + m.compactionSegment()
	}
	rows := make([]string, 3)
	for i := range rows {
		if width == 0 {
			continue
		}
		rightWidth := min(lipgloss.Width(right[i]), width-1)
		r := ansi.TruncateLeft(right[i], lipgloss.Width(right[i])-rightWidth, "")
		gap := min(3, width-1-rightWidth)
		leftWidth := width - 1 - rightWidth - gap
		rows[i] = statusCell(left[i], leftWidth) + strings.Repeat(" ", gap) + r + " "
	}
	return strings.Join(rows, "\n")
}

func (m model) statusFields() []string {
	status := m.runtimeStatus
	model := status.Model.ModelID
	if status.Effort != "" {
		model += " (" + string(status.Effort) + ")"
	}
	fields := []string{model, m.contextSegment(false), m.usageStatus()}
	if quota := renderCodexQuotaStatus(m.selectedCodexQuota(), m.codexQuotasStale); quota != "" {
		fields = append(fields, "cdx "+quota)
	}
	if m.claudeQuota != nil {
		fields = append(fields, "ant "+formatClaudeQuota(*m.claudeQuota))
	}
	if status.TokPerSec > 0 {
		fields = append(fields, "rate "+humanRate(status.TokPerSec))
	}
	if fast := renderFast(status.SpeedMode, status.SpeedRecursive); fast != "" {
		fields = append(fields, fast)
	}
	if status.ThinkingBudget > 0 {
		fields = append(fields, "think "+humanCount(status.ThinkingBudget))
	}
	if profile := status.SystemProfile; profile != "" && profile != cortex.SystemProfileDefault {
		fields = append(fields, sanitizePreviewLine(profile))
	}
	fields = append(fields, m.compactionSegment(), shortenHome(m.cwd))
	for i, field := range fields {
		fields[i] = ansi.Strip(field)
	}
	return fields
}

func statusField(label, value string) string {
	return styleMuted.Render(label+" ") + stylePrimary.Render(value)
}

func statusCell(text string, width int) string {
	text = ansi.Truncate(strings.ReplaceAll(text, "\n", " "), width, "…")
	return text + strings.Repeat(" ", max(width-lipgloss.Width(text), 0))
}

func (m model) contextSegment(meter bool) string {
	percent := m.contextFillPercent()
	text := styleMuted.Render("ctx ")
	if meter {
		filled := min((percent*8+50)/100, 8)
		text += stylePrimary.Foreground(accent).Render(strings.Repeat("▰", filled)+strings.Repeat("▱", 8-filled)) + " "
	}
	return text + stylePrimary.Render(fmt.Sprintf("%d%%", percent))
}

func renderFast(mode llm.SpeedMode, recursive bool) string {
	if mode == llm.Standard {
		return ""
	}
	label := "fast"
	if mode == llm.UltraFast {
		label = "ultrafast"
	}
	if recursive {
		label += "*"
	}
	return styleFast.Render(label)
}

func humanRate(r float64) string {
	if r < 10 {
		return fmt.Sprintf("%.1f tok/s", r)
	}
	return fmt.Sprintf("%.0f tok/s", r)
}

func humanCount[T ~int | ~int64](n T) string {
	switch {
	case n < 1000:
		return fmt.Sprintf("%d", n)
	case n < 10_000:
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	case n < 1_000_000:
		return fmt.Sprintf("%dk", n/1000)
	case n < 10_000_000:
		return fmt.Sprintf("%.1fm", float64(n)/1_000_000)
	case n < 1_000_000_000:
		return fmt.Sprintf("%dm", n/1_000_000)
	default:
		return fmt.Sprintf("%.1fb", float64(n)/1_000_000_000)
	}
}

func shortenHome(p string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	if p == home {
		return "~"
	}
	if t, ok := strings.CutPrefix(p, home+string(filepath.Separator)); ok {
		return filepath.Join("~", t)
	}
	return p
}

func unregisteredToolLabel(name string) string {
	return "unregistered tool: " + strconv.Quote(name)
}

func completedToolBlock(ev agent.ToolEvent, display tools.Display) toolBlock {
	detail := ev.Detail
	isError := ev.Terminal.Outcome != agent.OutcomeOK
	if display.Formatter != nil {
		output := ev.Output
		if isError {
			output = ""
		}
		if summary := display.Formatter.Summary(ev.Input, output); summary != "" {
			detail = summary
		}
	}
	return toolBlock{
		verb:    display.Verb,
		detail:  detail,
		isError: isError,
	}
}
