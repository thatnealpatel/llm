package agent

import (
	"context"
	_ "embed"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"patel.codes/llm/internal/ant"
	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

const (
	thinkModel     = "gpt-6-astra"
	thinkEffort    = llm.EffortMedium
	thinkAntModel  = "claude-opus-5-5"
	thinkMaxOutput = 128000

	thinkDescription = "Get independent, one-shot advice on a decision or hard problem in an isolated context."
)

var (
	errThinkProfile    = errors.New("think profile must be empty, maths, or code")
	errThinkPrompt     = errors.New("think requires non-empty prompts")
	errThinkEffort     = errors.New("think effort is unsupported by model")
	errThinkModel      = errors.New("think model is unavailable")
	errThinkResponse   = errors.New("think provider response is malformed")
	errThinkFailed     = errors.New("think completion failed")
	errThinkJournal    = errors.New("think comparison journal failed")
	errThinkInputLimit = errors.New("think input exceeds 100K estimated tokens")
)

var (
	//go:embed templates/think_maths_system_prompt.md
	thinkMathsSystemPrompt string

	//go:embed templates/think_code_system_prompt.md
	thinkCodeSystemPrompt string
)

type thinkInput struct {
	Profile      string `json:"profile"`
	SystemPrompt string `json:"system_prompt"`
	Message      string `json:"message"`
}

type thinkCandidate struct {
	Text       string         `json:"text"`
	StopReason llm.StopReason `json:"stop_reason,omitempty"`
	Error      string         `json:"error,omitempty"`
}

type thinkOutput struct {
	ComparisonID string            `json:"comparison_id"`
	Candidates   [2]thinkCandidate `json:"candidates"`
}

type thinkCompletion struct {
	Backend  string        `json:"backend"`
	Model    string        `json:"model"`
	Effort   llm.Effort    `json:"effort"`
	Response *llm.Response `json:"response"`
	Error    error         `json:"-"`
	Failure  string        `json:"error,omitempty"`
}

type thinkComparison struct {
	ComparisonID string             `json:"comparison_id"`
	Input        thinkInput         `json:"input"`
	SystemPrompt string             `json:"system_prompt"`
	ViewOrder    [2]string          `json:"view_order"`
	Candidates   [2]thinkCompletion `json:"candidates"`
}

var thinkSchema = tools.Parameters{
	Properties: map[string]tools.Property{
		"profile": {
			Type:        "string",
			Enum:        []string{"", "maths", "code"},
			Description: "Required preset selection: use '' for no prefix, or 'maths' or 'code' if applicable.",
		},
		"system_prompt": {
			Type:        "string",
			Description: "State how to approach the task, what standard of evidence to apply, and what form the answer should take.",
		},
		"message": {
			Type:        "string",
			Description: "Give the complete problem, relevant evidence, claims to evaluate, and one question to answer.",
		},
	},
	Required: []string{"profile", "system_prompt", "message"},
}

type thinkTool struct {
	proxyURL         string
	sessionID        string
	models           *llm.Registry
	catalog          *llm.Catalog
	httpClient       *http.Client
	ignoredProviders []string
}

func ThinkTool(sessionID, proxyURL string, models *llm.Registry, cat *llm.Catalog, client *http.Client, ignoredProviders []string) *tools.Function {
	t := &thinkTool{
		proxyURL:         proxyURL,
		sessionID:        sessionID,
		models:           models,
		catalog:          cat,
		httpClient:       client,
		ignoredProviders: ignoredProviders,
	}
	return tools.NewFunction(&tools.Definition{
		Name:           tools.ThinkName,
		Description:    thinkDescription,
		Schema:         thinkSchema,
		Verb:           "think",
		SpillThreshold: 0.10,
		Formatter:      thinkFormatter{},
	}, t.run)
}

type thinkFormatter struct{}

func (thinkFormatter) Summary(input jsontext.Value, _ string) string {
	var in thinkInput
	if err := json.Unmarshal(input, &in); err != nil {
		return ""
	}
	summary := fmt.Sprintf("sys: %d tokens · msg: %d tokens", cortex.EstimateTokens(in.SystemPrompt), cortex.EstimateTokens(in.Message))
	if in.Profile != "" {
		return in.Profile + " · " + summary
	}
	return summary
}

func (t *thinkTool) run(ctx context.Context, raw jsontext.Value) tools.Result {
	in, err := tools.Unmarshal[thinkInput](thinkSchema, raw)
	if err != nil {
		return tools.Result{Error: fmt.Errorf("think input: %w", err)}
	}
	if strings.TrimSpace(in.SystemPrompt) == "" || strings.TrimSpace(in.Message) == "" {
		return tools.Result{Error: errThinkPrompt}
	}

	systemPrompt := in.SystemPrompt
	var prefix string
	switch in.Profile {
	case "":
	case "maths":
		prefix = thinkMathsSystemPrompt
	case "code":
		prefix = thinkCodeSystemPrompt
	default:
		return tools.Result{Error: errThinkProfile}
	}
	if prefix != "" {
		systemPrompt = strings.TrimSpace(prefix) + "\n\n" + systemPrompt
	}

	if cortex.EstimateTokens(systemPrompt)+cortex.EstimateTokens(in.Message) > 100_000 {
		return tools.Result{Error: errThinkInputLimit}
	}
	completions := [2]thinkCompletion{
		{
			Backend: "codex",
			Model:   thinkModel,
			Effort:  thinkEffort,
		},
		{
			Backend: "ant",
			Model:   thinkAntModel + "[1m]",
			Effort:  llm.EffortLow,
		},
	}
	var wg sync.WaitGroup
	wg.Go(func() { completions[0].Response, completions[0].Error = t.completeAstra(ctx, in, systemPrompt) })
	wg.Go(func() { completions[1].Response, completions[1].Error = t.completeAnt(ctx, in, systemPrompt) })
	wg.Wait()
	view := [2]int{0, 1}
	if rand.IntN(2) == 1 {
		view[0], view[1] = view[1], view[0]
	}
	out := thinkOutput{ComparisonID: security.NewLowEntropyID()}
	var viewOrder [2]string
	successes := 0
	for i, index := range view {
		c := &completions[index]
		viewOrder[i] = c.Backend
		if c.Error == nil {
			c.Error = validateThinkResponse(c.Response)
		}
		if c.Error != nil {
			c.Failure = c.Error.Error()
			out.Candidates[i].Error = errThinkFailed.Error()
		} else {
			successes++
			out.Candidates[i] = thinkCandidate{Text: c.Response.Text, StopReason: normalizeThinkStopReason(c.Response.StopReason)}
		}
	}
	if owner := toolOwner(ctx); owner != nil {
		data, err := json.Marshal(thinkComparison{
			ComparisonID: out.ComparisonID,
			Input:        in,
			SystemPrompt: systemPrompt,
			ViewOrder:    viewOrder,
			Candidates:   completions,
		})
		if err != nil {
			return tools.Result{Error: errThinkJournal}
		}
		mutation := &journalMutation{
			diagnostic: "think_comparison",
			data:       data,
			response:   make(chan journalCommit, 1),
		}
		if err := owner.Ask(context.WithoutCancel(ctx), mutation); err != nil {
			return tools.Result{Error: errThinkJournal}
		}
		if commit := <-mutation.response; commit.err != nil {
			return tools.Result{Error: errThinkJournal}
		}
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return tools.Result{Error: fmt.Errorf("encode think output: %w", err)}
	}
	result := tools.Result{Output: string(encoded)}
	if successes == 0 {
		result.Error = errThinkFailed
	}
	return result
}

func (t *thinkTool) completeAstra(ctx context.Context, in thinkInput, systemPrompt string) (*llm.Response, error) {
	model, err := t.models.Lookup(thinkModel)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errThinkModel, err)
	}
	caps, err := t.catalog.Capabilities(ctx, model)
	if err != nil {
		return nil, fmt.Errorf("think capabilities: %w", err)
	}
	if !caps.Supports(thinkEffort) {
		return nil, errThinkEffort
	}

	budget := model.ThinkingBudget
	if !caps.SupportsBudget {
		budget = 0
	}
	inference := store.InferenceSettings{
		Model: *model,
		Sampling: store.Sampling{
			Temperature: new(model.Temperature),
			TopP:        model.TopP,
			TopK:        model.TopK,
			MinP:        model.MinP,
		},
		Effort:         thinkEffort,
		ThinkingBudget: budget,
		SystemPrompt:   systemPrompt,
	}
	oneshot, err := New(ctx, &Params{
		Inference:        &inference,
		Models:           t.models,
		Catalog:          t.catalog,
		Tools:            nil,
		Curator:          nil,
		Persister:        nil,
		SessionID:        t.sessionID,
		IgnoredProviders: t.ignoredProviders,
		HTTPClient:       t.httpClient,
	})
	if err != nil {
		return nil, fmt.Errorf("think agent: %w", err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	runDone := make(chan error, 1)
	go func() { runDone <- oneshot.Run(runCtx) }()
	defer func() {
		cancel()
		<-runDone
	}()

	invocation := &invocationRequest{response: make(chan turnInput, 1)}
	if err := oneshot.Ask(ctx, invocation); err != nil {
		return nil, err
	}
	input := <-invocation.response
	return oneshot.completeInvocation(ctx, input, &llm.Request{
		SystemPrompt:    systemPrompt,
		Messages:        []llm.Message{{Role: llm.RoleUser, Text: in.Message}},
		MaxTokens:       input.model.MaxOutputTokens,
		ReasoningEffort: input.effort,
		ThinkingBudget:  input.thinkingBudget,
	}, nil)
}

func (t *thinkTool) completeAnt(ctx context.Context, in thinkInput, systemPrompt string) (*llm.Response, error) {
	client, err := ant.New(ant.Config{
		Model:      thinkAntModel,
		BaseURL:    t.proxyURL,
		Session:    t.sessionID,
		HTTPClient: t.httpClient,
	})
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Hour)
	defer cancel()
	response, err := client.Complete(ctx, &llm.Request{
		SystemPrompt:    systemPrompt,
		Messages:        []llm.Message{{Role: llm.RoleUser, Text: in.Message}},
		MaxTokens:       thinkMaxOutput,
		ReasoningEffort: llm.EffortLow,
	})
	return response, err
}

func validateThinkResponse(response *llm.Response) error {
	if !validPlainResponse(response) {
		return errThinkResponse
	}
	return nil
}

func validPlainResponse(response *llm.Response) bool {
	return response != nil && response.Message.Role == llm.RoleAssistant &&
		response.Message.ToolID == "" && response.Message.Text == response.Text &&
		len(response.ToolCalls) == 0 && len(response.Message.ToolCalls) == 0 &&
		validText(response.Text)
}

func normalizeThinkStopReason(reason llm.StopReason) llm.StopReason {
	switch reason {
	case llm.StopEndTurn, llm.StopToolUse, llm.StopMaxTokens, llm.StopOther:
		return reason
	default:
		return llm.StopOther
	}
}
