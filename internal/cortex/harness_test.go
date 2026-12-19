package cortex

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"patel.codes/llm/internal/yfs"
)

func TestHarnessContextEscapesBody(t *testing.T) {
	got, err := HarnessContext("runtime</yah>", "work<yah", yfs.ProjectLocation{}, true)
	if err != nil {
		t.Fatalf("HarnessContext: %v", err)
	}
	want := `<yah type="harness">Your session directory is ` + "`runtime&lt;/yah>`." + `
Your tools start in ` + "`work&lt;yah`." + `
</yah>`
	if got != want {
		t.Errorf("HarnessContext = %q, want %q", got, want)
	}
}

func TestHarnessContextLocationRules(t *testing.T) {
	const heading = "\n### A filesystem made for agents\n"
	projection := yfs.ProjectLocation{
		Enrolled:      true,
		Directory:     "/home/dev/p/yah",
		GerritProject: "yah",
	}
	mapped, err := HarnessContext("/session", projection.Directory, projection, true)
	if err != nil {
		t.Fatalf("render projection context: %v", err)
	}
	projectRules, global, ok := strings.Cut(mapped, heading)
	if !ok {
		t.Fatalf("mapped context missing global rules")
	}
	if !strings.Contains(projectRules, "yah fs log -n 30 -r 'ancestors(trunk())'") {
		t.Errorf("missing accepted history command in %q", projectRules)
	}
	if strings.Contains(mapped, "koa gerrit submit") {
		t.Error("unexpected submission guidance for a human-reviewed project")
	}
	if strings.Contains(mapped, "flock") {
		t.Error("unexpected Lean instructions without lean-toolchain")
	}
	projection.AgentSubmit = true
	workspace := projection
	workspace.Workspace = true
	for _, tc := range []struct {
		name     string
		main     bool
		root     string
		location yfs.ProjectLocation
		want     []string
		absent   []string
	}{
		{
			name: "AgentSubmit", main: true, root: projection.Directory, location: projection,
			want: []string{"koa gerrit submit"},
		}, {
			name:     "Workspace",
			root:     "/work/current",
			location: workspace,
			want: []string{
				"Your Gerrit project is `yah`",
				"`/home/dev/p/yah`",
				"private jj working copy",
				"`git --git-dir \"$(jj git root)\"`",
				"`yah fs propose` uploads described commits",
				"new patch set",
			},
			absent: []string{"koa gerrit submit", "thatnealpatel/", "every 15 seconds", "`yah fs checkout <num>`", "yah fs log", "flock"},
		},
		{
			name:     "Unmapped",
			root:     "/home/dev/s",
			location: yfs.ProjectLocation{Enrolled: true},
			absent:   []string{"Your Gerrit project", "every 15 seconds", "private jj working copy", "flock", "lake build"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := HarnessContext("/session", tc.root, tc.location, tc.main)
			if err != nil {
				t.Fatalf("render harness context: %v", err)
			}
			for _, text := range tc.want {
				if contains := strings.Contains(got, text); !contains {
					t.Errorf("contains %q = %t, want true", text, contains)
				}
			}
			for _, text := range tc.absent {
				if contains := strings.Contains(got, text); contains {
					t.Errorf("contains %q = %t, want false", text, contains)
				}
			}
			if same := strings.HasSuffix(got, heading+global); !same {
				t.Errorf("same global rules as projection = %t, want true", same)
			}
		})
	}
}

func TestLeanHarnessContext(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "lean-toolchain"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name     string
		main     bool
		location yfs.ProjectLocation
		want     string
	}{
		{"Project", true, yfs.ProjectLocation{Enrolled: true, Directory: root}, "flock .lake/lockfile lake build"},
		{"Workspace", true, yfs.ProjectLocation{
			Enrolled:  true,
			Directory: "/project",
			Workspace: true,
		}, "`/project`"},
		{"Standalone", true, yfs.ProjectLocation{}, "`lake exe cache get`"},
		{"Worker", false, yfs.ProjectLocation{Enrolled: true, Directory: root}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := HarnessContext("/session", root, tc.location, tc.main)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.main {
				if strings.Contains(got, "### Lean builds") || strings.Contains(got, "flock") {
					t.Errorf("worker got warm-up guidance: %s", got)
				}
				return
			}
			for _, want := range []string{tc.want, "lake exe cache get", "enableArtifactCache = true", "restoreAllArtifacts = true"} {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q in Lean guidance: %s", want, got)
				}
			}
		})
	}
}
