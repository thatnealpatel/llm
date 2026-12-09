package supermarket

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
)

func TestYFSPolicyValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mapping string
	}{
		{name: "SpaceMap", mapping: "a/repo project\n"},
		{name: "TraversalMap", mapping: "a/../repo\tproject\n"},
		{name: "ExcludedMap", mapping: "a/.git/repo\tproject\n"},
		{name: "DuplicateMap", mapping: "a/repo\tproject\na/repo\tother\n"},
		{name: "BadProject", mapping: "a/repo\t../project\n"},
		{name: "ExtraColumn", mapping: "a/repo\tproject\tother\n"},
		{name: "OverlapMap", mapping: "a/repo/sub\tother\na/repo\tproject\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := yfsPolicyHome(t, tc.mapping)
			if p, err := loadYFSPolicy(home); err == nil || p != nil {
				t.Errorf("policy = %v, %v; want fail closed", p, err)
			}
		})
	}
}

func yfsPolicyHome(t *testing.T, mapping string) string {
	t.Helper()
	home := t.TempDir()
	if err := os.Mkdir(filepath.Join(home, ".yfs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".yfs", "gerrit"), []byte(mapping), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestYFSBoundsAndManagedPaths(t *testing.T) {
	home := yfsPolicyHome(t, "a/repos/yah\tyah\na/s/repo\tproject\ns/repo\tscratch-project\n")
	p, err := loadYFSPolicy(home)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := p.projects(), (map[string]string{"a/repos/yah": "yah", "a/s/repo": "project"}); !maps.Equal(got, want) {
		t.Errorf("projects = %v, want %v", got, want)
	}
	for _, name := range []string{"", ".", "..", "/a/file", "a/../file", "a//file", "a/file/", "a\\file", "scratch/file", "B/file", "s/key", "s/repo", "a/.yah/key", "a/.lake/key", "a/.git/config", "a/.jj/repo", "a/.yfs/config", "a/.yfs-73e0058c-b817-44e9-8285-0c97651d4107.swp", "a/line\nfeed", "a/control\x01", "a/\xff"} {
		if p.allows(name, false) || p.allows(name, true) {
			t.Errorf("Allows(%q) = true", name)
		}
	}
	for _, name := range []string{"a", "a/repos", "a/repos/yah", "a/repos/yah/go.mod"} {
		if !p.allows(name, false) {
			t.Errorf("read denied: %q", name)
		}
		if p.allows(name, true) {
			t.Errorf("managed write allowed: %q", name)
		}
	}
	for _, name := range []string{"b/file", "z/file", "a/notes", "a/repos/yah-other", "a/src/.gitignore", "a/src/.github/workflows/tests.yml", "a/repos/other/main.go", "a/backups/data", "a/workspaces/task", "a/private/data", "a/SCCS/control", "a/_FOSSIL_", "a/_MTN/data", "a/key.bak", "a/file~", "a/old-pre-yfs.tar.gz", "a/.GIT/config", "a/S/key", "a/s/key", "a/.config/tool", "a/.env.local", "a/.ssh/source", "a/editor.swp", "a/.yfs-note.SWP"} {
		if !p.allows(name, true) {
			t.Errorf("unmanaged write denied: %q", name)
		}
	}
}
