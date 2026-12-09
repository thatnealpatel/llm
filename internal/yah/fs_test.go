package yah

import (
	"errors"
	"strings"
	"testing"
)

func TestFSRejectsArguments(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"pull"},
		{"init", "extra"},
		{"workspace", "g/yah"},
		{"workspace", "g/yah", "extra"},
		{"propose", "extra"},
		{"checkout"},
		{"checkout", "12", "extra"},
		{"track"},
		{"track", "project", "--nohuman"},
		{"track", "project", "-nohuman", "extra"},
	} {
		if err := FS(t.Context(), args); !errors.Is(err, errFSArguments) {
			t.Errorf("FS(%q) error = %v, want %v", args, err, errFSArguments)
		}
	}
}

func TestPrintTrackedProject(t *testing.T) {
	var out strings.Builder
	if err := printTrackedProject(&out, "100.64.0.1:9999", "agent/tools/demo"); err != nil {
		t.Fatalf("printTrackedProject: %v", err)
	}
	if got, want := out.String(), "http://100.64.0.1:9999/gerrit/admin/repos/agent/tools/demo\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
