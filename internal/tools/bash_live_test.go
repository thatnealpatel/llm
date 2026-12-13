package tools

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"patel.codes/llm/internal/security"
)

func TestBashExecutionLifetime(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cancel      bool
		independent bool
	}{
		{name: "SystemdScope"},
		{name: "SystemdCanceled", cancel: true},
		{
			name:        "ForcedWithIndependentWorker",
			cancel:      true,
			independent: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			deadline, stop := context.WithTimeout(WithScope(testContext(t), NewScope(dir)), 30*time.Second)
			defer stop()
			ctx, cancel := context.WithCancelCause(deadline)
			defer cancel(nil)
			// Closing the gates also releases the fixture on failed
			// setup, even if a process has not opened its gate yet.
			park := bashLifetimeGate(t, filepath.Join(dir, "park"))
			defer park.Close()
			release := bashLifetimeGate(t, filepath.Join(dir, "release"))
			defer release.Close()

			tool := &Bash{}
			closeOutput := "exec 3>&-; "
			if tc.cancel && !tc.independent {
				// Keep the output pipe open until
				// cancellation reaches the child.
				closeOutput = ""
			}
			child := `setsid bash -c 'exec 3>&1 >/dev/null 2>&1; printf "%s %s\n" "$$" "$1" >&3; ` + closeOutput + `exec 4<park; exec flock -x 4' bash "$$" &`
			command := child + "\nexec 4<release; flock -x 4"
			if tc.independent {
				command = "trap '' TERM; systemd-run --user --scope --collect --quiet -- " + child + "\nexec sleep 60"
			}
			input := mustJSON(t, bashInput{Command: command})
			progress := make(chan string, 1)
			result := make(chan Result, 1)
			go func() {
				defer close(result)
				result <- tool.Run(WithProgress(ctx, func(line string) {
					select {
					case progress <- line:
					default:
					}
				}), input)
			}()
			t.Cleanup(func() { <-result })

			var line string
			select {
			case line = <-progress:
			case got := <-result:
				t.Fatalf("Bash returned before readiness: (%q, %v)", got.Output, got.Error)
			case <-ctx.Done():
				t.Fatalf("waiting for Bash progress: %v", ctx.Err())
			}
			var pid, shell int
			if _, err := fmt.Sscan(line, &pid, &shell); err != nil || pid <= 0 || shell <= 0 {
				t.Fatalf("child readiness %q: %v", line, err)
			}
			fd, err := unix.PidfdOpen(pid, 0)
			if err != nil {
				t.Fatalf("pidfd_open(%d): %v", pid, err)
			}
			t.Cleanup(func() {
				defer unix.Close(fd)
				checkBashLifetimeExit(t, fd, time.Second, true)
			})
			checkBashLifetimeExit(t, fd, 0, false)
			if sid, err := unix.Getsid(pid); err != nil || sid != pid {
				t.Errorf("child SID = %d, want %d (err = %v)", sid, pid, err)
			}
			workerGroup := readBack(t, fmt.Sprintf("/proc/%d/cgroup", pid))
			driverGroup := readBack(t, fmt.Sprintf("/proc/%d/cgroup", shell))
			if got := workerGroup != driverGroup; got != tc.independent {
				t.Fatalf("worker and driver in separate cgroups = %t, want %t (%q, %q)", got, tc.independent, workerGroup, driverGroup)
			}

			select {
			case got := <-result:
				t.Fatalf("Bash returned while the shell was held: %v", got.Error)
			default:
			}
			cause := errors.New("test cancellation")
			resultDeadline := deadline
			if tc.cancel {
				// A prompt cancellation must not wait
				// out the 15s WaitDelay.
				var stopWaiting context.CancelFunc
				resultDeadline, stopWaiting = context.WithTimeout(deadline, 10*time.Second)
				defer stopWaiting()
				cancel(cause)
			} else if err := unix.Flock(int(release.Fd()), unix.LOCK_UN); err != nil {
				t.Fatal(err)
			}
			var got Result
			select {
			case got = <-result:
			case <-resultDeadline.Done():
				t.Fatalf("waiting for Bash result: %v", resultDeadline.Err())
			}
			if tc.independent {
				checkBashLifetimeExit(t, fd, 0, false)
			} else {
				checkBashLifetimeExit(t, fd, time.Second, true)
			}
			var wantErr error
			if tc.cancel {
				wantErr = cause
			}
			if !errors.Is(got.Error, wantErr) {
				t.Errorf("Run error = %v, want %v", got.Error, wantErr)
			}
			if got.BashExecution == nil {
				t.Error("Bash execution observations are missing")
			} else if !got.BashExecution.ProcessExited || !got.BashExecution.ScopeStoppedOrAbsent {
				t.Errorf("Bash execution = %+v, want waited and scope stop confirmed", got.BashExecution)
			}
			if got.Output != line {
				t.Errorf("Run output = %q, want %q", got.Output, line)
			}
		})
	}
}

func bashLifetimeGate(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		t.Fatalf("lock %s: %v", path, err)
	}
	return f
}

func checkBashLifetimeExit(t *testing.T, fd int, wait time.Duration, want bool) {
	t.Helper()
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	for {
		_, err := unix.Poll(fds, int(wait.Milliseconds()))
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if got := fds[0].Revents&(unix.POLLIN|unix.POLLHUP) != 0; err != nil || got != want {
			t.Errorf("process exited = %t, want %t (events = %#x, err = %v)", got, want, fds[0].Revents, err)
		}
		return
	}
}

func TestBashToolExportsSession(t *testing.T) {
	session := testArtifactSession(t, "bash-session")
	project := filepath.Join(security.HomeDir, "x", "project")
	if err := os.MkdirAll(filepath.Join(project, ".jj"), 0o700); err != nil {
		t.Fatal(err)
	}
	project, err := filepath.EvalSymlinks(project)
	if err != nil {
		t.Fatal(err)
	}
	cmd, _ := (&Bash{}).makeBashCommand(t.Context(), "true", project, io.Discard)
	for _, want := range []string{
		"YAH_SESSION=" + session,
		"YAH_WORKSPACES=" + filepath.Join(os.Getenv("HOME"), ".yah", "jj", session, "workspaces"),
		"YAH_PROJECT_RIDER=" + filepath.Join(security.HomeDir, ".config", "yah", strings.ReplaceAll(project, "/", "-"), "system.md"),
	} {
		if !slices.Contains(cmd.Env, want) {
			t.Errorf("missing %q in shell environment", want)
		}
	}
}

func TestBashToolClearsUnresolvedProjectRider(t *testing.T) {
	t.Setenv("YAH_PROJECT_RIDER", filepath.Join(t.TempDir(), "stale", "system.md"))
	state := filepath.Join(security.HomeDir, ".yfs", "state.json")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(filepath.Join(security.HomeDir, ".yfs")) })
	var out bytes.Buffer
	cmd, _ := (&Bash{}).makeBashCommand(t.Context(), `printf %s "$YAH_PROJECT_RIDER"`, t.TempDir(), &out)
	if err := cmd.Run(); err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	if out.String() != "" {
		t.Errorf("YAH_PROJECT_RIDER = %q, want empty", out.String())
	}
}

func TestBashInvocationStartsAtScopeRoot(t *testing.T) {
	root := t.TempDir()
	ctx := WithScope(testContext(t), NewScope(root))
	result := BashTool().Run(ctx, jsontext.Value(`{"command":"pwd"}`))
	if result.Error != nil {
		t.Fatalf("Run: %v", result.Error)
	}
	if got, want := strings.TrimSpace(result.Output), root; got != want {
		t.Errorf("execution directory = %q, want %q", got, want)
	}
}

func TestBashRejectsRemovedSlowOK(t *testing.T) {
	tool := BashTool()
	result := tool.Run(testContext(t), jsontext.Value(`{"command":"echo hi","slow_ok":true}`))
	if !errors.Is(result.Error, errUnknownInputField) {
		t.Errorf("Run error = %v, want %v", result.Error, errUnknownInputField)
	}
}

func TestBashToolRejectsDangerous(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	tool := BashTool()
	root := t.TempDir()
	result := tool.Run(WithScope(testContext(t), NewScope(root)), jsontext.Value(`{"command":"git add -A; touch marker"}`))
	if result.Error == nil {
		t.Fatalf("Run error = nil, want blind git add denial")
	}
	if errors.Is(result.Error, exec.ErrNotFound) {
		t.Errorf("Run error = %v, want guard denial rather than %v", result.Error, exec.ErrNotFound)
	}
	if _, err := os.Stat(filepath.Join(root, "marker")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("marker stat error = %v, want %v", err, os.ErrNotExist)
	}
}

func TestBashToolRejectsProhibited(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, tt := range []struct {
		name    string
		command string
	}{
		{name: "ProcSelf", command: "/proc/self/exe"},
		{name: "SSH", command: "ssh tailnet-host"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bt := BashTool()
			root := t.TempDir()
			input, err := json.Marshal(bashInput{Command: tt.command + "; touch marker"})
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}

			res := bt.Run(WithScope(testContext(t), NewScope(root)), input)
			if !errors.Is(res.Error, errDangerousCommand) {
				t.Errorf("Run(%q) error = %v, want %v", tt.command, res.Error, errDangerousCommand)
			}
			if _, err := os.Stat(filepath.Join(root, "marker")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("marker stat error = %v, want %v", err, os.ErrNotExist)
			}
		})
	}
}

func TestBashToolAllowsYahInvocation(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "yah"), []byte("#!/bin/sh\necho \"$1\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := WithScope(testContext(t), NewScope(root))
	result := BashTool().Run(ctx, jsontext.Value(`{"command":"./yah version"}`))
	if result.Error != nil {
		t.Fatalf("Run: %v", result.Error)
	}
	if got, want := result.Output, "version\n"; got != want {
		t.Errorf("Output = %q, want %q", got, want)
	}
}

func TestBashToolNonZeroExitKeepsOutput(t *testing.T) {
	ctx, cancel := context.WithTimeout(testContext(t), 15*time.Second)
	defer cancel()
	// $$ is the outer Bash PID even in the
	// substitution. Write to the inherited
	// stderr only after the runner has
	// reaped that shell.
	const command = `: <(
		deadline=$((SECONDS + 5))
		while [[ -d /proc/$$ ]]; do
			(( SECONDS < deadline )) || exit 1
			sleep .01
		done
		printf 'after shell exit\n' >&2
	)
	printf 'oops\n'
	exit 7`
	result := BashTool().Run(ctx, mustJSON(t, bashInput{Command: command}))
	exitErr, ok := errors.AsType[*exec.ExitError](result.Error)
	if !ok {
		t.Fatalf("Run error = %v, want exit error", result.Error)
	}
	if got, want := exitErr.ExitCode(), 7; got != want {
		t.Errorf("exit code = %d, want %d", got, want)
	}
	if got, want := result.Output, "oops\nafter shell exit\n"; got != want {
		t.Errorf("Output = %q, want %q", got, want)
	}
}

func TestBashProgressLines(t *testing.T) {
	var lines []string
	ctx := WithProgress(testContext(t), func(text string) { lines = append(lines, text) })
	tool := BashTool()
	result := tool.Run(ctx, jsontext.Value(`{"command":"printf 'alpha\nbeta\ngamma\n'"}`))
	if result.Error != nil {
		t.Fatalf("Run: %v", result.Error)
	}
	want := []string{"alpha\n", "beta\n", "gamma\n"}
	if !slices.Equal(lines, want) {
		t.Errorf("progress = %q, want %q", lines, want)
	}
	if got, want := result.Output, "alpha\nbeta\ngamma\n"; got != want {
		t.Errorf("Output = %q, want %q", got, want)
	}
}
