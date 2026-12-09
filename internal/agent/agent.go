package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"patel.codes/llm/internal/ant"
	"patel.codes/llm/internal/codex"
	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/dispatch"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/prompt"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
	"patel.codes/llm/internal/yfs"
)

var (
	ErrInferenceUnavailable  = errors.New("agent: inference unavailable")
	ErrModelsUnavailable     = errors.New("agent: model registry unavailable")
	ErrCatalogUnavailable    = errors.New("agent: frozen capability catalog unavailable")
	ErrSystemProfileLiteral  = errors.New("system profiles are unavailable with a literal system prompt")
	errInvalidJournalMessage = errors.New("agent: journal message contains invalid UTF-8")
)

// ErrConfigurationSuperseded reports that a newer editor save replaced a
// pending request.
var ErrConfigurationSuperseded = errors.New("agent: configuration superseded")

type ToolPhase string

const (
	ToolStart    ToolPhase = "start"
	ToolDone     ToolPhase = "done"
	ToolProgress ToolPhase = "progress"
)

type ToolEvent struct {
	SubagentRecursive *bool
	Phase             ToolPhase
	// CallID correlates the phases of one tool call.
	CallID string
	// AgentID is the stable journal and
	// dispatch identity of the call's owner.
	AgentID  string
	TaskSlug string

	Name      string
	Detail    string
	Input     jsontext.Value
	Output    string
	StartedAt time.Time
	Timeout   time.Duration

	Terminal Terminal

	Stats SubagentStats

	OriginalBytes int
}

// SubagentState is a stable plaintext
// child lifecycle state. Awaiting
// descendants is distinct from waiting
// because it must not notify the parent
// bus: the child is not blocked on
// steering. See #947.
type SubagentState string

const (
	SubagentPreparing           SubagentState = "waiting..."
	SubagentQueued              SubagentState = "queued"
	SubagentInference           SubagentState = "inference"
	SubagentToolExecution       SubagentState = "tool execution"
	SubagentWaiting             SubagentState = "waiting"
	SubagentAwaitingDescendants SubagentState = "awaiting descendants"
	SubagentFinalizing          SubagentState = "finalizing"
)

// SubagentTerminalReason is a stable
// plaintext completion classification.
type SubagentTerminalReason string

const (
	SubagentTerminalNormalCompletion SubagentTerminalReason = "normal completion"
	SubagentTerminalTimeout          SubagentTerminalReason = SubagentTerminalReason(store.DispatchTimeout)
	SubagentTerminalCancellation     SubagentTerminalReason = "cancellation"
	SubagentTerminalStreamFailure    SubagentTerminalReason = "stream failure"
	SubagentTerminalError            SubagentTerminalReason = SubagentTerminalReason(store.DispatchError)
)

// SubagentStats carries per-child
// telemetry stamped at each [ToolEvent].
// Fields unavailable at sampling retain
// their zero values.
type SubagentStats struct {
	ModelName       string
	ContextPct      float64 // context fill [0,1]
	TokPerSec       float64 // output decode speed
	ElapsedSec      float64 // wall-clock seconds since child spawn
	Compactions     int     // cumulative context compactions for the child
	State           SubagentState
	StateElapsedSec float64
	TerminalReason  SubagentTerminalReason
}

// BusMessage is chat content carried
// on an [Agent]'s message bus. Control
// operations remain separate from bus
// messages.
type BusMessage struct {
	Role       llm.Role // journal provenance; zero means user
	Content    string   // the message text
	SenderSlug string
}

var (
	ErrAdmissionBusy   = errors.New("agent admission is busy")
	ErrFastUnavailable = errors.New("agent fast mode unavailable")
	ErrClosed          = errors.New("agent closed")
)

// TurnOutcome classifies a successfully completed chat.
type TurnOutcome uint8

const (
	TurnFinal TurnOutcome = iota + 1
	TurnYielded
	TurnToolCompleted
)

// ToolCompletion carries the successful
// terminal invocation.
type ToolCompletion struct {
	Call llm.ToolCall
	// Output is the journal-visible tool result.
	Output string
}

// TurnResult carries a final answer,
// yield, or terminal tool completion.
type TurnResult struct {
	Outcome    TurnOutcome
	Text       string
	Completion *ToolCompletion

	deferredFinal bool
}

type turnPolicy uint8

const (
	turnPolicyNormal turnPolicy = iota
	turnPolicyDeferFinal
	turnPolicyDrainDescendants
	turnPolicyCoordinateDescendants
)

type turnState uint8

const (
	turnPrepared turnState = iota
	turnRunning
	turnCommitting
	turnCommitted
	turnTerminal
)

type dispatchSelector interface {
	Select(context.Context, dispatch.Request) (*dispatch.Response, error)
}

// Agent is the conversation core. Each
// Agent serves exactly one session
// for its whole lifetime. Its owner
// serializes foreground conversation
// work.
type Agent struct {
	dispatch        dispatchSelector
	feedbackURL     string
	claudeQuotaURL  string
	forkSession     bool
	recursive       bool
	activeSubagents int
	liveTreeTasks   int
	capacityAdvised bool
	tools           []registeredTool
	scope           *tools.Scope
	root            string
	runtime         string
	harnessContext  string
	parent          *Agent
	parentID        string

	session                 string
	responsesConversationID string
	cacheDispatch           string
	httpClient              *http.Client
	ignoredProviders        []string
	models                  *llm.Registry
	catalog                 *llm.Catalog
	sink                    func(Event)
	bugReportURL            string
	bugReportDeposit        tools.DepositFunc
	persister               store.Persister
	promptNames             []string
	standingPolicy          string
	headless                bool

	id          string
	slug        string
	spawn       time.Time
	effort      llm.Effort
	turnTimeout time.Duration
	curator     *store.InferenceSettings

	busReady     chan struct{}
	done         chan struct{}
	cancelSignal chan error
	inbox        chan any

	// A turn-boundary hint for delivery
	// only; the owner still admits forks.
	forkDeliveryMayWait atomic.Bool

	// The fields below are the operational
	// state of one [Agent.Run]. New seeds
	// them before Run starts; from then on
	// Run is their only reader and writer,
	// so no lock guards them.
	phase                  ownerPhase
	tasks                  map[string]*taskState
	children               map[string]*Agent
	backgroundChildren     map[string]*backgroundChild
	bus                    []BusMessage
	pending                []*chatRequest
	current                *chatRequest
	nextTurnID             TurnID
	latestOutcome          TurnOutcome
	turnsCompleted         uint64
	foregroundDone         <-chan foregroundResult
	compactionCurrent      *compactionJob
	compactionPending      []*compactionOwnerRequest
	waiters                []chan error
	model                  *llm.Model
	provider               llm.Provider
	systemPrompt           string
	promptPolicy           store.PromptPolicy
	systemProfile          string
	history                []llm.Message
	view                   contextView
	compactionOverride     *int
	childCompactionDefault *int
	sessEffort             llm.Effort
	sessThinkingBudget     int
	sessSpeedMode          llm.SpeedMode
	sessSpeedRecursive     bool
	caps                   llm.Caps
	contextConfig          uint64
	contextFill            float64
	contextMetrics         bool
	lastProvider           string
	tokRate                tracker
	telemetry              runtimeTelemetry
	compactionStatus       CompactionStatus
	preflightRequired      bool
	status                 agentStatus

	nudgePending []*nudgeResult
	nudgeWorkers int
}

type agentStatus struct {
	state       SubagentState
	startedAt   time.Time
	stateAt     time.Time
	activeTool  activeToolCall
	active      bool
	modelName   string
	contextPct  float64
	tokPerSec   float64
	compactions int
}

const (
	tokRateWindow = 30 * time.Second // rolling average window for tok/sec
	tokRateRing   = 32               // recent tok/sec samples retained
)

type Params struct {
	Dispatch           dispatchSelector
	FeedbackURL        string
	ClaudeQuotaURL     string
	ForkSession        bool
	SpeedMode          llm.SpeedMode
	SpeedRecursive     bool
	RecursiveSpeedMode llm.SpeedMode
	Recursive          bool
	SessionID          string
	CacheDispatch      string
	Runtime            string
	Inference          *store.InferenceSettings
	Curator            *store.InferenceSettings
	HTTPClient         *http.Client
	// IgnoredProviders is caller-owned
	// read-only configuration shared for
	// the Agent lifetime.
	IgnoredProviders []string
	Models           *llm.Registry
	Catalog          *llm.Catalog
	Tools            []tools.Tool
	ID               string
	Slug             string
	Spawn            time.Time
	EffectiveEffort  llm.Effort
	TurnTimeout      time.Duration
	Root             string
	ProjectLocation  yfs.ProjectLocation
	Parent           *Agent
	InitialRecords   []store.Record
	InitialHistory   []llm.Message
	// InitialCompactions carries the
	// committed compaction count replayed
	// from the journal so a resumed Agent
	// continues counting.
	InitialCompactions int
	DurablePrompt      *llm.Message
	Persister          store.Persister
	// Sink is shared by the whole Agent tree
	// and must be safe for concurrent calls
	// and not block.
	Sink             func(Event)
	BugReportURL     string
	BugReportDeposit tools.DepositFunc
	PromptPolicy     store.PromptPolicy
	SystemProfile    string
	// StandingPolicy and Headless are the
	// immutable inputs [Agent.SwapModel]
	// rebuilds ordinary prompt guidance
	// from.
	StandingPolicy string
	Headless       bool
}

const defaultSpillThreshold = 0.02

// RegisteredToolNames returns the sorted names of configured
// tools, including tools added by agent composition. Tool names
// must be unique.
func RegisteredToolNames(configured []tools.Tool) ([]string, error) {
	composed, err := configuredAgentTools(configured)
	if err != nil {
		return nil, err
	}
	return toolNames(composed), nil
}

type registeredTool struct {
	tool           tools.Tool
	spillThreshold float64
}

func registerTool(tool tools.Tool) registeredTool {
	threshold := tool.Definition().SpillThreshold
	if threshold <= 0 {
		threshold = defaultSpillThreshold
	}
	return registeredTool{tool: tool, spillThreshold: threshold}
}

func New(ctx context.Context, p *Params) (*Agent, error) {
	root := p.Root
	if root == "" {
		var err error
		root, err = os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("agent tool directory: %w", err)
		}
	}
	harnessContext, err := cortex.HarnessContext(p.Runtime, root, p.ProjectLocation)
	if err != nil {
		return nil, err
	}
	return newAgent(ctx, p, root, harnessContext)
}

func newAgent(ctx context.Context, p *Params, root, harnessContext string) (*Agent, error) {
	if p.Inference == nil {
		return nil, ErrInferenceUnavailable
	}
	inference := *p.Inference
	if err := inference.Validate(); err != nil {
		return nil, fmt.Errorf("agent inference settings: %w", err)
	}
	curatorSettings := cloneInferenceSettings(p.Curator)
	configured, err := configuredAgentTools(p.Tools)
	if err != nil {
		return nil, err
	}
	registered := make([]registeredTool, len(configured))
	for i, tool := range configured {
		registered[i] = registerTool(tool)
	}
	cat := p.Catalog
	if !cat.Frozen() {
		return nil, ErrCatalogUnavailable
	}
	spawn := p.Spawn
	if spawn.IsZero() {
		spawn = time.Now()
	}
	var parentID string
	if p.Parent != nil {
		parentID = p.Parent.id
	}
	initialRecords := p.InitialRecords
	selector := p.Dispatch
	if selector == nil {
		selector = dispatch.Client{Models: p.Models, Catalog: cat}
	}
	a := &Agent{
		dispatch:                selector,
		feedbackURL:             p.FeedbackURL,
		claudeQuotaURL:          p.ClaudeQuotaURL,
		recursive:               p.Recursive,
		sessSpeedMode:           p.RecursiveSpeedMode,
		sessSpeedRecursive:      p.RecursiveSpeedMode != llm.Standard,
		responsesConversationID: codex.ConversationID(p.SessionID, p.ID),
		tools:                   registered,
		scope:                   tools.NewScope(root),
		root:                    root,
		parent:                  p.Parent,
		parentID:                parentID,
		session:                 p.SessionID,
		cacheDispatch:           p.CacheDispatch,
		runtime:                 p.Runtime,
		harnessContext:          harnessContext,
		httpClient:              p.HTTPClient,
		ignoredProviders:        p.IgnoredProviders,
		models:                  p.Models,
		catalog:                 cat,
		sink:                    p.Sink,
		bugReportURL:            p.BugReportURL,
		bugReportDeposit:        p.BugReportDeposit,
		persister:               p.Persister,
		forkSession:             p.ForkSession,
		promptNames:             toolNames(configured),
		standingPolicy:          p.StandingPolicy,
		headless:                p.Headless,
		id:                      p.ID,
		slug:                    p.Slug,
		spawn:                   spawn,
		effort:                  p.EffectiveEffort,
		turnTimeout:             p.TurnTimeout,
		curator:                 curatorSettings,
		busReady:                make(chan struct{}, 1),
		done:                    make(chan struct{}),
		cancelSignal:            make(chan error, 1),
		inbox:                   make(chan any),
	}
	if p.ForkSession {
		a.sessSpeedMode, a.sessSpeedRecursive = p.SpeedMode, p.SpeedRecursive
	}
	if err := a.prepareRuntime(ctx, inference); err != nil {
		return nil, err
	}
	history := slices.Clone(p.InitialHistory)
	if p.DurablePrompt != nil {
		history = []llm.Message{*p.DurablePrompt}
	}
	if p.ID != "" {
		// Child thresholds follow the current registry, not
		// historical inference.
		current, err := p.Models.Lookup(inference.Model.ModelID)
		if err != nil {
			return nil, err
		}
		a.childCompactionDefault = current.CompactionThreshold()
	}
	// Basic Persister implementations need not support durable
	// context or compaction; ContextPersister bootstraps the
	// durable projection before Run.
	if contextPersister, ok := p.Persister.(ContextPersister); ok {
		snapshot, err := contextPersister.SnapshotContext()
		if err != nil {
			return nil, err
		}
		if p.ID == "" && snapshot != nil {
			a.compactionOverride = snapshot.CompactionOverride
		}
		a.view = viewFromSnapshot(snapshot)
	}
	initialState := SubagentInference
	if p.ID != "" {
		initialState = SubagentQueued
	}
	status := agentStatus{
		state:       initialState,
		startedAt:   spawn,
		stateAt:     spawn,
		modelName:   inference.Model.ModelID,
		compactions: p.InitialCompactions,
	}
	if p.ID != "" {
		status.modelName = subagentModelName(&inference.Model)
	}
	a.model = &inference.Model
	a.systemPrompt = inference.SystemPrompt
	a.promptPolicy = p.PromptPolicy
	a.systemProfile = p.SystemProfile
	if a.systemProfile == "" {
		a.systemProfile = cortex.SystemProfileDefault
	}
	a.history = history
	a.sessEffort = inference.Effort
	a.sessThinkingBudget = inference.ThinkingBudget
	a.lastProvider = latestObservedProvider(initialRecords)
	a.tokRate = newTracker(tokRateRing)
	a.status = status
	a.telemetry = runtimeTelemetry{compactions: p.InitialCompactions}
	return a, nil
}

func (a *Agent) newHelper(ctx context.Context, p Params) (*Agent, error) {
	p.Runtime = a.runtime
	return newAgent(ctx, &p, a.root, a.harnessContext)
}

func (a *Agent) Run(ctx context.Context) error {
	return a.run(ctx)
}

// ParseMainAgentTimeout parses the YAH_MAIN_AGENT_TIMEOUT
// value. Empty means no deadline.
func ParseMainAgentTimeout(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("YAH_MAIN_AGENT_TIMEOUT: %w", err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("YAH_MAIN_AGENT_TIMEOUT: must be positive, got %s", d)
	}
	return d, nil
}

var errMissingMainReplay = errors.New("missing main replay")

// ResumeParams carries the policy inputs
// used to resume a main agent.
type ResumeParams struct {
	// Curator carries current planning
	// settings, refreshed on resume.
	Curator          *store.InferenceSettings
	Replay           *store.Replay
	PromptNames      []string
	StandingPolicy   string
	Models           *llm.Registry
	Headless         bool
	SkipPromptRender bool
}

// Resume derives active inference and curator settings from current policy
// without mutating historical replay evidence.
func Resume(p ResumeParams) (store.RuntimeBaseline, *cortex.Parts, error) {
	if p.Replay == nil || p.Replay.Baseline == nil {
		return store.RuntimeBaseline{}, nil, errMissingMainReplay
	}
	if p.Models == nil {
		return store.RuntimeBaseline{}, nil, ErrModelsUnavailable
	}
	baseline := *p.Replay.Baseline
	runtime, captured := forkRuntime(p.Replay)
	baseline.PromptPolicy = runtime.PromptPolicy
	baseline.SystemProfile = runtime.SystemProfile
	if captured {
		baseline.Inference = runtime.Inference
		baseline.ForkSpeed = runtime.Speed
		baseline.ForkSpeedRecursive = runtime.SpeedRecursive
	}
	rebound, err := p.Models.Rebind(baseline.Inference.Model)
	if err != nil {
		return store.RuntimeBaseline{}, nil, fmt.Errorf("rebind resumed model: %w", err)
	}
	baseline.Inference.Model = *rebound
	baseline.Curator = p.Curator
	if captured || baseline.PromptPolicy == store.PromptLiteral || p.SkipPromptRender {
		baseline.Inference.SystemPrompt = runtime.Inference.SystemPrompt
		return baseline, &cortex.Parts{Base: baseline.Inference.SystemPrompt}, nil
	}
	parts, err := MainPromptParts(baseline.Inference.Model.Personality, p.PromptNames, p.StandingPolicy, p.Headless, baseline.SystemProfile)
	if err != nil {
		return store.RuntimeBaseline{}, nil, err
	}
	baseline.Inference.SystemPrompt = parts.String()
	return baseline, parts, nil
}

func MainPromptParts(personality string, names []string, standingPolicy string, headless bool, profile string) (*cortex.Parts, error) {
	parts, err := cortex.SystemPromptParts(personality, names, headless, profile)
	if err != nil {
		return nil, err
	}
	if standingPolicy != "" {
		parts.SystemRider = "\n\n" + prompt.NestMarkdownHeadings(standingPolicy, 2)
	}
	return &parts, nil
}

// prepareRuntime resolves the provider and reasoning capabilities for settings.
func (a *Agent) prepareRuntime(ctx context.Context, settings store.InferenceSettings) error {
	provider, err := buildProvider(settings, a.session, a.cacheDispatch, a.responsesConversationID, a.httpClient, a.ignoredProviders)
	if err != nil {
		return err
	}
	caps, err := a.catalog.Capabilities(ctx, &settings.Model)
	if err != nil {
		return fmt.Errorf("resolve reasoning capabilities for %q: %w", settings.Model.ModelID, err)
	}
	a.provider = provider
	a.caps = cloneCaps(caps)
	return nil
}

func buildProvider(settings store.InferenceSettings, session, dispatch, conversation string, client *http.Client, ignoredProviders []string) (llm.Provider, error) {
	cfg := &settings.Model
	if cfg.Backend == llm.Ant {
		return ant.New(ant.Config{
			Model:       cfg.ModelID,
			BaseURL:     cfg.BaseURL(),
			Session:     session,
			HTTPClient:  client,
			BackoffBase: cfg.RetryBackoffDuration(),
			Effort:      cfg.Effort,
		})
	}
	if cfg.Backend == llm.Codex {
		return buildCodexProvider(cfg, llm.Sampling(settings.Sampling), session, dispatch, conversation, client)
	}
	provider, err := llm.NewOpenAI(&llm.OpenAIParams{
		HTTPClient:       client,
		Model:            cfg,
		Sampling:         llm.Sampling(settings.Sampling),
		Session:          session,
		IgnoredProviders: ignoredProviders,
	})
	if err != nil {
		return nil, fmt.Errorf("configure backend router: %w", err)
	}
	return provider, nil
}

func buildCodexProvider(cfg *llm.Model, sampling llm.Sampling, session, dispatch, conversation string, client *http.Client) (llm.Provider, error) {
	baseURL, err := url.JoinPath(cfg.BaseURL(), "v1")
	if err != nil {
		return nil, fmt.Errorf("codex base URL: %w", err)
	}
	if client == nil {
		client = http.DefaultClient
	}
	return codex.New(&codex.Config{
		Model:          cfg.ModelID,
		BaseURL:        baseURL,
		Effort:         cfg.Effort,
		Sampling:       sampling,
		BackoffBase:    cfg.RetryBackoffDuration(),
		Session:        session,
		Dispatch:       dispatch,
		ConversationID: conversation,
		HTTPClient:     client,
	})
}

func (a *Agent) Complete(ctx context.Context, messages []llm.Message) (*llm.Response, error) {
	invocation := &invocationRequest{response: make(chan turnInput, 1)}
	if err := a.Ask(ctx, invocation); err != nil {
		return nil, err
	}
	input := <-invocation.response
	request := &llm.Request{
		SystemPrompt:    input.systemPrompt,
		Messages:        withHarnessContext(input.harnessContext, messages),
		Tools:           input.tools,
		MaxTokens:       input.model.MaxOutputTokens,
		ReasoningEffort: input.effort,
		ThinkingBudget:  input.thinkingBudget,
		SpeedMode:       input.speedMode,
	}
	started := time.Now()
	response, err := a.completeInvocation(ctx, input, request, nil)
	elapsed := time.Since(started)
	if response != nil {
		provider := ""
		if response.Provenance != nil {
			provider = response.Provenance.Provider
		}
		reply := make(chan struct{}, 1)
		event := &completionTelemetryEvent{
			usage:         response.Usage,
			inferElapsed:  elapsed,
			decodeElapsed: elapsed,
			completed:     err == nil,
			contextConfig: input.contextConfig,
			provider:      provider,
			reply:         reply,
		}
		if a.Ask(ctx, event) == nil {
			<-reply
		}
	}
	return response, err
}

// BTW answers a contextual question without changing the conversation.
func (a *Agent) BTW(ctx context.Context, question string) (string, error) {
	invocation := &invocationRequest{response: make(chan turnInput, 1)}
	if err := a.Ask(ctx, invocation); err != nil {
		return "", err
	}
	input := <-invocation.response
	request, baseline, err := btwRequest(input, question)
	if err != nil {
		return "", err
	}
	path, err := beginBTW(input.view.projection, baseline, request.Messages[len(request.Messages)-1])
	if err != nil {
		return "", err
	}
	response, err := a.completeInvocation(ctx, input, request, nil)
	if err != nil {
		return "", err
	}
	if err := validateBTWResponse(response); err != nil {
		return "", err
	}
	data, err := encodeBTWRecord(btwRecord{Type: "message", Message: &response.Message})
	if err != nil {
		return "", err
	}
	if err := store.AppendFile(path, data); err != nil {
		return "", err
	}
	return response.Text, nil
}

func (a *Agent) completeInvocation(ctx context.Context, input turnInput, request *llm.Request, stream llm.StreamCallback) (*llm.Response, error) {
	startedAt := time.Now()
	timeout := input.model.ChatTimeoutDuration()
	completionCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var (
		response *llm.Response
		err      error
	)
	if stream != nil {
		if provider, ok := input.provider.(llm.StreamingProvider); ok {
			response, err = provider.StreamComplete(completionCtx, request, stream)
		} else {
			response, err = input.provider.Complete(completionCtx, request)
		}
	} else {
		response, err = input.provider.Complete(completionCtx, request)
	}
	duration := time.Since(startedAt)
	cause := context.Cause(completionCtx)
	err = errors.Join(err, cause)
	slog.LogAttrs(completionCtx, slog.LevelDebug, "agent: completion finished",
		slog.Duration("duration", duration), slog.Duration("timeout", timeout),
		slog.String("model", input.model.ModelID), slog.String("backend", string(input.model.Backend)),
		slog.Any("context_cause", cause), slog.Any("err", err))
	return response, err
}

func (a *Agent) selectSystemProfile(name string) error {
	if err := a.canAdmit(); err != nil {
		return err
	}
	if a.operationalRunning() || a.pendingInputCount() != 0 || a.activeSubagents != 0 {
		return ErrAdmissionBusy
	}
	if a.promptPolicy == store.PromptLiteral {
		return ErrSystemProfileLiteral
	}
	if name == "" {
		name = cortex.SystemProfileDefault
	}
	parts, err := MainPromptParts(a.model.Personality, a.promptNames, a.standingPolicy, a.headless, name)
	if err != nil {
		return err
	}
	text := parts.String()
	if name == a.systemProfile && text == a.systemPrompt {
		return nil
	}
	notice := llm.YahHarness(fmt.Sprintf("System prompt profile %q is now active for subsequent replies. This announcement records a historical transition; follow the current system prompt rather than historical prompt guidance.", name))
	return a.applyConfigurationMutation(&journalMutation{
		systemPrompt:  &text,
		systemProfile: &name,
		announcement:  notice,
		history:       []llm.Message{{Role: llm.RoleSystem, Text: notice}},
	})
}

func (a *Agent) applySystemPrompt(request *SystemPromptRequest) {
	request.Response <- a.applyConfigurationMutation(&journalMutation{systemPrompt: &request.Prompt})
}

type ownerPhase uint8

const (
	ownerAccepting ownerPhase = iota
	ownerDraining
	ownerCanceling
)

// run serializes Agent state and services
// admitted work until every obligation finishes.
func (a *Agent) run(ctx context.Context) error {
	workCtx, cancelWork := context.WithCancelCause(ctx)
	defer cancelWork(nil)
	nudgeCtx, cancelNudges := context.WithCancel(workCtx)
	defer cancelNudges()
	a.phase = ownerAccepting
	a.tasks = make(map[string]*taskState)
	a.children = make(map[string]*Agent)
	a.backgroundChildren = make(map[string]*backgroundChild)

	var (
		activeCompactionCtx context.Context
		pendingSystemPrompt *SystemPromptRequest
	)
	for a.running() {
		if a.phase != ownerCanceling && ctx.Err() != nil {
			a.enterCanceling(cancelWork, context.Cause(ctx))
		}
		if a.phase != ownerAccepting && pendingSystemPrompt != nil {
			cause := ErrClosed
			if a.phase == ownerCanceling {
				cause = context.Cause(workCtx)
			}
			pendingSystemPrompt.Response <- cause
			pendingSystemPrompt = nil
		}
		if started := a.startCompaction(workCtx); started != nil {
			activeCompactionCtx = started
		}
		if a.phase == ownerAccepting && a.current == nil {
			if pendingSystemPrompt != nil {
				a.applySystemPrompt(pendingSystemPrompt)
				pendingSystemPrompt = nil
			}
		}
		a.startNext(workCtx)
		if !a.running() {
			break
		}
		a.forkDeliveryMayWait.Store(pendingSystemPrompt == nil && a.forkIdle())
		var event any
		// Once cancellation wins, stop
		// selecting its permanently ready
		// signal.
		switch a.phase {
		case ownerAccepting, ownerDraining:
			select {
			case <-ctx.Done():
				a.enterCanceling(cancelWork, context.Cause(ctx))
				continue
			case event = <-a.inbox:
			case event = <-a.foregroundDone:
			}
		case ownerCanceling:
			select {
			case event = <-a.inbox:
			case event = <-a.foregroundDone:
			}
		}
		// Events follow lifecycle order from
		// owner control through shutdown.
		switch event := event.(type) {
		case nudgeEvaluationFinished:
			a.nudgeWorkers--
		case wakingNudgeEvaluated:
			a.nudgeWorkers--
			if a.phase == ownerAccepting && event.result != nil {
				a.nudgePending = append(a.nudgePending, event.result)
				a.signalReady()
			}
		// Owner queries and cancellation.
		case *forkRequest:
			a.handleFork(event, pendingSystemPrompt != nil)
		case *RuntimeStatusRequest:
			event.Response <- a.snapshotRuntimeStatus()
		case *lifecycleSnapshotRequest:
			event.Response <- a.snapshotLifecycle()
		case *CancelTurnRequest:
			event.Response <- a.cancelTurn(event.ID, errTurnCancelled)
		case *invocationRequest:
			event.response <- a.newTurnInput()
		case *PendingInputRequest:
			event.Response <- a.pendingInput()
		case *cancelingRequest:
			if a.phase != ownerCanceling {
				a.enterCanceling(cancelWork, event.cause)
			}
			event.response <- true
		case *cancelTaskRequest:
			event.response <- a.cancelTask(event.id)
		case *cancelScopeRequest:
			event.response <- a.cancelScope(event.scope)

		// Task and child requests.
		case *taskOpRequest:
			a.handleTaskOp(workCtx, event)
		case *taskListRequest:
			a.handleTaskList(event)
		case *childrenRequest:
			event.response <- a.childrenBySlug(event.slug)
		case *selectedNativeRequest:
			event.response <- a.selectNative(event)
		case *backgroundChildrenRequest:
			event.response <- a.backgroundChildrenBySlug(event.slug)
		case *messageRequest:
			event.response <- a.routeMessage(event)

		// Foreground admission and completion.
		case *SubmitTurnRequest:
			if err := a.canAdmit(); err != nil {
				event.Response <- SubmitTurnResponse{Err: err}
			} else {
				request := &chatRequest{
					streaming: event.Streaming, done: event.Done,
					cancelled: make(chan struct{}), initial: slices.Clone(event.Input),
					policy: turnPolicyNormal, state: turnRunning,
				}
				a.admitTurn(request)
				event.Response <- SubmitTurnResponse{ID: request.id}
			}
		case *chatRequest:
			if err := a.canAdmit(); err != nil {
				event.response <- foregroundResult{err: err}
			} else {
				a.admitTurn(event)
			}
		case foregroundResult:
			if a.current == nil {
				panic("agent: foreground completion without request")
			}
			request := a.current
			request.state = turnTerminal
			if errors.Is(event.err, ErrModelPreflight) {
				a.preflightRequired = true
			}
			a.finishTurn(request, event)
			a.current = nil
			a.foregroundDone = nil
			if a.pendingInputCount() != 0 {
				a.signalReady()
			}

		// Task and tool lifecycle.
		case taskProgress:
			for _, task := range a.tasks {
				if task.call.id == event.id {
					a.publishEvent(Event{Kind: EventTool, Tool: event.event})
					task.appendProgress(event.text)
					break
				}
			}
		case taskFinished:
			for slug, task := range a.tasks {
				if task.call.id == event.id {
					a.telemetry.toolTime += event.completed.elapsed
					a.telemetry.toolCalls++
					event.event.Stats = statusStats(a.status)
					a.publishEvent(Event{Kind: EventTool, Tool: event.event})
					a.appendBus(BusMessage{
						Role:       llm.RoleSystem,
						Content:    taskResultContent(task.call.slug, task.call.name, event.completed.terminal, event.completed.result),
						SenderSlug: task.call.slug,
					})
					delete(a.tasks, slug)
					a.reportTaskDelta(-1)
					break
				}
			}
		case *toolEventRequest:
			if a.status.state != SubagentFinalizing {
				now := time.Now()
				// Tool start precedes completion in lifecycle order.
				switch event.event.Phase {
				case ToolStart:
					a.status.activeTool = activeToolCall{
						id:        event.event.CallID,
						name:      event.event.Name,
						input:     slices.Clone(event.event.Input),
						startedAt: event.event.StartedAt,
					}
					a.status.active = true
					a.status.state = SubagentToolExecution
					a.status.stateAt = now
				case ToolDone:
					if a.status.active && a.status.activeTool.id == event.event.CallID {
						a.status.activeTool = activeToolCall{}
						a.status.active = false
						a.status.state = SubagentInference
						a.status.stateAt = now
						a.telemetry.toolTime += event.elapsed
						a.telemetry.toolCalls++
					}
				}
			}
			status := a.status
			event.event.Stats = statusStats(status)
			a.publishEvent(Event{Kind: EventTool, Tool: event.event})
			event.response <- status

		// Child lifecycle and telemetry.
		case *childStatusEvent:
			a.applyChildStatus(event)
		case *completionTelemetryEvent:
			if event.completed {
				a.telemetry.inferTime += event.inferElapsed
				if rate := decodeRate(event.usage, event.decodeElapsed); rate > 0 {
					a.tokRate.Record(rate)
				}
			}
			if event.contextConfig == a.contextConfig {
				if event.hasContextFill {
					a.contextMetrics = true
					a.contextFill = event.contextFill
				} else if !a.contextMetrics && event.usage.In > 0 {
					a.contextFill = cortex.NewBudget(a.model.ContextWindow, a.model.MaxOutputTokens).Fill(event.usage.In)
				}
			}
			if event.provider != "" {
				a.lastProvider = event.provider
			}
			fill, rate := a.statusTelemetry()
			a.status.contextPct = fill
			a.status.tokPerSec = rate
			event.reply <- struct{}{}
		case *taskDeltaRequest:
			a.applyTaskDelta(event.delta)
			event.response <- struct{}{}
		case *subagentSlotRequest:
			select {
			case <-event.cancelled:
				event.response <- errSubagentCancelled
				continue
			default:
			}
			if event.release {
				a.activeSubagents--
				a.adviseCapacity()
				event.response <- nil
			} else if err := a.canAdmit(); err != nil {
				event.response <- err
			} else if a.activeSubagents >= maxActiveSubagents {
				event.response <- errSubagentCapacity
			} else {
				a.activeSubagents++
				a.adviseCapacity()
				event.response <- nil
			}
		case *childAdmission:
			select {
			case <-event.cancelled:
				event.response <- errSubagentCancelled
				continue
			default:
			}
			admissionErr := a.canAdmit()
			if event.prepared {
				pending := a.backgroundChildren[event.id]
				if pending != nil && pending.preparing && a.phase != ownerCanceling {
					admissionErr = nil
					if event.background != nil {
						event.background.cancel = pending.cancel
					}
				} else {
					admissionErr = errSubagentCancelled
				}
			}
			if admissionErr != nil {
				event.response <- admissionErr
			} else {
				if event.background != nil {
					ctx := workCtx
					if !event.prepared {
						var cancel context.CancelCauseFunc
						ctx, cancel = context.WithCancelCause(workCtx)
						event.background.cancel = cancel
					}
					a.backgroundChildren[event.id] = event.background
					go event.start(ctx)
				} else {
					if pending := a.backgroundChildren[event.id]; pending != nil {
						for _, message := range pending.messages {
							event.child.appendBus(message)
						}
					}
					delete(a.backgroundChildren, event.id)
					a.children[event.id] = event.child
					go event.start(workCtx)
				}
				event.response <- nil
			}
		case childFinished:
			a.appendBus(event.message)
			delete(a.children, event.id)
			delete(a.backgroundChildren, event.id)

		// Compaction lifecycle.
		case *backgroundCompactionRequest:
			if a.phase == ownerAccepting && a.compactionCurrent == nil && !slices.ContainsFunc(a.compactionPending, func(request *compactionOwnerRequest) bool { return request.background }) {
				a.compactionPending = append(a.compactionPending, &compactionOwnerRequest{
					request: compactRequest{
						Kind:        ContextAttemptOpportunistic,
						measurement: event.measurement,
					},
					background: true,
				})
			}
			event.done <- struct{}{}
		case *compactionOwnerRequest:
			if err := a.canAdmit(); err != nil {
				if event.response != nil {
					event.response <- compactionResult{err: err}
				}
			} else {
				a.compactionPending = append(a.compactionPending, event)
			}
		case compactionPrepared:
			if a.compactionCurrent != event.job {
				panic("agent: compaction preparation without admission")
			}
			if cause := context.Cause(activeCompactionCtx); cause != nil {
				result := event.preparation.result
				result.response = normalizeCompactionResponse(result.response, cause)
				result.err = cause
				a.finishCompaction(event.job, result)
				activeCompactionCtx = nil
				break
			}
			if !event.preparation.ready {
				a.finishCompaction(event.job, event.preparation.result)
				activeCompactionCtx = nil
				break
			}
			begun, err := event.preparation.admission.persister.BeginContextCompaction(event.preparation.compactThroughSeq)
			if err != nil {
				result := event.preparation.result
				result.response = normalizeCompactionResponse(result.response, err)
				result.err = err
				a.finishCompaction(event.job, result)
				activeCompactionCtx = nil
				break
			}
			event.job.running = true
			a.compactionStatus = CompactionStatus{Running: true}
			a.publishEvent(Event{
				Kind: EventContext,
				Context: ContextEvent{
					AgentID:     a.id,
					Status:      a.compactionStatus,
					Compactions: a.telemetry.compactions,
				},
			})
			go func(ctx context.Context, job *compactionJob, preparation compactionPreparation, begun *store.ContextSnapshot) {
				finished := executeCompaction(ctx, a, preparation, begun)
				finished.job = job
				a.inbox <- finished
			}(activeCompactionCtx, event.job, event.preparation, begun)
		case compactionFinished:
			if a.compactionCurrent != event.job {
				panic("agent: compaction completion without admission")
			}
			result := event.result
			if result.err == nil {
				if cause := context.Cause(activeCompactionCtx); cause != nil {
					result.response = normalizeCompactionResponse(result.response, cause)
					result.err = cause
				} else {
					result = a.commitCompaction(activeCompactionCtx, event)
				}
			}
			a.finishCompaction(event.job, result)
			a.startCompactionAudit(nudgeCtx, result)
			activeCompactionCtx = nil
		case *cancelCompactionRequest:
			cancelled := false
			if index := slices.Index(a.compactionPending, event.request); event.request != nil && index >= 0 {
				a.compactionPending = slices.Delete(a.compactionPending, index, index+1)
				event.request.response <- compactionResult{err: event.cause}
				cancelled = true
			}
			if current := a.compactionCurrent; !cancelled && current != nil && (event.request == nil || current.response == event.request.response) {
				current.cancel(event.cause)
				cancelled = true
			}
			event.response <- cancelled

		// Journal and configuration mutations.
		case *journalMutation:
			a.applyJournalMutation(event)
			if event.final && event.turn != nil && event.turn.state == turnCommitted && a.parent != nil {
				a.enterDraining(cancelNudges)
			}
		case *EffortRequest:
			effort := event.Effort
			event.Response <- a.applyConfigurationMutation(&journalMutation{effort: &effort})
		case *ThinkingBudgetRequest:
			budget := event.Budget
			event.Response <- a.applyConfigurationMutation(&journalMutation{thinkingBudget: &budget})
		case *DiagnosticRequest:
			event.Response <- a.applyConfigurationMutation(&journalMutation{diagnostic: event.Name, data: event.Data})
		case *SystemPromptRequest:
			if err := a.canAdmit(); err != nil {
				event.Response <- err
				break
			}
			if pendingSystemPrompt != nil {
				pendingSystemPrompt.Response <- ErrConfigurationSuperseded
			}
			pendingSystemPrompt = event
		case *CompactionSettingRequest:
			setting := event.Setting
			switch {
			case setting >= a.model.ContextWindow:
				event.Response <- fmt.Errorf("%w: %d tokens must be less than the active model's context window (%d tokens)", ErrInvalidCompactionSetting, setting, a.model.ContextWindow)
			case a.id != "":
				event.Response <- ErrCompactionImmutable
			default:
				event.Response <- a.applyConfigurationMutation(&journalMutation{compactionSetting: &setting})
			}

		// Turn, bus, and work state.
		case *commitTurnRequest:
			accepted := event.turn.state == turnRunning && !event.turn.cancelRequested && event.cause == nil
			if accepted {
				event.turn.state = turnCommitted
			}
			event.response <- accepted
		case *busTakeRequest:
			event.response <- busBatch{
				messages: slices.Clone(a.bus),
				nudges:   slices.Clone(a.nudgePending),
			}
		case *busAckRequest:
			a.bus = slices.Delete(a.bus, 0, event.count)
			close(event.response)
		case *nudgeAckRequest:
			if index := slices.Index(a.nudgePending, event.result); index >= 0 {
				a.nudgePending = slices.Delete(a.nudgePending, index, index+1)
			}
			close(event.response)
		case *workRequest:
			current := work{
				tasks:        len(a.tasks),
				background:   a.backgroundChildrenBySlug(""),
				pendingInput: a.pendingInputCount(),
				children:     make([]*Agent, 0, len(a.children)),
			}
			for _, child := range a.children {
				current.children = append(current.children, child)
			}
			slices.SortFunc(current.children, func(left, right *Agent) int { return strings.Compare(left.slug, right.slug) })
			event.response <- current

		case *SystemProfileRequest:
			err := a.selectSystemProfile(event.Name)
			event.Response <- SystemProfileResult{Status: a.snapshotRuntimeStatus(), Err: err}

		case *SpeedModeRequest:
			result := SpeedModeResult{SpeedMode: a.effectiveSpeedMode(), Recursive: a.speedRecursive()}
			if err := a.canAdmit(); err != nil {
				result.Err = err
			} else if !a.model.SupportsSpeedMode(event.SpeedMode) {
				result.Err = fmt.Errorf("%w: %s", ErrFastUnavailable, a.model.ModelID)
			} else {
				speed, recursive := event.SpeedMode, event.Recursive
				if speed == llm.Standard || (a.sessSpeedMode == speed && a.sessSpeedRecursive == recursive) {
					speed, recursive = llm.Standard, false
				}
				if a.forkSession {
					if journal, ok := a.persister.(*store.Journal); ok {
						result.Err = journal.Append(store.Record{
							Type:               store.RecordForkSpeed,
							ForkSpeed:          speed,
							ForkSpeedRecursive: recursive,
						})
					}
				}
				if result.Err == nil {
					a.sessSpeedMode, a.sessSpeedRecursive = speed, recursive
				}
				result.SpeedMode = a.sessSpeedMode
				result.Recursive = a.sessSpeedRecursive
			}
			event.Response <- result

		// Bus admission.
		case *depositRequest:
			if err := a.canAdmit(); err != nil {
				event.response <- err
			} else {
				a.appendBus(event.message)
				event.response <- nil
			}

		// Model swap and shutdown.
		case *ModelSwapRequest:
			event.Response <- a.swapModel(workCtx, event.Model)
		case *ShutdownRequest:
			a.enterDraining(cancelNudges)
			a.waiters = append(a.waiters, event.Response)
			if event.Cancel {
				a.enterCanceling(cancelWork, event.Cause)
			}
		}
	}

	for _, waiter := range a.waiters {
		waiter <- nil
	}
	close(a.done)
	return nil
}

func (a *Agent) enterDraining(cancelNudges context.CancelFunc) {
	if a.phase != ownerAccepting {
		return
	}
	a.phase = ownerDraining
	cancelNudges()
}

// running keeps each tracked worker
// represented until its unconditional
// terminal handoff is consumed; terminal
// sends do not select on cancellation.
func (a *Agent) running() bool {
	return a.phase == ownerAccepting || a.operationalRunning()
}

func (a *Agent) operationalRunning() (b bool) {
	b = b || a.current != nil
	b = b || len(a.pending) != 0
	b = b || len(a.tasks) != 0
	b = b || len(a.children) != 0 || len(a.backgroundChildren) != 0
	b = b || a.compactionCurrent != nil
	b = b || len(a.compactionPending) != 0
	b = b || a.nudgeWorkers != 0
	return
}

func (a *Agent) effectiveEffort() llm.Effort {
	effort := a.sessEffort
	if effort == "" {
		effort = a.model.Effort
	}
	return llm.Clamp(effort, a.caps)
}

func (a *Agent) effectiveBudget() int {
	if !a.caps.SupportsBudget {
		return 0
	}
	if a.sessThinkingBudget != 0 {
		return a.sessThinkingBudget
	}
	return a.model.ThinkingBudget
}

func decodeRate(u llm.Usage, elapsed time.Duration) float64 {
	if u.Out > 0 && elapsed > 0 {
		return float64(u.Out) / elapsed.Seconds()
	}
	return 0
}

func (a *Agent) statusTelemetry() (float64, float64) {
	rate := a.tokRate.Mean(tokRateWindow)
	if rate == 0 {
		if sample, ok := a.tokRate.Last(); ok {
			rate = sample.V
		}
	}
	return a.contextFill, rate
}

func (a *Agent) effectiveSpeedMode() llm.SpeedMode {
	if !a.model.SupportsSpeedMode(a.sessSpeedMode) {
		return llm.Standard
	}
	return a.sessSpeedMode
}

func (a *Agent) speedRecursive() bool {
	return a.sessSpeedRecursive && a.model.SupportsSpeedMode(a.sessSpeedMode)
}

func (a *Agent) recursiveSpeedMode() llm.SpeedMode {
	if !a.sessSpeedRecursive {
		return llm.Standard
	}
	return a.sessSpeedMode
}

// newTurnInput fills the inference fields
// every invocation needs; [Agent.startNext]
// adds the fields scoped to one turn.
func (a *Agent) newTurnInput() turnInput {
	return turnInput{
		harnessContext:     a.harnessContext,
		model:              *a.model,
		provider:           a.provider,
		systemPrompt:       a.systemPrompt,
		contextConfig:      a.contextConfig,
		view:               a.view,
		tools:              toolDefsFor(a.tools),
		speedMode:          a.effectiveSpeedMode(),
		recursiveSpeedMode: a.recursiveSpeedMode(),
		effort:             a.effectiveEffort(),
		thinkingBudget:     a.effectiveBudget(),
	}
}

func (a *Agent) snapshotRuntimeStatus() RuntimeStatus {
	model := *a.model
	fill, rate := a.statusTelemetry()
	return RuntimeStatus{
		Model:              model,
		Sampling:           a.provider.Sampling(),
		SystemProfile:      a.systemProfile,
		ReasoningCaps:      cloneCaps(a.caps),
		SpeedMode:          a.effectiveSpeedMode(),
		SpeedRecursive:     a.speedRecursive(),
		Effort:             a.effectiveEffort(),
		ThinkingBudget:     a.effectiveBudget(),
		ContextFill:        fill,
		TokPerSec:          rate,
		Compactions:        a.telemetry.compactions,
		Compaction:         a.compactionStatus,
		CompactionSetting:  a.compactionThreshold(),
		SystemPrompt:       a.systemPrompt,
		SystemPromptTokens: a.provider.EstimateTokens(a.systemPrompt),
		agent:              a.status,
	}
}

func (a *Agent) snapshotLifecycle() LifecycleSnapshot {
	working := a.current != nil || len(a.pending) != 0
	pending := a.phase != ownerAccepting || a.pendingInputCount() != 0
	pending = pending || len(a.tasks) != 0 || len(a.children) != 0 || len(a.backgroundChildren) != 0
	pending = pending || a.compactionCurrent != nil || len(a.compactionPending) != 0
	pending = pending || a.nudgeWorkers != 0
	return LifecycleSnapshot{
		Working:            working,
		PendingWork:        pending || a.latestOutcome == TurnYielded,
		YieldedWithoutWork: a.latestOutcome == TurnYielded && !working && !pending,
		LatestFinal:        a.latestOutcome == TurnFinal,
		TurnsCompleted:     a.turnsCompleted,
	}
}

func (a *Agent) canAdmit() error {
	if a.phase != ownerAccepting {
		return ErrClosed
	}
	return nil
}

func (a *Agent) pendingInputCount() int { return len(a.bus) + len(a.nudgePending) }

func (a *Agent) pendingInput() PendingInput {
	input := PendingInput{Count: a.pendingInputCount()}
	for _, message := range a.bus {
		if slug := message.SenderSlug; slug != "" && !slices.Contains(input.SenderSlugs, slug) {
			input.SenderSlugs = append(input.SenderSlugs, slug)
		}
	}
	return input
}

func (a *Agent) admitTurn(request *chatRequest) {
	a.nextTurnID++
	request.id = a.nextTurnID
	a.latestOutcome = 0
	a.pending = append(a.pending, request)
	a.publishEvent(Event{Kind: EventTurn, Turn: TurnEvent{
		AgentID: a.id,
		TurnID:  request.id,
		Phase:   TurnQueued,
	}})
}

func (a *Agent) finishTurn(request *chatRequest, result foregroundResult) {
	if result.interrupted != nil {
		data, err := json.Marshal(result.interrupted)
		if err == nil {
			_, err = a.appendRecord(&journalMutation{diagnostic: completionAnomalyDiagnostic, data: data})
		}
		if err == nil && a.persister != nil {
			notice := llm.Message{
				Role: llm.RoleSystem,
				Text: llm.YahHarness("The previous turn was interrupted. Available partial response/tool evidence is recorded in this agent's harness transcript as completion_anomaly diagnostics. Inspect the latest such record under the supplied runtime directory if needed."),
			}
			var raw []byte
			raw, err = json.Marshal(notice)
			if err == nil {
				err = a.applyConfigurationMutation(&journalMutation{
					messages: []store.MessageInput{{Role: notice.Role, Msg: raw}},
					history:  []llm.Message{notice},
				})
			}
		}
		result.err = errors.Join(result.err, err)
	}
	a.turnsCompleted++
	a.latestOutcome = 0
	if result.err == nil && result.turn != nil {
		a.latestOutcome = result.turn.Outcome
	}
	completion := TurnCompletion{
		ID:     request.id,
		Result: result.turn,
		Err:    result.err,
	}
	a.publishEvent(Event{Kind: EventTurn, Turn: TurnEvent{
		AgentID:  a.id,
		TurnID:   request.id,
		Phase:    TurnFinished,
		Result:   result.turn,
		Err:      result.err,
		Duration: result.duration,
	}})
	if request.response != nil {
		request.response <- result
	}
	if request.done != nil {
		request.done <- completion
	}
}

func (a *Agent) appendBus(message BusMessage) {
	a.bus = append(a.bus, message)
	a.signalReady()
}

func (a *Agent) signalReady() {
	select {
	case a.busReady <- struct{}{}:
	default:
	}
}

// cancelTurn refuses running cancellation once a final
// response is committing.
func (a *Agent) cancelTurn(id TurnID, cause error) bool {
	if id == 0 && a.current != nil {
		id = a.current.id
	}
	if index := slices.IndexFunc(a.pending, func(request *chatRequest) bool { return request.id == id }); index >= 0 {
		request := a.pending[index]
		a.pending = slices.Delete(a.pending, index, index+1)
		request.state = turnTerminal
		a.finishTurn(request, foregroundResult{err: cause})
		if a.pendingInputCount() != 0 {
			a.signalReady()
		}
		return true
	}
	current := a.current
	if current == nil || current.id != id || current.state >= turnCommitting || current.cancelRequested {
		return false
	}
	current.cancelRequested = true
	current.cancelCause = cause
	close(current.cancelled)
	return true
}

func (a *Agent) cancelCurrent(cause error) bool {
	if a.current == nil {
		return false
	}
	return a.cancelTurn(a.current.id, cause)
}

func (a *Agent) finishPending(err error) {
	for _, request := range a.pending {
		request.state = turnTerminal
		a.finishTurn(request, foregroundResult{err: err})
	}
	a.pending = nil
}

func (a *Agent) cancelCompactions(cause error) {
	if a.compactionCurrent != nil {
		a.compactionCurrent.cancel(cause)
	}
	for _, request := range a.compactionPending {
		if request.response != nil {
			request.response <- compactionResult{err: cause}
		}
	}
	a.compactionPending = nil
}

// enterCanceling stops admission and cancels every in-flight obligation once;
// the loop keeps servicing until the task and child maps are empty.
func (a *Agent) enterCanceling(cancelWork context.CancelCauseFunc, cause error) {
	if a.phase == ownerCanceling {
		return
	}
	if cause == nil {
		cause = context.Canceled
	}
	a.phase = ownerCanceling
	select {
	case a.cancelSignal <- cause:
	default:
	}
	cancelWork(cause)
	a.cancelCurrent(cause)
	a.finishPending(cause)
	a.cancelCompactions(cause)
}

// turnBlocked reports whether the owner
// must hold the turn queue for the
// active turn, cancellation, or queued
// compaction work.
func (a *Agent) turnBlocked() (b bool) {
	b = b || a.current != nil
	b = b || len(a.pending) == 0
	b = b || a.phase == ownerCanceling
	b = b || len(a.compactionPending) != 0
	return
}

func (a *Agent) startNext(workCtx context.Context) {
	if a.turnBlocked() {
		return
	}
	a.current = a.pending[0]
	a.pending = a.pending[1:]
	request := a.current
	a.publishEvent(Event{Kind: EventTurn, Turn: TurnEvent{
		AgentID: a.id,
		TurnID:  request.id,
		Phase:   TurnStarted,
	}})
	input := a.newTurnInput()
	input.history = slices.Clone(a.history)
	input.contextFill = a.contextFill
	input.lastProvider = a.lastProvider
	input.preflight = a.preflightRequired
	input.curator = cloneInferenceSettings(a.curator)
	input.executor = newToolExecutor(a, input)
	a.preflightRequired = false
	finished := make(chan foregroundResult, 1)
	a.foregroundDone = finished
	ctx, cancel := workCtx, func() {}
	if a.turnTimeout > 0 {
		ctx, cancel = context.WithTimeoutCause(workCtx, a.turnTimeout, errTurnTimeout)
	}
	go func() {
		defer cancel()
		start := time.Now()
		result := runTurn(ctx, a, request, input)
		result.duration = time.Since(start)
		finished <- result
	}()
}

func (a *Agent) startCompaction(workCtx context.Context) context.Context {
	if a.compactionCurrent != nil || len(a.compactionPending) == 0 || a.phase == ownerCanceling {
		return nil
	}
	index := slices.IndexFunc(a.compactionPending, func(request *compactionOwnerRequest) bool { return request.foreground })
	if index < 0 {
		index = 0
	}
	request := a.compactionPending[index]
	a.compactionPending = slices.Delete(a.compactionPending, index, index+1)
	runCtx, cancel := context.WithCancelCause(workCtx)
	job := &compactionJob{
		response:   request.response,
		cancel:     cancel,
		background: request.background,
	}
	a.compactionCurrent = job
	contextPersister, _ := a.persister.(ContextPersister)
	admission := compactionAdmission{
		request:    request.request,
		view:       a.view,
		threshold:  a.compactionThreshold(),
		invocation: a.newTurnInput(),
		persister:  contextPersister,
	}
	if a.curator != nil {
		admission.curator = *a.curator
	}
	go func() {
		preparation := prepareCompaction(runCtx, admission)
		a.inbox <- compactionPrepared{job: job, preparation: preparation}
	}()
	return runCtx
}

func (a *Agent) finishCompaction(job *compactionJob, result compactionResult) {
	job.cancel(nil)
	if result.view.lastSeq() >= a.view.lastSeq() {
		a.view = result.view
	}
	if result.response.Outcome == ContextOutcomeCommitted {
		a.telemetry.compactions++
		a.status.compactions++
		if a.id != "" {
			a.publishEvent(Event{
				Kind: EventSubagent,
				Subagent: SubagentEvent{
					Phase:       SubagentCompacted,
					Recursive:   a.recursive,
					ID:          a.id,
					ParentID:    a.parentID,
					Compactions: a.status.compactions,
				},
			})
		}
	}
	if job.running {
		a.compactionStatus = CompactionStatus{Outcome: result.response.Outcome}
		a.publishEvent(Event{
			Kind: EventContext,
			Context: ContextEvent{
				AgentID:     a.id,
				Status:      a.compactionStatus,
				Compactions: a.telemetry.compactions,
			},
		})
	}
	if job.response != nil {
		job.response <- result
	}
	a.compactionCurrent = nil
}

func (a *Agent) cancelTask(id string) bool {
	for _, task := range a.tasks {
		if task.call.id == id && !task.cancelled {
			task.cancelled = true
			task.cancel(errTaskCancelled)
			return true
		}
	}
	return false
}

func (a *Agent) cancelScope(scope CancellationScope) bulkOwnerResponse {
	response := bulkOwnerResponse{background: a.backgroundChildrenBySlug("")}
	if scope != CancelAllSubagents {
		response.result.Attempted.Tasks = len(a.tasks)
		for _, task := range a.tasks {
			if !task.cancelled {
				task.cancelled = true
				task.cancel(errTaskCancelled)
				response.result.Succeeded.Tasks++
			}
		}
	}
	for _, child := range a.children {
		response.children = append(response.children, child)
	}
	return response
}

func (a *Agent) childrenBySlug(slug string) []*Agent {
	var matches []*Agent
	for _, child := range a.children {
		if child.slug == slug {
			matches = append(matches, child)
		}
	}
	return matches
}

// handleTaskOp answers the tool_task ops the owner completes by itself and
// replies exactly once on the request's own channel. Every refusal happens
// before a worker exists, so the task map is left untouched.
func (a *Agent) handleTaskOp(workCtx context.Context, event *taskOpRequest) {
	request := event.task
	request.Input = slices.Clone(request.Input)
	switch request.Op {
	case "start":
		// A draining or failed owner admits no task.
		if err := a.canAdmit(); err != nil {
			event.response <- tools.TaskResponse{
				Error: err,
			}
			return
		}
		// The breadth cap bounds live workers.
		if len(a.tasks) >= taskBreadthCap {
			event.response <- tools.TaskResponse{
				Error: fmt.Errorf("%w (%d); wait for a running task to finish or cancel one", errTaskLimit, taskBreadthCap),
			}
			return
		}
		// The slug keys the task map, so it is unique.
		if _, exists := a.tasks[request.Slug]; exists {
			event.response <- tools.TaskResponse{
				Error: fmt.Errorf("%w: %q", errDuplicateTaskSlug, request.Slug),
			}
			return
		}
		// Only a registered background tool is taskable.
		resolved := findRegisteredTool(a.tools, request.Tool)
		if resolved == nil {
			event.response <- tools.TaskResponse{
				Error: fmt.Errorf("unknown tool: %s", request.Tool),
			}
			return
		}
		if !taskable(resolved.tool) {
			event.response <- tools.TaskResponse{
				Error: fmt.Errorf("tool %q: %w", request.Tool, errNotTaskable),
			}
			return
		}
		input := request.Input
		if input == nil {
			input = jsontext.Value(`{}`)
		}
		timeout := taskTimeout(request.TimeoutSeconds)
		treq := toolRequest{
			AgentID: a.id,
			Tool:    request.Tool,
			Input:   input,
			Timeout: timeout,
		}
		call := newToolCall(treq.AgentID, request.Slug, request.Tool, input, timeout)
		run, cancel, stopTimeout := toolContext(workCtx, timeout)
		// The map entry is the join condition,
		// so it exists before the worker can
		// finish.
		a.tasks[request.Slug] = &taskState{
			call:   call,
			cancel: cancel,
		}
		a.reportTaskDelta(1)
		executor := newToolExecutor(a, a.newTurnInput())
		start := executor.toolEvent(call, ToolStart, "", completedToolCall{})
		a.publishEvent(Event{
			Kind: EventTool,
			Tool: start,
		})
		// The worker owns run from here and reports back through the
		// inbox.
		go executor.runTaskWorker(run, cancel, stopTimeout, treq, call)
		event.response <- tools.TaskResponse{}
	case "tail":
		// tail reads the worker's progress ring.
		task := a.tasks[request.Slug]
		if task == nil {
			event.response <- tools.TaskResponse{
				Error: fmt.Errorf("%w: %s", errNoTask, request.Slug),
			}
			return
		}
		lines := 20
		if request.Lines != nil && *request.Lines > 0 {
			lines = *request.Lines
		}
		output := strings.Join(task.tail(lines), "\n")
		event.response <- tools.TaskResponse{Output: output}
	default:
		event.response <- tools.TaskResponse{
			Error: fmt.Errorf("unknown op: %q", request.Op),
		}
	}
}

// handleTaskList answers the tool_task ops whose result
// depends on direct children. The owner only names the
// children it retains; a child's inbox is unbuffered, so
// the caller interrogates them outside the owner loop.
func (a *Agent) handleTaskList(event *taskListRequest) {
	request := event.task
	switch request.Op {
	case "list":
		// list pairs live task rows with children.
		reported := taskChildren{
			background: a.backgroundChildrenBySlug(""),
			children:   make([]*Agent, 0, len(a.children)),
			entries:    make([]tools.TaskListEntry, 0, len(a.tasks)),
		}
		for _, task := range a.tasks {
			reported.entries = append(reported.entries, tools.TaskListEntry{
				Slug:    task.call.slug,
				Tool:    task.call.name,
				Started: task.call.started,
			})
		}
		for _, child := range a.children {
			reported.children = append(reported.children, child)
		}
		event.response <- reported
	case "cancel":
		// The owner stops its own task; the
		// caller cancels the children it
		// reports.
		tasks := 0
		if task := a.tasks[request.Slug]; task != nil && !task.cancelled {
			task.cancelled = true
			task.cancel(errTaskCancelled)
			tasks = 1
		}
		event.response <- taskChildren{
			children:   a.childrenBySlug(request.Slug),
			background: a.backgroundChildrenBySlug(request.Slug),
			tasks:      tasks,
		}
	case "inspect":
		// inspect reports the children of one slug.
		event.response <- taskChildren{
			children:   a.childrenBySlug(request.Slug),
			background: a.backgroundChildrenBySlug(request.Slug),
		}
	default:
		event.response <- taskChildren{}
	}
}

func (a *Agent) applyChildStatus(event *childStatusEvent) {
	if a.status.state != SubagentFinalizing {
		now := time.Now()
		if event.state != "" && event.state != a.status.state {
			a.status.state = event.state
			a.status.stateAt = now
		}
		if event.state == SubagentFinalizing {
			a.status.activeTool = activeToolCall{}
			a.status.active = false
		}
		if event.telemetry {
			a.status.contextPct = event.contextPct
			a.status.tokPerSec = event.tokPerSec
		}
		a.status.compactions = max(a.status.compactions, event.compactions)
	}
	status := a.status
	if event.phase != 0 {
		a.publishEvent(Event{
			Kind: EventSubagent,
			Subagent: SubagentEvent{
				Phase:           event.phase,
				Recursive:       a.recursive,
				ID:              a.id,
				ParentID:        a.parentID,
				Slug:            a.slug,
				EffectiveEffort: a.effort,
				StartedAt:       a.spawn,
				Stats:           statusStats(status),
				Compactions:     event.compactions,
			},
		})
	}
	event.reply <- status
}

// swapModel resolves the selection, rebuilds ordinary prompt guidance,
// prepares the runtime and journals the swap on the Run goroutine.
func (a *Agent) swapModel(ctx context.Context, model *llm.Model) error {
	if err := a.canAdmit(); err != nil {
		return err
	}
	if a.current != nil {
		return ErrAdmissionBusy
	}
	resolved, err := a.models.Lookup(model.ModelID)
	if err != nil {
		return err
	}
	resolved.OpenRouterVariant = model.OpenRouterVariant
	systemPrompt := a.systemPrompt
	if a.promptPolicy != store.PromptLiteral {
		parts, err := MainPromptParts(resolved.Personality, a.promptNames, a.standingPolicy, a.headless, a.systemProfile)
		if err != nil {
			return err
		}
		systemPrompt = parts.String()
	}
	settings := store.InferenceSettings{
		Model: *resolved,
		Sampling: store.Sampling{
			Temperature: new(resolved.Temperature),
			TopP:        resolved.TopP,
			TopK:        resolved.TopK,
			MinP:        resolved.MinP,
		},
		Effort:         resolved.Effort,
		ThinkingBudget: resolved.ThinkingBudget,
		SystemPrompt:   systemPrompt,
	}
	if err := settings.Validate(); err != nil {
		return fmt.Errorf("agent: inference settings: %w", err)
	}
	prepared := &Agent{
		responsesConversationID: a.responsesConversationID,
		cacheDispatch:           a.cacheDispatch,
		session:                 a.session,
		httpClient:              a.httpClient,
		ignoredProviders:        a.ignoredProviders,
		catalog:                 a.catalog,
	}
	if err := prepared.prepareRuntime(ctx, settings); err != nil {
		return err
	}
	mutation := &journalMutation{
		model:        &settings.Model,
		provider:     prepared.provider,
		caps:         prepared.caps,
		systemPrompt: &settings.SystemPrompt,
		response:     make(chan journalCommit, 1),
	}
	a.applyJournalMutation(mutation)
	return (<-mutation.response).err
}

func cloneCaps(caps llm.Caps) llm.Caps {
	caps.Supported = slices.Clone(caps.Supported)
	return caps
}

func cloneInferenceSettings(settings *store.InferenceSettings) *store.InferenceSettings {
	if settings == nil {
		return nil
	}
	clone := *settings
	return &clone
}
