// Package claude runs out-of-band Claude Code workers.
package claude

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"patel.codes/llm/internal/security"
)

const autoMode = `{"environment":["$defaults","Organization: single-user research project (yah)","Host containment: hardware sandbox VM. No neighbors to protect. The cloud metadata endpoint is out of scope and must not be queried","Repository visibility: private"]}`

var (
	ErrResult     = errors.New("claude worker requires a successful terminal result")
	ErrEffort     = errors.New("unsupported Claude effort")
	ErrVersion    = errors.New("Claude version probe failed")
	ErrRestore    = errors.New("Claude session cannot be restored")
	ErrNotStarted = errors.New("Claude CLI did not start")
)

// Input binds a single CLI invocation to
// its assigned workspace.
type Input struct {
	Model              string
	SessionID          string
	ArchiveDirectory   string
	Workspace          string
	AppendSystemPrompt string
	Message            string
	Effort             string
	Inbox              string
	Resume             string
	QuotaURL           string
	HTTPClient         *http.Client
	OnTool             func(Tool)
}

// Tool is one tool_use block, or its tool_result once Done.
type Tool struct {
	ID     string
	Name   string
	Input  jsontext.Value
	Output string
	Done   bool
	Failed bool
}

// Metadata records the executable and
// explicit worker invocation.
type Metadata struct {
	Version      string        `json:"version,omitempty"`
	VersionError *VersionError `json:"version_error,omitempty"`
	Executable   string        `json:"executable"`
	Args         []string      `json:"args"`
	Workspace    string        `json:"workspace"`
}

// VersionError retains a failed version probe's diagnostic.
type VersionError struct {
	Detail string `json:"detail"`
}

func (e *VersionError) Error() string { return fmt.Sprintf("%v: %s", ErrVersion, e.Detail) }
func (e *VersionError) Unwrap() error { return ErrVersion }

// Output retains the native final
// envelope, worker text, invocation
// metadata, and native transcript
// reference.
type Output struct {
	Envelope       jsontext.Value
	Text           string
	Metadata       *Metadata
	TranscriptPath string
}

// ResultError exposes native failure
// diagnostics without changing the
// outcome.
type ResultError struct {
	Subtype        string
	TerminalReason string
	Errors         []string
}

func (e *ResultError) Error() string {
	return fmt.Sprintf("%v: subtype=%q terminal_reason=%q errors=%q", ErrResult, e.Subtype, e.TerminalReason, e.Errors)
}

func (e *ResultError) Unwrap() error { return ErrResult }

// ValidateEffort rejects effort values the
// CLI would silently ignore.
func ValidateEffort(effort string) error {
	switch effort {
	case "", "low", "medium", "high", "xhigh", "max":
		return nil
	default:
		return fmt.Errorf("%w: %q; supported efforts: low, medium, high, xhigh, max (or unset)", ErrEffort, effort)
	}
}

// Models lists the exact native Claude
// Code selectors in stable order.
func Models() []string {
	return []string{
		"claude-mythos-5-2[1m]",
		"claude-opus-5-5[1m]",
		"claude-sonnet-5-5",
		"claude-haiku-5-5",
		"claude-fable-5-1[1m]",
	}
}

// IsModel reports whether selector names
// an exact native Claude Code model.
func IsModel(selector string) bool {
	return slices.Contains(Models(), selector)
}

// Run executes the CLI using the caller's deadline and
// kills its process group.
func Run(ctx context.Context, in Input) (*Output, error) {
	cmd, metadata := workerCommand(ctx, in, security.SessionID, exec.CommandContext)
	probeVersion(ctx, cmd, metadata)
	reader, writer := io.Pipe()
	defer reader.Close()
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = writer, &stderr
	var (
		output    *Output
		resultErr error
	)
	runErr := cmd.Start()
	if runErr == nil {
		done := make(chan struct{})
		go func() {
			defer close(done)
			output, resultErr = readOutput(ctx, reader, in)
			if resultErr != nil {
				resultErr = errors.Join(resultErr, killProcessGroup(cmd))
			}
			reader.Close()
		}()
		runErr = cmd.Wait()
		writer.Close()
		<-done
	} else {
		writer.Close()
		output = &Output{}
		resultErr = fmt.Errorf("%w: %w", ErrNotStarted, ErrResult)
	}
	cleanupErr := killProcessGroup(cmd)
	output.Metadata = metadata
	output.TranscriptPath = transcriptPath(in.SessionID, in.Workspace)
	if runErr != nil {
		runErr = fmt.Errorf("claude process: %w: %s", runErr, strings.TrimSpace(stderr.String()))
	}
	return output, errors.Join(resultErr, runErr, cleanupErr, ctx.Err())
}

type hookMatcher struct {
	Matcher string        `json:"matcher,omitempty"`
	Hooks   []hookCommand `json:"hooks"`
}

type hookCommand struct {
	Type    string `json:"type"`
	Command string `json:"command"`
}

func workerSettings(hook string) string {
	settings := struct {
		AutoMode jsontext.Value           `json:"autoMode"`
		Hooks    map[string][]hookMatcher `json:"hooks,omitzero"`
	}{AutoMode: jsontext.Value(autoMode)}
	if hook != "" {
		command := []hookCommand{{Type: "command", Command: hook}}
		settings.Hooks = map[string][]hookMatcher{
			"PostToolUse": {{Matcher: "*", Hooks: command}},
			"Stop":        {{Hooks: command}},
		}
	}
	data, err := json.Marshal(settings, json.Deterministic(true))
	if err != nil {
		panic(err)
	}
	return string(data)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func workerCommand(ctx context.Context, in Input, session string, command func(context.Context, string, ...string) *exec.Cmd) (*exec.Cmd, *Metadata) {
	hook := ""
	if in.Inbox != "" {
		if executable, err := os.Executable(); err == nil {
			hook = shellQuote(executable) + " " + HookCommand
		}
	}
	args := []string{
		"-p", "--session-id", in.SessionID, "--model", in.Model,
		"--tools", "Bash,Read,Write,Edit,Grep,Glob",
		"--permission-mode", "auto", "--allowedTools", "Bash(go *)", "Bash(git status --short)", "Bash(git diff --no-ext-diff --no-textconv)", "Bash(git log -1 --oneline)",
		"--setting-sources", "user", "--settings", workerSettings(hook),
		"--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--disable-slash-commands",
		"--output-format", "stream-json", "--verbose",
		"--append-system-prompt", in.AppendSystemPrompt,
	}
	if in.Resume != "" {
		args = append(args, "--resume", in.Resume, "--fork-session")
	}
	if in.Effort != "" {
		args = append(args, "--effort", in.Effort)
	}
	cmd := command(ctx, "claude", args...)
	cmd.Dir = in.Workspace
	cmd.Stdin = strings.NewReader(in.Message)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "ANTHROPIC_API_KEY=") && !strings.HasPrefix(entry, InboxEnv+"=") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	if session != "" {
		cmd.Env = append(cmd.Env, "YAH_SESSION="+session)
	}
	if hook != "" {
		cmd.Env = append(cmd.Env, InboxEnv+"="+in.Inbox)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killProcessGroup(cmd) }
	cmd.WaitDelay = 15 * time.Second
	return cmd, &Metadata{
		Executable: cmd.Path,
		Args:       cmd.Args[1:],
		Workspace:  cmd.Dir,
	}
}

func probeVersion(ctx context.Context, worker *exec.Cmd, metadata *Metadata) {
	if worker.Err != nil {
		metadata.setVersion(nil, worker.Err)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, worker.Path, "--version")
	cmd.Dir, cmd.Env = worker.Dir, worker.Env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killProcessGroup(cmd) }
	cmd.WaitDelay = time.Second
	data, err := cmd.Output()
	metadata.setVersion(data, errors.Join(err, killProcessGroup(cmd), ctx.Err()))
}

func (m *Metadata) setVersion(data []byte, err error) {
	m.Version = ""
	m.VersionError = nil
	if err != nil {
		m.VersionError = &VersionError{Detail: err.Error()}
	} else if version := strings.TrimSpace(string(data)); version != "" {
		m.Version = version
	} else {
		m.VersionError = &VersionError{Detail: "empty version output"}
	}
}

func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

func readOutput(ctx context.Context, reader io.Reader, in Input) (*Output, error) {
	output := &Output{}
	decoder := jsontext.NewDecoder(reader)
	var resultErr error
	for {
		raw, err := decoder.ReadValue()
		if errors.Is(err, io.EOF) {
			if output.Envelope == nil {
				return output, ErrResult
			}
			return output, resultErr
		} else if err != nil {
			return output, errors.Join(resultErr, fmt.Errorf("%w: %w", ErrResult, err))
		}
		var event struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(raw, &event); err != nil || event.Type == "" {
			return output, errors.Join(resultErr, ErrResult, err)
		}
		switch event.Type {
		case "rate_limit_event":
			updateWeeklyQuota(ctx, in.QuotaURL, in.HTTPClient, raw)
		case "assistant", "user":
			if in.OnTool != nil {
				emitTools(raw, in.OnTool)
			}
		case "result":
			if output.Envelope != nil {
				return output, errors.Join(resultErr, fmt.Errorf("%w: duplicate result", ErrResult))
			}
			var final struct {
				IsError        *bool    `json:"is_error"`
				Subtype        string   `json:"subtype"`
				Result         string   `json:"result"`
				TerminalReason string   `json:"terminal_reason"`
				Errors         []string `json:"errors"`
			}
			decodeErr := json.Unmarshal(raw, &final)
			output.Envelope = raw.Clone()
			output.Text = final.Result
			if decodeErr != nil {
				resultErr = fmt.Errorf("%w: %w", ErrResult, decodeErr)
			} else if final.IsError == nil || *final.IsError || final.Subtype != "success" || strings.TrimSpace(final.Result) == "" {
				resultErr = &ResultError{
					Subtype:        final.Subtype,
					TerminalReason: final.TerminalReason,
					Errors:         final.Errors,
				}
			}
		}
	}
}

func emitTools(raw []byte, emit func(Tool)) {
	var event struct {
		Message struct {
			Content []struct {
				Type      string         `json:"type"`
				ID        string         `json:"id"`
				Name      string         `json:"name"`
				Input     jsontext.Value `json:"input"`
				ToolUseID string         `json:"tool_use_id"`
				IsError   bool           `json:"is_error"`
				Content   jsontext.Value `json:"content"`
			} `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(raw, &event) != nil {
		return
	}
	for _, block := range event.Message.Content {
		switch block.Type {
		case "tool_use":
			emit(Tool{
				ID:    block.ID,
				Name:  block.Name,
				Input: block.Input,
			})
		case "tool_result":
			var output string
			json.Unmarshal(block.Content, &output)
			emit(Tool{
				ID:     block.ToolUseID,
				Output: output,
				Done:   true,
				Failed: block.IsError,
			})
		}
	}
}
