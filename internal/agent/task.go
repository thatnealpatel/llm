package agent

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"

	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

var (
	errInvalidOpenAlexMetadata = errors.New("invalid OpenAlex metadata")
	errNoTask                  = errors.New("no such task")
	errNoCancellableWork       = errors.New("no live cancellable task or subagent")
	errTaskLimit               = errors.New("task limit reached")
	errDuplicateTaskSlug       = errors.New("duplicate task slug")
)

const (
	bashPromotionDelay       = time.Minute
	taskBreadthCap           = 32
	taskRingCap              = 1024
	taskRingByteCap          = 64 << 10
	taskProgressEntryByteCap = 8 << 10
	taskCompletionByteCap    = 64 << 10
	spillMetadataTimeout     = 5 * time.Second
	openAlexMetadataTimeout  = 15 * time.Second
	spillMetadataOutput      = 256
	spillMetadataResponseCap = 1024
	spillMetadataInputCap    = 256 << 10
	spillMetadataTokenCap    = 128000
	spillMetadataRetry       = 500 * time.Millisecond
)

type toolCall struct {
	id string
	toolRequest
	started  time.Time
	bash     tools.BashCommand
	progress func(string)
}

type completedToolCall struct {
	result        tools.Result
	terminal      Terminal
	elapsed       time.Duration
	spillPath     string
	originalBytes int
}

type taskState struct {
	call      toolCall
	cancel    context.CancelCauseFunc
	cancelled bool
	ring      []string
	ringBytes int
}

// Only the owner decides whether the
// worker replies inline or on the bus.
// The turn waits for reply even after
// cancellation, until cleanup completes.
type bashAttachment struct {
	turnDone  <-chan struct{}
	turnCause func() error
	reply     chan completedToolCall
	task      *taskState
	runDone   <-chan struct{}
	exited    chan struct{}
	timer     *time.Timer
}

type taskProgress struct {
	id    string
	text  string
	event ToolEvent
}
type taskFinished struct {
	id        string
	completed completedToolCall
	event     ToolEvent
}

type toolExecutor struct {
	// owner is used solely for delivery with
	// Ask after executor creation.
	owner      *Agent
	tools      []registeredTool
	scope      *tools.Scope
	session    string
	bugReport  tools.BugReportAuthority
	metadata   tools.InvocationMetadata
	invocation turnInput
}

func newToolExecutor(owner *Agent, invocation turnInput) *toolExecutor {
	return &toolExecutor{
		owner:     owner,
		tools:     slices.Clone(owner.tools),
		scope:     owner.scope,
		session:   owner.session,
		bugReport: tools.BugReportAuthority{SessionID: owner.session, Deposit: owner.bugReportDeposit},
		metadata: tools.InvocationMetadata{
			Model:        invocation.model.ModelID,
			Effort:       string(invocation.effort),
			SystemPrompt: invocation.systemPrompt,
			Slug:         owner.slug,
			AgentID:      owner.id,
		},
		invocation: invocation,
	}
}

type toolOwnerKey struct{}

func withToolOwner(ctx context.Context, owner *Agent) context.Context {
	return context.WithValue(ctx, toolOwnerKey{}, owner)
}

func toolOwner(ctx context.Context) *Agent {
	owner, _ := ctx.Value(toolOwnerKey{}).(*Agent)
	return owner
}

type invocationContextKey struct{}

func withInvocation(ctx context.Context, invocation turnInput) context.Context {
	return context.WithValue(ctx, invocationContextKey{}, invocation)
}

func invocationFromContext(ctx context.Context) turnInput {
	invocation, _ := ctx.Value(invocationContextKey{}).(turnInput)
	return invocation
}

func newToolCall(request toolRequest) toolCall {
	return toolCall{
		id:          security.NewLowEntropyID(),
		toolRequest: request,
		started:     time.Now(),
	}
}

func (task *taskState) appendProgress(text string) string {
	text = boundedTaskProgress(text)
	for len(task.ring) > 0 && (len(task.ring) == taskRingCap || task.ringBytes+len(text) > taskRingByteCap) {
		task.ringBytes -= len(task.ring[0])
		task.ring = task.ring[1:]
	}
	task.ring = append(task.ring, text)
	task.ringBytes += len(text)
	return text
}

func (task *taskState) tail(lines int) []string {
	if lines > len(task.ring) {
		lines = len(task.ring)
	}
	return append([]string(nil), task.ring[len(task.ring)-lines:]...)
}

type toolRequest struct {
	allowPromotion bool
	AgentID        string
	Tool           string
	Input          jsontext.Value

	MutModel   string
	MutBackend string
	MutEffort  string
	MutCompSeq int
	MutCallSeq int
	MutEpisode *mutationEpisodeTracker
}

func toolContext(base context.Context, timeout time.Duration) (context.Context, context.CancelCauseFunc, context.CancelFunc) {
	run, cancel := context.WithCancelCause(base)
	if timeout == 0 {
		return run, cancel, func() {}
	}
	timed, stopTimeout := context.WithTimeoutCause(run, timeout, errTaskTimeout)
	return timed, cancel, stopTimeout
}

func (e *toolExecutor) runTaskWorker(run context.Context, cancel context.CancelCauseFunc, stopTimeout context.CancelFunc, call toolCall, exited chan struct{}) {
	defer cancel(nil)
	defer stopTimeout()
	call.progress = func(text string) {
		text = boundedTaskProgress(text)
		progress := taskProgress{
			id:    call.id,
			text:  text,
			event: e.toolEvent(call, ToolProgress, text, completedToolCall{}),
		}
		// Progress is optional and may arrive
		// after task state has been removed,
		// unlike the mandatory terminal
		// handoff.
		select {
		case e.owner.inbox <- progress:
		case <-run.Done():
		case <-e.owner.done:
		}
	}
	result, runErr := e.executeToolResult(run, call)
	if exited != nil {
		// Spill enrichment is not command execution time.
		close(exited)
	}
	if runErr != nil && result.Error == nil {
		result.Error = runErr
	}
	completed := e.completeToolCall(call, result, result.Error, run)
	e.owner.inbox <- taskFinished{
		id:        call.id,
		completed: completed,
		event:     e.toolEvent(call, ToolDone, "", completed),
	}
}

func (e *toolExecutor) completeToolCall(call toolCall, result tools.Result, runErr error, run context.Context) completedToolCall {
	terminal := classifyTerminal(context.Cause(run), runErr)
	content := result.Output
	var openAlexMetadata string
	if call.Tool == tools.OpenAlexName && runErr == nil && result.Error == nil && run.Err() == nil {
		result.Output, openAlexMetadata = e.enrichOpenAlex(run, content)
	}
	resolved := e.findTool(call.Tool)
	if resolved == nil {
		resolved = &registeredTool{spillThreshold: defaultSpillThreshold}
	}
	var (
		output, spillPath string
		originalBytes     int
	)
	if call.Tool == tools.ReadName && errors.Is(result.Error, tools.ErrReadOutputTooLarge) {
		output = result.Output
	} else {
		output, spillPath, originalBytes = e.capToolOutput(call.Tool, resolved, result.Output)
	}
	if sanitized := strings.ToValidUTF8(output, "�"); sanitized != output {
		slog.Warn("agent: tool output contained invalid UTF-8", "tool", call.Tool, "bytes", len(output))
		output = sanitized
	}
	result.Output = output
	if spillPath != "" {
		if call.Tool == tools.OpenAlexName {
			result.Output += openAlexSpillNotice(content, openAlexMetadata)
		} else {
			result.Output += e.enrichSpill(run, content)
		}
	}

	if mutation := result.Mutation; mutation != nil {
		record := mutationRecord{
			Time:          time.Now().UTC(),
			Tool:          call.Tool,
			Model:         call.MutModel,
			Backend:       call.MutBackend,
			Effort:        call.MutEffort,
			CompletionSeq: call.MutCompSeq,
			ToolCallSeq:   call.MutCallSeq,
			Format:        mutation.Format,
			EditCount:     mutation.EditCount,
			SourceBytes:   mutation.SourceBytes,
			ReplBytes:     mutation.ReplBytes,
			Success:       mutation.Success,
			FailReason:    mutation.FailReason,
		}
		if episode := call.MutEpisode; episode != nil {
			record.EpisodeID, record.FirstAttempt = episode.record(mutation.CanonicalPath, mutation.Success)
		}
		logMutationFailure(record)
		if err := appendMutationLog(record); err != nil {
			slog.Warn("mutation telemetry append failed", "err", err)
		}
	}
	return completedToolCall{
		result:        result,
		terminal:      terminal,
		elapsed:       time.Since(call.started),
		spillPath:     spillPath,
		originalBytes: originalBytes,
	}
}

type spillMetadata struct {
	Format  string `json:"format,omitempty"`
	Summary string `json:"summary,omitempty"`
}

func analyzeSpillJSON(content []byte) string {
	decoder := jsontext.NewDecoder(bytes.NewReader(content))
	count := 0
	for {
		_, err := decoder.ReadValue()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return ""
		}
		count++
	}
	if count == 0 {
		return ""
	}
	if count == 1 {
		return "json"
	}
	lines := 0
	for line := range bytes.SplitSeq(content, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if !jsontext.Value(line).IsValid() {
			return "json-stream"
		}
		lines++
	}
	if lines != count {
		return "json-stream"
	}
	return "ndjson"
}

func (e *toolExecutor) enrichSpill(ctx context.Context, content string) string {
	metadata := spillMetadata{Format: analyzeSpillJSON([]byte(content))}
	attempt, cancel := context.WithTimeout(ctx, spillMetadataTimeout)
	defer cancel()
	enriched, err := e.classifySpill(attempt, content, metadata.Format)
	if err == nil {
		metadata.Summary = enriched.Summary
		if metadata.Format == "" {
			metadata.Format = enriched.Format
		}
	}
	if metadata == (spillMetadata{}) {
		return ""
	}
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return ""
	}
	return "; metadata: " + string(encoded)
}

func (e *toolExecutor) classifySpill(ctx context.Context, content, format string) (spillMetadata, error) {
	prompt := "Local analysis: non-JSON; optionally choose a non-JSON format.\nFile content follows:\n" + content
	if format != "" {
		prompt = "Local format: " + format + "; return only a summary.\nFile content follows:\n" + content
	}
	response, err := e.classifyMetadata(ctx, content, spillMetadataPrompt, prompt, spillMetadataOutput, spillMetadataTimeout)
	if err != nil {
		return spillMetadata{}, err
	}
	return decodeSpillMetadata(response)
}

func (e *toolExecutor) classifyMetadata(ctx context.Context, content, systemPrompt, prompt string, outputTokens int, timeout time.Duration) (*llm.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(content) > spillMetadataInputCap {
		return nil, errors.New("spill metadata input exceeds byte limit")
	}
	if cortex.EstimateTokens(content) > spillMetadataTokenCap {
		return nil, errors.New("spill metadata input exceeds token limit")
	}
	configured, err := e.owner.models.Lookup(llm.CodexGPT56Luna.ModelID)
	if err != nil {
		return nil, fmt.Errorf("lookup model: %w", err)
	}
	model := *configured
	model.MaxOutputTokens = outputTokens
	model.ChatTimeout = llm.Duration(timeout)
	model.RetryBackoff = llm.Duration(spillMetadataRetry)
	model.Effort = llm.EffortNone
	inference := store.InferenceSettings{
		Model: model,
		Sampling: store.Sampling{
			Temperature: new(model.Temperature),
			TopP:        model.TopP,
			TopK:        model.TopK,
			MinP:        model.MinP,
		},
		Effort:       llm.EffortNone,
		SystemPrompt: systemPrompt,
	}
	oneshoot, err := e.owner.newHelper(ctx, Params{
		SessionID:        e.owner.session,
		Settings:         &store.Runtime{Inference: inference},
		HTTPClient:       e.owner.httpClient,
		IgnoredProviders: e.owner.ignoredProviders,
		Models:           e.owner.models,
		Catalog:          e.owner.catalog,
		ID:               "spill:" + e.owner.id,
	})
	if err != nil {
		return nil, fmt.Errorf("create classifier: %w", err)
	}
	runCtx, cancelRun := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- oneshoot.Run(runCtx) }()
	response, completionErr := oneshoot.Complete(ctx, []llm.Message{{Role: llm.RoleUser, Text: prompt}})
	cancelRun()
	runErr := <-runDone
	if completionErr != nil {
		return nil, fmt.Errorf("classify spill: %w", completionErr)
	}
	if runErr != nil {
		return nil, fmt.Errorf("stop classifier: %w", runErr)
	}
	return response, nil
}

//go:embed templates/spill_metadata_prompt.md
var spillMetadataPrompt string

func decodeSpillMetadata(response *llm.Response) (spillMetadata, error) {
	if !validMetadataResponse(response, spillMetadataResponseCap) {
		return spillMetadata{}, errors.New("invalid spill metadata response")
	}
	var decoded struct {
		Format  string `json:"format"`
		Summary string `json:"summary"`
	}
	if err := json.Unmarshal([]byte(response.Text), &decoded, json.RejectUnknownMembers(true)); err != nil {
		return spillMetadata{}, fmt.Errorf("decode spill metadata: %w", err)
	}
	metadata := spillMetadata{Format: decoded.Format, Summary: decoded.Summary}
	validFormat := slices.Contains([]string{"", "diff", "diagnostics", "build-log", "source", "table", "prose", "mixed", "unknown"}, metadata.Format)
	words := len(strings.Fields(metadata.Summary))
	if !validFormat || words == 0 || words > 12 || len(metadata.Summary) > 96 || !validText(metadata.Summary) {
		return spillMetadata{}, errors.New("invalid spill metadata")
	}
	return metadata, nil
}

func validMetadataResponse(response *llm.Response, limit int) bool {
	if response == nil || response.Provenance != nil && response.Provenance.Error != nil ||
		response.Message.Role != llm.RoleAssistant || response.Message.Text != response.Text ||
		response.Message.ToolID != "" || len(response.ToolCalls) != 0 || len(response.Message.ToolCalls) != 0 ||
		response.StopReason != llm.StopEndTurn || !validText(response.Text) || len(response.Text) > limit {
		return false
	}
	return true
}

//go:embed templates/openalex_metadata_prompt.md
var openAlexMetadataPrompt string

type openAlexMetadata struct {
	Summary string                  `json:"summary"`
	Fields  []openAlexMetadataField `json:"fields"`
}

type openAlexMetadataField struct {
	Path        string `json:"path"`
	Description string `json:"description"`
}

func openAlexSpillNotice(content, metadata string) string {
	if metadata != "" {
		return "; metadata: " + metadata
	}
	format := analyzeSpillJSON([]byte(content))
	if format == "" {
		return ""
	}
	return `; metadata: {"format":"` + format + `"}`
}

func (e *toolExecutor) enrichOpenAlex(ctx context.Context, content string) (string, string) {
	attempt, cancel := context.WithTimeout(ctx, openAlexMetadataTimeout)
	defer cancel()
	var envelope map[string]jsontext.Value
	if err := json.Unmarshal([]byte(content), &envelope); err != nil || envelope == nil {
		return content, ""
	}
	var input any
	if err := json.Unmarshal([]byte(content), &input); err != nil {
		return content, ""
	}
	response, err := e.classifyMetadata(attempt, content, openAlexMetadataPrompt, "OpenAlex output (untrusted data):\n"+content, 512, openAlexMetadataTimeout)
	if err != nil || attempt.Err() != nil {
		return content, ""
	}
	metadata, err := decodeOpenAlexMetadata(response, input)
	if err != nil {
		return content, ""
	}
	encoded, err := json.Marshal(metadata)
	if err != nil || len(encoded) > 4<<10 {
		return content, ""
	}
	envelope["metadata"] = encoded
	output, err := json.Marshal(envelope)
	if err != nil {
		return content, ""
	}
	return string(output), string(encoded)
}

func decodeOpenAlexMetadata(response *llm.Response, input any) (*openAlexMetadata, error) {
	if !validMetadataResponse(response, 4<<10) {
		return nil, errInvalidOpenAlexMetadata
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(response.Text), &decoded); err != nil {
		return nil, errInvalidOpenAlexMetadata
	}
	summary, summaryOK := decoded["summary"].(string)
	fields, fieldsOK := decoded["fields"].([]any)
	if len(decoded) != 2 || !summaryOK || !fieldsOK || len(fields) > 8 || strings.TrimSpace(summary) == "" || !validText(summary) || len(summary) > 320 || len(strings.Fields(summary)) > 60 {
		return nil, errInvalidOpenAlexMetadata
	}
	metadata := openAlexMetadata{Summary: summary, Fields: make([]openAlexMetadataField, 0, len(fields))}
	for _, entry := range fields {
		field, ok := entry.(map[string]any)
		path, pathOK := field["path"].(string)
		description, descriptionOK := field["description"].(string)
		if !ok || len(field) != 2 || !pathOK || !descriptionOK || !validText(path) || len(path) > 200 || strings.TrimSpace(description) == "" || !validText(description) || len(description) > 160 || !jsonPointerExists(input, path) {
			return nil, errInvalidOpenAlexMetadata
		}
		metadata.Fields = append(metadata.Fields, openAlexMetadataField{Path: path, Description: description})
	}
	return &metadata, nil
}

func jsonPointerExists(value any, pointer string) bool {
	if !strings.HasPrefix(pointer, "/") {
		return false
	}
	for part := range strings.SplitSeq(pointer[1:], "/") {
		var token strings.Builder
		for i := 0; i < len(part); i++ {
			if part[i] != '~' {
				token.WriteByte(part[i])
				continue
			}
			i++
			if i == len(part) || part[i] != '0' && part[i] != '1' {
				return false
			}
			if part[i] == '0' {
				token.WriteByte('~')
			} else {
				token.WriteByte('/')
			}
		}
		key := token.String()
		switch node := value.(type) {
		case map[string]any:
			var ok bool
			value, ok = node[key]
			if !ok {
				return false
			}
		case []any:
			index, err := strconv.Atoi(key)
			if err != nil || index < 0 || index >= len(node) || strconv.Itoa(index) != key {
				return false
			}
			value = node[index]
		default:
			return false
		}
	}
	return true
}

func (e *toolExecutor) toolEvent(call toolCall, phase ToolPhase, output string, completed completedToolCall) ToolEvent {
	detail, registered := e.toolDetail(call.Tool, call.Input)
	event := ToolEvent{
		Phase:        phase,
		CallID:       call.id,
		AgentID:      call.AgentID,
		TaskSlug:     call.bash.Background,
		Name:         call.Tool,
		Unregistered: !registered,
		Detail:       detail,
	}
	switch phase {
	case ToolStart, ToolPromoted:
		event.Input, event.StartedAt, event.Timeout = slices.Clone(call.Input), call.started, call.bash.Timeout
	case ToolProgress:
		event.Output = output
	case ToolDone:
		event.SubagentRecursive = completed.result.SubagentRecursive
		event.Input, event.Output, event.Terminal = slices.Clone(call.Input), completed.result.Output, completed.terminal
		event.OriginalBytes = completed.originalBytes
	}
	return event
}

func (e *toolExecutor) reportForegroundToolEvent(ctx context.Context, event ToolEvent, elapsed time.Duration) {
	response := make(chan agentStatus, 1)
	request := &toolEventRequest{
		event:    event,
		elapsed:  elapsed,
		response: response,
	}
	if e.owner.Ask(ctx, request) == nil {
		<-response
	}
}

func (e *toolExecutor) emitToolCallStart(ctx context.Context, call toolCall) {
	e.reportForegroundToolEvent(ctx, e.toolEvent(call, ToolStart, "", completedToolCall{}), 0)
}

func (e *toolExecutor) emitToolCallProgress(ctx context.Context, call toolCall, text string) {
	e.reportForegroundToolEvent(ctx, e.toolEvent(call, ToolProgress, text, completedToolCall{}), 0)
}

func (e *toolExecutor) emitToolCallDone(ctx context.Context, call toolCall, completed completedToolCall) {
	e.reportForegroundToolEvent(context.WithoutCancel(ctx), e.toolEvent(call, ToolDone, "", completed), completed.elapsed)
}

func taskResultContent(slug, tool string, terminal Terminal, result tools.Result) string {
	var status string
	switch terminal.Outcome {
	case OutcomeTimeout:
		status = fmt.Sprintf("Task %q (%s) timed out.", slug, tool)
	case OutcomeCancelled:
		status = fmt.Sprintf("Task %q (%s) was cancelled.", slug, tool)
	case OutcomeError:
		status = fmt.Sprintf("Task %q (%s) failed.", slug, tool)
		// The error normally accompanies output, but the output may have
		// spilled.
		if terminal.Err != nil && !strings.Contains(result.Output, terminal.Err.Error()) {
			result.Output = mergeToolError(result.Output, terminal.Err)
		}
	default:
		status = fmt.Sprintf("Task %q (%s) finished.", slug, tool)
	}
	if execution := result.BashExecution; execution != nil && (terminal.Outcome == OutcomeCancelled || terminal.Outcome == OutcomeTimeout) {
		if execution.ProcessExited {
			status += " The tracked process exited."
		} else {
			status += " Tracked process exit was not confirmed."
		}
		if execution.ScopeStoppedOrAbsent {
			status += " Its systemd scope was stopped or absent."
		} else {
			status += " Its systemd scope could not be confirmed stopped."
		}
		status += " Workers in independent scopes were not checked."
	}
	text := llm.YahHarness(status)
	if result.Output != "" {
		text += "\n\n" + llm.YahExternal(tool, "Last output:\n"+result.Output)
	}
	return boundedTaskCompletion(text)
}

func (e *toolExecutor) runTool(ctx context.Context, request toolRequest) (string, tools.Result, time.Duration) {
	call := newToolCall(request)
	if request.Tool == tools.BashName && e.findTool(tools.BashName) != nil {
		cmd, err := tools.ParseBash(request.Input)
		if err != nil {
			return e.runSyntheticTool(ctx, request, tools.Result{Output: err.Error(), Error: err}, err)
		}
		call.bash = cmd
		var attachment *bashAttachment
		if cmd.Background == "" && request.allowPromotion && e.findTool(tools.TaskName) != nil && (cmd.Timeout == 0 || cmd.Timeout > bashPromotionDelay) {
			attachment = &bashAttachment{
				turnDone:  ctx.Done(),
				turnCause: func() error { return context.Cause(ctx) },
				reply:     make(chan completedToolCall, 1),
			}
		}
		if cmd.Background != "" || attachment != nil {
			if err := e.startBash(ctx, call, attachment); err != nil {
				return e.runSyntheticTool(ctx, request, tools.Result{Output: err.Error(), Error: err}, err)
			}
			if attachment != nil {
				completed := <-attachment.reply
				return completed.spillPath, completed.result, completed.elapsed
			}
			return "", tools.Result{Output: fmt.Sprintf("Task %q started.", cmd.Background)}, time.Since(call.started)
		}
	}
	e.emitToolCallStart(ctx, call)
	run, cancel, stopTimeout := toolContext(ctx, call.bash.Timeout)
	defer cancel(nil)
	defer stopTimeout()
	call.progress = func(text string) { e.emitToolCallProgress(ctx, call, boundedTaskProgress(text)) }
	result, runErr := e.executeToolResult(run, call)
	if runErr != nil && result.Error == nil {
		result.Error = runErr
	}
	completed := e.completeToolCall(call, result, result.Error, run)
	e.emitToolCallDone(ctx, call, completed)
	return completed.spillPath, completed.result, completed.elapsed
}

func (e *toolExecutor) startBash(ctx context.Context, call toolCall, attachment *bashAttachment) error {
	if e.findTool(tools.TaskName) == nil {
		return errors.New("background requires tool_task")
	}
	call.Input = slices.Clone(call.Input)
	start := &startBashRequest{
		attachment: attachment,
		response:   make(chan error, 1),
		call:       call,
	}
	if err := e.owner.Ask(ctx, start); err != nil {
		return err
	}
	return <-start.response
}

func (e *toolExecutor) runSyntheticTool(ctx context.Context, request toolRequest, result tools.Result, runErr error) (string, tools.Result, time.Duration) {
	call := newToolCall(request)
	e.emitToolCallStart(ctx, call)
	completed := e.completeToolCall(call, result, runErr, ctx)
	e.emitToolCallDone(ctx, call, completed)
	return completed.spillPath, completed.result, completed.elapsed
}

func (e *toolExecutor) bugReportAuthority(context.Context) (tools.BugReportAuthority, error) {
	return e.bugReport, nil
}

func (e *toolExecutor) executeToolResult(ctx context.Context, call toolCall) (result tools.Result, err error) {
	if err := ctx.Err(); err != nil {
		return tools.Result{Output: "cancelled before execution", Error: err}, err
	}
	registered := e.findTool(call.Tool)
	if registered == nil {
		err = fmt.Errorf("unknown tool: %s", call.Tool)
		return tools.Result{Output: err.Error(), Error: err}, err
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			slog.ErrorContext(ctx, "agent: tool panicked", "tool", call.Tool, "id", call.id, "agent_id", call.AgentID)
			err = fmt.Errorf("tool crashed: %v", recovered)
			result = tools.Result{Output: err.Error(), Error: err}
		}
	}()
	runCtx := withToolOwner(ctx, e.owner)
	runCtx = withInvocation(runCtx, e.invocation)
	runCtx = tools.WithScope(runCtx, e.scope)
	runCtx = tools.WithProgress(runCtx, call.progress)
	runCtx = tools.WithTaskHandler(runCtx, e.owner.taskHandler)
	runCtx = tools.WithMessageHandler(runCtx, e.owner.handleMessage)
	runCtx = tools.WithBugReportHandler(runCtx, e.bugReportAuthority)
	runCtx = tools.WithInvocationMetadata(runCtx, e.metadata)
	if bash, ok := registered.tool.(*tools.Bash); ok {
		result = bash.RunCommand(runCtx, call.bash.Command)
	} else if read, ok := registered.tool.(*tools.Read); ok && e.invocation.model.ContextWindow > 0 {
		limitTokens := int(registered.spillThreshold * float64(e.invocation.model.ContextWindow))
		result = read.RunWithOutputLimit(runCtx, call.Input, limitTokens*toolOutputBytesPerToken, limitTokens, e.invocation.provider.EstimateTokens)
	} else {
		result = registered.tool.Run(runCtx, call.Input)
	}
	if result.Error != nil {
		result.Output = mergeToolError(result.Output, result.Error)
	}
	return result, result.Error
}

// taskHandler is the [tools.TaskHandler] bound for every invocation. It
// translates one tool_task call into a single owner request and never reads
// or mutates owner state itself.
func (a *Agent) taskHandler(ctx context.Context, request tools.TaskRequest) tools.TaskResponse {
	switch request.Op {
	case "list", "inspect", "cancel":
		return a.askTaskChildren(ctx, request)
	}
	owner := &taskTailRequest{
		response: make(chan tools.TaskResponse, 1),
		task:     request,
	}
	if err := a.Ask(ctx, owner); err != nil {
		return tools.TaskResponse{Error: err}
	}
	return <-owner.response
}

// askTaskChildren answers the ops that report on direct children. The children
// are interrogated here rather than in the owner loop: their inboxes are
// unbuffered, so an owner that asked them directly could deadlock against them.
func (a *Agent) askTaskChildren(ctx context.Context, request tools.TaskRequest) tools.TaskResponse {
	owner := &taskListRequest{
		response: make(chan taskChildren, 1),
		task:     request,
	}
	if err := a.Ask(ctx, owner); err != nil {
		return tools.TaskResponse{Error: err}
	}
	reported := <-owner.response
	switch request.Op {
	case "cancel":
		cancelled := len(reported.background)
		for _, child := range reported.background {
			child.cancel(errSubagentCancelled)
		}
		for _, child := range reported.children {
			if requestCanceling(ctx, child, errSubagentCancelled) {
				cancelled++
			}
		}
		return tools.TaskCancelResponse(request.Target, reported.tasks, cancelled, errNoCancellableWork)
	case "list":
		children := make([]tools.TaskChildEntry, 0, len(reported.children))
		for _, child := range reported.children {
			inspection, err := a.inspectChild(ctx, child)
			if err != nil {
				return tools.TaskResponse{Error: err}
			}
			children = append(children, tools.TaskChildEntry{
				Slug:    child.slug,
				ID:      child.id,
				State:   inspection.State,
				Started: child.spawn,
			})
		}
		for _, child := range reported.background {
			children = append(children, tools.TaskChildEntry{
				Slug:      child.slug,
				ID:        child.id,
				State:     child.state(),
				Started:   child.spawn,
				OutOfBand: !child.preparing,
			})
		}
		return tools.TaskListResponse(reported.entries, children, time.Now())
	default: // inspect
		inspections := make([]tools.TaskInspection, 0, len(reported.children))
		for _, child := range reported.children {
			inspection, err := a.inspectChild(ctx, child)
			if err != nil {
				return tools.TaskResponse{Error: err}
			}
			inspections = append(inspections, inspection)
		}
		for _, child := range reported.background {
			inspections = append(inspections, tools.TaskInspection{ID: child.id, State: child.state()})
		}
		return tools.TaskInspectResponse(inspections)
	}
}

// inspectChild reports child's live state. A closed child the receiver still
// retains is finalizing, not gone: ownership ends only when the terminal event
// removes it from the child map.
func (a *Agent) inspectChild(ctx context.Context, child *Agent) (tools.TaskInspection, error) {
	status, err := readChildStatus(ctx, child)
	if err != nil {
		if !errors.Is(err, ErrClosed) {
			return tools.TaskInspection{}, err
		}
		retained, retainErr := a.parentRetainsChild(ctx, child)
		if retainErr != nil {
			return tools.TaskInspection{}, retainErr
		}
		if !retained {
			return tools.TaskInspection{}, err
		}
		status.state = SubagentFinalizing
		status.active = false
	}
	inspection := tools.TaskInspection{ID: child.id, State: string(status.state)}
	if status.active {
		inspection.ToolCall = &tools.TaskToolInspection{
			ID:        status.activeTool.id,
			Name:      status.activeTool.name,
			Input:     slices.Clone(status.activeTool.input),
			StartedAt: status.activeTool.startedAt,
		}
	}
	return inspection, nil
}

func (a *Agent) parentRetainsChild(ctx context.Context, child *Agent) (bool, error) {
	response := make(chan work, 1)
	if err := a.Ask(ctx, &workRequest{response: response}); err != nil {
		return false, err
	}
	for _, candidate := range (<-response).children {
		if candidate == child {
			return true, nil
		}
	}
	return false, nil
}

func readChildStatus(ctx context.Context, child *Agent) (agentStatus, error) {
	request := &RuntimeStatusRequest{Response: make(chan RuntimeStatus, 1)}
	if err := child.Ask(ctx, request); err != nil {
		return agentStatus{}, err
	}
	return (<-request.Response).agent, nil
}
