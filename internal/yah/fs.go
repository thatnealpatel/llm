package yah

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"

	"patel.codes/llm/internal/gerrit"
	"patel.codes/llm/internal/koa"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
	"patel.codes/llm/internal/yfs"
	"tailscale.com/client/local"
)

var errFSArguments = errors.New("usage: yah fs init | log [jj log args...] | workspace | propose | checkout <num> | track <name> | untrack <path>")

// FS executes the fs subcommand. Init only records
// enrollment of absent or empty published roots;
// yahd replicates after its next start.
func FS(ctx context.Context, args []string) error {
	switch {
	case len(args) == 1 && args[0] == "init":
		client := yfs.NewHTTPClient()
		defer client.CloseIdleConnections()
		if err := yfs.Init(ctx, security.HomeDir, new(local.Client), client); err != nil {
			return fmt.Errorf("fs init: %w", err)
		}
		_, err := fmt.Fprintln(os.Stdout, "YFS enrolled. Start or restart yahd to replicate; managed projects are read-only projections.")
		return err
	case len(args) == 1 && args[0] == "workspace":
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		dir, err := yfs.Workspace(ctx, security.HomeDir, new(local.Client), cwd)
		if err != nil {
			return fmt.Errorf("fs workspace: %w", err)
		}
		_, err = fmt.Fprintln(os.Stdout, dir)
		return err
	case len(args) == 1 && args[0] == "propose":
		if err := propose(ctx); err != nil {
			return fmt.Errorf("fs propose: %w", err)
		}
		return nil
	case len(args) == 2 && args[0] == "checkout":
		return checkout(ctx, args[1])
	case len(args) >= 2 && args[0] == "track" && (len(args) == 2 || len(args) == 3 && args[2] == "-nohuman"):
		if err := track(ctx, args[1], len(args) == 3); err != nil {
			return fmt.Errorf("fs track: %w", err)
		}
		return nil
	case len(args) == 2 && args[0] == "untrack":
		return untrack(ctx, args[1])
	default:
		return errFSArguments
	}
}

func propose(ctx context.Context) error {
	tag, err := koa.SessionTag()
	if err != nil {
		return err
	}
	addr, err := yetwork.ResolveService(ctx, new(local.Client), security.TagSupermarket, security.UntrustedPort)
	if err != nil {
		return err
	}
	client := yfs.NewHTTPClient()
	defer client.CloseIdleConnections()
	return gerrit.NewClient(client, gerritURL(addr, "/gerrit/a")).Upload(ctx, tag, os.Stdout, os.Stderr)
}

func gerritURL(address, path string) string {
	return (&url.URL{
		Scheme: "http",
		Host:   address,
		Path:   path,
	}).String()
}

func checkout(ctx context.Context, change string) error {
	status, err := new(local.Client).Status(ctx)
	if err != nil {
		return fmt.Errorf("read visible Tailscale peers: %w", err)
	}
	workDir, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolve working directory: %w", err)
	}
	if security.HostHasSandboxTag(status) {
		client := yfs.NewHTTPClient()
		defer client.CloseIdleConnections()
		dir, err := yfs.Checkout(ctx, security.HomeDir, status, client, workDir, change)
		if err != nil {
			return fmt.Errorf("fs checkout: %w", err)
		}
		_, err = fmt.Fprintln(os.Stdout, dir)
		return err
	}
	cmd := exec.CommandContext(ctx, "git", "remote", "get-url", "gerrit")
	cmd.Dir = workDir
	output, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("read gerrit remote: %w", err)
	}
	remote := strings.TrimSpace(string(output))
	admin, err := url.Parse(remote)
	if err != nil {
		return fmt.Errorf("parse gerrit remote: %w", err)
	}
	admin.Path = "/gerrit/a"
	admin.RawPath = ""
	controller := &gerrit.Controller{
		Client:      gerrit.NewClient(http.DefaultClient, admin.String()),
		AdminGitURL: remote,
		WorkDir:     workDir,
		Output:      os.Stdout,
	}
	return gerrit.Pull(ctx, change, controller)
}

func track(ctx context.Context, project string, noHuman bool) error {
	status, err := new(local.Client).Status(ctx)
	if err != nil {
		return fmt.Errorf("read visible Tailscale peers: %w", err)
	}
	client := yfs.NewHTTPClient()
	defer client.CloseIdleConnections()
	if !security.IsPrivilegedHost(status) {
		if noHuman || strings.HasPrefix(project, "-") {
			return errFSArguments
		}
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		trackedProject, err := yfs.TrackAgent(ctx, client, status, security.HomeDir, cwd, project)
		if err != nil {
			return err
		}
		adminAddress, err := yetwork.ServiceAddress(status, security.TagSupermarket, security.TrustedPort)
		if err != nil {
			return err
		}
		return printTrackedProject(os.Stdout, adminAddress, trackedProject)
	}
	if err := security.ValidateEnrollmentProject(project, noHuman); err != nil {
		return err
	}
	root, err := gerrit.CheckoutRoot(ctx, "")
	if err != nil {
		return err
	}
	adminAddress, err := yetwork.ServiceAddress(status, security.TagSupermarket, security.TrustedPort)
	if err != nil {
		return err
	}
	agentAddress, err := yetwork.ServiceAddress(status, security.TagSupermarket, security.UntrustedPort)
	if err != nil {
		return err
	}
	base := gerritURL(adminAddress, "/yfs/v1/")
	name, err := yfs.TrackingPath(ctx, client, base, security.HomeDir, root)
	if err != nil {
		return err
	}
	controller := &gerrit.Controller{
		Client:      gerrit.NewClient(http.DefaultClient, gerritURL(adminAddress, "/gerrit/a")),
		AdminGitURL: gerritURL(adminAddress, "/gerrit/a/"+project),
		AgentGitURL: gerritURL(agentAddress, "/gerrit/a/"+project),
		WorkDir:     root,
		Output:      os.Stdout,
		NoHuman:     noHuman,
	}
	if err := gerrit.Enroll(ctx, project, controller); err != nil {
		return err
	}
	if err := yfs.MapProject(ctx, client, base, name, project); err != nil {
		return err
	}
	return printTrackedProject(os.Stdout, adminAddress, project)
}

func printTrackedProject(out io.Writer, address, project string) error {
	_, err := fmt.Fprintln(out, gerritURL(address, "/gerrit/admin/repos/"+project))
	return err
}

func untrack(ctx context.Context, name string) error {
	status, err := new(local.Client).Status(ctx)
	if err != nil {
		return err
	}
	if security.HostHasSandboxTag(status) {
		return fmt.Errorf("%w: fs untrack requires the trusted host", security.ErrServiceRole)
	}
	addr, err := yetwork.ServiceAddress(status, security.TagSupermarket, security.TrustedPort)
	if err != nil {
		return err
	}
	client := yfs.NewHTTPClient()
	defer client.CloseIdleConnections()
	project, err := yfs.UnmapProject(ctx, client, gerritURL(addr, "/yfs/v1/"), name)
	if err != nil {
		return fmt.Errorf("fs untrack: %w", err)
	}
	_, err = fmt.Fprintf(os.Stdout, "%s\t%s\n", name, project)
	return err
}
