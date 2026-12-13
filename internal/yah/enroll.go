package yah

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"text/template"

	"patel.codes/llm/internal/security"
)

var (
	//go:embed templates/enroll.sh
	enrollFS embed.FS

	enrollTemplate = template.Must(template.ParseFS(enrollFS, "templates/enroll.sh"))

	errSSHHostname = errors.New("invalid SSH hostname")
)

func enroll(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	return runEnroll(ctx, args, stdout, stderr, (*exec.Cmd).Run)
}

func runEnroll(ctx context.Context, args []string, stdout, stderr io.Writer, run func(*exec.Cmd) error) error {
	cmd, err := enrollCommand(ctx, args)
	if err != nil {
		return err
	}
	output, diagnostics := &enrollOutput{dst: stdout}, &enrollOutput{dst: stderr}
	cmd.Stdout, cmd.Stderr = output, diagnostics
	if err := errors.Join(run(cmd), output.flush(false), diagnostics.flush(false)); err != nil {
		return fmt.Errorf("enroll %s: SSH bootstrap failed (see remote diagnostics): %w", args[0], err)
	}
	return nil
}

type enrollOutput struct {
	dst  io.Writer
	line []byte
}

func (w *enrollOutput) Write(p []byte) (int, error) {
	for i, c := range p {
		if c == '\n' {
			if err := w.flush(true); err != nil {
				return i, err
			}
		} else if len(w.line) < 64<<10 {
			w.line = append(w.line, c)
		}
	}
	return len(p), nil
}

func (w *enrollOutput) flush(newline bool) error {
	text := security.SanitizeOutput(string(w.line))
	w.line = w.line[:0]
	if newline {
		text += "\n"
	}
	_, err := io.WriteString(w.dst, text)
	return err
}

func enrollCommand(ctx context.Context, args []string) (*exec.Cmd, error) {
	if len(args) != 1 {
		return nil, fmt.Errorf("usage: yah enroll <hostname> (one short hostname, without .exe.xyz, user@, or options)")
	}
	address, err := exeSSHAddress(args[0])
	if err != nil {
		return nil, fmt.Errorf("yah enroll: %w", err)
	}
	var script strings.Builder
	if err := enrollTemplate.Execute(&script, &struct {
		Mirror   string
		YahdPort int
	}{Mirror: "yah-mirror:9001", YahdPort: security.YahdPort}); err != nil {
		return nil, fmt.Errorf("render enroll script: %w", err)
	}
	cmd := exec.CommandContext(ctx, "ssh", "-T", "--", address, "bash -l -s")
	cmd.Stdin = strings.NewReader(script.String())
	return cmd, nil
}

func exeSSHAddress(host string) (string, error) {
	if len(host) > 63 || !security.HostnameRE.MatchString(host) {
		return "", fmt.Errorf("%w %q", errSSHHostname, host)
	}
	return host + ".exe.xyz", nil
}
