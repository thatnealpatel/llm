package agent

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"patel.codes/llm/internal/codex"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

const finalReturnAttempts = 2

var (
	errParkedDescendantYield       = errors.New("yield blocked by parked descendants")
	errCoordinationToolUnavailable = errors.New("tool unavailable during descendant coordination")
)

// ErrUnusableCompletion identifies a completion rejected as unusable.
var ErrUnusableCompletion = errors.New("agent: unusable completion")

// UnusableReason empty means the completion is usable.
type UnusableReason string

const (
	unusableEmpty          UnusableReason = "empty"
	unusableReasoningOnly  UnusableReason = "reasoning_only"
	unusableRefusal        UnusableReason = "refusal"
	unusableProviderError  UnusableReason = "provider_error"
	unusableInvalidPayload UnusableReason = "invalid_payload"
)

const (
	completionCancelled       UnusableReason = UnusableReason(store.DispatchCancelled)
	completionDeadline        UnusableReason = "deadline_exceeded"
	completionIncomplete      UnusableReason = "incomplete_stream"
	completionContextCapacity UnusableReason = "context_capacity"
	completionGeneratedLoop   UnusableReason = "generated_loop"
	completionError           UnusableReason = "completion_error"
	completionFinishMismatch  UnusableReason = "finish_payload_mismatch"
	completionProviderChange  UnusableReason = "provider_transition"
)

// UnusableCompletionError reports that
// recovery was exhausted without a usable
// completion; no assistant message was
// persisted. See #798.
type UnusableCompletionError struct {
	Reason UnusableReason
}

func (e *UnusableCompletionError) Error() string {
	return fmt.Sprintf("agent: model returned no usable completion (%s); no final answer was produced and the session can be continued", e.Reason)
}

func (e *UnusableCompletionError) Unwrap() error {
	return ErrUnusableCompletion
}

type coordinationInferenceError struct {
	err error
}

func (e *coordinationInferenceError) Error() string { return e.err.Error() }
func (e *coordinationInferenceError) Unwrap() error { return e.err }

func markCoordinationInferenceFailure(policy turnPolicy, err error) error {
	if policy != turnPolicyCoordinateDescendants {
		return err
	}
	return &coordinationInferenceError{err: err}
}

// classifyCompletion is structural only: StopReason is
// metadata and never proves usability. See #798.
func classifyCompletion(resp *llm.Response) UnusableReason {
	if resp.Provenance != nil && resp.Provenance.Error != nil {
		return unusableProviderError
	}
	if len(resp.ToolCalls) > 0 || strings.TrimSpace(resp.Text) != "" {
		return ""
	}
	if resp.Provenance != nil && resp.Provenance.Refusal != "" {
		return unusableRefusal
	}
	if strings.TrimSpace(resp.Reasoning) != "" || len(resp.Message.Reasoning) > 0 {
		return unusableReasoningOnly
	}
	return unusableEmpty
}

func completionHasFinishMismatch(resp *llm.Response) bool {
	if resp == nil {
		return false
	}
	hasToolCalls := len(resp.ToolCalls) > 0
	switch resp.StopReason {
	case llm.StopToolUse:
		return !hasToolCalls
	case llm.StopEndTurn:
		return hasToolCalls
	default:
		return false
	}
}

func completionFailureReason(resp *llm.Response, err error) UnusableReason {
	if errors.Is(err, llm.ErrProviderResponse) || resp != nil && resp.Provenance != nil && resp.Provenance.Error != nil {
		return unusableProviderError
	}
	if errors.Is(err, llm.ErrGeneratedLoop) {
		return completionGeneratedLoop
	}
	if errors.Is(err, context.Canceled) {
		return completionCancelled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return completionDeadline
	}
	if errors.Is(err, llm.ErrIncompleteStream) {
		return completionIncomplete
	}
	if llm.IsContextCapacity(err) {
		return completionContextCapacity
	}
	return completionError
}

// Chat reports yield separately from an empty final response.
func (a *Agent) Chat(ctx context.Context, text string) (*TurnResult, error) {
	return a.submitAndWait(ctx, []BusMessage{{Role: llm.RoleUser, Content: text}})
}

func (a *Agent) submitAndWait(ctx context.Context, input []BusMessage) (*TurnResult, error) {
	done := make(chan TurnCompletion, 1)
	request := &SubmitTurnRequest{
		Input:    input,
		Response: make(chan SubmitTurnResponse, 1), Done: done,
	}
	if err := a.Ask(ctx, request); err != nil {
		return nil, err
	}
	if admission := <-request.Response; admission.Err != nil {
		return nil, admission.Err
	}
	completion := <-done
	return completion.Result, completion.Err
}

// turnInput is the immutable input to one
// turn. The owner builds it, and the turn
// goroutine then owns every value in it.
type turnInput struct {
	harnessContext     string
	model              llm.Model
	provider           llm.Provider
	systemPrompt       string
	tools              []llm.ToolDef
	speedMode          llm.SpeedMode
	recursiveSpeedMode llm.SpeedMode
	effort             llm.Effort
	thinkingBudget     int
	history            []llm.Message
	view               contextView
	contextFill        float64
	contextConfig      uint64
	lastProvider       string
	preflight          bool
	curator            *store.InferenceSettings
	executor           *toolExecutor
}

// runTurn drives one admitted foreground turn. The owner keeps servicing its
// inbox while this runs, so every owner interaction goes through [Agent.Ask].
func runTurn(ctx context.Context, a *Agent, request *chatRequest, input turnInput) foregroundResult {
	runCtx, cancel := context.WithCancelCause(codex.WithTurn(ctx))
	defer cancel(nil)
	outcomes := make(chan foregroundResult, 1)
	go func() {
		t := &turn{
			request:      request,
			input:        input,
			history:      input.history,
			view:         input.view,
			contextFill:  input.contextFill,
			lastProvider: input.lastProvider,
		}

		result, err := executeTurn(runCtx, a, t)
		outcomes <- foregroundResult{
			turn:        result,
			interrupted: t.interrupted,
			err:         err,
		}
	}()
	var outcome foregroundResult
	select {
	case outcome = <-outcomes:
	case <-request.cancelled:
		cancel(request.cancelCause)
		outcome = <-outcomes
	}
	return outcome
}

// preflightModel completes the context handoff a model swap left
// pending before the turn reaches its first inference.
func preflightModel(ctx context.Context, a *Agent, t *turn) error {
	if !t.input.preflight || t.input.curator == nil {
		return nil
	}
	response, err := compact(ctx, a, t, compactRequest{Kind: ContextAttemptModelSwap})
	if err != nil {
		return errors.Join(ErrModelPreflight, err)
	}
	if response.Outcome != ContextOutcomeBelow && response.Outcome != ContextOutcomeCommitted {
		return errors.Join(ErrModelPreflight, ErrContextRecoveryBlocked)
	}
	return nil
}

// compact asks the owner for one foreground compaction and republishes its
// context state onto the turn.
func compact(ctx context.Context, a *Agent, t *turn, req compactRequest) (compactResponse, error) {
	response := make(chan compactionResult, 1)
	event := &compactionOwnerRequest{
		request:    req,
		foreground: true,
		response:   response,
	}
	if err := a.Ask(ctx, event); err != nil {
		return compactResponse{}, err
	}
	var result compactionResult
	select {
	case result = <-response:
	case <-ctx.Done():
		cancellation := &cancelCompactionRequest{
			request:  event,
			cause:    context.Cause(ctx),
			response: make(chan bool, 1),
		}
		if err := a.Ask(context.WithoutCancel(ctx), cancellation); err == nil {
			<-cancellation.response
		}
		result = <-response
	}
	t.view = result.view
	return result.response, result.err
}

// turnErr names the cause a cancelled turn
// reports: cancellation always reaches the
// turn through its own context.
func turnErr(ctx context.Context) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return errTurnCancelled
}

// turn is what one foreground turn runs
// over: the [turnInput] it was handed
// plus the values it mutates. The turn
// goroutine owns it and threads it
// through the turn's helpers.
type turn struct {
	interrupted          *completionAnomaly
	request              *chatRequest
	input                turnInput
	history              []llm.Message
	view                 contextView
	contextFill          float64
	lastProvider         string
	attempts             int
	returnAttempts       int
	recovering           bool
	skipDrain            bool
	capacityRecoveryUsed bool
	loopRecoveryUsed     bool
}

func executeTurn(ctx context.Context, a *Agent, t *turn) (result *TurnResult, err error) {
	var (
		pending    *llm.Response
		streamText string
		results    []llm.ToolResult
	)
	defer func() {
		if err == nil {
			return
		}
		cause := err
		if ctx.Err() != nil {
			cause = turnErr(ctx)
		}
		select {
		case <-t.request.cancelled:
			cause = t.request.cancelCause
		default:
			if ctx.Err() == nil {
				return
			}
		}
		reason := completionCancelled
		if errors.Is(cause, context.DeadlineExceeded) {
			reason = completionDeadline
		}
		t.interrupted = completionDiagnostic(t.input, pending, reason, false, true, streamText, "", results, cause)
	}()

	if err := preflightModel(ctx, a, t); err != nil {
		return nil, err
	}
	for _, initial := range t.request.initial {
		if err := appendBusText(ctx, a, t, initial.Role, initial.Content); err != nil {
			return nil, err
		}
	}
	if ctx.Err() != nil {
		return nil, turnErr(ctx)
	}

	type callState struct {
		count int
		spill string // spill path; non-empty only when writeOverflow succeeded
	}
	callSeen := make(map[string]callState)
	const dedupThreshold = 3

	episodes := newMutationEpisodeTracker()
	if t.request.policy == turnPolicyCoordinateDescendants {
		t.returnAttempts = finalReturnAttempts
	}

	for {
		returning := t.returnAttempts > 0
		if returning {
			t.returnAttempts--
		}

		var ephemeral []llm.Message
		deferDrain := t.skipDrain
		t.skipDrain = false
		if ctx.Err() != nil {
			return nil, turnErr(ctx)
		}
		// Drain the bus except on a recovery
		// iteration, whose request must stay
		// identical to the one that produced
		// the unusable completion.
		if !t.recovering && !deferDrain {
			if err := drainBus(ctx, a, t); err != nil {
				return nil, err
			}
		}
		if ctx.Err() != nil {
			return nil, turnErr(ctx)
		}
		if t.request.policy == turnPolicyDrainDescendants {
			if !commitTurn(ctx, a, t) {
				return nil, turnErr(ctx)
			}
			return &TurnResult{Outcome: TurnYielded, deferredFinal: true}, nil
		}

		if !t.recovering {
			if err := announceChildren(ctx, a, t); err != nil {
				return nil, err
			}
		}

		if returning {
			ephemeral = append(ephemeral, llm.UserMessage(llm.YahHarness(
				"Descendants are waiting. Use tool_task now to message or cancel waiting descendants. You have one step. Do not start new work.")))
		}

		var msgs []llm.Message
		if t.input.harnessContext != "" {
			msgs = append(msgs, llm.UserMessage(t.input.harnessContext))
		}
		requestView := t.view
		if requestView.available {
			msgs = append(msgs, projectionMessages(requestView.projection)...)
		} else {
			for _, message := range t.history {
				msgs = append(msgs, conversationMessage(message))
			}
		}
		msgs = append(msgs, ephemeral...)
		var allowedTools []string
		if t.request.policy == turnPolicyCoordinateDescendants {
			allowedTools = []string{tools.TaskName}
		}
		req := &llm.Request{
			SystemPrompt:    t.input.systemPrompt,
			Messages:        msgs,
			Tools:           t.input.tools,
			AllowedTools:    allowedTools,
			MaxTokens:       t.input.model.MaxOutputTokens,
			ReasoningEffort: t.input.effort,
			ThinkingBudget:  t.input.thinkingBudget,
			SpeedMode:       t.input.speedMode,
		}

		useStream := t.request.streaming && !t.recovering
		var (
			resp           *llm.Response
			err            error
			partialVisible strings.Builder
			decodeStart    time.Time
		)
		start := time.Now()
		if useStream {
			resp, err = a.completeInvocation(ctx, t.input, req, func(delta string) {
				if delta != "" && decodeStart.IsZero() {
					decodeStart = time.Now()
				}
				partialVisible.WriteString(delta)
				a.publishEvent(Event{Kind: EventTurn, Turn: TurnEvent{
					AgentID: a.id,
					TurnID:  t.request.id,
					Phase:   TurnDelta,
					Delta:   delta,
				}})
			})
		} else {
			resp, err = a.completeInvocation(ctx, t.input, req, nil)
		}
		pending = resp
		streamText = partialVisible.String()
		results = nil
		completedAt := time.Now()
		t.attempts++
		if ctx.Err() != nil {
			err = turnErr(ctx)
		}
		if err != nil {
			if resp != nil {
				recordTelemetry(ctx, a, t, req, resp, 0, 0, false)
			}
			if ctx.Err() != nil {
				return nil, err
			}
			if journalErr := journalCompletionFailure(ctx, a, t, resp, completionFailureReason(resp, err), t.recovering || returning, partialVisible.String(), err); journalErr != nil {
				return nil, journalErr
			}
			pending, streamText = nil, ""
			if completionHasFinishMismatch(resp) {
				if journalErr := journalCompletionAnomaly(ctx, a, t, resp, completionFinishMismatch, t.recovering || returning); journalErr != nil {
					return nil, journalErr
				}
			}
			if observeErr := journalProviderTransition(ctx, a, t, resp); observeErr != nil {
				return nil, observeErr
			}
			if llm.IsContextCapacity(err) {
				if t.capacityRecoveryUsed {
					return nil, llm.ErrContextCapacity
				}
				t.capacityRecoveryUsed = true
				slog.InfoContext(ctx, "agent: context capacity recovery", "kind", ContextAttemptCapacity)
				resp, recoveryErr := compact(ctx, a, t, compactRequest{Kind: ContextAttemptCapacity, Force: true})
				if recoveryErr != nil {
					return nil, errors.Join(llm.ErrContextCapacity, recoveryErr)
				}
				if resp.Outcome != ContextOutcomeCommitted {
					return nil, errors.Join(llm.ErrContextCapacity, ErrContextRecoveryBlocked)
				}
				t.skipDrain = true
				continue
			}
			if errors.Is(err, llm.ErrGeneratedLoop) {
				if t.loopRecoveryUsed {
					unusable := &UnusableCompletionError{Reason: completionGeneratedLoop}
					return nil, markCoordinationInferenceFailure(t.request.policy, unusable)
				}
				t.loopRecoveryUsed = true
				_, err := a.emitDeterministicNudge(ctx, t, "generated-loop", "Your previous reply was discarded because it degenerated into repetitive output. Answer concisely without repeating.", store.NudgeOriginLoop, t.contextFill, "generated_output")
				if err != nil {
					return nil, err
				}
				continue
			}
			return nil, markCoordinationInferenceFailure(t.request.policy, err)
		}

		var measurement compactionMeasurement
		if requestView.available && resp.Usage.In > 0 {
			measurement = compactionMeasurement{
				endSeq: requestView.projection.EndSeq,
				config: t.input.contextConfig,
				input:  resp.Usage.In,
			}
		}
		if observeErr := journalProviderTransition(ctx, a, t, resp); observeErr != nil {
			return nil, observeErr
		}

		inferElapsed := completedAt.Sub(start)
		decodeElapsed := inferElapsed
		if !decodeStart.IsZero() && resp.Usage.ReasoningTokens == 0 && resp.Reasoning == "" {
			decodeElapsed = completedAt.Sub(decodeStart)
		}
		recordTelemetry(ctx, a, t, req, resp, inferElapsed, decodeElapsed, true)

		if completionHasFinishMismatch(resp) {
			if err := journalCompletionAnomaly(ctx, a, t, resp, completionFinishMismatch, t.recovering || returning); err != nil {
				return nil, err
			}
		}
		yieldRequested := len(resp.ToolCalls) == 1 && resp.ToolCalls[0].Name == yieldName
		yieldMixed := !yieldRequested && slices.ContainsFunc(resp.ToolCalls, func(tc llm.ToolCall) bool { return tc.Name == yieldName })
		terminalRequested := slices.ContainsFunc(resp.ToolCalls, func(tc llm.ToolCall) bool {
			tool := t.input.executor.findTool(tc.Name)
			return tool != nil && tool.tool.Definition().Terminal
		})
		terminalMixed := terminalRequested && len(resp.ToolCalls) != 1

		resp.Message.ToolCalls = slices.Clone(resp.ToolCalls)
		resp.Message.Text = rewriteAssistant(resp.Message.Text)
		resp.Text = rewriteAssistant(resp.Text)

		reason := classifyCompletion(resp)
		if reason == "" {
			if err := store.ValidateAssistantMessage(resp.Message); err != nil {
				reason = unusableInvalidPayload
			}
		}
		if reason != "" {
			if err := journalCompletionAnomaly(ctx, a, t, resp, reason, t.recovering || returning); err != nil {
				return nil, err
			}
			pending, streamText = nil, ""
			switch {
			case reason == unusableRefusal || reason == unusableProviderError:
				// Deterministic for this response;
				// retrying cannot make its refusal or
				// explicit provider failure usable.
			case !t.recovering:
				t.recovering = true
				continue
			}
			unusable := &UnusableCompletionError{Reason: reason}
			return nil, markCoordinationInferenceFailure(t.request.policy, unusable)
		}
		t.recovering = false

		if len(resp.ToolCalls) == 0 {
			reply := resp.Text
			if resp.StopReason == llm.StopMaxTokens {
				reply += "\n\n_(cut off at the length limit. Ask me to continue.)_"
			}
			resp.Text = reply
			resp.Message.Text = reply
			deferredFinal := t.request.policy == turnPolicyCoordinateDescendants ||
				t.request.policy == turnPolicyDeferFinal && a.hasDescendantObligations(ctx)
			if err := appendTurnAssistant(ctx, a, t, resp.Message, resp.Reasoning, resp.Provenance, !deferredFinal); err != nil {
				return nil, err
			}
			pending, streamText = nil, ""
			if deferredFinal {
				if !commitTurn(ctx, a, t) {
					return nil, turnErr(ctx)
				}
				return &TurnResult{
					Outcome:       TurnYielded,
					Text:          reply,
					deferredFinal: true,
				}, nil
			}
			if a.id == "" {
				requestBackgroundCompaction(ctx, a, measurement)
			}
			return &TurnResult{Outcome: TurnFinal, Text: reply}, nil
		}
		var (
			nudges      []string
			spillNudges []struct{ text, detail string }
		)

		for tcIdx, tc := range resp.ToolCalls {
			select {
			case <-t.request.cancelled:
				return nil, t.request.cancelCause
			default:
			}
			if ctx.Err() != nil {
				return nil, turnErr(ctx)
			}
			dedupKey := tc.Name + "\x00" + string(tc.Input)
			cs := callSeen[dedupKey]
			cs.count++
			callSeen[dedupKey] = cs
			if cs.count == dedupThreshold {
				nudges = append(nudges, tc.Name)
			}
			treq := toolRequest{
				AgentID: a.id,
				// Later calls in this batch may depend on the command
				// finishing.
				allowPromotion: a.id == "" && tcIdx == len(resp.ToolCalls)-1,
				Tool:           tc.Name,
				Input:          tc.Input,
			}
			if isMutationTool(tc.Name) {
				treq.MutModel = t.input.model.ModelID
				treq.MutBackend = string(t.input.model.Backend)
				treq.MutEffort = string(t.input.effort)
				treq.MutCompSeq = t.attempts
				treq.MutCallSeq = tcIdx
				treq.MutEpisode = episodes
			}
			var (
				result    tools.Result
				spillPath string
				elapsed   time.Duration
				policyErr error
			)
			if t.request.policy == turnPolicyCoordinateDescendants && tc.Name != tools.TaskName {
				policyErr = fmt.Errorf("%w: %s", errCoordinationToolUnavailable, tc.Name)
			}
			parkedYieldErr := a.parkedYieldError(ctx, tc.Name)
			if terminalMixed {
				mixedErr := fmt.Errorf("terminal tool must be the only tool call")
				spillPath, result, elapsed = t.input.executor.runSyntheticTool(ctx, treq, tools.Result{Output: mixedErr.Error(), Error: mixedErr}, mixedErr)
			} else if yieldMixed {
				spillPath, result, elapsed = t.input.executor.runSyntheticTool(ctx, treq, tools.Result{Output: errYieldMixed.Error(), Error: errYieldMixed}, errYieldMixed)
			} else if policyErr != nil {
				spillPath, result, elapsed = t.input.executor.runSyntheticTool(ctx, treq, tools.Result{Output: policyErr.Error(), Error: policyErr}, policyErr)
			} else if parkedYieldErr != nil {
				spillPath, result, elapsed = t.input.executor.runSyntheticTool(ctx, treq, tools.Result{Output: parkedYieldErr.Error(), Error: parkedYieldErr}, parkedYieldErr)
			} else {
				spillPath, result, elapsed = t.input.executor.runTool(ctx, treq)
			}
			output := result.Output
			errored := result.Error != nil
			if cs.count == 2 && cs.spill != "" {
				if _, err := os.Stat(cs.spill); err == nil {
					text := fmt.Sprintf("The full output of your previous identical %s call is at %s; "+
						"to re-read that data, filter it with jq via tool_bash.", tc.Name, cs.spill)
					spillNudges = append(spillNudges, struct{ text, detail string }{text: text, detail: tc.Name})
				}
			}
			if spillPath != "" {
				cs.spill = spillPath
				callSeen[dedupKey] = cs
			}
			results = append(results, llm.ToolResult{
				ID:      tc.ID,
				Output:  output,
				IsError: errored,
				Nanos:   elapsed.Nanoseconds(),
			})
			if tc.Name == yieldName && errored {
				yieldRequested = false
			}

		}

		if err := appendAssistantToolUnit(ctx, a, t, resp.Message, resp.Reasoning, resp.Provenance, results); err != nil {
			return nil, err
		}
		var completion *ToolCompletion
		if terminalRequested && !terminalMixed && !results[0].IsError {
			call := resp.ToolCalls[0]
			call.Input = slices.Clone(call.Input)
			completion = &ToolCompletion{Call: call, Output: results[0].Output}
		}
		pending, streamText, results = nil, "", nil
		if completion != nil {
			if !commitTurn(ctx, a, t) {
				return nil, turnErr(ctx)
			}
			return &TurnResult{Outcome: TurnToolCompleted, Completion: completion}, nil
		}
		for _, pending := range spillNudges {
			_, err := a.emitDeterministicNudge(ctx, t, "duplicate-spill", pending.text, store.NudgeOriginSpill, t.contextFill, pending.detail)
			if err != nil {
				return nil, err
			}
		}
		requestBackgroundCompaction(ctx, a, measurement)
		if t.request.policy == turnPolicyCoordinateDescendants {
			if !commitTurn(ctx, a, t) {
				return nil, turnErr(ctx)
			}
			return &TurnResult{Outcome: TurnYielded, deferredFinal: true}, nil
		}
		if yieldRequested {
			if !commitTurn(ctx, a, t) {
				return nil, turnErr(ctx)
			}
			return &TurnResult{Outcome: TurnYielded}, nil
		}

		if len(nudges) > 0 {
			text := fmt.Sprintf("You have called %s with identical arguments %d times. This looks like a loop — vary your approach or stop.", strings.Join(nudges, ", "), dedupThreshold)
			_, err := a.emitDeterministicNudge(ctx, t, "repeated-tool", text, store.NudgeOriginLoop, t.contextFill, strings.Join(nudges, ","))
			if err != nil {
				return nil, err
			}
		}
	}
}

func requestBackgroundCompaction(ctx context.Context, a *Agent, measurement compactionMeasurement) {
	background := &backgroundCompactionRequest{
		measurement: measurement,
		done:        make(chan struct{}, 1),
	}
	if a.Ask(ctx, background) == nil {
		<-background.done
	}
}

// recordTelemetry hands one completion measurement to the owner and returns
// once the owner has applied it.
func recordTelemetry(ctx context.Context, a *Agent, t *turn, req *llm.Request, resp *llm.Response, inferElapsed, decodeElapsed time.Duration, completed bool) {
	provider := ""
	if resp.Provenance != nil {
		provider = resp.Provenance.Provider
	}
	reply := make(chan struct{}, 1)
	event := &completionTelemetryEvent{
		usage:         resp.Usage,
		inferElapsed:  inferElapsed,
		decodeElapsed: decodeElapsed,
		completed:     completed,
		contextConfig: t.input.contextConfig,
		provider:      provider,
		reply:         reply,
	}
	if completed || resp.Usage.In > 0 {
		event.contextFill, event.hasContextFill = contextFillForRequest(t.input, req, resp.Usage.In)
		if event.hasContextFill {
			t.contextFill = event.contextFill
		}
	}
	if a.Ask(ctx, event) == nil {
		<-reply
	}
}

// announceChildren records the running children when they differ from
// the last reminder in the visible history. Keeping the reminder in
// place preserves the request prefix for incremental replay.
func announceChildren(ctx context.Context, a *Agent, t *turn) error {
	const label = "Background subagents currently running: "
	isReminder := func(m llm.Message) bool {
		return m.Role == llm.RoleSystem && strings.HasPrefix(m.Text, `<yah type="harness">`+label)
	}
	var previous string
	if t.view.available {
		for _, record := range slices.Backward(t.view.projection.Suffix) {
			if isReminder(record.Message) {
				previous = record.Message.Text
				break
			}
		}
	} else {
		for _, m := range slices.Backward(t.history) {
			if isReminder(m) {
				previous = m.Text
				break
			}
		}
	}
	slugs := a.childSlugs(ctx)
	if len(slugs) == 0 && previous == "" {
		return nil
	}
	text := label + "None."
	if len(slugs) > 0 {
		text = fmt.Sprintf(label+"%q. Their results will be delivered when they finish.", slugs)
	}
	reminder := llm.YahHarness(text)
	if reminder == previous {
		return nil
	}
	return appendBusText(ctx, a, t, llm.RoleSystem, reminder)
}

func (a *Agent) childSlugs(ctx context.Context) []string {
	response := make(chan work, 1)
	if err := a.Ask(ctx, &workRequest{response: response}); err != nil {
		return nil
	}
	current := <-response
	children := current.children
	slugs := make([]string, 0, len(children)+len(current.background))
	for _, child := range current.background {
		slugs = append(slugs, child.slug)
	}
	for _, child := range children {
		slugs = append(slugs, child.slug)
	}
	slices.Sort(slugs)
	return slugs
}

func (a *Agent) parkedYieldError(ctx context.Context, tool string) error {
	if tool != yieldName {
		return nil
	}
	response := make(chan work, 1)
	if err := a.Ask(ctx, &workRequest{response: response}); err != nil {
		return nil
	}
	if (<-response).tasks != 0 {
		return nil
	}
	if slugs := a.parkedChildSlugs(ctx); len(slugs) > 0 {
		return fmt.Errorf("%w: subagents %q are waiting for steering; use tool_task to message them before yielding", errParkedDescendantYield, slugs)
	}
	return nil
}

func drainBus(ctx context.Context, a *Agent, t *turn) error {
	response := make(chan busBatch, 1)
	if err := a.Ask(ctx, &busTakeRequest{response: response}); err != nil {
		return err
	}
	var (
		batchResult = <-response
		messages    = batchResult.messages
		batch       []string
		batchCount  int
		role        llm.Role
	)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		content := strings.Join(batch, "\n\n")
		if err := appendBusText(ctx, a, t, role, content); err != nil {
			return err
		}
		ack := &busAckRequest{count: batchCount, response: make(chan struct{})}
		if err := a.Ask(context.WithoutCancel(ctx), ack); err != nil {
			return err
		}
		<-ack.response
		batch = batch[:0]
		batchCount = 0
		return nil
	}
	for _, message := range messages {
		r := cmp.Or(message.Role, llm.RoleUser)
		if len(batch) > 0 && r != role {
			if err := flush(); err != nil {
				return err
			}
		}
		role = r
		batch = append(batch, message.Content)
		batchCount++
	}
	if err := flush(); err != nil {
		return err
	}
	for _, result := range batchResult.nudges {
		if _, err := a.emitNudge(ctx, t, result.name, result.text, store.NudgeOriginModel, result.facts, &result.evidence); err != nil && !errors.Is(err, errNudgeInput) {
			return err
		}
		ack := &nudgeAckRequest{result: result, response: make(chan struct{})}
		if err := a.Ask(context.WithoutCancel(ctx), ack); err != nil {
			return err
		}
		<-ack.response
	}
	return nil
}

func mergeToolError(output string, err error) string {
	if output == "" {
		return err.Error()
	}
	return fmt.Sprintf("%s\n\n[%s]", output, err.Error())
}

func toolDefsFor(registered []registeredTool) []llm.ToolDef {
	var defs []llm.ToolDef
	hasTasks := findRegisteredTool(registered, tools.TaskName) != nil
	for _, registered := range registered {
		definition := registered.tool.Definition()
		schema := definition.Schema
		if definition.Name == tools.BashName && !hasTasks {
			schema.Properties = maps.Clone(schema.Properties)
			delete(schema.Properties, "background")
		}
		// Raw schemas must remain byte-stable for provider caching
		// and incremental replay.
		raw, err := json.Marshal(schema, json.Deterministic(true))
		if err != nil {
			slog.Error("agent: toolDefs marshal failed", "tool", definition.Name, "err", err)
			continue
		}
		defs = append(defs, llm.ToolDef{
			Name:        definition.Name,
			Description: definition.Description,
			Schema:      raw,
		})
	}
	return defs
}

const toolOutputBytesPerToken = 4

func findRegisteredTool(registered []registeredTool, name string) *registeredTool {
	for i := range registered {
		if registered[i].tool.Definition().Name == name {
			return &registered[i]
		}
	}
	return nil
}

func (e *toolExecutor) findTool(name string) *registeredTool {
	return findRegisteredTool(e.tools, name)
}

func (e *toolExecutor) capToolOutput(name string, tool *registeredTool, output string) (string, string, int) {
	limitTokens := int(tool.spillThreshold * float64(e.invocation.model.ContextWindow))
	originalBytes := len(output)
	estimatedTokens := e.invocation.provider.EstimateTokens(output)
	if estimatedTokens <= limitTokens && originalBytes <= limitTokens*toolOutputBytesPerToken {
		return output, "", 0
	}
	path, err := writeOverflow(e.session, name, output)
	if err == nil {
		slog.Warn("agent: tool output over budget", "tool", name, "bytes", originalBytes, "tokens", estimatedTokens, "limit", limitTokens, "action", "spilled", "path", path)
		message := fmt.Sprintf("output was %d bytes, placed in full at %s; for JSON results, filter with jq via tool_bash (e.g. jq '.matches[0]' %s); for plain text, read with tool_read", originalBytes, path, path)
		return message, path, originalBytes
	}
	slog.Error("agent: spill write failed", "tool", name, "err", err)
	slog.Warn("agent: tool output over budget", "tool", name, "bytes", originalBytes, "tokens", estimatedTokens, "limit", limitTokens, "action", "discarded")
	return fmt.Sprintf("output was %d bytes; could not be saved to a file (%v); it has been discarded", originalBytes, err), "", originalBytes
}

func (e *toolExecutor) toolDetail(name string, input jsontext.Value) (string, bool) {
	tool := e.findTool(name)
	if tool != nil && tool.tool.Definition().Formatter != nil {
		return tool.tool.Definition().Formatter.Summary(input, ""), true
	}
	return fallbackDetail(name, input), tool != nil
}

func isMutationTool(name string) bool {
	return name == tools.EditName
}

func fallbackDetail(name string, input jsontext.Value) string {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(input, &fields); err != nil {
		return ""
	}
	str := func(key string) string {
		raw, ok := fields[key]
		if !ok {
			return ""
		}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return ""
		}
		return s
	}
	switch name {
	case tools.BashName:
		return str("command")
	case tools.ReadName, tools.WriteName, tools.EditName:
		return str("path")
	default:
		return ""
	}
}

func withHarnessContext(context string, messages []llm.Message) []llm.Message {
	return append([]llm.Message{llm.UserMessage(context)}, messages...)
}
