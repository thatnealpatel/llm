package agent

import (
	"context"
	_ "embed"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/template"
	"time"

	"patel.codes/llm/internal/claude"
	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/dispatch"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/prompt"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
	"patel.codes/llm/internal/yfs"
)

const (
	subagentName             = "tool_subagent"
	subagentDescription      = `Accept a child agent launch or resume for background preparation and execution. Return its handle; deliver its result when it finishes.`
	defaultSubagentTimeout   = 45 * time.Minute
	maxSubagentTimeout       = 2 * time.Hour
	childFinalizationTimeout = time.Minute
)

var (
	subagentSlugPattern          = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	errSubagentSlug              = errors.New("invalid subagent slug")
	errSubagentMessage           = errors.New("subagent requires a non-empty message")
	errSubagentDirectory         = errors.New("new subagent requires an existing directory; omit directory on resume")
	errSubagentIntent            = errors.New("new subagent requires a non-empty intent")
	errSubagentUnsupportedEffort = errors.New("subagent effort is unsupported by model")
	errSubagentChildCreate       = errors.New("subagent child creation failed")
	errSubagentDuplicateTool     = errors.New("subagent admission contains duplicate tool definitions")
	errSubagentTerminal          = errors.New("subagent terminal persistence failed")
	errSubagentNotResumable      = errors.New("subagent is not ready to resume")
)

// SubagentConfig holds the parameters for [SubagentTool].
type SubagentConfig struct {
	HostPolicy string
	ChildTools []tools.Tool
	Store      *store.Store
	// Curator is retained and shared with every
	// child; callers must not mutate it.
	Curator             *store.InferenceSettings
	treeSessionEffort   llm.Effort
	treeSessionCaptured bool
	runClaude           func(context.Context, claude.Input) (*claude.Output, error)
}

// SubagentTool builds an in-process spawn tool. Each
// child [Agent] selects a registry model, observes tree
// capacity limits, and ignores parent model swaps.
func SubagentTool(cfg *SubagentConfig) *tools.Function {
	runClaude := cfg.runClaude
	if runClaude == nil {
		runClaude = claude.Run
	}
	schema := subagentSchema()
	s := &subagentTool{
		schema:              schema,
		hostPolicy:          cfg.HostPolicy,
		childTools:          cfg.ChildTools,
		store:               cfg.Store,
		curator:             cfg.Curator,
		treeSessionEffort:   cfg.treeSessionEffort,
		treeSessionCaptured: cfg.treeSessionCaptured,
		runClaude:           runClaude,
	}
	return tools.NewFunction(&tools.Definition{
		Name:           subagentName,
		Description:    subagentDescription,
		Schema:         *schema,
		Formatter:      tools.SubagentFormatter{},
		SpillThreshold: 0.10,
	}, s.run)
}

type subagentTool struct {
	schema              *tools.Parameters
	hostPolicy          string
	childTools          []tools.Tool
	store               *store.Store
	curator             *store.InferenceSettings
	treeSessionEffort   llm.Effort
	treeSessionCaptured bool
	runClaude           func(context.Context, claude.Input) (*claude.Output, error)
}

type childParamsInput struct {
	recursiveSpeedMode llm.SpeedMode
	baseline           *store.DispatchBaseline
	childTools         []tools.Tool
	id                 string
	slug               string
	spawn              time.Time
	effectiveEffort    llm.Effort
	initialRecords     []store.Record
	initialHistory     []llm.Message
	durablePrompt      *llm.Message
	journal            *store.Journal
	compactions        int
	sessionID          string
}

func (a *Agent) childParams(in childParamsInput) *Params {
	return &Params{
		Recursive:          in.baseline.Recursive,
		RecursiveSpeedMode: in.recursiveSpeedMode,
		Settings:           &store.Runtime{Inference: in.baseline.Inference},
		Curator:            in.baseline.Curator,
		Slug:               in.slug,
		Spawn:              in.spawn,
		EffectiveEffort:    in.effectiveEffort,
		Root:               in.baseline.Directory,
		ProjectLocation:    toolProject(in.baseline.Directory),
		Parent:             a,
		Tools:              in.childTools,
		ID:                 in.id,
		InitialRecords:     in.initialRecords,
		InitialHistory:     in.initialHistory,
		InitialCompactions: in.compactions,
		DurablePrompt:      in.durablePrompt,
		Persister:          in.journal,
		Sink:               a.sink,
		BugReportDeposit:   a.bugReportDeposit,
		HTTPClient:         a.httpClient,
		ClaudeQuotaURL:     a.claudeQuotaURL,
		Dispatch:           a.dispatch,
		IgnoredProviders:   a.ignoredProviders,
		Models:             a.models,
		Catalog:            a.catalog,
		SessionID:          in.sessionID,
		Runtime:            a.runtime,
	}
}

func toolProject(root string) yfs.ProjectLocation {
	home, err := os.UserHomeDir()
	if err != nil {
		return yfs.ProjectLocation{}
	}
	location, _ := yfs.LocateProject(home, root)
	return location
}

// replayedCompactions counts committed compactions
// across every prior execution epoch so a resumed
// child continues its count instead of restarting.
func replayedCompactions(records []store.Record) int {
	count := 0
	for _, record := range records {
		if record.Type == store.RecordCompactionEnd {
			count++
		}
	}
	return count
}

func (s *subagentTool) childToolSet(recursive bool, treeEffort llm.Effort) []tools.Tool {
	candidates := s.childTools
	base := append(slices.Clone(candidates), tools.TaskTool())
	if !recursive {
		return base
	}
	nested := SubagentTool(&SubagentConfig{
		HostPolicy:          s.hostPolicy,
		ChildTools:          candidates,
		Store:               s.store,
		Curator:             s.curator,
		treeSessionEffort:   treeEffort,
		treeSessionCaptured: true,
		runClaude:           s.runClaude,
	})
	return append(base, nested)
}

func toolNames(ts []tools.Tool) []string {
	names := make([]string, len(ts))
	for i, t := range ts {
		names[i] = t.Definition().Name
	}
	slices.Sort(names)
	return names
}

type subagentInput struct {
	Slug      string                  `json:"slug"`
	Intent    string                  `json:"intent,omitempty"`
	Message   string                  `json:"message"`
	Recursive *bool                   `json:"recursive,omitzero"`
	Model     string                  `json:"model"`
	Effort    dispatch.EffortSelector `json:"effort"`
	Resume    bool                    `json:"resume,omitzero"`
	Directory string                  `json:"directory,omitzero"`

	TimeoutSeconds int `json:"timeout_seconds,omitzero"`
}

func (s *subagentTool) run(ctx context.Context, input jsontext.Value) tools.Result {
	in, err := tools.Unmarshal[subagentInput](*s.schema, input)
	if err != nil {
		return tools.Result{Error: fmt.Errorf("invalid subagent input: %w", err)}
	}
	if !subagentSlugPattern.MatchString(in.Slug) {
		return tools.Result{Error: fmt.Errorf("%w: %q", errSubagentSlug, in.Slug)}
	}
	if strings.TrimSpace(in.Message) == "" {
		return tools.Result{Error: fmt.Errorf("%w: %q", errSubagentMessage, in.Message)}
	}
	if !in.Resume && strings.TrimSpace(in.Intent) == "" {
		return tools.Result{Error: errSubagentIntent}
	}
	if in.Resume == (in.Directory != "") {
		return tools.Result{Error: errSubagentDirectory}
	}
	parent := toolOwner(ctx)
	invocation := invocationFromContext(ctx)
	parentJournal := parent.persister.(*store.Journal)
	session := parentJournal.Session()
	if in.Resume {
		children, err := parent.askBackgroundChildren(ctx, in.Slug)
		if err != nil {
			return tools.Result{Error: err}
		}
		if len(children) != 0 {
			if children[0].preparing {
				return tools.Result{Error: errSubagentNotResumable}
			}
			return tools.Result{Error: fmt.Errorf("%w: subagent %q still running or finalizing; wait for its finished notification before resuming", errSubagentNotResumable, in.Slug)}
		}
	}
	release, err := parent.reserveSubagent(ctx)
	if err != nil {
		return tools.Result{Error: err}
	}
	admitted := false
	defer func() {
		if !admitted {
			release()
		}
	}()
	var (
		journal          *store.Journal
		lease            *store.Lease
		replay           *store.DispatchReplay
		id               string
		intent           string
		selection        *dispatch.Response
		selectionRequest *dispatch.Request
		parentID         = parentJournal.Dispatch()
		depth            = parent.childDepth()
	)
	if in.Resume {
		request := &childrenRequest{slug: in.Slug, response: make(chan []*Agent, 1)}
		if err := parent.Ask(ctx, request); err != nil {
			return tools.Result{Error: err}
		}
		if children := <-request.response; len(children) != 0 {
			return tools.Result{Error: fmt.Errorf("%w: subagent %q still running or finalizing; wait for its finished notification before resuming", errSubagentNotResumable, in.Slug)}
		}
		journal, lease, err = s.store.LeaseChild(parentJournal, in.Slug)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				err = fmt.Errorf("subagent %q has no execution journal to resume; start a new dispatch with resume=false: %w", in.Slug, err)
			}
			return tools.Result{Error: err}
		}
		id = journal.Dispatch()
		replay, err = journal.ReplayDispatch()
		if err != nil {
			return tools.Result{Error: errors.Join(err, lease.Close())}
		}
		if native := replay.EffectiveBaseline.Claude; native != nil {
			in.Model = native.Model
		} else {
			in.Recursive = new(replay.EffectiveBaseline.Recursive)
			in.Model = subagentModelName(&replay.EffectiveBaseline.Inference.Model)
		}
		intent = replay.EffectiveBaseline.Intent
		depth = replay.EffectiveBaseline.Depth
	} else {
		intent = in.Intent
		id = security.NewLowEntropyID()
	}

	failBeforeEpoch := func(cause error) tools.Result {
		if lease != nil {
			cause = errors.Join(cause, lease.Close())
		}
		if !in.Resume {
			cause = fmt.Errorf("preparation failed before initial execution journal creation; this dispatch is not resumable; start a new dispatch with resume=false: %w", cause)
		}
		return tools.Result{Error: fmt.Errorf("subagent %s: %w", id, cause)}
	}
	prepare := func(ctx context.Context, cancel context.CancelCauseFunc) tools.Result {
		if ctx.Err() != nil {
			return failBeforeEpoch(context.Cause(ctx))
		}
		treeEffort := s.treeSessionEffort
		if !s.treeSessionCaptured {
			treeEffort = invocation.effort
		}
		directory := in.Directory
		if in.Resume {
			directory = replay.EffectiveBaseline.Directory
		}
		directory, err := resolveDirectory(parent.root, directory)
		if err != nil {
			return failBeforeEpoch(err)
		}
		if in.Resume && replay.EffectiveBaseline.Claude != nil {
			return s.prepareClaude(ctx, in, directory, parent, parentJournal, replay.EffectiveBaseline.EffectiveEffort, id, nil, nil, &claudeResume{
				journal: journal,
				lease:   lease,
				replay:  replay,
			}, failBeforeEpoch)
		}
		if !in.Resume {
			request, err := s.selectionRequest(parent, id, directory, in, invocation, treeEffort)
			if err != nil {
				return failBeforeEpoch(err)
			}
			selectionRequest = &request
			selection, err = parent.dispatch.Select(ctx, request)
			if err != nil {
				return failBeforeEpoch(err)
			}
			if err := recordSelection(ctx, parent, request, selection); err != nil {
				return failBeforeEpoch(err)
			}
			if selection.Blocked != nil {
				return failBeforeEpoch(selection.Blocked)
			}
			selected := selection.Spec
			in.Message, in.Model, in.Effort, in.Recursive = selected.Message, selected.Model, selected.Effort, new(selected.Recursive)
		} else {
			baseline := replay.EffectiveBaseline
			selectionRequest, selection = baseline.SelectionRequest, baseline.SelectionResponse
			in.Effort = baseline.EffortSelector
			if selectionRequest != nil {
				treeEffort = selectionRequest.Metadata.Effort
			}
		}
		recursive := in.Recursive != nil && *in.Recursive
		requested := in.Effort.Resolve(treeEffort)
		if in.Resume {
			requested = replay.EffectiveBaseline.RequestedEffort
		}
		if !in.Resume && claude.IsModel(in.Model) {
			if err := validateClaude(in, requested); err != nil {
				return failBeforeEpoch(err)
			}
			return s.prepareClaude(ctx, in, directory, parent, parentJournal, requested, id, selectionRequest, selection, nil, failBeforeEpoch)
		}
		var model *llm.Model
		if in.Resume {
			model, err = parent.models.Rebind(replay.EffectiveBaseline.Inference.Model)
		} else if llm.IsGPTFamily(in.Model) {
			model, err = selectGPTVersion(ctx, parent.models, parent.catalog, in.Model, requested)
		} else {
			model, err = dispatch.LookupModel(parent.models, in.Model)
		}
		if err != nil {
			return failBeforeEpoch(fmt.Errorf("subagent model: %w", err))
		}
		capsForModel, err := parent.catalog.Capabilities(ctx, model)
		if err != nil {
			return failBeforeEpoch(fmt.Errorf("subagent capabilities: %w", err))
		}
		effective := requested
		if in.Resume {
			effective = replay.EffectiveBaseline.EffectiveEffort
		} else if effective == "" {
			effective = model.Effort
		}
		if !capsForModel.Supports(effective) {
			return failBeforeEpoch(fmt.Errorf("%w: model %q does not support effort %q; supported efforts: %q", errSubagentUnsupportedEffort, model.ModelID, effective, capsForModel.Supported))
		}
		thinkingBudget := model.ThinkingBudget
		if in.Resume {
			thinkingBudget = replay.EffectiveBaseline.Inference.ThinkingBudget
		} else if !capsForModel.SupportsBudget {
			thinkingBudget = 0
		}

		childTools := s.childToolSet(recursive, treeEffort)
		if in.Resume {
			childTools = slices.DeleteFunc(childTools, func(tool tools.Tool) bool {
				return !slices.Contains(replay.EffectiveBaseline.Tools, tool.Definition().Name)
			})
		}
		toolNames, err := RegisteredToolNames(childTools)
		if err != nil {
			return failBeforeEpoch(err)
		}
		if in.Resume && !slices.Equal(toolNames, replay.EffectiveBaseline.Tools) {
			return failBeforeEpoch(fmt.Errorf("persisted child tools are unavailable"))
		}
		var systemPrompt string
		if in.Resume {
			systemPrompt = replay.EffectiveBaseline.Inference.SystemPrompt
		} else {
			systemPrompt, err = subagentSystemPromptFor(s.hostPolicy, model.Personality, selection.Spec.Guidance, toolNames)
			if err != nil {
				return failBeforeEpoch(fmt.Errorf("subagent system prompt: %w", err))
			}
		}
		createdAt, err := store.NewUTCTime(time.Now().UTC())
		if err != nil {
			return failBeforeEpoch(err)
		}
		timeout := clampTimeout(in.TimeoutSeconds)
		deadline := createdAt.Add(timeout)
		inference := store.InferenceSettings{
			Model: *model,
			Sampling: store.Sampling{
				Temperature: new(model.Temperature),
				TopP:        model.TopP,
				TopK:        model.TopK,
				MinP:        model.MinP,
			},
			Effort:         effective,
			ThinkingBudget: thinkingBudget,
			SystemPrompt:   systemPrompt,
		}
		baseline := store.DispatchBaseline{
			Session:         session,
			ParentDispatch:  parentID,
			Slug:            in.Slug,
			Intent:          intent,
			Depth:           depth,
			Recursive:       recursive,
			CreatedAt:       createdAt,
			TimeoutSeconds:  int(timeout / time.Second),
			Inference:       inference,
			Curator:         s.curator,
			EffortSelector:  in.Effort,
			RequestedEffort: requested,
			EffectiveEffort: effective,
			Tools:           toolNames,
			Directory:       directory,
		}
		baseline.SelectionRequest, baseline.SelectionResponse = selectionRequest, selection
		if in.Resume {
			baseline.Inference = replay.EffectiveBaseline.Inference
			baseline.Inference.Model = *model
			baseline.Curator = replay.EffectiveBaseline.Curator
			if baseline.Curator != nil {
				curator := *baseline.Curator
				rebound, err := parent.models.Rebind(curator.Model)
				if err != nil {
					return failBeforeEpoch(err)
				}
				curator.Model = *rebound
				baseline.Curator = &curator
			}
		}

		if in.Resume {
			reminder, err := descendantResumeReminder(journal)
			if err != nil {
				return failBeforeEpoch(err)
			}
			if err := journal.Resume(baseline, in.Message); err != nil {
				return failBeforeEpoch(err)
			}
			if reminder != nil {
				_, err = journal.CommitMessage(*reminder)
			}
			if err == nil {
				replay, err = journal.ReplayDispatch()
			}
			if err != nil {
				spec := childSpec{
					journal: journal,
					lease:   lease,
					parent:  parent,
				}
				return tools.Result{Error: postCreationFailure(spec, id, err, OutcomeError)}
			}
			baseline = *replay.EffectiveBaseline
		} else {
			journal, lease, err = s.store.CreateDispatch(session, id, baseline, in.Message)
			if err != nil {
				return failBeforeEpoch(fmt.Errorf("%w: %w", errSubagentChildCreate, err))
			}
		}

		compactions := 0
		if replay != nil {
			compactions = replayedCompactions(replay.Records)
		}
		spec := childSpec{
			journal:         journal,
			lease:           lease,
			parent:          parent,
			slug:            in.Slug,
			recursive:       recursive,
			compactions:     compactions,
			spawn:           createdAt.Time,
			deadline:        deadline,
			modelName:       subagentModelName(model),
			effectiveEffort: baseline.EffectiveEffort,
			sink:            parent.sink,
		}
		failEpoch := func(cause error, outcome Outcome) tools.Result {
			return tools.Result{Error: postCreationFailure(spec, id, cause, outcome)}
		}

		var (
			history        []llm.Message
			initialRecords []store.Record
		)
		if replay != nil {
			history = make([]llm.Message, 0, len(replay.Messages))
			for _, record := range replay.Messages {
				history = append(history, record.Message)
			}
			initialRecords = replay.Records
		}
		var durablePrompt *llm.Message
		if !in.Resume {
			prompt := llm.UserMessage(in.Message)
			durablePrompt = &prompt
		}
		params := parent.childParams(childParamsInput{
			recursiveSpeedMode: invocation.recursiveSpeedMode,
			baseline:           &baseline,
			childTools:         childTools,
			id:                 id,
			slug:               in.Slug,
			spawn:              createdAt.Time,
			effectiveEffort:    baseline.EffectiveEffort,
			initialRecords:     initialRecords,
			initialHistory:     history,
			durablePrompt:      durablePrompt,
			journal:            journal,
			compactions:        compactions,
			sessionID:          session,
		})
		child, err := New(ctx, params)
		if err != nil {
			return failEpoch(err, OutcomeError)
		}
		response := make(chan error, 1)
		admissionEvent := &childAdmission{
			prepared:  true,
			cancelled: ctx.Done(),
			id:        id,
			child:     child,
			start: func(context.Context) {
				defer cancel(nil)
				runChild(ctx, spec, child)
			},
			response: response,
		}
		if err := parent.Ask(ctx, admissionEvent); err != nil {
			return failEpoch(err, OutcomeCancelled)
		}
		if err := <-response; err != nil {
			return failEpoch(err, OutcomeCancelled)
		}
		return tools.Result{}
	}
	result := s.accept(ctx, in, parent, id, prepare)
	admitted = result.Error == nil
	if !admitted && lease != nil {
		result.Error = errors.Join(result.Error, lease.Close())
	}
	return result
}

func subagentModelName(model *llm.Model) string {
	if model.Backend == llm.Ant {
		return dispatch.ModelSelector(model)
	}
	return model.ModelID
}

func resolveDirectory(root, path string) (string, error) {
	if !filepath.IsAbs(path) {
		path = filepath.Join(root, path)
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("inspect child directory: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("child path %q is not a directory", path)
	}
	return path, nil
}

func selectGPTVersion(ctx context.Context, models *llm.Registry, catalog *llm.Catalog, family string, effort llm.Effort) (*llm.Model, error) {
	eligible, err := models.EligibleGPTVersions(ctx, catalog, family, effort)
	if err != nil {
		return nil, err
	}
	return eligible[rand.IntN(len(eligible))], nil
}

var (
	//go:embed templates/subagent_timeout_guidance.md
	subagentTimeoutGuidance string

	//go:embed templates/descendant_resume_reminder.md
	descendantResumePrompt string

	descendantResumeTemplate = template.Must(template.New("descendant_resume_reminder").Parse(descendantResumePrompt))
)

func descendantResumeReminder(journal *store.Journal) (*store.MessageInput, error) {
	children, err := journal.RecordedChildren()
	if err != nil || len(children) == 0 {
		return nil, err
	}
	var text strings.Builder
	if err := descendantResumeTemplate.Execute(&text, children); err != nil {
		return nil, err
	}
	message := llm.Message{Role: llm.RoleSystem, Text: llm.YahHarness(text.String())}
	raw, err := json.Marshal(message)
	if err != nil {
		return nil, err
	}
	return &store.MessageInput{Role: message.Role, Msg: raw}, nil
}

type backgroundChild struct {
	id        string
	slug      string
	spawn     time.Time
	preparing bool
	native    bool
	messages  []BusMessage
	steer     func(BusMessage) error
	cancel    context.CancelCauseFunc
}

type selectedNativeRequest struct {
	id        string
	cancelled <-chan struct{}
	response  chan selectedNativeResult
}

type selectedNativeResult struct {
	messages []BusMessage
	err      error
}

func (a *Agent) selectNative(request *selectedNativeRequest) selectedNativeResult {
	select {
	case <-request.cancelled:
		return selectedNativeResult{err: errSubagentCancelled}
	default:
	}
	pending := a.backgroundChildren[request.id]
	if pending == nil || !pending.preparing || pending.native || a.phase == ownerCanceling {
		return selectedNativeResult{err: errSubagentCancelled}
	}
	pending.native = true
	messages := pending.messages
	pending.messages = nil
	return selectedNativeResult{messages: messages}
}

type backgroundChildrenRequest struct {
	slug     string
	response chan []*backgroundChild
}

func (c *backgroundChild) state() string {
	if c.preparing {
		return string(SubagentPreparing)
	}
	return "working..."
}

func (a *Agent) backgroundChildrenBySlug(slug string) []*backgroundChild {
	var children []*backgroundChild
	for _, child := range a.backgroundChildren {
		if slug == "" || child.slug == slug {
			children = append(children, child)
		}
	}
	return children
}

func (a *Agent) askBackgroundChildren(ctx context.Context, slug string) ([]*backgroundChild, error) {
	request := &backgroundChildrenRequest{slug: slug, response: make(chan []*backgroundChild, 1)}
	if err := a.Ask(ctx, request); err != nil {
		return nil, err
	}
	return <-request.response, nil
}

func recordSelection(ctx context.Context, parent *Agent, request dispatch.Request, response *dispatch.Response) error {
	data, err := json.Marshal(struct {
		Request  dispatch.Request   `json:"selection_request"`
		Response *dispatch.Response `json:"selection_response"`
	}{request, response})
	if err != nil {
		return err
	}
	record := &DiagnosticRequest{
		Name:     "dispatch_selection",
		Data:     data,
		Response: make(chan error, 1),
	}
	if err := parent.Ask(ctx, record); err != nil {
		return err
	}
	return <-record.Response
}

func (s *subagentTool) selectionRequest(parent *Agent, id, directory string, in subagentInput, invocation turnInput, treeEffort llm.Effort) (dispatch.Request, error) {
	names, err := RegisteredToolNames(s.childToolSet(true, treeEffort))
	if err != nil {
		return dispatch.Request{}, err
	}
	var models []string
	for _, registered := range llm.Models {
		model, err := parent.models.Lookup(registered.ModelID)
		if err != nil {
			continue
		}
		id := dispatch.ModelSelector(model)
		if !slices.Contains(models, id) {
			models = append(models, id)
		}
	}
	models = append(models, claude.Models()...)
	callerModel := dispatch.ModelSelector(&invocation.model)
	return dispatch.Request{
		Intent:  in.Intent,
		Message: in.Message,
		Metadata: dispatch.Metadata{
			SessionID:   parent.session,
			RequesterID: parent.id,
			DispatchID:  id,
			Repository:  directory,
			Tools:       names,
			Models:      models,
			Model:       callerModel,
			Effort:      treeEffort,
			Recursive:   true,
		},
	}, nil
}

func (s *subagentTool) accept(ctx context.Context, in subagentInput, parent *Agent, id string, prepare func(context.Context, context.CancelCauseFunc) tools.Result) tools.Result {
	pending := &backgroundChild{
		id:        id,
		slug:      in.Slug,
		spawn:     time.Now(),
		preparing: true,
	}
	recursive := in.Recursive != nil && *in.Recursive
	spec := childSpec{
		parent:    parent,
		slug:      in.Slug,
		spawn:     pending.spawn,
		recursive: recursive,
		modelName: in.Model,
		sink:      parent.sink,
	}
	admission := &childAdmission{
		cancelled: ctx.Done(), id: id, background: pending, response: make(chan error, 1),
		start: func(ctx context.Context) {
			publishSubagent(spec, SubagentEvent{
				Phase:     SubagentStarted,
				ID:        id,
				ParentID:  parent.id,
				Slug:      in.Slug,
				StartedAt: spec.spawn,
				Stats:     SubagentStats{State: SubagentPreparing, ModelName: spec.modelName},
			})
			result := prepare(ctx, pending.cancel)
			if result.Error == nil {
				return
			}
			terminal := classifyTerminal(context.Cause(ctx), result.Error)
			pending.cancel(nil)
			delivery := childResult(spec, id, "", terminal, nil)
			var blocked *dispatch.BlockedError
			if errors.As(result.Error, &blocked) {
				if terminal.Outcome == OutcomeError {
					delivery.Output = llm.YahHarness(fmt.Sprintf("Subagent %q selection was blocked (agent %s); no worker was launched and there is no execution journal to resume.", in.Slug, id))
				}
				detail := fmt.Sprintf("Unmet requirement: %s\nReason: %s", blocked.Requirement, blocked.Reason)
				delivery.Output += "\n\n" + llm.YahExternal("dispatch-selector", detail)
			} else if terminal.Outcome != OutcomeError {
				delivery.Output += "\n\n" + llm.YahHarness("Preparation stopped: "+result.Error.Error())
			}
			publishSubagent(spec, SubagentEvent{
				Phase:     SubagentFinished,
				ID:        id,
				ParentID:  parent.id,
				Slug:      in.Slug,
				StartedAt: spec.spawn,
				Stats: SubagentStats{
					State:          SubagentPreparing,
					ModelName:      spec.modelName,
					TerminalReason: subagentTerminalReason(terminal),
				},
			})
			parent.releaseSubagent()
			parent.inbox <- childFinished{id: id, message: BusMessage{
				Role:       llm.RoleSystem,
				Content:    delivery.Output,
				SenderSlug: spec.slug,
			}}
		},
	}
	if err := parent.Ask(ctx, admission); err != nil {
		return tools.Result{Error: err}
	}
	if err := <-admission.response; err != nil {
		return tools.Result{Error: err}
	}
	return tools.Result{SubagentRecursive: in.Recursive, Output: fmt.Sprintf("Subagent %q accepted for background preparation and execution (agent %s); its result will be delivered when it finishes.", in.Slug, id)}
}

type childSpec struct {
	recursive       bool
	journal         *store.Journal
	lease           *store.Lease
	parent          *Agent
	slug            string
	compactions     int
	spawn           time.Time
	deadline        time.Time
	nativeClaude    bool
	undelivered     int
	modelName       string
	effectiveEffort llm.Effort
	sink            func(Event)
}

func sendChildStatus(ctx context.Context, child *Agent, event childStatusEvent) (agentStatus, error) {
	event.reply = make(chan agentStatus, 1)
	if err := child.Ask(ctx, &event); err != nil {
		return agentStatus{}, err
	}
	return <-event.reply, nil
}

func statusStats(status agentStatus) SubagentStats {
	return SubagentStats{
		ModelName:       status.modelName,
		ContextPct:      status.contextPct,
		TokPerSec:       status.tokPerSec,
		ElapsedSec:      max(time.Since(status.startedAt).Seconds(), 0),
		Compactions:     status.compactions,
		State:           status.state,
		StateElapsedSec: max(time.Since(status.stateAt).Seconds(), 0),
	}
}

func publishSubagent(spec childSpec, ev SubagentEvent) {
	ev.Recursive = spec.recursive
	if spec.sink != nil {
		spec.sink(Event{Kind: EventSubagent, Subagent: ev})
	}
}

type activeToolCall struct {
	id        string
	name      string
	input     jsontext.Value
	startedAt time.Time
}

type childRunResult struct {
	result   *TurnResult
	err      error
	cause    error
	accepted bool
}

func transitionChild(ctx context.Context, spec childSpec, child *Agent, state SubagentState) agentStatus {
	status, err := sendChildStatus(ctx, child, childStatusEvent{
		state: state,
		phase: SubagentUpdated,
	})
	if err == nil {
		return status
	}
	return agentStatus{
		state:     state,
		startedAt: spec.spawn,
		stateAt:   time.Now(),
		modelName: spec.modelName,
	}
}

// runChild owns one execution epoch. The child owner runs on ownerCtx
// so a successful final drains admitted work; only the turn driver is
// bounded by the child deadline. Terminal persistence and delivery
// follow the owner join.
func runChild(ownerCtx context.Context, spec childSpec, child *Agent) {
	initial := agentStatus{
		state:       SubagentQueued,
		startedAt:   spec.spawn,
		stateAt:     spec.spawn,
		modelName:   spec.modelName,
		compactions: spec.compactions,
	}
	publishSubagent(spec, SubagentEvent{
		Phase:           SubagentUpdated,
		ID:              child.id,
		ParentID:        spec.parent.id,
		Slug:            spec.slug,
		StartedAt:       spec.spawn,
		EffectiveEffort: spec.effectiveEffort,
		Stats:           statusStats(initial),
	})

	ctx, cancel := context.WithDeadlineCause(ownerCtx, spec.deadline, errSubagentTimeout)
	defer cancel()
	childDone := make(chan error, 1)
	go func() { childDone <- child.Run(ownerCtx) }()
	finished := make(chan childRunResult, 1)
	go func() { finished <- runSubagentTurns(ctx, spec, child) }()

	var (
		outcome  childRunResult
		runCause error
		expired  bool
	)
	select {
	case outcome = <-finished:
		runCause = context.Cause(ctx)
	case <-ctx.Done():
		runCause = context.Cause(ctx)
		expired = true
	}

	finalizeCtx, cancelFinalize := context.WithTimeout(context.WithoutCancel(ownerCtx), childFinalizationTimeout)
	defer cancelFinalize()
	if expired {
		cancelTurn := &CancelTurnRequest{Response: make(chan bool, 1)}
		if child.Ask(finalizeCtx, cancelTurn) == nil {
			<-cancelTurn.Response
		}
		outcome = <-finished
	}

	accepted := outcome.accepted && outcome.err == nil && outcome.cause == nil && outcome.result != nil
	terminalCause := errors.Join(runCause, outcome.cause)
	finalStatus := transitionChild(finalizeCtx, spec, child, SubagentFinalizing)
	var cleanupErr error
	if accepted {
		cleanupErr = child.drain(finalizeCtx)
	} else {
		cause := errors.Join(terminalCause, outcome.err)
		if cause == nil {
			cause = errSubagentCancelled
			terminalCause = cause
		}
		requestCanceling(finalizeCtx, child, cause)
	}
	cancel()
	childRunErr := <-childDone

	terminal := Terminal{Outcome: OutcomeOK}
	if accepted {
		cleanupErr = errors.Join(cleanupErr, childRunErr)
	} else {
		terminal = classifyTerminal(terminalCause, errors.Join(outcome.err, childRunErr))
	}
	text := ""
	if outcome.result != nil {
		text = outcome.result.Text
	}
	finishChild(spec, child.id, child.root, terminal, text, finalStatus, cleanupErr)
}

func finishChild(spec childSpec, id, directory string, terminal Terminal, text string, finalStatus agentStatus, cleanupErr error) {
	home, err := os.UserHomeDir()
	if err == nil {
		err = yfs.CleanupWorkspaceLake(home, directory)
	}
	cleanupErr = errors.Join(cleanupErr, err)
	terminalErr := appendDispatchTerminal(spec.journal, terminal)
	if spec.lease != nil {
		cleanupErr = errors.Join(cleanupErr, spec.lease.Close())
	}
	content := childResult(spec, id, text, terminal, terminalErr).Output
	if cleanupErr != nil {
		content += "\n\n" + llm.YahHarness("Finalization error: "+cleanupErr.Error())
	}
	finalStats := statusStats(finalStatus)
	finalStats.TerminalReason = subagentTerminalReason(terminal)
	if terminalErr != nil {
		finalStats.TerminalReason = SubagentTerminalError
	}
	publishSubagent(spec, SubagentEvent{
		Phase:     SubagentFinished,
		ID:        id,
		ParentID:  spec.parent.id,
		Slug:      spec.slug,
		StartedAt: spec.spawn,
		Stats:     finalStats,
	})
	spec.parent.releaseSubagent()
	spec.parent.inbox <- childFinished{id: id, message: BusMessage{
		Role:       llm.RoleSystem,
		Content:    content,
		SenderSlug: spec.slug,
	}}
}

func appendDispatchTerminal(journal *store.Journal, terminal Terminal) error {
	wire := store.DispatchTerminal{
		Outcome:    store.DispatchOutcome(outcomeName(terminal.Outcome)),
		NotStarted: terminal.NotStarted,
	}
	if terminal.Outcome == OutcomeError {
		wire.Error = terminal.Err.Error()
	}
	if err := journal.AppendDispatchTerminal(wire); err != nil {
		return fmt.Errorf("%w: %w", errSubagentTerminal, err)
	}
	return nil
}

func outcomeName(outcome Outcome) string {
	switch outcome {
	case OutcomeOK:
		return string(store.DispatchOK)
	case OutcomeTimeout:
		return string(store.DispatchTimeout)
	case OutcomeCancelled:
		return string(store.DispatchCancelled)
	default:
		return string(store.DispatchError)
	}
}

func postCreationFailure(spec childSpec, id string, cause error, outcome Outcome) error {
	terminalErr := appendDispatchTerminal(spec.journal, Terminal{
		Outcome:    outcome,
		Err:        cause,
		NotStarted: spec.nativeClaude,
	})
	if spec.lease != nil {
		cause = errors.Join(cause, spec.lease.Close())
	}
	return fmt.Errorf("subagent %s: %w", id, errors.Join(cause, terminalErr))
}

func childResult(spec childSpec, id, text string, terminal Terminal, persistenceErr error) tools.Result {
	slug := spec.slug
	nativeClaude := spec.nativeClaude
	var result tools.Result
	switch terminal.Outcome {
	case OutcomeOK:
		result.Output = llm.YahHarness(fmt.Sprintf("Subagent %q finished (agent %s):", slug, id))
		if strings.TrimSpace(text) != "" {
			result.Output += "\n\n" + llm.YahExternal("agent:"+id, text)
		}
	case OutcomeTimeout:
		result.Output = llm.YahHarness(fmt.Sprintf("Subagent %q did not finish within its timeout and was stopped (agent %s).", slug, id))
	case OutcomeCancelled:
		result.Output = llm.YahHarness(fmt.Sprintf("Subagent %q was cancelled before it finished (agent %s).", slug, id))
	case OutcomeError:
		result.Error = fmt.Errorf("subagent %q failed (agent %s): %w", slug, id, terminal.Err)
		result.Output = llm.YahHarness(result.Error.Error())
	}
	if persistenceErr != nil {
		result.Error = errors.Join(result.Error, persistenceErr)
		result.Output = llm.YahHarness(fmt.Sprintf("Subagent %q result unavailable (agent %s): %v", slug, id, persistenceErr))
	}
	if terminal.Outcome == OutcomeTimeout {
		result.Output += "\n\n" + llm.YahHarness(subagentTimeoutGuidance)
	}
	failedClaude := nativeClaude && terminal.Outcome != OutcomeOK
	if failedClaude {
		if terminal.Outcome != OutcomeError && terminal.Err != nil {
			result.Output += "\n\n" + llm.YahHarness(terminal.Err.Error())
		}
		if strings.TrimSpace(text) != "" {
			result.Output += "\n\n" + llm.YahExternal("agent:"+id, "Native result text:\n"+text)
		}
	}
	if spec.undelivered != 0 {
		result.Output += "\n\n" + llm.YahHarness(fmt.Sprintf("%d steering message(s) arrived after this Claude worker stopped reading them and were not delivered.", spec.undelivered))
	}
	if nativeClaude {
		result.Output += "\n\n" + llm.YahHarness("Native Claude model: "+spec.modelName+".")
	}
	return result
}

func subagentTerminalReason(terminal Terminal) SubagentTerminalReason {
	switch terminal.Outcome {
	case OutcomeOK:
		return SubagentTerminalNormalCompletion
	case OutcomeTimeout:
		return SubagentTerminalTimeout
	case OutcomeCancelled:
		return SubagentTerminalCancellation
	}
	if errors.Is(terminal.Err, llm.ErrIncompleteStream) {
		return SubagentTerminalStreamFailure
	}
	return SubagentTerminalError
}

func runSubagentTurns(ctx context.Context, spec childSpec, child *Agent) childRunResult {
	policy := turnPolicyDeferFinal
	coordinated := false
	for {
		transitionChild(ctx, spec, child, SubagentInference)
		outcome := child.chat(ctx, chatParams{policy: policy})
		result, err := outcome.turn, outcome.err
		var inferenceError *coordinationInferenceError
		if errors.As(err, &inferenceError) && ctx.Err() == nil && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, ErrClosed) {
			result = &TurnResult{Outcome: TurnYielded, deferredFinal: true}
			err = nil
		}
		if err != nil {
			return childRunFailure(ctx, child, result, err)
		}
		if result == nil {
			return childRunResult{err: errors.New("subagent: missing turn result")}
		}
		if result.Outcome != TurnYielded {
			return childRunResult{result: result, accepted: true}
		}
		if !result.deferredFinal {
			transitionChild(ctx, spec, child, SubagentWaiting)
			if !child.canProgressAutonomously(ctx) {
				message := llm.YahHarness(fmt.Sprintf("Subagent %q is waiting for steering (agent %s). Send it a message before yielding.", spec.slug, child.id))
				deposit := &depositRequest{
					message: BusMessage{
						Role:       llm.RoleSystem,
						Content:    message,
						SenderSlug: spec.slug,
					},
					response: make(chan error, 1),
				}
				err := spec.parent.Ask(ctx, deposit)
				if err == nil {
					err = <-deposit.response
				}
				if err != nil {
					slog.Debug("subagent: waiting notification failed", "slug", spec.slug, "err", err)
				}
			}
			for {
				pending := &PendingInputRequest{Response: make(chan PendingInput, 1)}
				if err := child.Ask(ctx, pending); err != nil {
					return childRunFailure(ctx, child, nil, err)
				}
				if (<-pending.Response).Count != 0 {
					break
				}
				if cause := waitForChildWake(ctx, child); cause != nil {
					return childRunResult{cause: cause}
				}
			}
			policy = turnPolicyDeferFinal
			continue
		}
		for {
			if !child.hasDescendantObligations(ctx) {
				policy = turnPolicyDeferFinal
				break
			}
			if child.descendantsParked(ctx) && !coordinated {
				policy = turnPolicyCoordinateDescendants
				coordinated = true
				break
			}
			pending := &PendingInputRequest{Response: make(chan PendingInput, 1)}
			if err := child.Ask(ctx, pending); err != nil {
				return childRunFailure(ctx, child, nil, err)
			}
			if (<-pending.Response).Count > 0 {
				policy = turnPolicyDrainDescendants
				break
			}
			transitionChild(ctx, spec, child, SubagentAwaitingDescendants)
			if cause := waitForChildWake(ctx, child); cause != nil {
				return childRunResult{cause: cause}
			}
		}
	}
}

func childRunFailure(ctx context.Context, child *Agent, result *TurnResult, runErr error) childRunResult {
	failure := childRunResult{
		result: result,
		err:    runErr,
	}
	select {
	case failure.cause = <-child.cancelSignal:
		failure.err = nil
	default:
		if cause := context.Cause(ctx); cause != nil {
			failure.cause = cause
			failure.err = nil
		}
	}
	return failure
}

func waitForChildWake(ctx context.Context, child *Agent) error {
	select {
	case <-child.Ready():
		return nil
	case cause := <-child.cancelSignal:
		return cause
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (a *Agent) hasDescendantObligations(ctx context.Context) bool {
	response := make(chan work, 1)
	if err := a.Ask(ctx, &workRequest{response: response}); err != nil {
		return false
	}
	current := <-response
	// A finished descendant leaves the active set when its result enters the bus,
	// before an inference has consumed it.
	return current.pendingInput != 0 || len(current.children) != 0 || len(current.background) != 0
}

func (a *Agent) descendantsParked(ctx context.Context) bool {
	response := make(chan work, 1)
	if err := a.Ask(ctx, &workRequest{response: response}); err != nil {
		return false
	}
	current := <-response
	if current.tasks != 0 || len(current.background) != 0 || len(current.children) == 0 {
		return false
	}
	for _, child := range current.children {
		status, err := readChildStatus(ctx, child)
		if err != nil {
			return false
		}
		if status.state != SubagentWaiting && status.state != SubagentAwaitingDescendants {
			return false
		}
	}
	return !a.canProgressAutonomously(ctx)
}

// parkedChildSlugs names every direct child only when all of
// them are parked in [SubagentWaiting] with no wake producer;
// it is nil otherwise, so a single working child suppresses
// the parked-yield refusal.
func (a *Agent) parkedChildSlugs(ctx context.Context) []string {
	response := make(chan work, 1)
	if err := a.Ask(ctx, &workRequest{response: response}); err != nil {
		return nil
	}
	current := <-response
	children := current.children
	if len(children) == 0 || len(current.background) != 0 {
		return nil
	}
	slugs := make([]string, 0, len(children))
	for _, child := range children {
		status, err := readChildStatus(ctx, child)
		if err != nil || status.state != SubagentWaiting {
			return nil
		}
		if child.canProgressAutonomously(ctx) {
			return nil
		}
		slugs = append(slugs, child.slug)
	}
	slices.Sort(slugs)
	return slugs
}

func (a *Agent) canProgressAutonomously(ctx context.Context) bool {
	response := make(chan work, 1)
	if err := a.Ask(ctx, &workRequest{response: response}); err != nil {
		return false
	}
	current := <-response
	if current.tasks != 0 || current.pendingInput != 0 || len(current.background) != 0 {
		return true
	}
	for _, child := range current.children {
		status, err := readChildStatus(ctx, child)
		if err == nil && status.state == SubagentInference {
			return true
		}
		if child.canProgressAutonomously(ctx) {
			return true
		}
	}
	return false
}

func clampTimeout(seconds int) time.Duration {
	if seconds <= 0 {
		return defaultSubagentTimeout
	}
	return min(time.Duration(seconds)*time.Second, maxSubagentTimeout)
}

func validateUniqueTools(ts []tools.Tool) error {
	seen := make(map[string]struct{}, len(ts)+1)
	for _, tool := range ts {
		if tool == nil || tool.Definition() == nil {
			return fmt.Errorf("%w: nil tool definition", errSubagentDuplicateTool)
		}
		name := tool.Definition().Name
		if _, ok := seen[name]; ok {
			return fmt.Errorf("%w: %q", errSubagentDuplicateTool, name)
		}
		seen[name] = struct{}{}
	}
	return nil
}

func subagentSystemPromptFor(hostPolicy, personality, agentPrompt string, names []string) (string, error) {
	base, err := cortex.SubagentSystemPrompt(hostPolicy)
	if err != nil {
		return "", err
	}
	guidance, err := cortex.ToolGuidance("child", names)
	if err != nil {
		return "", err
	}
	if guidance != "" {
		base += "\n\n" + guidance
	}
	for _, section := range []struct{ title, text string }{
		{"Model guidance", personality},
		{"Agent guidance", agentPrompt},
	} {
		if strings.TrimSpace(section.text) != "" {
			base += "\n\n## " + section.title + "\n\n" + prompt.NestMarkdownHeadings(strings.TrimSpace(section.text), 3)
		}
	}
	return base, nil
}

func subagentSchema() *tools.Parameters {
	return &tools.Parameters{
		Properties: map[string]tools.Property{
			"slug":            {Type: "string", Description: "A 1-64 character ASCII identifier. Start with a letter or digit; remaining characters may also use '.', '_', or '-'."},
			"intent":          {Type: "string", Description: "Context and execution requirements addressed to the selector, which cannot see conversation history. Required and nonblank for new launches. Include explicit model or role requirements here. On resume it may be omitted; original selection is retained. Model selectors: " + strings.Join(dispatch.ModelStrings(), ", ")},
			"message":         {Type: "string", Description: "The task objective, context, constraints, and desired deliverable. With resume=false, this is the separate assignment message; with resume=true, this is the additive continuation instruction after restored history."},
			"resume":          {Type: "boolean", Description: "Resume the newest recorded direct child with this slug in the current session. When false or omitted, the call is a new launch and requires intent and directory."},
			"directory":       {Type: "string", Description: "Required when resume is false: existing caller-prepared directory for the new child; the call is rejected without it. Relative paths resolve from your tool directory. Forbidden when resuming: resume uses the persisted directory on this host."},
			"timeout_seconds": {Type: "integer", Description: "The child's execution timeout in seconds (default: 2700), starting after directory validation and remote selection. For native Claude workers, any explicit positive value is honored; other models cap it at 7200. Omitted or nonpositive values use the default. If the child has not finished by this deadline a timed-out message is delivered."},
		},
		Required: []string{"slug", "message"},
	}
}
