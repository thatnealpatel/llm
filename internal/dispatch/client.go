package dispatch

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"patel.codes/llm/internal/llm"
)

var (
	//go:embed templates/selector.md
	prompt string

	//go:embed templates/answer.json
	answerSchema string
)

type Client struct {
	Models  *llm.Registry
	Catalog *llm.Catalog
}

func (c Client) Select(ctx context.Context, request Request) (*Response, error) {
	if err := request.Validate(); err != nil {
		return nil, err
	}
	data, err := json.Marshal(c.selectorRequest(ctx, request), json.FormatNilSliceAsNull(true), json.Deterministic(true))
	if err != nil {
		return nil, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	selector := "yah"
	if rand.IntN(2) == 1 {
		selector = "claude"
	}
	directory := filepath.Join(home, "y", "lib")
	for {
		response, err := c.selectWith(ctx, selector, directory, data, request.Metadata)
		if cause := context.Cause(ctx); cause != nil {
			return nil, cause
		}
		if err == nil || selector == "yah" {
			return response, err
		}
		slog.Warn("Claude selector failed; falling back to yah", "error", err)
		selector = "yah"
	}
}

func (c Client) selectWith(ctx context.Context, selector, directory string, data []byte, metadata Metadata) (*Response, error) {
	answer, err := runSelector(ctx, selector, directory, data)
	if err != nil {
		return nil, fmt.Errorf("%s selector: %w", selector, err)
	}
	var blocked BlockedError
	if err := json.Unmarshal(answer, &blocked, json.RejectUnknownMembers(true)); err == nil {
		if err := blocked.Validate(); err != nil {
			return nil, fmt.Errorf("%s blocked answer: %w", selector, err)
		}
		return &Response{Selector: selector, Blocked: &blocked}, nil
	}
	var spec Spec
	if err := json.Unmarshal(answer, &spec, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("decode %s selector answer: %w", selector, err)
	}
	if err := spec.ValidateSelection(ctx, metadata, c.Models, c.Catalog); err != nil {
		return nil, fmt.Errorf("%s selector answer: %w", selector, err)
	}
	return &Response{Selector: selector, Spec: spec}, nil
}

func runSelector(ctx context.Context, name, directory string, request []byte) (jsontext.Value, error) {
	var cmd *exec.Cmd
	if name == "claude" {
		pin := llm.DispatchSelectorClaude
		cmd = exec.CommandContext(ctx, "claude", "-p", "--model", pin.ModelID, "--effort", string(pin.Effort),
			"--tools", "Bash", "--allowedTools", "Bash", "--strict-mcp-config", "--disable-slash-commands", "--setting-sources", "user",
			"--system-prompt", prompt, "--json-schema", answerSchema, "--output-format", "json")
		cmd.Dir = directory
		cmd.Env = slices.DeleteFunc(cmd.Environ(), func(s string) bool { return strings.HasPrefix(s, "ANTHROPIC_API_KEY=") })
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	} else {
		exe, err := os.Executable()
		if err != nil {
			return nil, err
		}
		pin := llm.DispatchSelectorNative
		cmd = exec.CommandContext(ctx, exe, "-model", pin.ModelID, "-effort", string(pin.Effort), "-replace", prompt, "-jsonschema", answerSchema)
		cmd.Dir = directory
		cmd.Env = append(cmd.Environ(), "YAH_BASH_ONLY=1")
		cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	}
	cmd.Stdin = bytes.NewReader(request)
	cmd.WaitDelay = 20 * time.Second
	output, err := cmd.Output()
	if name == "claude" {
		return claudeAnswer(output, err)
	}
	return output, selectorCommandError(err)
}

func claudeAnswer(output []byte, runErr error) (jsontext.Value, error) {
	var envelope struct {
		Subtype          string         `json:"subtype"`
		IsError          bool           `json:"is_error"`
		Result           string         `json:"result"`
		StructuredOutput jsontext.Value `json:"structured_output"`
	}
	err := json.Unmarshal(output, &envelope)
	if err == nil && (envelope.IsError || envelope.Subtype != "success") {
		return nil, fmt.Errorf("Claude %s: %s", envelope.Subtype, envelope.Result)
	}
	if runErr != nil {
		return nil, selectorCommandError(runErr)
	}
	if err != nil {
		return nil, err
	}
	if envelope.StructuredOutput.Kind() != '{' {
		return nil, errors.New("Claude returned no structured answer")
	}
	return envelope.StructuredOutput, nil
}

func selectorCommandError(err error) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) != 0 {
		return fmt.Errorf("%w: %s", err, exit.Stderr)
	}
	return err
}

func (c Client) selectorRequest(ctx context.Context, request Request) selectorRequest {
	modelEfforts := make(map[string][]EffortSelector)
	efforts := EffortStrings()
	for _, model := range request.Metadata.Models {
		if _, ok := modelEfforts[model]; ok {
			continue
		}
		for _, effort := range efforts {
			spec := Spec{
				Message: "assignment",
				Model:   model,
				Effort:  EffortSelector(effort),
			}
			if spec.ValidateSelection(ctx, request.Metadata, c.Models, c.Catalog) == nil {
				modelEfforts[model] = append(modelEfforts[model], spec.Effort)
			}
		}
	}
	return selectorRequest{
		Message: request.Message,
		Intent:  request.Intent,
		Metadata: selectorMetadata{
			Metadata:     request.Metadata,
			ModelEfforts: modelEfforts,
		},
	}
}

type selectorRequest struct {
	Message  string           `json:"message"`
	Intent   string           `json:"intent"`
	Metadata selectorMetadata `json:"metadata"`
}

type selectorMetadata struct {
	Metadata     `json:",inline"`
	ModelEfforts map[string][]EffortSelector `json:"models"`
}
