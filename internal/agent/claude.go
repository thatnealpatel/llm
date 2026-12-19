package agent

import (
	"cmp"
	"context"
	_ "embed"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"text/template"
	"time"
	"uuid"

	"patel.codes/llm/internal/claude"
	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/dispatch"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/prompt"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

var (
	//go:embed templates/claude_worker_system_prompt.md
	claudeWorkerSystemPrompt string

	claudeWorkerTemplate = template.Must(template.Must(template.New("claude_worker").Parse(claudeWorkerSystemPrompt)).Parse(cortex.SharedTemplates))

	errClaudeRecursive = errors.New("native Claude cannot delegate yah subagents")
	errClaudeMessage   = errors.New("Claude worker is starting and cannot accept messages yet")
)

func validateClaude(in subagentInput, effort llm.Effort) error {
	if in.Recursive != nil && *in.Recursive {
		return errClaudeRecursive
	}
	if err := claude.ValidateEffort(string(effort)); err != nil {
		return err
	}
	return nil
}

type claudeResume struct {
	journal *store.Journal
	lease   *store.Lease
	replay  *store.DispatchReplay
}

func (s *subagentTool) prepareClaude(ctx context.Context, in subagentInput, directory string, parent *Agent, parentJournal *store.Journal, effort llm.Effort, id string, request *dispatch.Request, selection *dispatch.Response, resume *claudeResume, failBeforeEpoch func(error) tools.Result) tools.Result {
	timeout := defaultSubagentTimeout
	if in.TimeoutSeconds > 0 {
		timeout = time.Duration(in.TimeoutSeconds) * time.Second
	}
	var (
		input claude.Input
		err   error
	)
	if resume == nil {
		input, err = s.claudeInput(in, directory, selection, effort)
	} else {
		input, err = s.resumeClaudeInput(in, directory, resume.replay)
	}
	if err != nil {
		return failBeforeEpoch(err)
	}
	if resume == nil {
		harnessContext, err := cortex.HarnessContext(parent.runtime, directory, toolProject(directory), false)
		if err != nil {
			return failBeforeEpoch(err)
		}
		input.Message = harnessContext + "\n\n" + input.Message
	}
	input.QuotaURL = parent.claudeQuotaURL
	input.HTTPClient = parent.httpClient
	transition := &selectedNativeRequest{
		id:        id,
		cancelled: ctx.Done(),
		response:  make(chan selectedNativeResult, 1),
	}
	if err := parent.Ask(ctx, transition); err != nil {
		return failBeforeEpoch(err)
	}
	queued := <-transition.response
	if queued.err != nil {
		return failBeforeEpoch(queued.err)
	}
	for _, message := range queued.messages {
		input.Message += "\n\n" + message.Content
	}

	createdAt, err := store.NewUTCTime(time.Now().UTC())
	if err != nil {
		return failBeforeEpoch(err)
	}
	native := &store.ClaudeDispatch{
		Model:            input.Model,
		Message:          input.Message,
		SystemPrompt:     input.AppendSystemPrompt,
		SessionID:        input.SessionID,
		ArchiveDirectory: input.ArchiveDirectory,
	}
	baseline := store.DispatchBaseline{
		Claude:            native,
		Session:           parentJournal.Session(),
		ParentDispatch:    parentJournal.Dispatch(),
		Slug:              in.Slug,
		Intent:            in.Intent,
		SelectionRequest:  request,
		SelectionResponse: selection,
		Depth:             parent.childDepth(),
		CreatedAt:         createdAt,
		TimeoutSeconds:    int(timeout / time.Second),
		EffortSelector:    in.Effort,
		RequestedEffort:   effort,
		EffectiveEffort:   effort,
		Tools:             []string{"Bash", "Edit", "Glob", "Grep", "Read", "Write"},
		Directory:         input.Workspace,
	}
	var (
		journal *store.Journal
		lease   *store.Lease
	)
	if resume == nil {
		journal, lease, err = s.store.CreateDispatch(parentJournal.Session(), id, baseline, in.Message)
	} else {
		journal, lease = resume.journal, resume.lease
		baseline = *resume.replay.EffectiveBaseline
		baseline.Claude = native
		baseline.CreatedAt = createdAt
		baseline.TimeoutSeconds = int(timeout / time.Second)
		err = journal.Resume(baseline, in.Message)
	}
	if err != nil {
		return failBeforeEpoch(err)
	}
	for _, message := range queued.messages {
		if err := commitBusMessage(journal, message); err != nil {
			spec := childSpec{
				journal:      journal,
				lease:        lease,
				parent:       parent,
				nativeClaude: true,
			}
			return tools.Result{Error: postCreationFailure(spec, id, err, OutcomeError)}
		}
	}
	if err := claude.OpenInbox(input.Inbox); err != nil {
		spec := childSpec{
			journal:      journal,
			lease:        lease,
			parent:       parent,
			nativeClaude: true,
		}
		return tools.Result{Error: postCreationFailure(spec, id, err, OutcomeError)}
	}

	spec := childSpec{
		journal:         journal,
		lease:           lease,
		parent:          parent,
		slug:            in.Slug,
		spawn:           createdAt.Time,
		deadline:        createdAt.Add(timeout),
		nativeClaude:    true,
		modelName:       input.Model,
		effectiveEffort: effort,
		sink:            parent.sink,
	}
	child := &backgroundChild{
		id:     id,
		slug:   in.Slug,
		spawn:  createdAt.Time,
		native: true,
		steer: func(message BusMessage) error {
			err := claude.Send(input.Inbox, message.Content, func() error {
				return commitBusMessage(journal, message)
			})
			if errors.Is(err, claude.ErrInboxClosed) {
				return fmt.Errorf("%w: %w", errSubagentUnavailable, err)
			}
			return err
		},
	}
	admission := &childAdmission{
		prepared:  true,
		cancelled: ctx.Done(),
		id:        id, background: child,
		start: func(context.Context) {
			runClaudeChild(ctx, spec, child, input, s.runClaude)
		},
		response: make(chan error, 1),
	}
	err = parent.Ask(ctx, admission)
	if err == nil {
		err = <-admission.response
	}
	if err != nil {
		_, closeErr := claude.CloseInbox(input.Inbox)
		return tools.Result{Error: postCreationFailure(spec, id, errors.Join(err, closeErr), OutcomeCancelled)}
	}
	return tools.Result{}
}

func commitBusMessage(journal *store.Journal, message BusMessage) error {
	raw, err := json.Marshal(llm.Message{Role: message.Role, Text: message.Content})
	if err == nil {
		_, err = journal.CommitMessage(store.MessageInput{Role: message.Role, Msg: raw})
	}
	return err
}

func (s *subagentTool) claudeInput(in subagentInput, directory string, selection *dispatch.Response, effort llm.Effort) (claude.Input, error) {
	var rendered strings.Builder
	if err := claudeWorkerTemplate.Execute(&rendered, struct {
		Directory  string
		HostPolicy string
	}{
		Directory:  directory,
		HostPolicy: s.hostPolicy,
	}); err != nil {
		return claude.Input{}, err
	}
	promptText := strings.TrimSpace(rendered.String())
	if guidance := strings.TrimSpace(selection.Spec.Guidance); guidance != "" {
		promptText += "\n\n## Agent guidance\n\n" + prompt.NestMarkdownHeadings(guidance, 3)
	}
	message := in.Message
	sessionID := uuid.NewV7().String()
	archive := filepath.Join(filepath.Dir(s.store.Root()), "claude", sessionID)
	return claude.Input{
		Model:              in.Model,
		SessionID:          sessionID,
		ArchiveDirectory:   archive,
		Inbox:              archive + ".inbox",
		Workspace:          directory,
		AppendSystemPrompt: promptText,
		Message:            message,
		Effort:             string(effort),
	}, nil
}

func (s *subagentTool) resumeClaudeInput(in subagentInput, directory string, replay *store.DispatchReplay) (claude.Input, error) {
	var (
		sessions   []*store.ClaudeDispatch
		notStarted []bool
	)
	for _, record := range replay.Records {
		if record.DispatchBaseline != nil && record.DispatchBaseline.Claude != nil {
			sessions = append(sessions, record.DispatchBaseline.Claude)
			notStarted = append(notStarted, false)
		} else if record.Terminal != nil && len(notStarted) != 0 {
			notStarted[len(notStarted)-1] = record.Terminal.NotStarted
		}
	}
	for i := len(sessions) - 1; i >= 0; i-- {
		resume := claude.ResumeArgument(sessions[i].SessionID, sessions[i].ArchiveDirectory, directory)
		if resume == "" && notStarted[i] {
			continue
		} else if resume == "" {
			return claude.Input{}, fmt.Errorf("%w: session %s has no transcript in the archive or CLI cache", claude.ErrRestore, sessions[i].SessionID)
		}
		for _, session := range sessions[:i+1] {
			if err := claude.RestoreSidecars(session.SessionID, session.ArchiveDirectory, directory); err != nil {
				return claude.Input{}, err
			}
		}
		baseline := replay.EffectiveBaseline
		sessionID := uuid.NewV7().String()
		archive := filepath.Join(filepath.Dir(s.store.Root()), "claude", sessionID)
		return claude.Input{
			Model:              baseline.Claude.Model,
			SessionID:          sessionID,
			ArchiveDirectory:   archive,
			Inbox:              archive + ".inbox",
			Workspace:          directory,
			AppendSystemPrompt: baseline.Claude.SystemPrompt,
			Message:            in.Message,
			Effort:             string(baseline.EffectiveEffort),
			Resume:             resume,
		}, nil
	}
	return claude.Input{}, fmt.Errorf("%w: no recorded transcript in the archive or CLI cache", claude.ErrRestore)
}

// runClaudeChild owns archival, journal persistence, and terminal delivery; the
// transport owns process cleanup.
func runClaudeChild(ownerCtx context.Context, spec childSpec, child *backgroundChild, input claude.Input, run func(context.Context, claude.Input) (*claude.Output, error)) {
	defer child.cancel(nil)
	status := agentStatus{
		state:     SubagentInference,
		startedAt: spec.spawn,
		stateAt:   spec.spawn,
		modelName: spec.modelName,
	}
	publishSubagent(spec, SubagentEvent{
		Phase: SubagentUpdated, ID: child.id, ParentID: spec.parent.id, Slug: spec.slug,
		StartedAt: spec.spawn, EffectiveEffort: spec.effectiveEffort, Stats: statusStats(status),
	})
	if spec.sink != nil {
		input.OnTool = claudeToolEvents(child.id, status, spec.sink)
	}
	ctx, cancel := context.WithDeadlineCause(ownerCtx, spec.deadline, errSubagentTimeout)
	defer cancel()
	output, runErr := run(ctx, input)
	terminal := classifyTerminal(context.Cause(ctx), runErr)
	if terminal.Outcome == OutcomeTimeout || terminal.Outcome == OutcomeCancelled {
		terminal.Err = errors.Join(terminal.Err, runErr)
	}
	terminal.NotStarted = errors.Is(runErr, claude.ErrNotStarted)
	cancel()
	undelivered, err := claude.CloseInbox(input.Inbox)
	if err != nil {
		slog.Warn("close Claude inbox", "session", input.SessionID, "error", err)
	}
	if err := claude.Archive(input); err != nil {
		slog.Warn("archive Claude session", "session", input.SessionID, "directory", input.ArchiveDirectory, "error", err)
	}
	text := ""
	var persistErr error
	if output != nil && len(output.Envelope) != 0 {
		persistErr = spec.journal.Append(store.Record{Type: store.RecordClaudeRun, ClaudeRun: &store.ClaudeRun{
			Envelope:       output.Envelope,
			Metadata:       output.Metadata,
			TranscriptPath: output.TranscriptPath,
		}})
		text = output.Text
	}
	if persistErr == nil && terminal.Outcome == OutcomeOK {
		message, err := json.Marshal(llm.Message{Role: llm.RoleAssistant, Text: text})
		if err != nil {
			persistErr = err
		} else {
			_, persistErr = spec.journal.CommitMessage(store.MessageInput{Role: llm.RoleAssistant, Msg: message})
		}
	}
	if persistErr != nil {
		terminal = Terminal{Outcome: OutcomeError, Err: errors.Join(runErr, persistErr)}
	}
	spec.undelivered = undelivered
	finishChild(spec, child.id, input.Workspace, terminal, text, status, persistErr)
}

func claudeToolEvents(id string, status agentStatus, sink func(Event)) func(claude.Tool) {
	calls := make(map[string]ToolEvent)
	return func(tool claude.Tool) {
		event := calls[tool.ID]
		if tool.Done {
			delete(calls, tool.ID)
			event.Phase = ToolDone
			event.Output = tool.Output
			event.Terminal.Outcome = OutcomeOK
			if tool.Failed {
				event.Terminal.Outcome = OutcomeError
			}
		} else {
			event = ToolEvent{
				Phase:     ToolStart,
				CallID:    tool.ID,
				AgentID:   id,
				Name:      tool.Name,
				Detail:    claudeToolDetail(tool.Input),
				Input:     tool.Input,
				StartedAt: time.Now(),
			}
			calls[tool.ID] = event
		}
		event.Stats = statusStats(status)
		sink(Event{Kind: EventTool, Tool: event})
	}
}

func claudeToolDetail(input jsontext.Value) string {
	var fields struct {
		Command  string `json:"command"`
		FilePath string `json:"file_path"`
		Pattern  string `json:"pattern"`
	}
	json.Unmarshal(input, &fields)
	return cmp.Or(fields.Command, fields.FilePath, fields.Pattern)
}
