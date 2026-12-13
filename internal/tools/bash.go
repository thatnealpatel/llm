package tools

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"uuid"

	"mvdan.cc/sh/v3/syntax"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yfs"
)

const (
	BashName        = "tool_bash"
	bashDescription = `Execute shell commands via bash -c and return combined stdout and stderr. Invoke yah to exercise the CLI, not to delegate work.`
	bashPreamble    = `printf '500' > /proc/self/oom_score_adj || { printf 'failed to set worker oom_score_adj to 500\n' >&2; exit 1; }; exec bash -o pipefail -O globstar -O dotglob -c "$1"`

	bashScopeStopTimeout = 10 * time.Second
)

var (
	bashSchema = Parameters{
		Properties: map[string]Property{
			"command":         {Type: "string", Description: "Shell command to execute"},
			"background":      {Type: "string", Description: "Omit to wait for completion. To run asynchronously, supply a slug (1-64 ASCII letters, digits, dots, underscores, or hyphens, starting with a letter or digit)."},
			"timeout_seconds": {Type: "integer", Description: "Command timeout in seconds (0 disables the deadline in either mode). Defaults to 0 in the foreground and 900 in the background."},
		},
		Required: []string{"command"},
	}

	errDangerousCommand = errors.New("command classified as dangerous")
	ansiRe              = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
)

// BashTool returns a ready-to-register
// bash tool that executes shell commands
// in isolated executions and honors
// caller cancellation.
func BashTool() *Bash {
	return &Bash{
		definition: &Definition{
			Name:        BashName,
			Description: bashDescription,
			Schema:      bashSchema,
			Verb:        "%",
			Formatter:   bashFormatter{},
		},
		ownerScope: systemdOwnerScope(),
	}
}

type Bash struct {
	// PrepareLakeBuild runs before a command containing "lake
	// build". dir is the tool's assigned working directory.
	PrepareLakeBuild func(ctx context.Context, dir string) error

	definition *Definition
	ownerScope string
}

func (b *Bash) Definition() *Definition {
	return b.definition
}

type bashInput struct {
	Command    string  `json:"command"`
	Background *string `json:"background,omitempty"`
	Timeout    *int64  `json:"timeout_seconds,omitempty"`
}

type BashCommand struct {
	Command    string
	Background string
	Timeout    time.Duration
}

func ParseBash(input jsontext.Value) (BashCommand, error) {
	in, err := Unmarshal[bashInput](bashSchema, input)
	if err != nil {
		return BashCommand{}, fmt.Errorf("invalid bash input: %w", err)
	}
	if strings.TrimSpace(in.Command) == "" {
		return BashCommand{}, errors.New("empty command")
	}
	cmd := BashCommand{Command: in.Command}
	if in.Background != nil {
		if !taskSlugPattern.MatchString(*in.Background) {
			return BashCommand{}, fmt.Errorf("invalid background slug: %q", *in.Background)
		}
		cmd.Background = *in.Background
		cmd.Timeout = 15 * time.Minute
	}
	if in.Timeout != nil {
		if *in.Timeout < 0 || *in.Timeout > math.MaxInt64/int64(time.Second) {
			return BashCommand{}, errors.New("timeout_seconds out of range")
		}
		cmd.Timeout = time.Duration(*in.Timeout) * time.Second
	}
	return cmd, nil
}

func (b *Bash) Run(ctx context.Context, input jsontext.Value) Result {
	cmd, err := ParseBash(input)
	if err != nil {
		return Result{Error: err}
	}
	if cmd.Background != "" || cmd.Timeout != 0 {
		return Result{Error: ErrNoInvocationAuthority}
	}
	return b.RunCommand(ctx, cmd.Command)
}

func (b *Bash) RunCommand(ctx context.Context, command string) Result {
	if isProhibited(command) {
		return Result{Error: fmt.Errorf("%w: %s", errDangerousCommand, command)}
	}

	// Skip the AST checks if parsing fails. They are not a security
	// barrier.
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		file = nil
	}
	if err := checkBashFile(file); err != nil {
		return Result{Error: err}
	}

	scope, scopeErr := scopeFromContext(ctx)
	if scopeErr != nil {
		return Result{Error: scopeErr}
	}
	if b.PrepareLakeBuild != nil && strings.Contains(command, "lake build") {
		if err := b.PrepareLakeBuild(ctx, scope.root); err != nil {
			return Result{Error: err}
		}
	}
	return b.execute(ctx, command, scope.root)
}

func (b *Bash) execute(ctx context.Context, command, dir string) Result {
	buf := new(bytes.Buffer)
	cmd, unit := b.makeBashCommand(ctx, command, dir, ProgressWriter(ctx, buf))
	if err := cmd.Start(); err != nil {
		return Result{Error: fmt.Errorf("command failed to start: %w", err)}
	}
	// Descendants, including process
	// substitutions, can still write output
	// after the shell exits. Wait drains
	// their output up to WaitDelay.
	waitErr := cmd.Wait()
	stopErr := stopBashScope(unit)
	if exitErr, ok := errors.AsType[*exec.ExitError](stopErr); ok && exitErr.ExitCode() == 5 {
		// --collect can unload the scope before the final stop.
		stopErr = nil
	}
	result := Result{
		Output: stripANSI(buf.String()),
		BashExecution: &BashExecution{
			ProcessExited:        cmd.ProcessState != nil,
			ScopeStoppedOrAbsent: stopErr == nil,
		},
	}
	var interrupted error
	if cause := context.Cause(ctx); cause != nil {
		interrupted = fmt.Errorf("command interrupted: %w", cause)
	}
	// Wait returns the command's exit error directly. Cancel can also
	// wrap a systemctl exit, which is not the command's status.
	if exitErr, ok := waitErr.(*exec.ExitError); ok && stopErr != nil {
		result.Error = errors.Join(fmt.Errorf("command failed: %w", exitErr), stopErr, interrupted)
	} else if interrupted != nil {
		result.Error = errors.Join(stopErr, interrupted)
	} else if stopErr != nil {
		result.Error = stopErr
	} else if waitErr != nil {
		result.Error = fmt.Errorf("command failed: %w", waitErr)
	}
	return result
}

func (b *Bash) makeBashCommand(ctx context.Context, command, dir string, out io.Writer) (*exec.Cmd, string) {
	unit := "yah-exec-" + uuid.NewV7().String() + ".scope"
	args := []string{
		"--user", "--scope", "--quiet", "--collect", "--unit=" + unit,
		"--property=TimeoutStopSec=5s",
	}
	if b.ownerScope != "" {
		// systemd unescapes dependency property values before
		// looking up units.
		owner := strings.ReplaceAll(b.ownerScope, `\`, `\\`)
		args = append(args, "--property=BindsTo="+owner, "--property=After="+owner)
	}
	args = append(args, "--", "sh", "-c", bashPreamble, "sh", command)
	cmd := exec.CommandContext(ctx, "systemd-run", args...)
	cmd.Cancel = func() error {
		if err := stopBashScope(unit); err != nil {
			// A stop can miss a scope that hasn't registered yet. Kill the launcher,
			// then retry before Wait drains output the payload may still be holding
			// open.
			if killErr := cmd.Process.Kill(); killErr != nil && !errors.Is(killErr, os.ErrProcessDone) {
				return errors.Join(err, killErr)
			}
			return stopBashScope(unit)
		}
		return nil
	}
	configureBashCommand(cmd, dir, out)
	return cmd, unit
}

func stopBashScope(unit string) error {
	ctx, cancel := context.WithTimeout(context.Background(), bashScopeStopTimeout)
	defer cancel()
	ctl := exec.CommandContext(ctx, "systemctl", "--user", "stop", "--", unit)
	ctl.Env = systemdEnv()
	if err := ctl.Run(); err != nil {
		return fmt.Errorf("stop bash scope %s: %w", unit, errors.Join(err, ctx.Err()))
	}
	return nil
}

func configureBashCommand(cmd *exec.Cmd, dir string, out io.Writer) {
	cmd.Dir = dir
	cmd.Stdin = nil
	cmd.Stdout = out
	cmd.Stderr = out
	cmd.WaitDelay = 15 * time.Second
	cmd.Env = systemdEnv()
	cmd.Env = append(cmd.Env, "NO_COLOR=1", "TERM=dumb", "EDITOR=/bin/false", "GIT_TERMINAL_PROMPT=0")
	if id := security.SessionID; id != "" {
		rider, _, err := yfs.PolicyPath(security.HomeDir, dir)
		if err != nil {
			rider = ""
		}
		cmd.Env = append(cmd.Env, "YAH_SESSION="+id,
			"YAH_WORKSPACES="+filepath.Join(security.Root, "jj", id, "workspaces"),
			"YAH_PROJECT_RIDER="+rider)
	}
}

func systemdOwnerScope() string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "systemctl", "--user", "whoami", strconv.Itoa(os.Getpid()))
	cmd.Env = systemdEnv()
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	// BindsTo can pull a unit into a start
	// transaction. Do not bring up an
	// enclosing service when its lifetime
	// is ending.
	unit := strings.TrimSpace(string(out))
	if !strings.HasSuffix(unit, ".scope") {
		return ""
	}
	return unit
}

func systemdEnv() []string {
	runtimeDir := filepath.Join("/run/user", strconv.Itoa(os.Getuid()))
	return append(os.Environ(), "XDG_RUNTIME_DIR="+runtimeDir, "DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(runtimeDir, "bus"))
}

func stripANSI(s string) string {
	return ansiRe.ReplaceAllString(s, "")
}

type progressWriter struct {
	out      io.Writer
	progress func(string)
	line     []byte // partial line accumulator
}

func (w *progressWriter) Write(p []byte) (int, error) {
	n, err := w.out.Write(p)
	rest := p[:n]
	for len(rest) > 0 {
		i := bytes.IndexByte(rest, '\n')
		if i < 0 {
			w.line = append(w.line, rest...)
			break
		}
		w.line = append(w.line, rest[:i+1]...)
		w.progress(string(w.line))
		w.line = w.line[:0]
		rest = rest[i+1:]
	}
	return n, err
}
