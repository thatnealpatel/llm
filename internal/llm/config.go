package llm

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"time"
)

var (
	errConfigURIRequired        = errors.New("config: uri is required")
	errCompactionThreshold      = errors.New("config: invalid model compaction threshold")
	errContextWindowRequired    = errors.New("config: contextWindow is required")
	errOpenRouterVariantInvalid = errors.New("config: invalid openRouterVariant")
)

// openRouterVariants are the selectable OpenRouter
// routing variants; the empty value is the unsuffixed
// base route.
var openRouterVariants = []string{"", "exacto", "nitro"}

// OpenRouterVariants returns the
// selectable OpenRouter routing variants,
// including the empty base route, as a
// fresh slice callers may not mutate the
// table through.
func OpenRouterVariants() []string {
	return slices.Clone(openRouterVariants)
}

// validOpenRouterVariant reports whether v is
// a selectable variant: the unset sentinel ""
// or a named route.
func validOpenRouterVariant(v string) bool {
	return slices.Contains(openRouterVariants, v)
}

// Duration wraps [time.Duration] with
// human-readable JSON marshaling.
type Duration time.Duration

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration: %w", err)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("duration: %w", err)
	}
	*d = Duration(v)
	return nil
}

// Model holds the runtime configuration
// for a single deployment.
type Model struct {
	URI             string  `json:"uri"`                 // required
	Backend         Backend `json:"backend"`             // required
	ModelID         string  `json:"model"`               // required
	MaxOutputTokens int     `json:"maxOutputTokens"`     // required. per-completion cap
	ContextWindow   int     `json:"contextWindow"`       // required. serving model context window size
	Compaction      int     `json:"compaction,omitzero"` // default threshold in tokens; 0 leaves it unset

	// Personality contains a required, model-specific
	// fine tune of the system prompt to address quirks
	// or unwanted behaviors.
	Personality string `json:"personality"` // optional.

	// Effort is the default reasoning level for this
	// model; "" selects the model's template default;
	// "none" suppresses thinking; any named [Effort]
	// level enables it.
	//
	// For OpenRouter, reasoning is on iff the value
	// is neither "" nor "none".
	//
	// A per-turn [Request.ReasoningEffort] overrides;
	// see [Model.ReasoningOn].
	Effort Effort `json:"effort,omitempty"` // required.

	// ThinkingBudget is the default reasoning-token cap for
	// this model; 0 omits the cap. When set it must fall within
	// [MinThinkingBudget, MaxThinkingBudget]. Only reaches the
	// wire on backends whose [Caps.SupportsBudget] is true; a
	// session override supersedes it.
	ThinkingBudget int `json:"thinkingBudget,omitzero"` // optional.

	// OpenRouterVariant selects an OpenRouter model variant. The
	// empty value keeps the base model route, "exacto" selects
	// quality-first routing, and "nitro" selects throughput-first
	// routing with priority-tier eligibility that may cost more.
	OpenRouterVariant string `json:"openRouterVariant,omitempty"`

	// ChatTimeout bounds each individual provider
	// completion call. Defaults to 5m when zero.
	ChatTimeout Duration `json:"chatTimeout,omitzero"`

	// RetryBackoff is the base delay for exponential
	// backoff on retryable HTTP errors (503, 429).
	// Defaults to 1s when zero.
	RetryBackoff Duration `json:"retryBackoff,omitzero"`

	// The following sampling parameters are a union of all
	// of the possible knobs exposed through known providers.
	// Model is not responsible for sanitizing or validating.

	Temperature float64  `json:"temperature"`   // required
	TopP        *float64 `json:"topP,omitzero"` // optional
	TopK        *int     `json:"topK,omitzero"` // optional
	MinP        *float64 `json:"minP,omitzero"` // optional
}

// CompactionThreshold returns the model
// default, if configured. A session
// override of zero is a threshold, not an
// unset default.
func (m *Model) CompactionThreshold() *int {
	if m.Compaction == 0 {
		return nil
	}
	return new(m.Compaction)
}

// ChatTimeoutDuration returns the chat timeout,
// defaulting to 5m.
func (m *Model) ChatTimeoutDuration() time.Duration {
	if m.ChatTimeout > 0 {
		return time.Duration(m.ChatTimeout)
	}
	return 5 * time.Minute
}

// RetryBackoffDuration returns the retry backoff base,
// defaulting to 1s.
func (m *Model) RetryBackoffDuration() time.Duration {
	if m.RetryBackoff > 0 {
		return time.Duration(m.RetryBackoff)
	}
	return time.Second
}

// ReasoningOn reports whether
// [Model.Effort] enables reasoning: a
// level that is neither unset ("") nor
// the explicit "none" suppress sentinel.
func (m *Model) ReasoningOn() bool {
	return m.Effort != "" && m.Effort != EffortNone
}

// Validate checks that all required fields are populated.
func (m *Model) Validate() error {
	var errs []error
	if m.URI == "" {
		errs = append(errs, errConfigURIRequired)
	}
	if m.ModelID == "" {
		errs = append(errs, fmt.Errorf("config: model is required"))
	}
	if m.MaxOutputTokens == 0 {
		errs = append(errs, fmt.Errorf("config: maxOutputTokens is required"))
	}
	if m.ContextWindow == 0 {
		errs = append(errs, errContextWindowRequired)
	}
	if m.Compaction < 0 || m.Compaction > 0 && m.Compaction >= m.ContextWindow {
		errs = append(errs, fmt.Errorf("%w: model %q: got %d tokens, want 0 (unset) or a positive count below %d", errCompactionThreshold, m.ModelID, m.Compaction, m.ContextWindow))
	}
	if !m.Effort.Valid() {
		errs = append(errs, fmt.Errorf("config: model %q effort %q must be unset or one of none, minimal, low, medium, high, xhigh, max", m.ModelID, m.Effort))
	}
	if !ValidThinkingBudget(m.ThinkingBudget) {
		errs = append(errs, fmt.Errorf("config: model %q thinkingBudget %d must be 0 or within [%d, %d]", m.ModelID, m.ThinkingBudget, MinThinkingBudget, MaxThinkingBudget))
	}
	if m.OpenRouterVariant != "" {
		if !validOpenRouterVariant(m.OpenRouterVariant) {
			errs = append(errs, fmt.Errorf("%w %q: must be unset, exacto, or nitro", errOpenRouterVariantInvalid, m.OpenRouterVariant))
		} else if m.Backend != OpenRouter {
			errs = append(errs, fmt.Errorf("%w %q: only supported by backend %q", errOpenRouterVariantInvalid, m.OpenRouterVariant, OpenRouter))
		}
	}
	if m.ReasoningOn() && m.Temperature == 0 {
		errs = append(errs, fmt.Errorf("config: temperature must be > 0 when thinking is enabled"))
	}
	return errors.Join(errs...)
}
