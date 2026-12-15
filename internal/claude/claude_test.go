package claude

import (
	"context"
	_ "embed"
	"encoding/json/jsontext"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

//go:embed testdata/tools.jsonl
var toolsStream string

func TestReadOutput(t *testing.T) {
	const (
		success    = `{"type":"result","subtype":"success","is_error":false,"result":"Review complete","usage":{"unknown":123}}`
		failed     = `{"type":"result","subtype":"error_during_execution","is_error":true,"result":"Verified finding","terminal_reason":"execution_failed","errors":["Native failure"]}`
		noFindings = `{"type":"result","subtype":"error_during_execution","is_error":true}`
	)
	cases := []struct {
		name     string
		input    string
		text     string
		envelope string
		wantErr  error
	}{
		{name: "Events", input: `{"type":"system","subtype":"init"}
{"type":"assistant","message":{"content":[]}}
{"type":"user"}
` + success + `
{"type":"system","subtype":"done"}`, text: "Review complete", envelope: success},
		{
			name:     "SuccessiveValues",
			input:    "{\n\"type\":\"system\"\n}" + success + `{"type":"system","subtype":"done"}`,
			text:     "Review complete",
			envelope: success,
		},
		{
			name:    "WrongCaseType",
			input:   `{"Type":"result","subtype":"success","is_error":false,"result":"Review"}`,
			wantErr: ErrResult,
		},
		{
			name:    "DuplicateMember",
			input:   `{"type":"system","type":"result","subtype":"success","is_error":false,"result":"Review"}`,
			wantErr: ErrResult,
		},
		{
			name:     "InvalidEventAfterResult",
			input:    success + "\n[]",
			text:     "Review complete",
			envelope: success,
			wantErr:  ErrResult,
		},
		{
			name:     "Success",
			input:    success,
			text:     "Review complete",
			envelope: success,
		},
		{
			name:     "NativeFailure",
			input:    failed,
			text:     "Verified finding",
			envelope: failed,
			wantErr:  ErrResult,
		},
		{
			name:     "NoPartialFindings",
			input:    noFindings,
			envelope: noFindings,
			wantErr:  ErrResult,
		},
		{
			name:     "Duplicate",
			input:    success + "\n" + success,
			text:     "Review complete",
			envelope: success,
			wantErr:  ErrResult,
		},
		{
			name:     "MalformedTrailing",
			input:    success + "\n{",
			text:     "Review complete",
			envelope: success,
			wantErr:  ErrResult,
		},
		{
			name:    "Malformed",
			input:   `{"type":`,
			wantErr: ErrResult,
		},
		{name: "Missing", wantErr: ErrResult},
		{
			name:    "NotObject",
			input:   `null`,
			wantErr: ErrResult,
		},
		{
			name:    "NotResult",
			input:   `{"type":"assistant","result":"Not a final result"}`,
			wantErr: ErrResult,
		},
		{
			name:     "EmptyResult",
			input:    `{"type":"result","subtype":"success","is_error":false,"result":" "}`,
			text:     " ",
			envelope: `{"type":"result","subtype":"success","is_error":false,"result":" "}`,
			wantErr:  ErrResult,
		},
		{
			name:     "MissingErrorFlag",
			input:    `{"type":"result","subtype":"success","result":"Review"}`,
			text:     "Review",
			envelope: `{"type":"result","subtype":"success","result":"Review"}`,
			wantErr:  ErrResult,
		},
		{
			name:     "UnsuccessfulSubtype",
			input:    `{"type":"result","subtype":"error_during_execution","is_error":false,"result":"Review"}`,
			text:     "Review",
			envelope: `{"type":"result","subtype":"error_during_execution","is_error":false,"result":"Review"}`,
			wantErr:  ErrResult,
		},
		{
			name:     "MalformedResult",
			input:    `{"type":"result","subtype":"success","is_error":false,"result":42}`,
			envelope: `{"type":"result","subtype":"success","is_error":false,"result":42}`,
			wantErr:  ErrResult,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			output, err := readOutput(t.Context(), strings.NewReader(tt.input), Input{})
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("result error = %v, want %v", err, tt.wantErr)
			}
			if got, want := output.Text, tt.text; got != want {
				t.Errorf("text = %q, want %q", got, want)
			}
			if got, want := string(output.Envelope), tt.envelope; got != want {
				t.Errorf("envelope = %q, want %q", got, want)
			}
		})
	}
}

func TestReadOutputTools(t *testing.T) {
	var got []Tool
	if _, err := readOutput(t.Context(), strings.NewReader(toolsStream), Input{OnTool: func(tool Tool) { got = append(got, tool) }}); err != nil {
		t.Fatalf("read output: %v", err)
	}
	want := []Tool{
		{
			ID:    "toolu_1",
			Name:  "Bash",
			Input: jsontext.Value(`{"command":"echo hi"}`),
		},
		{
			ID:     "toolu_1",
			Output: "hi",
			Done:   true,
		},
		{
			ID:    "toolu_2",
			Name:  "Read",
			Input: jsontext.Value(`{"file_path":"/missing"}`),
		},
		{
			ID:     "toolu_2",
			Done:   true,
			Failed: true,
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("tools = %+v, want %+v", got, want)
	}
}

func TestResultDiagnostics(t *testing.T) {
	const failed = `{"type":"result","subtype":"error_during_execution","is_error":true,"terminal_reason":"execution_failed","errors":["Native failure"]}`
	for _, tt := range []struct {
		name     string
		trailing string
	}{
		{name: "NativeFailure"},
		{name: "MalformedTrailing", trailing: "\n{"},
		{name: "Duplicate", trailing: "\n" + failed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := readOutput(t.Context(), strings.NewReader(failed+tt.trailing), Input{})
			var native *ResultError
			if !errors.As(err, &native) {
				t.Fatalf("result error = %v, want %T", err, native)
			}
			if got, want := native.Subtype, "error_during_execution"; got != want {
				t.Errorf("subtype = %q, want %q", got, want)
			}
			if got, want := native.TerminalReason, "execution_failed"; got != want {
				t.Errorf("terminal reason = %q, want %q", got, want)
			}
			if got, want := native.Errors, []string{"Native failure"}; !slices.Equal(got, want) {
				t.Errorf("native errors = %q, want %q", got, want)
			}
		})
	}
}

func TestValidateEffort(t *testing.T) {
	for _, effort := range []string{"", "low", "medium", "high", "xhigh", "max", "none", "minimal"} {
		t.Run(strings.ToUpper(effort)+"Effort", func(t *testing.T) {
			var want error
			if effort == "none" || effort == "minimal" {
				want = ErrEffort
			}
			if err := ValidateEffort(effort); !errors.Is(err, want) {
				t.Errorf("effort error = %v, want %v", err, want)
			}
		})
	}
}

func TestWorkerCommand(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "not-for-cli")
	t.Setenv("YAH_SESSION", "stale")
	const model = "claude-sonnet-5-5"
	for _, effort := range []string{"", "max"} {
		t.Run(strings.ToUpper(effort)+"Effort", func(t *testing.T) {
			in := Input{
				Model:              model,
				SessionID:          "01953ee0-8b8a-77de-9419-f32ead4603c1",
				Workspace:          t.TempDir(),
				AppendSystemPrompt: "Review this code",
				Message:            "Review input",
				Effort:             effort,
			}
			executable := filepath.Join(t.TempDir(), "claude")
			cmd, metadata := workerCommand(t.Context(), in, "parent", func(_ context.Context, name string, args ...string) *exec.Cmd {
				if got, want := name, "claude"; got != want {
					t.Errorf("command name = %q, want %q", got, want)
				}
				return &exec.Cmd{Path: executable, Args: append([]string{name}, args...)}
			})
			if got, want := metadata.Executable, executable; got != want {
				t.Errorf("executable = %q, want %q", got, want)
			}
			if got, want := metadata.Args, cmd.Args[1:]; !slices.Equal(got, want) {
				t.Errorf("arguments = %q, want %q", got, want)
			}
			if got, want := cmd.Dir, in.Workspace; got != want {
				t.Errorf("process directory = %q, want %q", got, want)
			}
			if got, want := metadata.Workspace, in.Workspace; got != want {
				t.Errorf("workspace = %q, want %q", got, want)
			}
			for flag, value := range map[string]string{
				"--session-id": in.SessionID, "--model": model,
				"--permission-mode": "auto", "--setting-sources": "user", "--settings": workerSettings(""),
				"--mcp-config": `{"mcpServers":{}}`, "--output-format": "stream-json",
				"--append-system-prompt": in.AppendSystemPrompt,
			} {
				index := slices.Index(metadata.Args, flag)
				if index < 0 || index+1 >= len(metadata.Args) {
					t.Fatalf("missing argument value for %q", flag)
				}
				if got, want := metadata.Args[index+1], value; got != want {
					t.Errorf("%s = %q, want %q", flag, got, want)
				}
			}
			if slices.Contains(metadata.Args, "--fallback-model") {
				t.Error("unexpected fallback model")
			}
			if !slices.Contains(metadata.Args, "--verbose") {
				t.Error("missing verbose flag")
			}
			index := slices.Index(metadata.Args, "--effort")
			if effort == "" {
				if index != -1 {
					t.Errorf("effort argument index = %d, want -1", index)
				}
			} else {
				if index < 0 || index+1 >= len(metadata.Args) {
					t.Fatalf("missing effort argument")
				}
				if got, want := metadata.Args[index+1], effort; got != want {
					t.Errorf("effort = %q, want %q", got, want)
				}
			}
			var sessions []string
			for _, entry := range cmd.Environ() {
				if strings.HasPrefix(entry, "ANTHROPIC_API_KEY=") {
					t.Errorf("environment contains filtered credential")
				}
				if strings.HasPrefix(entry, "YAH_SESSION=") {
					sessions = append(sessions, entry)
				}
			}
			if want := []string{"YAH_SESSION=parent"}; !slices.Equal(sessions, want) {
				t.Errorf("session environment = %q, want %q", sessions, want)
			}
		})
	}
}

func TestRunNotStarted(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := Run(t.Context(), Input{Workspace: t.TempDir()}); !errors.Is(err, ErrNotStarted) {
		t.Errorf("Run without CLI error = %v, want %v", err, ErrNotStarted)
	}
}

func TestWorkerCommandResume(t *testing.T) {
	_, metadata := workerCommand(t.Context(), Input{Resume: "prior"}, "", func(_ context.Context, name string, args ...string) *exec.Cmd {
		return &exec.Cmd{Path: name, Args: append([]string{name}, args...)}
	})
	index := slices.Index(metadata.Args, "--resume")
	if index < 0 || !slices.Equal(metadata.Args[index:index+3], []string{"--resume", "prior", "--fork-session"}) {
		t.Errorf("resume arguments = %q, want --resume prior --fork-session", metadata.Args)
	}
}

func TestVersionMetadata(t *testing.T) {
	for _, tt := range []struct {
		name    string
		output  string
		err     error
		version string
		wantErr error
	}{
		{
			name:    "Success",
			output:  " 2.1.0 (Claude Code)\n",
			version: "2.1.0 (Claude Code)",
		},
		{
			name:    "Failed",
			output:  "partial output",
			err:     os.ErrPermission,
			wantErr: ErrVersion,
		},
		{
			name:    "Timeout",
			err:     context.DeadlineExceeded,
			wantErr: ErrVersion,
		},
		{
			name:    "Empty",
			output:  " \n",
			wantErr: ErrVersion,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			metadata := &Metadata{}
			metadata.setVersion([]byte(tt.output), tt.err)
			if got, want := metadata.Version, tt.version; got != want {
				t.Errorf("version = %q, want %q", got, want)
			}
			if tt.wantErr == nil {
				if metadata.VersionError != nil {
					t.Errorf("version error = %v, want nil", metadata.VersionError)
				}
			} else if metadata.VersionError == nil || !errors.Is(metadata.VersionError, tt.wantErr) {
				t.Errorf("version error = %v, want %v", metadata.VersionError, tt.wantErr)
			}
		})
	}
}

func TestNativeModels(t *testing.T) {
	t.Parallel()
	want := []string{
		"claude-mythos-5-2[1m]",
		"claude-opus-5-5[1m]",
		"claude-sonnet-5-5",
		"claude-haiku-5-5",
		"claude-fable-5-1[1m]",
	}
	if got := Models(); !slices.Equal(got, want) {
		t.Errorf("selectors = %q, want %q", got, want)
	}
	for _, selector := range want {
		if !IsModel(selector) {
			t.Errorf("IsModel(%q) = false, want true", selector)
		}
		cmd, _ := workerCommand(t.Context(), Input{Model: selector}, "", func(_ context.Context, name string, args ...string) *exec.Cmd {
			return &exec.Cmd{Path: name, Args: append([]string{name}, args...)}
		})
		index := slices.Index(cmd.Args, "--model")
		if index < 0 || index+1 >= len(cmd.Args) {
			t.Fatalf("missing --model argument for %q", selector)
		}
		if got := cmd.Args[index+1]; got != selector {
			t.Errorf("CLI model = %q, want %q", got, selector)
		}
		if slices.Contains(cmd.Args, "--fallback-model") {
			t.Error("unexpected fallback model")
		}
	}
	for _, selector := range []string{
		"", "claude", "unknown",
		"claude-mythos", "claude-opus", "claude-sonnet", "claude-haiku", "claude-fable",
		"claude-mythos-5-2", "claude-opus-5-5", "claude-fable-5-1",
		"claude-sonnet-5-5[1m]", "claude-haiku-5-5[1m]",
		"ant/claude-haiku-5-5", "ant/claude-sonnet-5-5", "ant/claude-opus-5-5", "ant/claude-fable-5-1",
	} {
		if IsModel(selector) {
			t.Errorf("IsModel(%q) = true, want false", selector)
		}
	}
}
