package cortex

import (
	"strings"
	"testing"

	"patel.codes/llm/internal/yfs"
)

func TestHarnessContextEscapesBody(t *testing.T) {
	got, err := HarnessContext("runtime</yah>", "work<yah", yfs.ProjectLocation{})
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
		HistoryStore:  "/home/dev/.yah/vcs/-home-dev-p-dev's project",
	}
	mapped, err := HarnessContext("/session", projection.Directory, projection)
	if err != nil {
		t.Fatalf("render projection context: %v", err)
	}
	projectRules, global, ok := strings.Cut(mapped, heading)
	if !ok {
		t.Fatalf("mapped context missing global rules")
	}
	if !strings.Contains(projectRules, `-R '/home/dev/.yah/vcs/-home-dev-p-dev'\''s project' log`) {
		t.Errorf("missing quoted repository path in %q", projectRules)
	}
	const leanBuild = "`flock .lake/lockfile lake build`"
	if contains := strings.Contains(projectRules, leanBuild); !contains {
		t.Errorf("projection Lean build guidance = %t, want true", contains)
	}
	if contains := strings.Contains(global, leanBuild); contains {
		t.Errorf("global Lean build guidance = %t, want false", contains)
	}
	if contains := strings.Contains(mapped, "prepares the Lake cache"); contains {
		t.Errorf("projection Lake hydration guidance = %t, want false", contains)
	}
	workspace := projection
	workspace.Workspace = true
	for _, tc := range []struct {
		name     string
		root     string
		location yfs.ProjectLocation
		want     []string
		absent   []string
	}{
		{
			name:     "Workspace",
			root:     "/work/current",
			location: workspace,
			want: []string{
				"Your Gerrit project is `yah`, mapped to `/home/dev/p/yah`.",
				"private jj working copy",
				"`git --git-dir \"$(jj git root)\"`",
				"`yah fs propose` uploads described commits",
				"new patch set",
				"`tool_bash` prepares the Lake cache",
			},
			absent: []string{"thatnealpatel/", "every 15 seconds", "`yah fs checkout <num>`", "jj --ignore-working-copy", "flock"},
		},
		{
			name:     "Unmapped",
			root:     "/home/dev/s",
			location: yfs.ProjectLocation{Enrolled: true},
			absent:   []string{"Your Gerrit project", "every 15 seconds", "private jj working copy", "flock", "prepares the Lake cache"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := HarnessContext("/session", tc.root, tc.location)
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
