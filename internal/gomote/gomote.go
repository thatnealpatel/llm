// Package gomote provisions rootless mote runners.
//
// The proxy needs a logged-in gomote CLI with noninteractive SSH
// and a pinned host key. Store the tag:mote enrollment key in
// mote_auth_key in SecretsDir.
//
// The proxy builds unmodified rsc.io/cmd/mote@v0.1.2 on demand with
// a Go 1.27 or newer toolchain and access to module dependencies.
//
// koa gomote create assumes the sandbox has completed its one-time
// mote login tail://CLIENT.
package gomote

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"text/template"
	"time"

	"patel.codes/llm/internal/security"
)

var (
	//go:embed templates/bootstrap.sh
	bootstrapSource   string
	bootstrapTemplate = template.Must(template.New("bootstrap.sh").Parse(bootstrapSource))
)

func Builders(ctx context.Context) ([]string, error) {
	cmd := exec.CommandContext(ctx, "gomote", "create", "-list")
	cmd.Env = append(os.Environ(), "GOMOTE_GROUP=")
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

// Provision reports whether the upstream create command started, even on error.
func Provision(ctx context.Context, secretsDir, builder, hostname string) (started bool, err error) {
	if !security.ValidGomoteName(builder) || !filepath.IsAbs(secretsDir) {
		return false, errors.New("invalid gomote provision request")
	}
	key, err := security.ReadSecret(filepath.Join(secretsDir, "mote_auth_key"))
	if err != nil {
		return false, err
	}
	goos, goarch, ok := builderPlatform(builder)
	if !ok {
		return false, errors.New("invalid gomote builder format")
	}
	dir, err := os.MkdirTemp("", "yah-mote-*")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(dir)
	if err := buildMote(ctx, dir, goos, goarch); err != nil {
		return false, err
	}
	cliEnv := append(os.Environ(), "GOMOTE_GROUP=")
	instance, started, err := create(ctx, cliEnv, builder)
	if err != nil {
		return started, err
	}
	put := exec.CommandContext(ctx, "gomote", "put", "-mode=0700", instance, filepath.Join(dir, "mote"), "mote")
	put.Env = cliEnv
	if err := put.Run(); err != nil {
		return true, err
	}
	var script strings.Builder
	if err := bootstrapTemplate.Execute(&script, hostname); err != nil {
		return true, err
	}
	input := strings.NewReader(key + "\n")
	return true, bootstrap(ctx, cliEnv, instance, script.String(), input)
}

func builderPlatform(builder string) (goos, goarch string, ok bool) {
	if strings.HasPrefix(builder, "x_") {
		_, builder, _ = strings.Cut(builder, "-")
	}
	parts := strings.SplitN(builder, "-", 4)
	if len(parts) < 3 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	arch, _, _ := strings.Cut(parts[2], "_")
	if arch == "" {
		return "", "", false
	}
	return parts[1], arch, true
}

func buildMote(ctx context.Context, dir, goos, goarch string) error {
	const mod = `module yah-mote

go 1.27

require rsc.io/cmd/mote v0.1.2
`
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod), 0600); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-mod=mod", "-o", "mote", "rsc.io/cmd/mote")
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "GOWORK=off", "GOOS="+goos, "GOARCH="+goarch, "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("build mote: %w\n%s", err, out)
	}
	return nil
}

func create(ctx context.Context, env []string, builder string) (string, bool, error) {
	cmd := exec.CommandContext(ctx, "gomote", "create", "-status=false", builder)
	cmd.Env = env
	cmd.Stderr = io.Discard
	out, err := cmd.Output()
	if err != nil {
		return "", cmd.Process != nil, err
	}
	instance := strings.TrimSpace(string(out))
	if !security.ValidGomoteName(instance) {
		return "", true, errors.New("unexpected gomote create output")
	}
	return instance, true, nil
}

func bootstrap(ctx context.Context, env []string, instance, script string, stdin io.Reader) error {
	cmd := exec.CommandContext(ctx, "gomote", "ssh", "--", instance, script)
	cmd.Env = env
	cmd.Stdin = stdin
	// gomote ssh starts OpenSSH. Cancel both, not just
	// the parent CLI process.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 2 * time.Second
	return cmd.Run()
}
