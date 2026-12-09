package llm

import (
	"fmt"
	"strings"
)

// Backend identifies the serving
// layer behind an OpenAI-compatible
// chat-completions endpoint. The wire
// shape of reasoning, privacy, and
// provider routing fields differs per
// backend.
type Backend string

const (
	Ant              Backend = "ant"
	OpenRouter       Backend = "openrouter"
	OpenCode         Backend = "opencode"
	PaperInstruments Backend = "paperinstruments"
	// Codex serves an OpenAI Responses API
	// over a ChatGPT subscription. It is
	// handled entirely in internal/codex;
	// [newRouter] has no case for it
	// because codex uses its own provider,
	// not [NewOpenAI].
	Codex Backend = "codex"
)

// Effort is a reasoning-intensity
// directive. The seven named levels
// are the canonical OpenRouter enum;
// [EffortNone] is a real directive that
// disables thinking, not the unset
// sentinel. The unset zero value ("")
// is deliberately not a named const: it
// means "defer to the model/template
// default" and emits no directive on
// the wire.
type Effort string

const (
	EffortNone    Effort = "none"
	EffortMinimal Effort = "minimal"
	EffortLow     Effort = "low"
	EffortMedium  Effort = "medium"
	EffortHigh    Effort = "high"
	EffortXHigh   Effort = "xhigh"
	EffortMax     Effort = "max"
)

// Valid reports whether e is a usable
// directive: one of the seven named
// levels or the unset sentinel "" (which
// is valid input that emits nothing).
func (e Effort) Valid() bool {
	switch e {
	case "", EffortNone, EffortMinimal, EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax:
		return true
	}
	return false
}

// MinThinkingBudget and MaxThinkingBudget
// bound the reasoning-token cap,
// matching OpenRouter's documented
// reasoning.max_tokens range.
const (
	MinThinkingBudget = 1024
	MaxThinkingBudget = 128000
)

// ValidThinkingBudget reports whether n
// is a usable reasoning-token cap: the
// unset sentinel 0 (which emits nothing)
// or a value within the bounds.
func ValidThinkingBudget(n int) bool {
	return n == 0 || (n >= MinThinkingBudget && n <= MaxThinkingBudget)
}

type router interface {
	// Apply mutates body with
	// backend-specific request fields:
	// the reasoning directive and, for
	// OpenRouter, the provider object
	// carrying routing and privacy
	// settings. It must run after the
	// sampling knobs are placed on body so
	// the OpenRouter require_parameters
	// check can observe TopK/MinP.
	Apply(body *openAIRequest, req *Request)
	// Build assembles the wire message list
	// from typed Messages.
	Build(req *Request) []chatMessage
}

// ParseIgnoredProviders parses a colon-separated
// provider slug list.
func ParseIgnoredProviders(s string) []string {
	var providers []string
	for provider := range strings.SplitSeq(s, ":") {
		if provider = strings.TrimSpace(provider); provider != "" {
			providers = append(providers, provider)
		}
	}
	return providers
}

func newRouter(backend Backend, modelID string, effort Effort, ignoredProviders []string) (router, error) {
	base := baseRouter{
		modelID: modelID,
		effort:  effort,
		backend: backend,
	}
	switch backend {
	case OpenRouter:
		return openRouterRouter{baseRouter: base, ignoredProviders: ignoredProviders}, nil
	case OpenCode:
		return opencodeRouter{base}, nil
	case PaperInstruments:
		return paperRouter{base}, nil
	default:
		return nil, fmt.Errorf("llm: unknown backend %q", backend)
	}
}

type baseRouter struct {
	modelID string
	effort  Effort
	backend Backend
}

// Build assembles the wire messages for req via
// [buildChatMessages].
func (b baseRouter) Build(req *Request) []chatMessage {
	return buildChatMessages(req.SystemPrompt, req.Messages, b.modelID, b.backend)
}

// resolvedEffort returns the per-turn reasoning level,
// falling back to the per-model default.
func (b baseRouter) resolvedEffort(req *Request) Effort {
	if req.ReasoningEffort != "" {
		return req.ReasoningEffort
	}
	return b.effort
}

type opencodeRouter struct {
	baseRouter
}

// Apply translates the resolved reasoning effort to the portable
// reasoning_effort field and nothing else: the OpenCode gateway
// forwards an oa-compat body verbatim and has no reasoning object,
// provider object, chat-template kwargs, or thinking budget. A
// disable emits no directive, since these models think by default
// and reject "none"; [Clamp] promotes it instead.
//
// It also strips the registry slug prefix so opencode/glm-5.3
// reaches the wire as glm-5.3.
func (r opencodeRouter) Apply(body *openAIRequest, req *Request) {
	effort := r.resolvedEffort(req)
	if effort != "" && effort != EffortNone {
		body.ReasoningEffort = string(effort)
	}
	body.Model = strings.TrimPrefix(body.Model, string(OpenCode)+"/")
}

type paperRouter struct {
	baseRouter
}

func (r paperRouter) Apply(body *openAIRequest, req *Request) {
	effort := r.resolvedEffort(req)
	if effort != "" && effort != EffortNone {
		body.ReasoningEffort = string(effort)
	}
	body.MaxTokens = 0
}

type openRouterRouter struct {
	baseRouter
	ignoredProviders []string
}

// Apply sets the OpenRouter provider object and reasoning directive.
// The privacy flag data_collection:"deny" rides every request so
// prompts are not retained for training. require_parameters:true is
// added when a non-universal sampling param (top_k/min_p) is present
// so OpenRouter routes only to providers that honor it rather than
// silently dropping it.
//
// A real level emits reasoning:{effort:"<level>"}; "none"
// emits the active reasoning:{enabled:false} disable, since a
// thinking-by-default model would otherwise keep thinking. The
// per-turn req.ReasoningEffort overrides the per-model default.
//
// req.ThinkingBudget adds reasoning.max_tokens, which coexists
// with an effort level; "none" wins over a budget since disabling
// thinking and capping it are contradictory.
func (r openRouterRouter) Apply(body *openAIRequest, req *Request) {
	body.Provider = &providerConfig{DataCollection: "deny", Ignore: r.ignoredProviders}
	if body.TopK != nil || body.MinP != nil {
		body.Provider.RequireParameters = true
	}
	effort := r.resolvedEffort(req)
	if effort == EffortNone {
		disabled := false
		body.Reasoning = &reasoningConfig{Enabled: &disabled}
		return
	}
	rc := reasoningConfig{}
	set := false
	if effort != "" {
		rc.Effort = string(effort)
		set = true
	}
	if req.ThinkingBudget > 0 {
		rc.MaxTokens = req.ThinkingBudget
		set = true
	}
	if set {
		body.Reasoning = &rc
	}
}
