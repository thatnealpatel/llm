package tools

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func TestBashOptions(t *testing.T) {
	for _, raw := range []string{
		`{"command":"true","background":""}`,
		`{"command":"true","background":"bad slug"}`,
		`{"command":"true","background":true}`,
		`{"command":"true","timeout_seconds":-1}`,
		`{"command":"true","timeout_seconds":9223372037}`,
	} {
		if _, err := ParseBash(jsontext.Value(raw)); err == nil {
			t.Errorf("ParseBash(%s) succeeded", raw)
		}
	}
	for _, raw := range []string{`{"command":"true"}`, `{"command":"true","timeout_seconds":0}`} {
		cmd, err := ParseBash(jsontext.Value(raw))
		if err != nil || cmd != (BashCommand{Command: "true"}) {
			t.Errorf("ParseBash(%s) = %+v, %v, want unbounded foreground", raw, cmd, err)
		}
	}
	result := (&Bash{}).Run(t.Context(), jsontext.Value(`{"command":"true","timeout_seconds":1}`))
	if !errors.Is(result.Error, ErrNoInvocationAuthority) {
		t.Errorf("direct Bash timeout error = %v, want %v", result.Error, ErrNoInvocationAuthority)
	}
}

func TestBashReopenQuotedReport(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "koa"), []byte("#!/bin/sh\nprintf '%s' \"$6\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	const report = "> I should be able to fork this session!"
	input := mustJSON(t, bashInput{Command: "./koa issue reopen thatnealpatel/yah 1477 -c '" + report + "'"})
	result := BashTool().Run(WithScope(t.Context(), NewScope(root)), input)
	if result.Error != nil || result.Output != report {
		t.Errorf("reopen comment = %q, %v; want %q, nil", result.Output, result.Error, report)
	}
}

func TestMakeBashCommandEscapesOwnerScope(t *testing.T) {
	bash := &Bash{ownerScope: `rv1505-a\x2db.scope`}
	cmd, _ := bash.makeBashCommand(t.Context(), "true", "", io.Discard)
	for _, want := range []string{`--property=BindsTo=rv1505-a\\x2db.scope`, `--property=After=rv1505-a\\x2db.scope`} {
		if !slices.Contains(cmd.Args, want) {
			t.Errorf("Args = %q, want argument %q", cmd.Args, want)
		}
	}
}

func TestBashDefaultGlobbing(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".hidden"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".hidden/nested.txt", ".root.txt", "visible.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	cmd, _ := (&Bash{}).makeBashCommand(t.Context(), `printf '%s\n' **/*.txt`, dir, &out)
	if err := cmd.Run(); err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	if got, want := out.String(), ".hidden/nested.txt\n.root.txt\nvisible.txt\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestBashDefaultPipefail(t *testing.T) {
	var out bytes.Buffer
	cmd, _ := (&Bash{}).makeBashCommand(t.Context(), `printf 'pipeline ran\n'; false | true`, t.TempDir(), &out)
	if err := cmd.Run(); err == nil {
		t.Errorf("Run error = nil, want upstream pipeline failure")
	}
	if got, want := out.String(), "pipeline ran\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestBashPipefailCanBeDisabled(t *testing.T) {
	var out bytes.Buffer
	cmd, _ := (&Bash{}).makeBashCommand(t.Context(), `printf 'pipeline ran\n'; set +o pipefail; false | true`, t.TempDir(), &out)
	if err := cmd.Run(); err != nil {
		t.Fatalf("Run: %v\n%s", err, out.String())
	}
	if got, want := out.String(), "pipeline ran\n"; got != want {
		t.Errorf("output = %q, want %q", got, want)
	}
}

func TestBashRequiresSystemdRun(t *testing.T) {
	dir := t.TempDir()
	for _, shell := range []string{"sh", "bash"} {
		if err := os.Symlink("/bin/"+shell, filepath.Join(dir, shell)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	ctx := WithScope(t.Context(), NewScope(dir))
	result := BashTool().Run(ctx, jsontext.Value(`{"command":"echo ran > marker"}`))
	if !errors.Is(result.Error, exec.ErrNotFound) || result.BashExecution != nil {
		t.Fatalf("result = %+v, want missing systemd-run and no execution", result)
	}
	if _, err := os.Stat(filepath.Join(dir, "marker")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unscoped command marker: %v, want not found", err)
	}
}

func TestBashPreparesLakeInAssignedScope(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stop := errors.New("stop before command execution")
	bash := &Bash{
		PrepareLakeBuild: func(_ context.Context, got string) error {
			if got != dir {
				t.Errorf("Lake preparation directory = %q, want %q", got, dir)
			}
			return stop
		},
	}
	ctx := WithScope(t.Context(), NewScope(dir))
	result := bash.Run(ctx, jsontext.Value(`{"command":"lake build"}`))
	if !errors.Is(result.Error, stop) {
		t.Errorf("Bash error = %v, want %v", result.Error, stop)
	}
	if result.BashExecution != nil {
		t.Errorf("Bash execution = %+v, want nil before launch", result.BashExecution)
	}
}

func TestProgressWriterSplitsChunks(t *testing.T) {
	var lines []string
	buf := new(bytes.Buffer)
	ctx := WithProgress(t.Context(), func(text string) { lines = append(lines, text) })
	pw := ProgressWriter(ctx, buf)

	if n, err := pw.Write([]byte("aaa\nbbb\n")); err != nil || n != 8 {
		t.Fatalf("Write: n=%d, err=%v", n, err)
	}
	if n, err := pw.Write([]byte("cc")); err != nil || n != 2 {
		t.Fatalf("Write: n=%d, err=%v", n, err)
	}
	if n, err := pw.Write([]byte("c\nddd")); err != nil || n != 5 {
		t.Fatalf("Write: n=%d, err=%v", n, err)
	}

	want := []string{"aaa\n", "bbb\n", "ccc\n"}
	if got, wantLen := len(lines), len(want); got != wantLen {
		t.Fatalf("progress calls = %d, want %d; got %q", got, wantLen, lines)
	}
	for i, w := range want {
		if got := lines[i]; got != w {
			t.Errorf("progress[%d] = %q, want %q", i, got, w)
		}
	}
	if got, wantBuf := buf.String(), "aaa\nbbb\nccc\nddd"; got != wantBuf {
		t.Errorf("buf = %q, want %q", got, wantBuf)
	}
}
