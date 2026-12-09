package dispatch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"patel.codes/llm/internal/claude"
	"patel.codes/llm/internal/llm"
)

var (
	ErrModelUnavailable  = errors.New("dispatch model not advertised")
	ErrRecursive         = errors.New("dispatch recursion not available")
	ErrUnsupportedEffort = errors.New("dispatch effort is unsupported by model")
	ErrBlocked           = errors.New("dispatch selection blocked")
)

type Request struct {
	Message  string   `json:"message"`
	Intent   string   `json:"intent"`
	Metadata Metadata `json:"metadata"`
}

type Metadata struct {
	SessionID   string     `json:"session_id"`
	RequesterID string     `json:"requester_id"`
	DispatchID  string     `json:"dispatch_id"`
	Repository  string     `json:"repository,omitempty"`
	Tools       []string   `json:"tools"`
	Models      []string   `json:"models"`
	Model       string     `json:"model"`
	Effort      llm.Effort `json:"effort"`
	Recursive   bool       `json:"recursive"`
}

// Spec contains selected instructions,
// not launcher authority. The caller
// retains admission, directory, timeout,
// and capability policy.
type Spec struct {
	Message   string         `json:"message"`
	Guidance  string         `json:"guidance"`
	Model     string         `json:"model"`
	Effort    EffortSelector `json:"effort"`
	Recursive bool           `json:"recursive"`
}

type Response struct {
	Selector string        `json:"selector"`
	Spec     Spec          `json:"spec,omitzero"`
	Blocked  *BlockedError `json:"blocked,omitzero"`
}

// BlockedError reports an explicit worker
// requirement the selector cannot meet.
type BlockedError struct {
	Requirement string `json:"requirement"`
	Reason      string `json:"reason"`
}

func (e *BlockedError) Validate() error {
	if !nonblank(e.Requirement) || !nonblank(e.Reason) {
		return errors.New("blocked selection requirement and reason must be nonblank UTF-8")
	}
	return nil
}

func (e *BlockedError) Error() string {
	return fmt.Sprintf("%s: %s: %s", ErrBlocked, e.Requirement, e.Reason)
}

func (e *BlockedError) Unwrap() error {
	return ErrBlocked
}

func (r Request) Validate() error {
	if !nonblank(r.Message) || !nonblank(r.Intent) {
		return fmt.Errorf("message and intent must be nonblank UTF-8")
	}
	if !r.Metadata.Effort.Valid() {
		return fmt.Errorf("invalid caller effort %q", r.Metadata.Effort)
	}
	return nil
}

func ModelStrings() []string {
	var models []string
	for _, model := range llm.Models {
		id := ModelSelector(model)
		if !slices.Contains(models, id) {
			models = append(models, id)
		}
	}
	return append(models, claude.Models()...)
}

// ModelSelector disambiguates hosted Ant
// models from native Claude selectors.
func ModelSelector(model *llm.Model) string {
	if model.Backend == llm.Ant {
		return "ant/" + model.ModelID
	}
	if family := llm.GPTFamily(model.ModelID); family != "" {
		return family
	}
	return model.ModelID
}

// LookupModel resolves a hosted dispatch selector without changing
// provider IDs.
func LookupModel(models *llm.Registry, selector string) (*llm.Model, error) {
	id, ant := strings.CutPrefix(selector, "ant/")
	model, err := models.Lookup(id)
	if err != nil {
		return nil, err
	}
	if ant != (model.Backend == llm.Ant) {
		return nil, fmt.Errorf("%w: %q", llm.ErrUnknownModel, selector)
	}
	return model, nil
}

func (s Spec) Validate() error {
	if err := s.ValidateStructure(); err != nil {
		return err
	}
	if !slices.Contains(ModelStrings(), s.Model) {
		return fmt.Errorf("invalid dispatch model %q", s.Model)
	}
	return nil
}

// ValidateSelection checks a selection, not launch admission. Catalog must be
// the caller's frozen snapshot; no model is drawn for a GPT family.
func (s Spec) ValidateSelection(ctx context.Context, metadata Metadata, models *llm.Registry, catalog *llm.Catalog) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if !slices.Contains(metadata.Models, s.Model) {
		return fmt.Errorf("%w: %q; advertised models: %q", ErrModelUnavailable, s.Model, metadata.Models)
	}
	if s.Recursive && !metadata.Recursive {
		return ErrRecursive
	}
	effort := s.Effort.Resolve(metadata.Effort)
	if claude.IsModel(s.Model) {
		if s.Recursive {
			return fmt.Errorf("%w: native Claude cannot delegate yah subagents", ErrRecursive)
		}
		return claude.ValidateEffort(string(effort))
	}
	if llm.IsGPTFamily(s.Model) {
		_, err := models.EligibleGPTVersions(ctx, catalog, s.Model, effort)
		return err
	}
	model, err := LookupModel(models, s.Model)
	if err != nil {
		return err
	}
	caps, err := catalog.Capabilities(ctx, model)
	if err != nil {
		return err
	}
	if effort == "" {
		effort = model.Effort
	}
	if !caps.Supports(effort) {
		return fmt.Errorf("%w: model %q does not support effort %q; supported efforts: %q", ErrUnsupportedEffort, model.ModelID, effort, caps.Supported)
	}
	return nil
}

// ValidateStructure checks persisted
// selection evidence independently of
// current offerings.
func (s Spec) ValidateStructure() error {
	if !nonblank(s.Message) || !nonblank(s.Model) || !utf8.ValidString(s.Guidance) || strings.ContainsRune(s.Guidance, 0) {
		return fmt.Errorf("message and model must be nonblank UTF-8; guidance must be UTF-8")
	}
	if s.Effort == "" || !s.Effort.Valid() {
		return fmt.Errorf("invalid effort selector %q", s.Effort)
	}
	return nil
}

func nonblank(s string) bool {
	return strings.TrimSpace(s) != "" && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}
