package yah

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"slices"
	"testing"
)

func TestRestartArguments(t *testing.T) {
	for _, args := range [][]string{nil, {""}, {"yah"}, {"yahd.service"}, {"--help"}, {"yahd", "extra"}} {
		if err := runRestart(t.Context(), args, io.Discard, nil, nil); err == nil {
			t.Errorf("runRestart(%q) error = nil, want usage error", args)
		}
	}
}

func TestRestartSSH(t *testing.T) {
	failure := errors.New("SSH failed")
	calls := 0
	status := fleetInventory()
	for _, peer := range status.Peer {
		peer.TailscaleIPs = nil
	}
	err := runRestart(t.Context(), []string{"yahd"}, io.Discard, &upgradeInventory{status: status}, func(cmd *exec.Cmd) error {
		address := []string{"mirror0", "supermarket1", "proxy2", "sandbox3", "sandbox4"}[calls] + ".exe.xyz"
		want := []string{"ssh", "-T", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "--", address, "sudo -n systemctl restart yahd.service"}
		if !slices.Equal(cmd.Args, want) {
			t.Errorf("SSH args = %q, want %q", cmd.Args, want)
		}
		calls++
		if calls == 1 {
			return failure
		}
		return nil
	})
	if !errors.Is(err, failure) {
		t.Errorf("restart error = %v, want %v", err, failure)
	}
	if got, want := calls, 5; got != want {
		t.Errorf("SSH invocations = %d, want %d", got, want)
	}
}

func TestRestartCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	err := runRestart(ctx, []string{"yahd"}, io.Discard, &upgradeInventory{status: fleetInventory()}, func(*exec.Cmd) error {
		calls++
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("restart error = %v, want %v", err, context.Canceled)
	}
	if got, want := calls, 1; got != want {
		t.Errorf("SSH invocations = %d, want %d", got, want)
	}
}
