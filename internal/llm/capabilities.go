package llm

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sync"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
	"patel.codes/llm/internal/yetwork"
)

// allEfforts is the full seven-level
// range, used by binary-thinking models
// (on/off only).
var allEfforts = []Effort{
	EffortNone, EffortMinimal, EffortLow, EffortMedium,
	EffortHigh, EffortXHigh, EffortMax,
}

// Caps describes the reasoning-effort
// levels a model accepts.
//
// A zero Caps (empty Supported) means
// "unknown or uncatalogued": [Clamp]
// passes the requested level through
// unchanged.
type Caps struct {
	// Supported lists the effort levels the
	// model accepts, ordered as returned by
	// the upstream catalog.
	Supported []Effort
	// Mandatory means the model rejects
	// [EffortNone]; [Clamp] promotes it to
	// the lowest real level.
	Mandatory bool
	// SupportsBudget means the backend
	// enforces a reasoning-token cap. False
	// means a budget is silently ignored
	// and the stamp path drops it.
	SupportsBudget bool
}

// Supports reports whether effort is
// explicitly supported. Unknown capability
// sets and an unset effort remain admissible
// because neither gives the caller an
// incompatible pair to reject.
func (c Caps) Supports(effort Effort) bool {
	return len(c.Supported) == 0 || effort == "" || slices.Contains(c.Supported, effort)
}

// Catalog resolves reasoning [Caps] for
// any backend. OpenRouter entries are
// fetched from /v1/models and memoised
// per base URL; static backends
// use curated tables. Create with
// [NewCatalog].
type Catalog struct {
	client *http.Client
	mu     sync.Mutex
	cache  map[string][]catalogEntry
	loads  singleflight.Group
	frozen map[string]Caps
}

// NewCatalog builds a mutable capability source.
// A nil client uses [http.DefaultClient],
// matching [NewOpenAI]. Runtime users must
// hydrate it with [LoadCatalog] before
// constructing an agent.
func NewCatalog(client *http.Client) *Catalog {
	if client == nil {
		client = http.DefaultClient
	}
	return &Catalog{
		client: client,
		cache:  map[string][]catalogEntry{},
	}
}

// LoadCatalog resolves every model in registry concurrently and returns a
// catalog whose lookups use only the resulting immutable snapshot.
func LoadCatalog(ctx context.Context, registry *Registry, client *http.Client) (*Catalog, error) {
	source := NewCatalog(client)
	models := make([]Model, 0, len(registry.models))
	for _, model := range registry.models {
		models = append(models, model)
	}
	resolved := make([]Caps, len(models))
	group, groupCtx := errgroup.WithContext(ctx)
	for i := range models {
		group.Go(func() error {
			var (
				caps Caps
				err  error
			)
			if models[i].Backend == OpenRouter {
				var found bool
				caps, found, err = source.openRouterCapsFound(groupCtx, models[i].BaseURL(), models[i].ModelID)
				if err == nil && !found {
					err = ErrUnknownModel
				}
			} else {
				caps, err = source.Capabilities(groupCtx, &models[i])
			}
			if err != nil {
				return fmt.Errorf("resolve model %q capabilities: %w", models[i].ModelID, err)
			}
			resolved[i] = cloneCaps(caps)
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	frozen := make(map[string]Caps, len(models))
	for i, model := range models {
		frozen[model.ModelID] = resolved[i]
	}
	return NewFrozenCatalog(frozen), nil
}

// NewFrozenCatalog returns an immutable catalog
// containing caps.
func NewFrozenCatalog(caps map[string]Caps) *Catalog {
	frozen := make(map[string]Caps, len(caps))
	for model, capability := range caps {
		frozen[model] = cloneCaps(capability)
	}
	return &Catalog{frozen: frozen}
}

// Frozen reports whether lookups are
// restricted to an immutable snapshot.
func (c *Catalog) Frozen() bool {
	return c != nil && c.frozen != nil
}

// Capabilities returns the reasoning [Caps] for m. OpenRouter fetches the
// public catalog at m.URI; Codex and OpenCode use curated tables. A table
// miss yields zero Caps so the caller degrades to no clamp.
func (c *Catalog) Capabilities(ctx context.Context, m *Model) (Caps, error) {
	if c.frozen != nil {
		caps, ok := c.frozen[m.ModelID]
		if !ok {
			return Caps{}, fmt.Errorf("llm catalog: %w %q", ErrUnknownModel, m.ModelID)
		}
		return cloneCaps(caps), nil
	}
	switch m.Backend {
	case OpenRouter:
		return c.openRouterCaps(ctx, m.BaseURL(), m.ModelID)
	case Ant:
		return antCaps[m.ModelID], nil
	case Codex:
		return codexCaps[m.ModelID], nil
	case PaperInstruments:
		return Caps{Supported: []Effort{EffortLow, EffortHigh, EffortMax}, Mandatory: true}, nil
	case OpenCode:
		return opencodeCaps[m.ModelID], nil
	default:
		return Caps{}, fmt.Errorf("llm: unknown backend %q", m.Backend)
	}
}

func cloneCaps(caps Caps) Caps {
	caps.Supported = slices.Clone(caps.Supported)
	return caps
}

type catalogEntry struct {
	ID        string          `json:"id"`
	Reasoning *modelReasoning `json:"reasoning"`
}

type modelReasoning struct {
	SupportedEfforts  []string `json:"supported_efforts"`
	Mandatory         bool     `json:"mandatory"`
	SupportsMaxTokens bool     `json:"supports_max_tokens"`
}

func (c *Catalog) openRouterCaps(ctx context.Context, baseURL, modelID string) (Caps, error) {
	caps, _, err := c.openRouterCapsFound(ctx, baseURL, modelID)
	return caps, err
}

func (c *Catalog) openRouterCapsFound(ctx context.Context, baseURL, modelID string) (Caps, bool, error) {
	entries, err := c.catalogFor(ctx, baseURL)
	if err != nil {
		return Caps{}, false, err
	}
	for _, e := range entries {
		if e.ID != modelID {
			continue
		}
		if e.Reasoning == nil {
			return Caps{Supported: []Effort{EffortNone}}, true, nil
		}
		return e.Reasoning.caps(), true, nil
	}
	return Caps{}, false, nil
}

func (c *Catalog) catalogFor(ctx context.Context, baseURL string) ([]catalogEntry, error) {
	key := baseURL
	loaded, err, _ := c.loads.Do(key, func() (any, error) {
		c.mu.Lock()
		entries, ok := c.cache[key]
		c.mu.Unlock()
		if ok {
			return entries, nil
		}

		endpoint, err := url.JoinPath(key, "v1", "models")
		if err != nil {
			return nil, err
		}
		req, err := yetwork.NewRequest(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		resp, err := c.client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
			return nil, newHTTPError(resp.StatusCode, body)
		}

		var env struct {
			Data []catalogEntry `json:"data"`
		}
		if err := json.UnmarshalRead(resp.Body, &env); err != nil {
			return nil, fmt.Errorf("models decode: %w", err)
		}

		c.mu.Lock()
		c.cache[key] = env.Data
		c.mu.Unlock()
		return env.Data, nil
	})
	if err != nil {
		return nil, err
	}
	return loaded.([]catalogEntry), nil
}

// caps maps the OpenRouter reasoning
// object to [Caps], dropping
// unknown effort levels. An empty
// supported_efforts with a present
// reasoning object means binary
// thinking; the full range is returned
// so [Clamp] passes through.
func (mr modelReasoning) caps() Caps {
	c := Caps{
		Mandatory:      mr.Mandatory,
		SupportsBudget: mr.SupportsMaxTokens,
	}
	for _, s := range mr.SupportedEfforts {
		if e := Effort(s); e != "" && e.Valid() {
			c.Supported = append(c.Supported, e)
		}
	}
	if len(c.Supported) == 0 {
		c.Supported = allEfforts
	}
	return c
}

var (
	antReasoningCaps = Caps{
		Supported: []Effort{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax},
		Mandatory: true,
	}
	antCaps = map[string]Caps{
		"claude-haiku-5-5":  {Supported: []Effort{EffortNone, EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax}},
		"claude-sonnet-5-5": antReasoningCaps,
		"claude-opus-5-5":   antReasoningCaps,
		"claude-fable-5-1":  antReasoningCaps,
	}
	codexCaps = map[string]Caps{
		"gpt-6.1-sol": {
			Supported: []Effort{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax},
			Mandatory: true,
		},
		"gpt-6.2-sol": {
			Supported: []Effort{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax},
			Mandatory: true,
		},
		"gpt-6.2-astra": {
			Supported: []Effort{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax},
			Mandatory: true,
		},
		"gpt-5.6-luna": {
			Supported: []Effort{EffortNone, EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax},
		},
		// https://developers.openai.com/api/docs/models/gpt-6-astra
		"gpt-6-astra": {
			Supported: []Effort{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax},
			Mandatory: true,
		},
	}

	opencodeReasoningCaps = Caps{
		Supported: []Effort{EffortLow, EffortHigh, EffortMax},
		Mandatory: true,
	}

	// Gemini 4 Argon stops at high: its
	// catalog declares no max tier.
	opencodeGeminiArgonCaps = Caps{
		Supported: []Effort{EffortLow, EffortMedium, EffortHigh},
		Mandatory: true,
	}

	// https://opencode.ai/inference/go/v1/models
	// for more details.
	opencodeCaps = map[string]Caps{
		"opencode/glm-5.4": opencodeReasoningCaps,
		"opencode/minimax-m4": {
			Supported: []Effort{EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax},
			Mandatory: true,
		},
		"opencode/glm-5.3":        opencodeReasoningCaps,
		"opencode/glm-5.3-flash":  opencodeReasoningCaps,
		"opencode/kimi-k3.1-pro":  opencodeReasoningCaps,
		"opencode/gemini-4-argon": opencodeGeminiArgonCaps,
	}
)

// Clamp maps requested onto a level the model
// accepts: requested itself when supported,
// else the highest supported level below it.
// When caps are unknown because the backend has
// no metadata for the model (empty Supported),
// requested is returned unchanged.
//
// The unset effort "" defers to the model
// default and is never clamped. A mandatory
// model rejects [EffortNone]; disabled thinking
// or an unsupported level below its minimum is
// promoted to the lowest real supported level.
func Clamp(requested Effort, caps Caps) Effort {
	if len(caps.Supported) == 0 || requested == "" {
		return requested
	}
	result := clampDown(requested, caps.Supported)
	if caps.Mandatory && (result == EffortNone || !caps.Supports(result)) {
		if lo := lowestReal(caps.Supported); lo != "" {
			return lo
		}
	}
	return result
}

func clampDown(requested Effort, supported []Effort) Effort {
	reqRank := effortRank(requested)
	best := requested
	bestRank := -1
	for _, s := range supported {
		r := effortRank(s)
		if r == reqRank {
			return s
		}
		if r < reqRank && r > bestRank {
			best, bestRank = s, r
		}
	}
	return best
}

func lowestReal(supported []Effort) Effort {
	best := Effort("")
	bestRank := -1
	for _, s := range supported {
		if s == EffortNone {
			continue
		}
		if r := effortRank(s); bestRank < 0 || r < bestRank {
			best, bestRank = s, r
		}
	}
	return best
}

func effortRank(e Effort) int {
	switch e {
	case EffortNone:
		return 0
	case EffortMinimal:
		return 1
	case EffortLow:
		return 2
	case EffortMedium:
		return 3
	case EffortHigh:
		return 4
	case EffortXHigh:
		return 5
	case EffortMax:
		return 6
	}
	return -1
}
