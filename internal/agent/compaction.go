package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"patel.codes/llm/internal/codex"
	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
)

var (
	errCyberPolicy               = errors.New("agent: curator cyber policy rejection")
	ErrCompactionTooLarge        = errors.New("agent: compaction source exceeds curator capacity")
	ErrCompactionInvalidResponse = errors.New("agent: invalid compaction response")
	ErrCompactionTranscript      = errors.New("agent: invalid compaction transcript")
	ErrCompactionCurator         = errors.New("agent: compaction curator failed")
	ErrInvalidContextCapacity    = errors.New("agent: invalid context capacity")
)

type transcriptEnvelope struct {
	Version int              `json:"version"`
	Units   []transcriptUnit `json:"units"`
}

type transcriptUnit struct {
	Messages []transcriptMessage `json:"messages"`
}

type transcriptMessage struct {
	Role               llm.Role             `json:"role"`
	Text               string               `json:"text,omitempty"`
	ToolCallID         string               `json:"tool_call_id,omitempty"`
	Model              string               `json:"model,omitempty"`
	PromptVersion      int                  `json:"prompt_version,omitzero"`
	Reasoning          string               `json:"reasoning,omitempty"`
	ReasoningSummaries []string             `json:"reasoning_summaries,omitempty"`
	ToolCalls          []transcriptToolCall `json:"tool_calls,omitempty"`
}

type transcriptToolCall struct {
	ID     string `json:"id"`
	ItemID string `json:"item_id,omitempty"`
	Name   string `json:"name"`
	Input  string `json:"input"`
}

// ActiveCuratorSettings returns the default curator configuration.
func ActiveCuratorSettings(models *llm.Registry) (*store.InferenceSettings, error) {
	if models == nil {
		return nil, ErrModelsUnavailable
	}
	model, err := models.Lookup(llm.CodexGPT63Astra.ModelID)
	if err != nil {
		return nil, fmt.Errorf("resolve compaction model: %w", err)
	}
	return curatorSettings(model, security.CompactionPromptV3), nil
}

func curatorSettings(model *llm.Model, prompt string) *store.InferenceSettings {
	model.Effort = llm.EffortLow
	return &store.InferenceSettings{
		Model: *model,
		Sampling: store.Sampling{
			Temperature: new(model.Temperature),
			TopP:        model.TopP,
			TopK:        model.TopK,
			MinP:        model.MinP,
		},
		Effort:         llm.EffortLow,
		ThinkingBudget: model.ThinkingBudget,
		SystemPrompt:   prompt,
	}
}

// retentionCut computes the compact_through_seq for
// 80/20 retention. It returns the seq of the last
// message record included in the curator input.
// Returns 0 when all records should be retained (the
// curator sees everything).
func retentionCut(suffix []store.MessageRecord) uint64 {
	n := len(suffix)
	if n == 0 {
		return 0
	}
	keep := (n + 4) / 5 // ceil(0.20 * n)
	if keep >= n {
		return 0
	}
	cutIdx := n - keep
	// Retain the full assistant/tool-result unit.
	for cutIdx > 0 && suffix[cutIdx].Role == llm.RoleTool {
		cutIdx--
	}
	if cutIdx == 0 {
		return 0
	}
	slog.Debug("agent: retention cut",
		"suffix_records", n, "keep", keep, "cut_index", cutIdx,
		"compact_through_seq", suffix[cutIdx-1].Seq)
	return suffix[cutIdx-1].Seq
}

func curatorInput(projection store.ContextProjection, compactThroughSeq uint64) store.ContextProjection {
	out := projection
	i := slices.IndexFunc(out.Suffix, func(m store.MessageRecord) bool { return m.Seq == compactThroughSeq })
	out.Suffix = out.Suffix[:i+1]
	return out
}

func encodeTranscript(units []transcriptUnit, startSeq, endSeq uint64) (string, error) {
	// Transcript strings must not close the surrounding compaction delimiter.
	encoded, err := json.Marshal(transcriptEnvelope{Version: 1, Units: units}, jsontext.EscapeForHTML(true))
	if err != nil {
		return "", fmt.Errorf("%w: encode: %w", ErrCompactionTranscript, err)
	}
	tag := fmt.Sprintf("compaction-%d-to-%d", startSeq, endSeq)
	return "<" + tag + ">\n" + string(encoded) + "\n</" + tag + ">", nil
}

func organizeUnits(projection store.ContextProjection) []transcriptUnit {
	units := make([]transcriptUnit, 0)
	for i := 0; i < len(projection.Suffix); {
		message := projection.Suffix[i]
		unit := transcriptUnit{Messages: []transcriptMessage{transcriptMessageFromRecord(message)}}
		i++
		if message.Message.Role == llm.RoleAssistant && len(message.Message.ToolCalls) > 0 {
			for range message.Message.ToolCalls {
				unit.Messages = append(unit.Messages, transcriptMessageFromRecord(projection.Suffix[i]))
				i++
			}
		}
		units = append(units, unit)
	}
	return units
}

type continuationSeed struct {
	Text    string                  `json:"text"`
	Curator store.InferenceSettings `json:"curator"`
}

func compactionMessages(path string, seed continuationSeed, riders []compactionRider) []llm.Message {
	messages := []llm.Message{{
		Role: llm.RoleSystem,
		Text: llm.YahHarness(fmt.Sprintf("Compaction journal: %q", path)),
	}, {
		Role: llm.RoleAssistant,
		Text: llm.YahCompaction(seed.Curator.Model.ModelID, seed.Text),
	}}
	if len(riders) == 0 {
		return messages
	}
	var b strings.Builder
	b.WriteString("Results from these children will be delivered by the harness. Do not start them again.\n")
	for _, e := range riders {
		fmt.Fprintf(&b, "- id=%s slug=%s\n", e.ID, e.Slug)
	}
	return append(messages, llm.Message{
		Role: llm.RoleSystem,
		Text: llm.YahHarness(b.String()),
	})
}

func transcriptMessageFromRecord(record store.MessageRecord) transcriptMessage {
	message := record.Message
	out := transcriptMessage{
		Role: message.Role,
		Text: message.Text,
	}
	if message.Role == llm.RoleTool {
		out.ToolCallID = message.ToolID
		return out
	}
	if message.Role != llm.RoleAssistant {
		return out
	}
	out.Reasoning = record.Reasoning
	for _, block := range message.Reasoning {
		for _, summary := range block.Summary {
			if summary != "" {
				out.ReasoningSummaries = append(out.ReasoningSummaries, summary)
			}
		}
	}
	for _, call := range message.ToolCalls {
		out.ToolCalls = append(out.ToolCalls, transcriptToolCall{
			ID:     call.ID,
			ItemID: call.ItemID,
			Name:   call.Name,
			Input:  string(call.Input),
		})
	}
	return out
}

func projectionMessages(projection store.ContextProjection) []llm.Message {
	var messages []llm.Message
	for _, record := range projection.Suffix {
		messages = append(messages, conversationMessage(record.Message))
	}
	return messages
}

type compactionPlan struct {
	Messages       []llm.Message
	InputTokens    int
	SourceUnits    int
	SourceMessages int
}

func planCompaction(projection store.ContextProjection, curator store.InferenceSettings) (*compactionPlan, error) {
	units := organizeUnits(projection)
	transcript, err := encodeTranscript(units, projection.StartSeq, projection.EndSeq)
	if err != nil {
		return nil, err
	}
	messages := []llm.Message{llm.UserMessage(transcript)}
	tokens, err := estimateCuratorInput(messages, curator)
	if err != nil {
		return nil, err
	}
	sourceMessages := 0
	for _, unit := range units {
		sourceMessages += len(unit.Messages)
	}
	return &compactionPlan{
		Messages:       messages,
		InputTokens:    tokens,
		SourceUnits:    len(units),
		SourceMessages: sourceMessages,
	}, nil
}

func estimateCuratorInput(messages []llm.Message, curator store.InferenceSettings) (int, error) {
	tokens := 32 + cortex.EstimateTokens(curator.SystemPrompt)
	for _, message := range messages {
		encoded, err := json.Marshal(message)
		if err != nil {
			return 0, err
		}
		tokens += cortex.EstimateTokens(string(encoded)) + 8
	}
	return tokens, nil
}

func (a *Agent) compactProjection(ctx context.Context, plan *compactionPlan) (continuationSeed, error) {
	if a.curator == nil {
		return continuationSeed{}, ErrCompactionUnavailable
	}
	settings := *a.curator
	ceiling, err := ordinaryInputCeiling(&settings.Model)
	if err != nil {
		return continuationSeed{}, err
	}
	if plan.InputTokens > ceiling {
		return continuationSeed{}, fmt.Errorf("%w: estimated %d tokens", ErrCompactionTooLarge, plan.InputTokens)
	}
	for _, fallback := range []bool{false, true} {
		settings := *a.curator
		if fallback {
			if err := ctx.Err(); err != nil {
				return continuationSeed{}, err
			}
			model, err := a.models.Lookup(llm.ORDeepSeekV41Flash.ModelID)
			if err != nil {
				return continuationSeed{}, err
			}
			settings = *curatorSettings(model, settings.SystemPrompt)
			tokens, err := estimateCuratorInput(plan.Messages, settings)
			if err != nil {
				return continuationSeed{}, err
			}
			ceiling, err := ordinaryInputCeiling(&settings.Model)
			if err != nil {
				return continuationSeed{}, err
			}
			if tokens > ceiling {
				return continuationSeed{}, fmt.Errorf("%w: estimated %d tokens", ErrCompactionTooLarge, tokens)
			}
		}
		seed, err := a.runCompactionCurator(ctx, plan, settings, fallback)
		if !fallback && errors.Is(err, errCyberPolicy) {
			continue
		}
		return seed, err
	}
	return continuationSeed{}, ErrCompactionCurator
}

func (a *Agent) runCompactionCurator(ctx context.Context, plan *compactionPlan, settings store.InferenceSettings, fallback bool) (continuationSeed, error) {
	curator, err := a.newHelper(ctx, Params{
		Settings:         &store.Runtime{Inference: settings},
		HTTPClient:       a.httpClient,
		IgnoredProviders: a.ignoredProviders,
		Catalog:          a.catalog,
		SessionID:        a.session,
	})
	if err != nil {
		return continuationSeed{}, err
	}
	runCtx, cancel := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- curator.Run(runCtx) }()
	defer func() {
		cancel()
		<-runDone
	}()
	var lastErr error
	for range 2 {
		if err := ctx.Err(); err != nil {
			return continuationSeed{}, err
		}
		response, err := curator.Complete(ctx, plan.Messages)
		if err != nil {
			if errors.Is(err, ErrClosed) || ctx.Err() != nil {
				return continuationSeed{}, err
			}
			lastErr = classifyCompactionProviderError(err)
			if !fallback && settings.Model.Backend == llm.Codex && errors.Is(lastErr, ErrCompactionCurator) && codex.IsCyberPolicy(err) && ctx.Err() == nil {
				return continuationSeed{}, errCyberPolicy
			}
			if !fallback || !errors.Is(lastErr, ErrCompactionCurator) {
				return continuationSeed{}, lastErr
			}
			continue
		}
		seed, err := validateCompactionResponse(response, settings)
		if err != nil {
			if !fallback {
				return continuationSeed{}, err
			}
			lastErr = err
			continue
		}
		if compactionSeedLabelCount(seed.Text) >= 4 {
			return seed, nil
		}
		lastErr = fmt.Errorf("%w: seed labels", ErrCompactionInvalidResponse)
	}
	return continuationSeed{}, lastErr
}

func classifyCompactionProviderError(err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case llm.IsContextCapacity(err):
		return llm.ErrContextCapacity
	default:
		return ErrCompactionCurator
	}
}

func validateCompactionResponse(response *llm.Response, curator store.InferenceSettings) (continuationSeed, error) {
	invalid := func(reason string) (continuationSeed, error) {
		return continuationSeed{}, fmt.Errorf("%w: %s", ErrCompactionInvalidResponse, reason)
	}
	if response == nil {
		return invalid("nil response")
	}
	if response.StopReason != llm.StopEndTurn {
		return invalid("stop reason")
	}
	if len(response.ToolCalls) != 0 || len(response.Message.ToolCalls) != 0 {
		return invalid("tool calls")
	}
	if response.Message.Role != llm.RoleAssistant || response.Message.ToolID != "" {
		return invalid("message role")
	}
	if response.Message.Text != response.Text {
		return invalid("text mismatch")
	}
	if !validText(response.Text) || !validText(response.Reasoning) {
		return invalid("invalid text")
	}
	if response.Usage.In <= 0 || response.Usage.Out < 1 {
		return invalid("usage")
	}
	if response.Usage.ReasoningTokens < 0 || response.Usage.ReasoningTokens > response.Usage.Out {
		return invalid("reasoning usage")
	}
	seed := continuationSeed{Text: strings.TrimSpace(response.Text), Curator: curator}
	if seed.Text == "" {
		return invalid("seed")
	}
	return seed, nil
}

var compactionSeedLabel = regexp.MustCompile(`(?mi)^(?:#+ )?[*_]*(objective|constraints|state|decisions|next|open)(?:[^a-z]|$)`)

func compactionSeedLabelCount(text string) int {
	seen := map[string]bool{}
	for _, m := range compactionSeedLabel.FindAllStringSubmatch(text, -1) {
		seen[strings.ToLower(m[1])] = true
	}
	return len(seen)
}

func validText(text string) bool {
	return utf8.ValidString(text) && !strings.ContainsRune(text, '\x00')
}

func textEstimate(provider llm.Provider, text string) (int, error) {
	if provider == nil {
		return 0, ErrInferenceUnavailable
	}
	// One token per three bytes lifts CJK
	// to roughly a token per rune without
	// byte-counting ASCII; provider
	// capacity errors backstop the residual
	// byte-token under-count. See #748.
	fallback := (len(text) + 2) / 3
	return max(provider.EstimateTokens(text), fallback), nil
}

func messageEstimate(input turnInput, message llm.Message) (int, error) {
	// Same-model Codex replay uses the raw items instead of the typed mirrors.
	if input.model.Backend == llm.Codex && message.Role == llm.RoleAssistant &&
		message.CodexOutput != nil && message.CodexOutput.Model == input.model.ModelID {
		message.Text = ""
		message.ToolCalls = nil
		message.Reasoning = nil
	} else {
		message.CodexOutput = nil
	}
	encoded, err := json.Marshal(message)
	if err != nil {
		return 0, err
	}
	tokens, err := textEstimate(input.provider, string(encoded))
	if err != nil {
		return 0, err
	}
	return tokens + 8, nil
}

func toolEstimate(provider llm.Provider, tool llm.ToolDef) (int, error) {
	encoded, err := json.Marshal(tool)
	if err != nil {
		return 0, err
	}
	tokens, err := textEstimate(provider, string(encoded))
	if err != nil {
		return 0, err
	}
	return tokens + 16, nil
}

func estimateRequest(input turnInput, request *llm.Request) (int, error) {
	total := 32
	text, err := textEstimate(input.provider, request.SystemPrompt)
	if err != nil {
		return 0, err
	}
	total += text
	for _, message := range request.Messages {
		n, err := messageEstimate(input, message)
		if err != nil {
			return 0, err
		}
		total += n
	}
	for _, tool := range request.Tools {
		n, err := toolEstimate(input.provider, tool)
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

func ordinaryInputCeiling(model *llm.Model) (int, error) {
	if model == nil {
		return 0, ErrInvalidContextCapacity
	}
	ceiling := model.ContextWindow - model.MaxOutputTokens
	if ceiling <= 0 {
		return 0, fmt.Errorf("%w: non-positive ordinary input ceiling", ErrInvalidContextCapacity)
	}
	return ceiling, nil
}

func clampContextFill(fill float64) float64 {
	return min(1, max(0, fill))
}
