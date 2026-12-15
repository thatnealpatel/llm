package yfs

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"patel.codes/llm/internal/yfspath"
)

func TestScanStopsBeforeProjections(t *testing.T) {
	for _, mapped := range []string{"a", "a/project"} {
		t.Run(mapped, func(t *testing.T) {
			home := t.TempDir()
			d, err := openDisk(home)
			if err != nil {
				t.Fatalf("open disk: %v", err)
			}
			defer d.close()
			projection := filepath.Join(home, mapped)
			if err := os.MkdirAll(filepath.Dir(projection), 0o755); err != nil {
				t.Fatalf("create projection parent: %v", err)
			}
			// Opening this projection would report a shape conflict,
			// even if a later filter prevented recording its files.
			if err := os.Symlink(t.TempDir(), projection); err != nil {
				t.Fatalf("create projection symlink: %v", err)
			}
			policyName := yfspath.PolicyFile(projection)
			for _, name := range []string{"b/unmanaged", policyName} {
				file := filepath.Join(home, name)
				if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
					t.Fatalf("create parent: %v", err)
				}
				if err := os.WriteFile(file, []byte(name), 0o644); err != nil {
					t.Fatalf("write file: %v", err)
				}
			}
			r := Replica{
				disk:     d,
				logger:   slog.Default(),
				reported: make(map[string]bool),
				cache:    make(map[string]cached),
			}
			tree, err := r.scan(t.Context(), policy{Projects: map[string]string{mapped: "remote"}})
			if err != nil {
				t.Fatalf("scan: %v", err)
			}
			if _, err := os.Readlink(projection); err != nil {
				t.Errorf("projection link changed: %v", err)
			}
			for _, name := range []string{"b/unmanaged", policyName} {
				if tree.files[name] == (fingerprint{}) {
					t.Errorf("scan omitted unmanaged file %q", name)
				}
			}
			if got := len(tree.files); got != 2 {
				t.Errorf("scanned %d files, want 2", got)
			}
		})
	}
}

func TestScanRejectsPolicyPrefixSymlinks(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, blocked string
	}{
		{"Config", ".config", ".config/yah/system.md"},
		{"Yah", ".config/yah", ".config/yah/project/system.md"},
		{"Claude", ".claude", ".claude/settings.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			link := filepath.Join(home, tc.prefix)
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatalf("create symlink parent: %v", err)
			}
			if err := os.Symlink(t.TempDir(), link); err != nil {
				t.Fatalf("create symlink: %v", err)
			}
			d, err := openDisk(home)
			if err != nil {
				t.Fatalf("open disk: %v", err)
			}
			t.Cleanup(func() {
				if err := d.close(); err != nil {
					t.Errorf("close disk: %v", err)
				}
			})
			r := Replica{
				disk:     d,
				logger:   slog.Default(),
				reported: make(map[string]bool),
			}
			tree, err := r.scan(t.Context(), policy{})
			if err != nil {
				t.Fatal(err)
			}
			if !tree.blocked(tc.blocked) {
				t.Errorf("scan did not block %s", tc.blocked)
			}
		})
	}
}

func TestScanSymlinkScope(t *testing.T) {
	home := t.TempDir()
	target := filepath.Join(home, "c/target")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(target, "note"), []byte("keep target"), 0o644); err != nil {
		t.Fatal(err)
	}
	excluded := []string{
		"s/link", "scratch/link", "Q/link", "b/.git/link", "b/.jj/link",
		"b/.lake", "b/.yah/link", "b/.yfs/link", "b/.yfs-temp.swp",
		".config/yah/.git",
		".config/yah/project-key/extra.md",
		".config/yah/sys/profile.md", ".config/yah/sys/system.md",
		".config/yah/sys/nested/profile.md", ".config/yah/sys/notes.txt",
	}
	walked := []string{"b/alias", "b/s/link", ".config/yah/s", ".config/yah/system.md"}
	for _, name := range append(excluded, walked...) {
		file := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, file); err != nil {
			t.Fatal(err)
		}
	}
	d, err := openDisk(home)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	r := Replica{
		disk:     d,
		logger:   slog.Default(),
		reported: make(map[string]bool),
		cache:    make(map[string]cached),
	}
	tree, err := r.scan(t.Context(), policy{})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range walked {
		if _, err := os.Lstat(filepath.Join(home, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("walked link %s error = %v, want %v", name, err, os.ErrNotExist)
		}
	}
	for _, name := range excluded {
		got, err := os.Readlink(filepath.Join(home, name))
		if err != nil {
			t.Errorf("excluded link %s: %v", name, err)
		} else if got != target {
			t.Errorf("excluded link %s = %q, want %q", name, got, target)
		}
	}
	data, err := os.ReadFile(filepath.Join(target, "note"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "keep target" {
		t.Errorf("target = %q, want keep target", data)
	}
	if len(tree.files) != 1 || tree.files["c/target/note"] == (fingerprint{}) {
		t.Errorf("scanned files = %v, want only c/target/note", tree.files)
	}
}
