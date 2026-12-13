package yfs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPolicyPath(t *testing.T) {
	home := t.TempDir()
	policyFile := func(project string) string {
		key := strings.ReplaceAll(filepath.Join(home, project), string(filepath.Separator), "-")
		return filepath.Join(home, ".config", "yah", key, "system.md")
	}
	project := filepath.Join(home, "a", "project", "sub")
	if err := os.MkdirAll(filepath.Join(project, ".jj"), 0o700); err != nil {
		t.Fatalf("create project: %v", err)
	}
	got, location, err := PolicyPath(home, project)
	if err != nil || got != policyFile("a/project/sub") {
		t.Errorf("unenrolled PolicyPath = %q, %v, want %q, nil", got, err, policyFile("a/project/sub"))
	}
	if want := (ProjectLocation{}); location != want {
		t.Errorf("unenrolled location = %+v, want %+v", location, want)
	}
	if _, err := os.Stat(filepath.Join(home, ".yfs")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("lookup created enrollment: error = %v, want %v", err, os.ErrNotExist)
	}
	d, err := openDisk(home)
	if err != nil {
		t.Fatalf("open disk: %v", err)
	}
	defer d.close()
	s := state{
		Node: "sandbox",
		Policy: policy{
			Epoch: "epoch",

			Projects: map[string]string{"a/project": "gerrit/project"},
		},
		Files: map[string]record{},
	}
	if err := d.save(&s); err != nil {
		t.Fatalf("save enrollment: %v", err)
	}
	for _, tc := range []struct {
		name    string
		project string
		root    string
		want    string
	}{
		{
			name:    "MappingBeforeAncestorMarker",
			project: "a/project/sub",
			root:    "a",
			want:    "a/project",
		},
		{
			name:    "EligibleMarker",
			project: "a/local/sub",
			root:    "a/local",
			want:    "a/local",
		},
		{
			name:    "OutOfScope",
			project: "b/project/sub",
			root:    "b/project",
			want:    "b/project",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.MkdirAll(filepath.Join(home, tc.root, ".jj"), 0o700); err != nil {
				t.Fatalf("create repository marker: %v", err)
			}
			project := filepath.Join(home, tc.project)
			if err := os.MkdirAll(project, 0o700); err != nil {
				t.Fatalf("create project: %v", err)
			}
			got, _, err := PolicyPath(home, project)
			if err != nil {
				t.Fatalf("PolicyPath: %v", err)
			}
			if want := policyFile(tc.want); got != want {
				t.Errorf("policy path = %q, want %q", got, want)
			}
		})
	}
}

func TestPolicyProjectIdentity(t *testing.T) {
	base, home := t.TempDir(), t.TempDir()
	first := filepath.Join(base, "project")
	if err := os.Mkdir(first, 0o700); err != nil {
		t.Fatalf("create project: %v", err)
	}
	if err := os.Mkdir(filepath.Join(first, ".jj"), 0o700); err != nil {
		t.Fatalf("create repository marker: %v", err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(first, alias); err != nil {
		t.Fatalf("create project alias: %v", err)
	}
	one, _, err := PolicyPath(home, first)
	if err != nil {
		t.Fatalf("first policy path: %v", err)
	}
	want := filepath.Join(home, ".config", "yah", strings.ReplaceAll(first, string(filepath.Separator), "-"), "system.md")
	if one != want {
		t.Errorf("policy path = %q, want %q", one, want)
	}
	got, _, err := PolicyPath(home, alias)
	if err != nil {
		t.Fatalf("alias policy path: %v", err)
	}
	if got != one {
		t.Errorf("alias policy path = %q, want %q", got, one)
	}
	subdir := filepath.Join(first, "subdir")
	if err := os.Mkdir(subdir, 0o700); err != nil {
		t.Fatalf("create subdirectory: %v", err)
	}
	got, _, err = PolicyPath(home, subdir)
	if err != nil {
		t.Fatalf("subdirectory policy path: %v", err)
	}
	if got != one {
		t.Errorf("subdirectory policy path = %q, want %q", got, one)
	}
}

func TestWorkspacePolicyUsesBackingRepo(t *testing.T) {
	home := t.TempDir()
	d, err := openDisk(home)
	if err != nil {
		t.Fatalf("open disk: %v", err)
	}
	defer d.close()
	s := state{
		Node: "sandbox",
		Policy: policy{
			Projects: map[string]string{"p/yah": "tools/yah"},
		},
		Files: map[string]record{},
	}
	if err := d.save(&s); err != nil {
		t.Fatalf("save enrollment: %v", err)
	}
	source := filepath.Join(home, "p", "yah")
	key := strings.ReplaceAll(source, "/", "-")
	repo := filepath.Join(home, ".yah", "vcs", key, ".jj", "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatalf("create backing repo: %v", err)
	}
	foreign := filepath.Join(home, "foreign", ".jj", "repo")
	if err := os.MkdirAll(foreign, 0o700); err != nil {
		t.Fatalf("create foreign repo: %v", err)
	}
	for _, tc := range []struct {
		name      string
		backing   string
		relative  bool
		nestedGit bool
		mapped    bool
	}{
		{
			name:    "First",
			backing: repo,
			mapped:  true,
		},
		{
			name:     "Second",
			backing:  repo,
			relative: true,
			mapped:   true,
		},
		{
			name:    "Foreign",
			backing: foreign,
		},
		{
			name:      "NestedGit",
			backing:   repo,
			nestedGit: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := filepath.Join(home, ".yah", "jj", "session", "workspaces", tc.name)
			marker := filepath.Join(workspace, ".jj", "repo")
			if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
				t.Fatalf("create workspace marker: %v", err)
			}
			pointer := tc.backing
			if tc.relative {
				pointer, err = filepath.Rel(filepath.Dir(marker), pointer)
				if err != nil {
					t.Fatalf("relative pointer: %v", err)
				}
			}
			if err := os.WriteFile(marker, []byte(pointer), 0o600); err != nil {
				t.Fatalf("write repo pointer: %v", err)
			}
			project := filepath.Join(workspace, "sub")
			if err := os.MkdirAll(project, 0o700); err != nil {
				t.Fatalf("create subdirectory: %v", err)
			}
			if tc.nestedGit {
				if err := os.Mkdir(filepath.Join(project, ".git"), 0o700); err != nil {
					t.Fatalf("create nested repository: %v", err)
				}
			}
			want := filepath.Join(home, ".config", "yah", key, "system.md")
			if !tc.mapped {
				want = filepath.Join(home, ".config", "yah", strings.ReplaceAll(workspace, "/", "-"), "system.md")
			}
			if tc.nestedGit {
				want = filepath.Join(home, ".config", "yah", strings.ReplaceAll(project, "/", "-"), "system.md")
			}
			got, location, err := PolicyPath(home, project)
			if err != nil {
				t.Fatalf("PolicyPath: %v", err)
			}
			if got != want {
				t.Errorf("workspace policy = %q, want %q", got, want)
			}
			wantLocation := ProjectLocation{Enrolled: true}
			if tc.mapped {
				wantLocation.Directory = source
				wantLocation.GerritProject = "tools/yah"
				wantLocation.Workspace = true
			}
			if location != wantLocation {
				t.Errorf("workspace location = %+v, want %+v", location, wantLocation)
			}
		})
	}
}
