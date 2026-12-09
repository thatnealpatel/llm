package vet

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestDiffCommand(t *testing.T) {
	for _, backend := range []string{"git", "jj", "jj-file"} {
		t.Run(backend, func(t *testing.T) {
			root := t.TempDir()
			if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(root, ".jj")
			switch backend {
			case "jj":
				if err := os.Mkdir(marker, 0o755); err != nil {
					t.Fatal(err)
				}
			case "jj-file":
				if err := os.WriteFile(marker, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			nested := filepath.Join(root, "cmd", "yet")
			if err := os.MkdirAll(nested, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, dir := range []string{root, nested} {
				for _, protected := range []bool{false, true} {
					cmd, err := DiffCommand(dir, protected)
					if err != nil {
						t.Fatal(err)
					}
					want := []string{"git", "diff", "--no-ext-diff", "--no-textconv", "--no-color", "HEAD"}
					if backend != "git" {
						want = []string{"jj", "--ignore-working-copy", "diff", "--git", "--color=never"}
					}
					if protected {
						if backend == "git" {
							want = append(want, "--", ":(top)cmd/yet", ":(top)internal/vet")
						} else {
							want = append(want, "--", "root:cmd/yet", "root:internal/vet")
						}
					} else if backend == "git" {
						want = append(want, "--unified=0")
					} else {
						want = append(want, "--context=0")
					}
					if !slices.Equal(cmd.Args, want) {
						t.Errorf("DiffCommand(%q, %t).Args = %q, want %q", dir, protected, cmd.Args, want)
					}
					if cmd.Dir != dir {
						t.Errorf("cmd.Dir = %q, want %q", cmd.Dir, dir)
					}
				}
			}
		})
	}
}
