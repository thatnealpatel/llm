package yahd

import (
	"bytes"
	"context"
	"debug/buildinfo"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
)

var (
	ErrExecution = errors.New("command failed")
	ErrHealth    = errors.New("service health check failed")
)

func runCommand(ctx context.Context, env []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), env...)
	var output limitBuffer
	cmd.Stdout, cmd.Stderr = &output, &output
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err != nil {
			if errors.Is(err, syscall.ESRCH) {
				return os.ErrProcessDone
			}
			return err
		}
		timer := time.NewTimer(2 * time.Second)
		defer timer.Stop()
		<-timer.C
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return nil
	}
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w: %s: %w\n%s", ErrExecution, name, err, output.String())
	}
	return nil
}

type limitBuffer struct{ bytes.Buffer }

func (b *limitBuffer) Write(p []byte) (int, error) {
	if remaining := (1 << 20) - b.Len(); remaining > 0 {
		_, _ = b.Buffer.Write(p[:min(len(p), remaining)])
	}
	return len(p), nil
}

func RunDiskSweeps(ctx context.Context, binDir string) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := sweepDisk(ctx, binDir); err != nil && ctx.Err() == nil {
			slog.Warn("disk sweep failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func sweepDisk(ctx context.Context, binDir string) error {
	out, err := exec.CommandContext(ctx, "findmnt", "--raw", "--noheadings", "--bytes", "--output", "SOURCE,USED,AVAIL").Output()
	if err != nil {
		return fmt.Errorf("findmnt: %w", err)
	}
	if !diskPressure(string(out)) {
		return nil
	}
	return runCommand(ctx, nil, filepath.Join(binDir, "yah"), "clean")
}

func diskPressure(mounts string) bool {
	for line := range strings.Lines(mounts) {
		fields := strings.Fields(line)
		if len(fields) != 3 || !strings.HasPrefix(fields[0], "/dev/vd") {
			continue
		}
		used, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			continue
		}
		avail, err := strconv.ParseUint(fields[2], 10, 64)
		if err == nil && float64(used)/float64(used+avail) > 0.80 {
			return true
		}
	}
	return false
}

type Executor struct {
	Config     *Config
	BinDir     string
	Host       string
	HTTPClient *http.Client
}

func GoBinDir(ctx context.Context) (string, error) {
	output, err := exec.CommandContext(ctx, "go", "env", "-json", "GOBIN", "GOPATH").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("query go environment: %w\n%s", err, output)
	}
	var env struct {
		GOBIN  string
		GOPATH string
	}
	if err := json.Unmarshal(output, &env); err != nil {
		return "", fmt.Errorf("decode go environment: %w", err)
	}
	if env.GOBIN != "" {
		return env.GOBIN, nil
	}
	paths := filepath.SplitList(env.GOPATH)
	if len(paths) == 0 {
		return "", errors.New("go environment has empty GOPATH")
	}
	return filepath.Join(paths[0], "bin"), nil
}

func (e *Executor) Upgrade(ctx context.Context, version string) error {
	err := runCommand(ctx, []string{
		"GOAUTH=off",
		"GOPROXY=" + strings.TrimRight(e.Config.MirrorURL, "/") + ",https://proxy.golang.org",
		"GONOPROXY=none",
		"GONOSUMDB=patel.codes/llm",
		"GOTOOLCHAIN=auto",
	}, "go", "install", "patel.codes/llm/cmd/...@"+version)
	if err != nil {
		return err
	}
	for _, service := range e.Config.services() {
		if err := runCommand(ctx, nil, "sudo", "-n", "systemctl", "restart", service+".service"); err != nil {
			return fmt.Errorf("restart %s: %w", service, err)
		}
		if err := e.waitHealthy(ctx, service, version); err != nil {
			return err
		}
	}
	return nil
}

func (e *Executor) Installed() map[string]Binary {
	binaries := append([]string{"yah", "yahd"}, e.Config.services()...)
	result := make(map[string]Binary, len(binaries))
	for _, name := range binaries {
		info, err := buildinfo.ReadFile(filepath.Join(e.BinDir, name))
		if err != nil {
			result[name] = Binary{Error: err.Error()}
			continue
		}
		result[name] = Binary{Version: security.ModuleBuildVersion(info)}
	}
	return result
}

func (e *Executor) waitHealthy(ctx context.Context, service, version string) error {
	healthCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	path := "/status"
	if service == "mirror" {
		path = "/patel.codes/llm/@v/list"
	}
	endpoint := "http://" + net.JoinHostPort(e.Host, fmt.Sprint(security.UntrustedPort)) + path
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var lastErr error
	for {
		req, err := http.NewRequestWithContext(healthCtx, http.MethodGet, endpoint, nil)
		if err != nil {
			return err
		}
		resp, err := e.HTTPClient.Do(req)
		lastErr = err
		if err == nil {
			if service == "mirror" {
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return nil
				}
				lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			} else {
				var info yetwork.ServerInfo
				decodeErr := json.UnmarshalRead(resp.Body, &info)
				resp.Body.Close()
				switch {
				case resp.StatusCode != http.StatusOK:
					lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
				case decodeErr != nil:
					lastErr = fmt.Errorf("decode status: %w", decodeErr)
				case info.Version != version:
					lastErr = fmt.Errorf("version %q, want %q", info.Version, version)
				default:
					lastErr = validateServiceHealth(service, info.Health)
					if lastErr == nil {
						return nil
					}
				}
			}
		}
		select {
		case <-healthCtx.Done():
			return fmt.Errorf("%w: %s: %w", ErrHealth, service, errors.Join(context.Cause(healthCtx), lastErr))
		case <-ticker.C:
		}
	}
}

func validateServiceHealth(service string, health map[string]string) error {
	if len(health) == 0 {
		return errors.New("empty health report")
	}
	for component, status := range health {
		healthy := status == "ok"
		switch service {
		case "proxy":
			healthy = healthy || status == "disabled"
		case "supermarket":
			healthy = healthy || strings.HasPrefix(status, "degraded: ")
		}
		if !healthy {
			return fmt.Errorf("%s health %q", component, status)
		}
	}
	return nil
}
