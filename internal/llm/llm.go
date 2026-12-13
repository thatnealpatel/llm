// Package llm defines the common
// interface shape for agentic
// interactions built on top of the
// model completion API.
package llm

import (
	"bytes"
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
	"time"

	"patel.codes/llm/internal/security"
)

var (
	ErrGPTFamily        = errors.New("no eligible GPT family version")
	ErrUnknownModel     = errors.New("unknown model")
	ErrRegistryEndpoint = errors.New("invalid LLM registry proxy endpoint")
	ErrRegistryModel    = errors.New("invalid LLM registry model")
)

// Predicate returns Gemini decision-1's probability that question holds
// for input. proxyURL is the relay root (without /v1); a nil client uses
// http.DefaultClient.
func Predicate(ctx context.Context, client *http.Client, proxyURL, input, question string) (float64, error) { //yah:exempt testonly: #1547 lands the first caller.
	body := struct {
		Model     string              `json:"model"`
		Input     string              `json:"input"`
		Questions []predicateQuestion `json:"questions"`
	}{
		Model: "gemini-decision-1",
		Input: input,
		Questions: []predicateQuestion{{
			Type:         "predicate",
			Instructions: question,
		}},
	}
	var result struct {
		Answers []struct {
			Type        string   `json:"type"`
			Probability *float64 `json:"probability"`
		} `json:"answers"`
	}
	if err := postOpenCode(ctx, client, proxyURL, "/v1/decisions", body, &result); err != nil {
		return 0, err
	}
	if len(result.Answers) != 1 || result.Answers[0].Type != "predicate" || result.Answers[0].Probability == nil {
		return 0, fmt.Errorf("%w: decisions: expected one predicate probability", errInvalidResponse)
	}
	probability := *result.Answers[0].Probability
	if !(probability >= 0 && probability <= 1) {
		return 0, fmt.Errorf("%w: decisions: probability outside [0,1]", errInvalidResponse)
	}
	return probability, nil
}

type predicateQuestion struct {
	Type         string `json:"type"`
	Instructions string `json:"instructions"`
}

var errInvalidResponse = errors.New("invalid LLM response")

func postOpenCode(ctx context.Context, client *http.Client, proxyURL, endpoint string, body, result any) error {
	if client == nil {
		client = http.DefaultClient
	}
	headers := map[string]string{
		security.HeaderBackend: string(OpenCode),
		"Content-Type":         "application/json",
	}
	data, err := doHTTP(ctx, slog.Default(), client, strings.TrimRight(proxyURL, "/")+endpoint, body, headers, 0)
	if err != nil {
		return fmt.Errorf("llm %s: %w", endpoint, err)
	}
	// An API error takes precedence even if
	// result fields fail to decode.
	if ae := apiError(data); ae != nil {
		return fmt.Errorf("%w: %s: %w", errInvalidResponse, endpoint, ae)
	}
	if err := json.Unmarshal(data, result); err != nil {
		return fmt.Errorf("%w: %s: %w", errInvalidResponse, endpoint, err)
	}
	return nil
}

// Embeddings returns Qwen3 embedding-8b vectors in input order, using response
// indices rather than record order. An empty batch returns an empty result
// without making a request. proxyURL and client work as in [Predicate].
func Embeddings(ctx context.Context, client *http.Client, proxyURL string, input []string) ([][]float32, error) { //yah:exempt testonly: #1547 lands the first caller.
	if len(input) == 0 {
		return [][]float32{}, nil
	}
	body := struct {
		Model string   `json:"model"`
		Input []string `json:"input"`
	}{
		Model: "qwen3-embedding-8b",
		Input: input,
	}
	var result struct {
		Data []struct {
			Index     *int           `json:"index"`
			Embedding jsontext.Value `json:"embedding"`
		} `json:"data"`
	}
	if err := postOpenCode(ctx, client, proxyURL, "/v1/embeddings", body, &result); err != nil {
		return nil, err
	}
	if len(result.Data) != len(input) {
		return nil, fmt.Errorf("%w: embeddings: got %d records for %d inputs", errInvalidResponse, len(result.Data), len(input))
	}
	vectors := make([][]float32, len(input))
	var dimensions int
	for _, record := range result.Data {
		if record.Index == nil || *record.Index < 0 || *record.Index >= len(input) {
			return nil, fmt.Errorf("%w: embeddings: missing or out-of-range index", errInvalidResponse)
		}
		index := *record.Index
		if vectors[index] != nil {
			return nil, fmt.Errorf("%w: embeddings: duplicate index %d", errInvalidResponse, index)
		}
		// JSON null would otherwise decode as zero in a
		// float32 slice.
		if bytes.Contains(record.Embedding, []byte("null")) {
			return nil, fmt.Errorf("%w: embeddings: null vector component", errInvalidResponse)
		}
		var vector []float32
		if len(record.Embedding) > 0 {
			if err := json.Unmarshal(record.Embedding, &vector); err != nil {
				return nil, fmt.Errorf("%w: embeddings: %w", errInvalidResponse, err)
			}
		}
		if len(vector) == 0 || dimensions != 0 && len(vector) != dimensions {
			return nil, fmt.Errorf("%w: embeddings: empty or inconsistent vectors", errInvalidResponse)
		}
		dimensions = len(vector)
		vectors[index] = vector
	}
	return vectors, nil
}

type Registry struct {
	models map[string]Model
}

func NewRegistry(proxyURL string) (*Registry, error) {
	u, err := url.Parse(proxyURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("%w: %q", ErrRegistryEndpoint, proxyURL)
	}
	return newRegistry(Models, strings.TrimRight(proxyURL, "/"))
}

func newRegistry(models []*Model, proxyURL string) (*Registry, error) {
	registry := &Registry{models: make(map[string]Model, len(models))}
	for _, model := range models {
		bound := cloneModel(model)
		if proxyURL != "" {
			bound.URI = proxyURL
		}
		if err := bound.Validate(); err != nil {

			return nil, fmt.Errorf("%w: model %q: %w", ErrRegistryModel, bound.ModelID, err)
		}
		registry.models[bound.ModelID] = *bound
	}
	return registry, nil
}

func (r *Registry) Lookup(id string) (*Model, error) {
	model, ok := r.models[id]
	if !ok {
		return nil, fmt.Errorf("config: %w %q", ErrUnknownModel, id)
	}
	return cloneModel(&model), nil
}

// GPTFamily returns the selector identity
// of a supported GPT deployment. Exact
// deployment slugs remain the registry
// and persistence identities.
func GPTFamily(id string) string {
	for _, model := range Models {
		if model.ModelID != id || model.Backend != Codex {
			continue
		}
		for _, family := range gptFamilies {
			if strings.HasSuffix(id, strings.TrimPrefix(family, "gpt")) {
				return family
			}
		}
	}
	return ""
}

var gptFamilies = []string{"gpt-sol", "gpt-astra", "gpt-terra", "gpt-luna"}

// IsGPTFamily reports whether id is a GPT
// dispatch selector.
func IsGPTFamily(id string) bool {
	return slices.Contains(gptFamilies, id)
}

// GPTVersions returns registered Codex deployments in
// a selector family. The registry is keyed by exact
// identity, so each version occurs once.
func (r *Registry) GPTVersions(family string) []*Model {
	var models []*Model
	for id, model := range r.models {
		if model.Backend == Codex && GPTFamily(id) == family && family != "" {
			models = append(models, cloneModel(&model))
		}
	}
	return models
}

// EligibleGPTVersions checks eligibility without drawing a deployment. An unset
// effort cannot use a version's default: that would couple effort to the draw.
func (r *Registry) EligibleGPTVersions(ctx context.Context, catalog *Catalog, family string, effort Effort) ([]*Model, error) {
	var (
		eligible  []*Model
		supported []Effort
	)
	for _, model := range r.GPTVersions(family) {
		caps, err := catalog.Capabilities(ctx, model)
		if err != nil {
			return nil, err
		}
		for _, choice := range allEfforts {
			if caps.Supports(choice) && !slices.Contains(supported, choice) {
				supported = append(supported, choice)
			}
		}
		if effort != "" && caps.Supports(effort) {
			eligible = append(eligible, model)
		}
	}
	if len(eligible) == 0 {
		return nil, fmt.Errorf("%w: %s at effort %q requires a supported nonempty effort; supported efforts: %q", ErrGPTFamily, family, effort, supported)
	}
	return eligible, nil
}

func (r *Registry) Rebind(historical Model) (*Model, error) {
	current, err := r.Lookup(historical.ModelID)
	if err != nil {
		return nil, err
	}
	rebound := cloneModel(&historical)
	rebound.URI = current.URI
	return rebound, nil
}

func cloneModel(model *Model) *Model {
	clone := *model
	if model.TopP != nil {
		clone.TopP = new(*model.TopP)
	}
	if model.TopK != nil {
		clone.TopK = new(*model.TopK)
	}
	if model.MinP != nil {
		clone.MinP = new(*model.MinP)
	}
	return &clone
}

func (m *Model) BaseURL() string { return m.URI }

var (
	// See the recommended settings at
	// https://huggingface.co/zai-org/GLM-5.3.
	ORGLM53 = &Model{
		Backend:         "openrouter",
		ModelID:         "z-ai/glm-5.3",
		Temperature:     1.0,
		TopP:            new(0.95),
		MaxOutputTokens: 128_000,
		ContextWindow:   1_000_000,
		Compaction:      250_000,
		Effort:          EffortMax,
		ChatTimeout:     Duration(10 * time.Minute),
		RetryBackoff:    Duration(5 * time.Second),
	}

	// See the recommended settings at
	// https://huggingface.co/zai-org/GLM-5.3-Flash.
	ORGLM53Flash = &Model{
		Backend:         "openrouter",
		ModelID:         "z-ai/glm-5.3-flash",
		Temperature:     1.0,
		TopP:            new(0.95),
		MaxOutputTokens: 131072,
		ContextWindow:   1 << 20,
		Compaction:      262_144,
		Effort:          EffortMax,
		ChatTimeout:     Duration(10 * time.Minute),
		RetryBackoff:    Duration(5 * time.Second),
	}

	// See the recommended settings at
	// https://huggingface.co/moonshotai/Kimi-K3.
	ORKimiK3 = &Model{
		Backend:         "openrouter",
		ModelID:         "moonshotai/kimi-k3",
		Temperature:     1.0,
		TopP:            new(1.0),
		MaxOutputTokens: 131072,
		ContextWindow:   1 << 20,
		Compaction:      262_144,
		Effort:          EffortMax,
		ChatTimeout:     Duration(10 * time.Minute),
		RetryBackoff:    Duration(5 * time.Second),
	}

	// PIUltramarine1Flash uses a
	// provisional conservative local
	// context budget from training context,
	// not a verified hosted API limit:
	// https://www.paperinstruments.com/blog/ultramarine.
	PIUltramarine1Flash = &Model{
		Backend:         PaperInstruments,
		ModelID:         "ultramarine-1-flash",
		Temperature:     1,
		TopP:            new(0.95),
		MaxOutputTokens: 32768,
		ContextWindow:   131072,
		Compaction:      32_768,
		Effort:          EffortMax,
		ChatTimeout:     Duration(10 * time.Minute),
		RetryBackoff:    Duration(5 * time.Second),
	}

	// The OpenCode Go lane, an
	// OpenAI-compatible chat-completions
	// endpoint. See the endpoint table at
	// https://opencode.ai/docs/go/ and the
	// models.dev `opencode-go` provider for
	// limits. The registry slug keeps each
	// entry distinct from the OpenRouter
	// entry for the same model; the router
	// strips the prefix on the wire.
	OCGLM54 = &Model{
		Backend:         "opencode",
		ModelID:         "opencode/glm-5.4",
		Temperature:     1.0,
		MaxOutputTokens: 131072,
		ContextWindow:   1_000_000,
		Compaction:      250_000,
		Effort:          EffortHigh,
		ChatTimeout:     Duration(10 * time.Minute),
		RetryBackoff:    Duration(5 * time.Second),
	}

	OCGLM53 = &Model{
		Backend:         "opencode",
		ModelID:         "opencode/glm-5.3",
		Temperature:     1.0,
		TopP:            new(0.95),
		MaxOutputTokens: 131072,
		ContextWindow:   1_000_000,
		Compaction:      250_000,
		Effort:          EffortHigh,
		ChatTimeout:     Duration(10 * time.Minute),
		RetryBackoff:    Duration(5 * time.Second),
	}

	OCGLM53Flash = &Model{
		Backend:         "opencode",
		ModelID:         "opencode/glm-5.3-flash",
		Temperature:     1.0,
		TopP:            new(0.95),
		MaxOutputTokens: 131072,
		ContextWindow:   1_000_000,
		Compaction:      250_000,
		Effort:          EffortHigh,
		ChatTimeout:     Duration(10 * time.Minute),
		RetryBackoff:    Duration(5 * time.Second),
	}

	// MiniMax M4 exposes no sampling
	// knobs; retain the required neutral
	// temperature and leave optional
	// sampling unset.
	OCMiniMaxM4 = &Model{
		Backend:         "opencode",
		ModelID:         "opencode/minimax-m4",
		Temperature:     1.0,
		MaxOutputTokens: 262144,
		ContextWindow:   1_000_000,
		Compaction:      250_000,
		Effort:          EffortMax,
		ChatTimeout:     Duration(10 * time.Minute),
		RetryBackoff:    Duration(5 * time.Second),
	}

	OCKimiK31Pro = &Model{
		Backend:         "opencode",
		ModelID:         "opencode/kimi-k3.1-pro",
		Temperature:     1.0,
		MaxOutputTokens: 131072,
		ContextWindow:   1 << 20,
		Compaction:      262_144,
		Effort:          EffortHigh,
		ChatTimeout:     Duration(10 * time.Minute),
		RetryBackoff:    Duration(5 * time.Second),
	}

	// Gemini 4 Argon takes no sampling
	// knobs, so only the required neutral
	// temperature is carried.
	OCGemini4Argon = &Model{
		Backend:         "opencode",
		ModelID:         "opencode/gemini-4-argon",
		Temperature:     1.0,
		MaxOutputTokens: 65536,
		ContextWindow:   1 << 20,
		Compaction:      262_144,
		Effort:          EffortHigh,
		ChatTimeout:     Duration(10 * time.Minute),
		RetryBackoff:    Duration(5 * time.Second),
	}

	// See the recommended settings at
	// https://huggingface.co/deepseek-ai/DeepSeek-V4-Pro-0813.
	ORDeepSeekV4Pro0813 = &Model{
		Backend:         "openrouter",
		ModelID:         "deepseek/deepseek-v4-pro-0813",
		Temperature:     1.0,
		TopP:            new(0.95),
		MaxOutputTokens: 384000,
		ContextWindow:   1 << 20,
		Compaction:      262_144,
		Effort:          EffortMax,
		ChatTimeout:     Duration(10 * time.Minute),
		RetryBackoff:    Duration(5 * time.Second),
	}

	// See the recommended settings at
	// https://huggingface.co/deepseek-ai/DeepSeek-V4.1-Flash.
	ORDeepSeekV41Flash = &Model{
		Backend:           "openrouter",
		ModelID:           "deepseek/deepseek-v4.1-flash",
		OpenRouterVariant: "exacto",
		Temperature:       1.0,
		TopP:              new(0.95),
		MaxOutputTokens:   384_000,
		ContextWindow:     1 << 20,
		Compaction:        262_144,
		Effort:            EffortHigh,
		// Allow slower generations to finish. See #1188.
		ChatTimeout:  Duration(20 * time.Minute),
		RetryBackoff: Duration(5 * time.Second),
	}

	// Codex models set temperature to
	// satisfy [Validate]; Responses API
	// ignores sampling (#291).
	CodexGPT61Sol = &Model{
		Backend:         "codex",
		ModelID:         "gpt-6.1-sol",
		Temperature:     1.0,
		MaxOutputTokens: 128000,
		ContextWindow:   1_050_000,
		Compaction:      262_500,
		Effort:          EffortMedium,
		ChatTimeout:     Duration(2 * time.Hour),
		RetryBackoff:    Duration(5 * time.Second),
	}

	CodexGPT62Sol = &Model{
		Backend:         "codex",
		ModelID:         "gpt-6.2-sol",
		Temperature:     1.0,
		MaxOutputTokens: 128_000,
		ContextWindow:   1_050_000,
		Compaction:      262_500,
		Effort:          EffortHigh,
		ChatTimeout:     Duration(2 * time.Hour),
		RetryBackoff:    Duration(5 * time.Second),
	}

	CodexGPT62Astra = &Model{
		Backend:         "codex",
		ModelID:         "gpt-6.2-astra",
		Temperature:     1.0,
		MaxOutputTokens: 128_000,
		ContextWindow:   1_050_000,
		Compaction:      262_500,
		Effort:          EffortHigh,
		ChatTimeout:     Duration(2 * time.Hour),
		RetryBackoff:    Duration(5 * time.Second),
	}

	CodexGPT63Astra = &Model{
		Backend:         "codex",
		ModelID:         "gpt-6.3-astra",
		Temperature:     1.0,
		MaxOutputTokens: 128_000,
		ContextWindow:   1_050_000,
		Compaction:      262_500,
		Effort:          EffortMedium,
		ChatTimeout:     Duration(2 * time.Hour),
		RetryBackoff:    Duration(5 * time.Second),
	}

	CodexGPT61Terra = &Model{
		Backend:         "codex",
		ModelID:         "gpt-6.1-terra",
		Temperature:     1.0,
		MaxOutputTokens: 128_000,
		ContextWindow:   1_050_000,
		Compaction:      262_500,
		Effort:          EffortMedium,
		ChatTimeout:     Duration(2 * time.Hour),
		RetryBackoff:    Duration(5 * time.Second),
	}

	// ContextWindow is 500K, not the 1.05M
	// on the model card: internal/codex
	// speaks the ChatGPT OAuth backend
	// which caps at ~500K total / ~372K
	// input / 128K output. Under our
	// total-minus-output budget semantics,
	// 500K yields exactly the 372K input
	// cap. See #492.
	CodexGPT56Luna = &Model{
		Backend:         "codex",
		ModelID:         "gpt-5.6-luna",
		Temperature:     1.0,
		MaxOutputTokens: 128000,
		ContextWindow:   500000,
		Compaction:      125_000,
		Effort:          EffortXHigh,
		ChatTimeout:     Duration(2 * time.Hour),
		RetryBackoff:    Duration(5 * time.Second),
	}

	// GPT 6 Astra does not have a surcharge
	// billing rate; thus, we declare the
	// full context window.
	CodexGPT6Astra = &Model{
		Backend:         "codex",
		ModelID:         "gpt-6-astra",
		Temperature:     1.0,
		MaxOutputTokens: 128000,
		ContextWindow:   1050000,
		Compaction:      262_500,
		Effort:          EffortMedium,
		ChatTimeout:     Duration(2 * time.Hour),
		RetryBackoff:    Duration(5 * time.Second),
	}
)

// DefaultModelID is the startup model
// when no model is selected explicitly.
// It MUST equal the [Model.ModelID]
// of one of the registered [Models];
// `TestDefaultModelID` guards against
// drift.
const DefaultModelID = "gpt-6.3-astra"

type selectorPin struct {
	ModelID string
	Effort  Effort
}

var (
	DispatchSelectorNative = selectorPin{"gpt-6.2-astra", EffortMedium}
	DispatchSelectorClaude = selectorPin{"claude-mythos-5-2[1m]", EffortMedium}
)

// Models is the set of all registered models.
var Models = startupModels(os.Getenv("YAH_ALLOW_CLAUDE_API"), os.Getenv("YAH_ALLOW_OPENROUTER_ALTERNATIVES"))

func startupModels(allowClaude, allowOpenRouterAlternatives string) []*Model {
	models := []*Model{
		ORDeepSeekV4Pro0813,
		ORDeepSeekV41Flash,
		CodexGPT61Sol,
		CodexGPT62Sol,
		CodexGPT62Astra,
		CodexGPT63Astra,
		CodexGPT61Terra,
		CodexGPT56Luna,
		CodexGPT6Astra,
		PIUltramarine1Flash,
		OCGLM54,
		OCGLM53,
		OCGLM53Flash,
		OCMiniMaxM4,
		OCKimiK31Pro,
		OCGemini4Argon,
	}

	if allowOpenRouterAlternatives == "1" {
		models = append(models, ORGLM53, ORGLM53Flash, ORKimiK3)
	}

	if allowClaude == "1" {
		for _, entry := range []struct {
			id     string
			effort Effort
		}{
			{"claude-haiku-5-5", EffortMedium}, {"claude-sonnet-5-5", EffortHigh}, {"claude-opus-5-5", EffortMedium}, {"claude-fable-5-1", EffortHigh},
		} {
			models = append(models, &Model{
				Backend:         Ant,
				ModelID:         entry.id,
				Temperature:     1,
				ContextWindow:   1_000_000,
				Compaction:      250_000,
				MaxOutputTokens: 128_000,
				Effort:          entry.effort,
				ChatTimeout:     Duration(2 * time.Hour),
				RetryBackoff:    Duration(5 * time.Second),
			})
		}
	}
	return models
}
