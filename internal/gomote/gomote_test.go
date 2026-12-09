package gomote

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestBuilderPlatform(t *testing.T) {
	for _, tt := range []struct {
		builder string
		goos    string
		goarch  string
	}{
		{
			builder: "gotip-linux-riscv64",
			goos:    "linux",
			goarch:  "riscv64",
		},
		{
			builder: "x_tools-go1.27-darwin-arm64_15-longtest-race",
			goos:    "darwin",
			goarch:  "arm64",
		},
		{
			builder: "gotip-windows-amd64-race",
			goos:    "windows",
			goarch:  "amd64",
		},
		{builder: "gotip-linux"},
		{builder: "gotip-linux-_host"},
	} {
		goos, goarch, ok := builderPlatform(tt.builder)
		wantOK := tt.goos != ""
		if goos != tt.goos || goarch != tt.goarch || ok != wantOK {
			t.Errorf("builderPlatform(%q) = %q, %q, %t; want %q, %q, %t", tt.builder, goos, goarch, ok, tt.goos, tt.goarch, wantOK)
		}
	}
}

func TestProvisionMissingKey(t *testing.T) {
	secrets := t.TempDir()
	started, err := Provision(t.Context(), secrets, "gotip-linux-riscv64", "runner")
	if started {
		t.Error("Provision started create without an enrollment key")
	}
	want := filepath.Join(secrets, "mote_auth_key")
	var pe *os.PathError
	if !errors.Is(err, os.ErrNotExist) || !errors.As(err, &pe) || pe.Path != want {
		t.Errorf("Provision error = %v; want missing enrollment key at %s", err, want)
	}
}
