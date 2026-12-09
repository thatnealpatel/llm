package yfs

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestWorkspaceScope(t *testing.T) {
	home := t.TempDir()
	s := state{
		Node: "sandbox",
		Policy: policy{
			Epoch: "epoch",
			Projects: map[string]string{
				"g/yah":        "tools/yah",
				"g/yah/nested": "tools/nested",
			},
		},
		Files: map[string]record{},
	}
	for _, tt := range []struct {
		name string
		path string
		want string
		root string
		err  error
	}{
		{
			name: "Root",
			path: "g/yah",
			want: "tools/yah",
			root: "g/yah",
		},
		{
			name: "Subdirectory",
			path: "g/yah/subdir",
			want: "tools/yah",
			root: "g/yah",
		},
		{
			name: "NestedMapping",
			path: "g/yah/nested/subdir",
			want: "tools/nested",
			root: "g/yah/nested",
		},
		{
			name: "Boundary",
			path: "g/yah-other",
			err:  ErrUnmanaged,
		},
		{
			name: "OutsideHome",
			path: "../yah",
			err:  ErrUnmanaged,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			mapped, got, err := workspaceProject(home, filepath.Join(home, tt.path), s.Policy)
			if !errors.Is(err, tt.err) {
				t.Errorf("workspaceProject error = %v, want %v", err, tt.err)
			}
			if got != tt.want {
				t.Errorf("remote project = %q, want %q", got, tt.want)
			}
			wantMapped := ""
			if tt.root != "" {
				wantMapped = filepath.Join(home, tt.root)
			}
			if mapped != wantMapped {
				t.Errorf("mapped root = %q, want %q", mapped, wantMapped)
			}
		})
	}
}

func TestWorkspaceNotEnrolled(t *testing.T) {
	home := t.TempDir()
	if _, err := Workspace(t.Context(), home, nil, home); !errors.Is(err, ErrNotEnrolled) {
		t.Errorf("Workspace error = %v, want %v", err, ErrNotEnrolled)
	}
}
