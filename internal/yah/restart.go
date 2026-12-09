package yah

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"patel.codes/llm/internal/yetwork"
	"tailscale.com/client/local"
)

func restart(ctx context.Context, args []string, output io.Writer) error {
	return runRestart(ctx, args, output, new(local.Client), (*exec.Cmd).Run)
}

func runRestart(ctx context.Context, args []string, output io.Writer, inventory yetwork.StatusClient, run func(*exec.Cmd) error) error {
	if len(args) != 1 || args[0] != "yahd" {
		return fmt.Errorf("usage: yah restart yahd")
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	status, err := inventory.Status(ctx)
	if err != nil {
		return fmt.Errorf("read tailnet inventory: %w", err)
	}
	hosts, err := fleet(status)
	if err != nil {
		return err
	}
	diagnostics := &enrollOutput{dst: output}
	var failures []error
	for _, host := range hosts {
		address, hostErr := exeSSHAddress(host.name)
		switch {
		case ctx.Err() != nil:
			hostErr = fmt.Errorf("not restarted: %w", context.Cause(ctx))
		case hostErr != nil:
			hostErr = fmt.Errorf("not restarted: %w", hostErr)
		default:
			if _, err := fmt.Fprintf(diagnostics, "%s (%s): restarting yahd.service\n", host.name, strings.Join(host.roles, ",")); err != nil {
				return errors.Join(append(failures, err)...)
			}
			cmd := exec.CommandContext(ctx, "ssh", "-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "--", address, "sudo -n systemctl restart yahd.service")
			cmd.Stdout, cmd.Stderr = diagnostics, diagnostics
			hostErr = errors.Join(run(cmd), diagnostics.flush(len(diagnostics.line) > 0))
			if ctx.Err() != nil {
				hostErr = errors.Join(hostErr, context.Cause(ctx))
			}
		}
		result := "succeeded"
		if hostErr != nil {
			result = hostErr.Error()
			failures = append(failures, fmt.Errorf("%s: %w", host.name, hostErr))
		}
		if _, err := fmt.Fprintf(diagnostics, "%s (%s): %s\n", host.name, strings.Join(host.roles, ","), result); err != nil {
			return errors.Join(append(failures, err)...)
		}
	}
	return errors.Join(append(failures, context.Cause(ctx))...)
}
