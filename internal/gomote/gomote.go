// Package gomote provisions rootless mote runners.
//
// The proxy needs a logged-in gomote CLI with noninteractive SSH
// and a pinned host key.
//
// The proxy builds unmodified rsc.io/cmd/mote@v0.1.2 on demand with
// a Go 1.27 or newer toolchain and access to module dependencies.
//
// For koa gomote create, store a Tailscale OAuth client ID and secret
// in mote_oauth_client_id and mote_oauth_client_secret in SecretsDir.
// Grant only auth_keys for tag:mote.
package gomote

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"text/template"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"
	"patel.codes/llm/internal/security"
	"tailscale.com/client/tailscale/v2"
)

var (
	//go:embed templates/bootstrap.sh
	bootstrapSource   string
	bootstrapTemplate = template.Must(template.New("bootstrap.sh").Parse(bootstrapSource))
)

func moteOAuth(secretsDir string) (*clientcredentials.Config, error) {
	if !filepath.IsAbs(secretsDir) {
		return nil, security.ErrInvalidSecret
	}
	id, err := security.ReadSecret(filepath.Join(secretsDir, "mote_oauth_client_id"))
	if err != nil {
		return nil, err
	}
	secret, err := security.ReadSecret(filepath.Join(secretsDir, "mote_oauth_client_secret"))
	if err != nil {
		return nil, err
	}
	// tailscale.OAuth would ignore our
	// client and deadline for the token
	// exchange.
	return &clientcredentials.Config{
		ClientID:     id,
		ClientSecret: secret,
		TokenURL:     "https://api.tailscale.com/api/v2/oauth/token",
		Scopes:       []string{"auth_keys"},
		AuthStyle:    oauth2.AuthStyleInParams,
	}, nil
}

func mintKey(ctx context.Context, client *http.Client, config *clientcredentials.Config) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ts := tailscale.Client{HTTP: config.Client(context.WithValue(ctx, oauth2.HTTPClient, client))}
	const ttl = 5 * time.Minute
	req := tailscale.CreateKeyRequest{ExpirySeconds: int64(ttl / time.Second)}
	req.Capabilities.Devices.Create.Tags = []string{security.TagMote}
	req.Capabilities.Devices.Create.Preauthorized = true
	req.Capabilities.Devices.Create.Ephemeral = true
	key, err := ts.Keys().CreateAuthKey(ctx, req)
	if err != nil {
		return "", err
	}
	grant := key.Capabilities.Devices.Create
	lifetime := key.Expires.Sub(key.Created)
	if key.Key == "" || key.KeyType != "auth" || key.Invalid ||
		grant.Reusable || !grant.Ephemeral || !grant.Preauthorized ||
		!slices.Equal(grant.Tags, req.Capabilities.Devices.Create.Tags) ||
		!key.Expires.After(time.Now()) || lifetime <= 0 || lifetime > ttl {
		return "", security.ErrInvalidSecret
	}
	return key.Key, nil
}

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
func Provision(ctx context.Context, client *http.Client, secretsDir, builder, hostname string) (started bool, err error) {
	if !security.ValidGomoteName(builder) {
		return false, errors.New("invalid gomote provision request")
	}
	config, err := moteOAuth(secretsDir)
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
		return started, fmt.Errorf("gomote create: %w", err)
	}
	put := exec.CommandContext(ctx, "gomote", "put", "-mode=0700", instance, filepath.Join(dir, "mote"), "mote")
	put.Env = cliEnv
	if err := put.Run(); err != nil {
		return true, fmt.Errorf("gomote put: %w", err)
	}
	var script strings.Builder
	if err := bootstrapTemplate.Execute(&script, hostname); err != nil {
		return true, err
	}
	// Start the five-minute window only after
	// the builder is ready.
	key, err := mintKey(ctx, client, config)
	if err != nil {
		// OAuth errors can include response bodies. Keep them
		// out of proxy logs.
		return true, fmt.Errorf("mint mote key: %T", err)
	}
	input := strings.NewReader(key + "\n")
	if err := bootstrap(ctx, cliEnv, instance, script.String(), input); err != nil {
		return true, fmt.Errorf("gomote ssh: %w", err)
	}
	return true, nil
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
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("build mote: %w", err)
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
