package agent

import (
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
)

type ContextPersister interface {
	// The initial main-agent snapshot includes the
	// explicit compaction override, if any.
	SnapshotContext() (*store.ContextSnapshot, error)
	BeginContextCompaction(compactThroughSeq uint64) (*store.ContextSnapshot, error)
	EndContextCompaction(uint64, store.InferenceSettings, ...store.MessageInput) (*store.ContextSnapshot, error)
	AppendCompactionSetting(int) error
}

type ContextAttemptKind string

const (
	ContextAttemptOpportunistic ContextAttemptKind = "opportunistic"
	ContextAttemptCapacity      ContextAttemptKind = "capacity"
	ContextAttemptModelSwap     ContextAttemptKind = "model_swap"
)

type ContextOutcome string

const (
	ContextOutcomeCommitted ContextOutcome = "committed"
	ContextOutcomeBelow     ContextOutcome = "below"
	ContextOutcomeStale     ContextOutcome = "stale"
	ContextOutcomeFailed    ContextOutcome = "failed"
	ContextOutcomeCancelled ContextOutcome = ContextOutcome(store.DispatchCancelled)
)

type ContextEvent struct {
	AgentID     string
	Status      CompactionStatus
	Compactions int
}

type CompactionStatus struct {
	Running bool
	Outcome ContextOutcome
}

var (
	ErrInvalidCompactionSetting = errors.New("agent: invalid compaction setting")
	ErrContextRecoveryBlocked   = errors.New("agent: context recovery blocked")
	ErrModelPreflight           = errors.New("agent: model preflight failed")
	ErrCompactionUnavailable    = errors.New("agent: compaction is not configured")
	ErrCompactionImmutable      = errors.New("agent: child compaction setting is immutable")
)

type compactRequest struct {
	Kind        ContextAttemptKind
	Force       bool
	measurement compactionMeasurement
}

type compactionMeasurement struct {
	endSeq    uint64
	suffixLen int
	config    uint64
	input     int
}

type compactResponse struct {
	Outcome        ContextOutcome
	SourceUnits    int
	SourceMessages int
	SourceTokens   int
	SeedTokens     int
}

// contextView values are copied by value
// between the owner and workers. Copies
// share referenced projection data,
// including backing data. This shared
// data is immutable after publication;
// changes construct fresh data rather
// than mutating it.
type contextView struct {
	projection store.ContextProjection
	available  bool
}

func (s contextView) lastSeq() uint64 {
	seq := s.projection.EndSeq
	if suffix := s.projection.Suffix; len(suffix) != 0 {
		seq = max(seq, suffix[len(suffix)-1].Seq)
	}
	return seq
}

func (a *Agent) compactionThreshold() *int {
	if a.compactionOverride != nil {
		return new(*a.compactionOverride)
	}
	if a.id != "" {
		if a.childCompactionDefault == nil {
			return nil
		}
		return new(*a.childCompactionDefault)
	}
	return a.model.CompactionThreshold()
}

type compactionAdmission struct {
	request    compactRequest
	view       contextView
	threshold  *int
	invocation turnInput
	persister  ContextPersister
	curator    store.InferenceSettings
}

type compactionResult struct {
	response compactResponse
	view     contextView
	audit    *compactionAuditInput
	err      error
}

type compactionOwnerRequest struct {
	request    compactRequest
	background bool
	foreground bool
	response   chan compactionResult
}

type compactionJob struct {
	response   chan compactionResult
	cancel     context.CancelCauseFunc
	running    bool
	background bool
}

type compactionPreparation struct {
	admission         compactionAdmission
	result            compactionResult
	compactThroughSeq uint64
	ready             bool
}

type compactionPrepared struct {
	job         *compactionJob
	preparation compactionPreparation
}

type compactionFinished struct {
	job         *compactionJob
	started     time.Time
	preparation compactionPreparation
	begun       *store.ContextSnapshot
	seed        continuationSeed
	result      compactionResult
}

type cancelCompactionRequest struct {
	request  *compactionOwnerRequest
	cause    error
	response chan bool
}

// CompactionSettingRequest asks
// the owner to journal a token
// threshold below the active model's
// context window. The reply reports
// [ErrInvalidCompactionSetting]
// for an invalid threshold and
// [ErrCompactionImmutable] on a
// child, whose setting is fixed at
// construction.
type CompactionSettingRequest struct {
	Setting  int
	Response chan error
}

func viewFromSnapshot(snapshot *store.ContextSnapshot) contextView {
	if snapshot == nil {
		return contextView{}
	}
	return contextView{
		projection: snapshot.Projection,
		available:  true,
	}
}

func prepareCompaction(ctx context.Context, admission compactionAdmission) compactionPreparation {
	preparation := compactionPreparation{admission: admission}
	if admission.persister == nil {
		if admission.request.Force {
			preparation.result = compactionResult{err: ErrCompactionUnavailable}
			return preparation
		}
		preparation.result = compactionResult{response: compactResponse{Outcome: ContextOutcomeBelow}, view: admission.view}
		return preparation
	}
	snapshot, err := admission.persister.SnapshotContext()
	if err != nil {
		preparation.result = compactionResult{err: err, view: admission.view}
		return preparation
	}
	admission.view = viewFromSnapshot(snapshot)
	preparation.admission = admission
	shouldRun, err := compactionEligible(ctx, admission)
	preparation.result = compactionResult{err: err, view: admission.view}
	if err != nil || !shouldRun {
		preparation.result.response = normalizeCompactionResponse(compactResponse{}, err)
		return preparation
	}
	preparation.compactThroughSeq = retentionCut(snapshot.Projection.Suffix)
	if preparation.compactThroughSeq == 0 {
		preparation.result.response.Outcome = ContextOutcomeBelow
		return preparation
	}
	preparation.ready = true
	return preparation
}

func compactionEligible(ctx context.Context, admission compactionAdmission) (bool, error) {
	if admission.request.Force {
		return true, nil
	}
	if admission.threshold == nil {
		return false, nil
	}
	if _, err := ordinaryInputCeiling(&admission.invocation.model); err != nil {
		return false, err
	}
	ordinary, err := compactionInputTokens(admission)
	if err != nil {
		return false, err
	}
	if ordinary >= *admission.threshold {
		return true, nil
	}
	slog.DebugContext(ctx, "agent: compaction below token threshold",
		"kind", admission.request.Kind, "setting", *admission.threshold, "ordinary_tokens", ordinary)
	return false, nil
}

func compactionInputTokens(admission compactionAdmission) (int, error) {
	input := admission.invocation
	projection := admission.view.projection
	measured := admission.request.measurement
	// The journal suffix is append-only until a compaction changes EndSeq.
	if measured.input > 0 && measured.config == input.contextConfig && measured.endSeq == projection.EndSeq &&
		measured.suffixLen <= len(projection.Suffix) {
		total := measured.input
		for _, record := range projection.Suffix[measured.suffixLen:] {
			tokens, err := messageEstimate(input, conversationMessage(record.Message))
			if err != nil {
				return 0, err
			}
			total += tokens
		}
		return total, nil
	}
	return estimateRequest(input, compactionRequestFor(input, projection))
}

func compactionRequestFor(input turnInput, projection store.ContextProjection) *llm.Request {
	return &llm.Request{
		SystemPrompt:    input.systemPrompt,
		Messages:        withHarnessContext(input.harnessContext, projectionMessages(projection)),
		Tools:           input.tools,
		MaxTokens:       input.model.MaxOutputTokens,
		ReasoningEffort: input.effort,
		ThinkingBudget:  input.thinkingBudget,
	}
}

type compactionRider struct {
	ID, Slug string
}

func (a *Agent) snapshotCompactionRiders() []compactionRider {
	entries := make([]compactionRider, 0, len(a.children))
	for _, child := range a.backgroundChildren {
		entries = append(entries, compactionRider{
			ID:   child.id,
			Slug: child.slug,
		})
	}
	for _, child := range a.children {
		entries = append(entries, compactionRider{
			ID:   child.id,
			Slug: child.slug,
		})
	}
	slices.SortFunc(entries, func(a, b compactionRider) int {
		return strings.Compare(a.ID, b.ID)
	})
	return entries
}

func executeCompaction(ctx context.Context, a *Agent, preparation compactionPreparation, begun *store.ContextSnapshot) compactionFinished {
	admission := preparation.admission
	var started time.Time
	response := preparation.result.response
	result := compactionResult{
		response: response,
		view:     viewFromSnapshot(begun),
	}
	curatorProjection := curatorInput(begun.Projection, preparation.compactThroughSeq)
	plan, err := planCompaction(curatorProjection, admission.curator)
	if err == nil {
		result.response.SourceUnits = plan.SourceUnits
		result.response.SourceMessages = plan.SourceMessages
		result.response.SourceTokens = plan.InputTokens
		started = time.Now()
		var setting any
		if admission.threshold != nil {
			setting = *admission.threshold
		}
		slog.InfoContext(ctx, "agent: compaction started",
			"kind", admission.request.Kind, "agent_id", a.id,
			"setting", setting, "source_units", result.response.SourceUnits,
			"source_messages", result.response.SourceMessages, "source_tokens", result.response.SourceTokens)
		var seed continuationSeed
		seed, err = a.compactProjection(ctx, plan)
		if err == nil {
			result.response.SeedTokens = cortexSeedTokens(seed)
			return compactionFinished{
				started:     started,
				preparation: preparation,
				begun:       begun,
				seed:        seed,
				result:      result,
			}
		}
	}
	if cause := context.Cause(ctx); cause != nil {
		err = cause
	}
	result.response = normalizeCompactionResponse(result.response, err)
	result.err = err
	return compactionFinished{
		started:     started,
		preparation: preparation,
		begun:       begun,
		result:      result,
	}
}

func (a *Agent) commitCompaction(ctx context.Context, finished compactionFinished) compactionResult {
	admission := finished.preparation.admission
	var inputs []store.MessageInput
	for _, message := range compactionMessages(finished.begun.Projection.JournalPath, finished.seed, a.snapshotCompactionRiders()) {
		raw, err := json.Marshal(message)
		if err != nil {
			panic(err)
		}
		inputs = append(inputs, store.MessageInput{
			Role: message.Role,
			Msg:  raw,
		})
	}
	committed, err := admission.persister.EndContextCompaction(finished.begun.StartSeq, finished.seed.Curator, inputs...)
	if err != nil {
		result := finished.result
		result.response = normalizeCompactionResponse(result.response, err)
		result.err = err
		return result
	}
	result := finished.result
	result.response.Outcome = ContextOutcomeCommitted
	result.view = viewFromSnapshot(committed)
	slog.InfoContext(ctx, "agent: compaction committed",
		"start_seq", finished.begun.StartSeq, "end_seq", committed.Projection.EndSeq,
		"duration", time.Since(finished.started),
		"source_units", result.response.SourceUnits,
		"source_messages", result.response.SourceMessages, "source_tokens", result.response.SourceTokens,
		"seed_tokens", result.response.SeedTokens)
	if path, ok := admission.persister.(interface{ Path() string }); ok {
		result.audit = &compactionAuditInput{
			JournalPath:       path.Path(),
			StartSeq:          finished.begun.StartSeq,
			EndSeq:            committed.Projection.EndSeq,
			CompactThroughSeq: finished.preparation.compactThroughSeq,
			Seed:              finished.seed,
		}
	}
	return result
}

func normalizeCompactionResponse(response compactResponse, err error) compactResponse {
	if response.Outcome == "" {
		switch {
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded), errors.Is(err, ErrClosed):
			response.Outcome = ContextOutcomeCancelled
		case errors.Is(err, store.ErrStaleHead):
			response.Outcome = ContextOutcomeStale
		case err != nil:
			response.Outcome = ContextOutcomeFailed
		default:
			response.Outcome = ContextOutcomeBelow
		}
	}
	return response
}

func contextFillForRequest(input turnInput, request *llm.Request, authoritative int) (float64, bool) {
	ceiling, err := ordinaryInputCeiling(&input.model)
	if err != nil {
		return 0, false
	}
	ordinary := authoritative
	if ordinary <= 0 {
		ordinary, err = estimateRequest(input, request)
		if err != nil {
			return 0, false
		}
	}
	return clampContextFill(float64(ordinary) / float64(ceiling)), true
}

func cortexSeedTokens(seed continuationSeed) int {
	if seed.Text == "" {
		return 0
	}
	return max(1, len([]rune(seed.Text))/4)
}
