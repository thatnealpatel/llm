package yah

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"text/template"

	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/yfs"
)

func TestStandingPolicy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	projection := filepath.Join(home, "a", "project")
	project := filepath.Join(projection, "sub")
	stateDir := filepath.Join(home, ".yfs")
	for _, dir := range []string{project, stateDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("create YFS directory: %v", err)
		}
	}
	const enrollment = `{"policy":{"projects":{"a/project":"gerrit-project"}}}`
	if err := os.WriteFile(filepath.Join(stateDir, "state.json"), []byte(enrollment), 0o600); err != nil {
		t.Fatalf("write YFS enrollment: %v", err)
	}
	path, _, err := policyPath(home, projection)
	if err != nil {
		t.Fatalf("policyPath: %v", err)
	}
	if got, err := loadStandingPolicy(home, project, "", false); err != nil || len(got.fragments) != 0 || got.workerHost != "" {
		t.Errorf("missing policy = %v, %v, want empty, nil", got, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("create config: %v", err)
	}
	const projectPolicy = "---\ncustom: literal\n---\n# Policy\n{{template \"fragment\" .}}\n"
	if err := os.WriteFile(path, []byte(projectPolicy), 0o600); err != nil {
		t.Fatalf("write project policy: %v", err)
	}
	const profile, hostPolicy, appendText = "review.md", "Host policy.", "CLI {{literal}}"
	root := filepath.Join(home, ".config", "yah")
	dir := filepath.Join(root, "sys")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create profile directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "system.md"), []byte(hostPolicy), 0o600); err != nil {
		t.Fatalf("write host policy: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, profile), []byte("Review custom guidance."), 0o600); err != nil {
		t.Fatalf("write profile: %v", err)
	}
	policy, err := loadStandingPolicy(home, project, appendText, false)
	if err != nil {
		t.Fatalf("loadStandingPolicy with append: %v", err)
	}
	wantLocation := yfs.ProjectLocation{
		Enrolled:      true,
		Directory:     projection,
		GerritProject: "gerrit-project",
		HistoryStore:  filepath.Join(home, ".yah", "vcs", strings.ReplaceAll(projection, "/", "-")),
	}
	if got := policy.location; got != wantLocation {
		t.Errorf("standing policy location = %+v, want %+v", got, wantLocation)
	}
	parts, err := agent.MainPromptParts("", nil, policy.String(), false, profile)
	if err != nil {
		t.Fatalf("MainPromptParts: %v", err)
	}
	baseline := store.RuntimeBaseline{SystemProfile: profile}
	parts, err = applyPromptOptions(nil, &baseline, parts, new(appendText), nil)
	if err != nil {
		t.Fatalf("applyPromptOptions with custom profile: %v", err)
	}
	want := "\n\n" + hostPolicy + "\n\n" + strings.Replace(projectPolicy, "# Policy", "## Policy", 1) + "\n\n" + appendText
	if got := parts.String(); !strings.HasSuffix(got, want) {
		t.Errorf("custom prompt = %q, want it to end with %q", got, want)
	}

	estimate := func(s string) int { return len(s) }
	breakdown := policy.tokenBreakdown(*parts, estimate)
	if breakdown.User != len(want) {
		t.Errorf("user estimate = %d, want %d", breakdown.User, len(want))
	}
	wantFragments := []cortex.NamedTokenEstimate{
		{Name: "host", Tokens: len(hostPolicy)},
		{Name: "project", Tokens: len(projectPolicy)},
		{Name: "append", Tokens: len(appendText)},
	}
	if !slices.Equal(breakdown.UserFragments, wantFragments) {
		t.Errorf("user fragments = %v, want %v", breakdown.UserFragments, wantFragments)
	}
	const replacement = "literal prompt"
	literal, err := applyPromptOptions(nil, &baseline, parts, nil, new(replacement))
	if err != nil {
		t.Fatalf("applyPromptOptions with replacement: %v", err)
	}
	breakdown = policy.tokenBreakdown(*literal, estimate)
	if breakdown.Base != len(replacement) || breakdown.User != 0 || len(breakdown.UserFragments) != 0 {
		t.Errorf("literal prompt breakdown = %+v, want base %d and no user guidance", breakdown, len(replacement))
	}
}

func TestStandingPolicyComposition(t *testing.T) {
	const (
		marker = "<!-- yah:template -->"
		tmpl   = marker + "\n{{.Headless}}"
	)
	for _, tc := range []struct {
		name       string
		global     *string
		policy     *string
		appendText string
		want       string
		wantHost   string
		headless   bool
	}{
		{name: "Missing"},
		{
			name:       "MissingWithAppend",
			appendText: "CLI {{literal}}",
			want:       "CLI {{literal}}",
		},
		{
			name:       "EmptyWithAppend",
			policy:     new(""),
			appendText: "CLI",
			want:       "CLI",
		},
		{
			name:   "PolicyOnly",
			policy: new("# Policy\n"),
			want:   "# Policy\n",
		},
		{
			name:       "Both",
			policy:     new("# Policy\n"),
			appendText: "# CLI\n{{literal}}",
			want:       "# Policy\n\n\n# CLI\n{{literal}}",
		},
		{
			name:     "GlobalOnly",
			global:   new("# Global\n{{literal}}\n"),
			want:     "# Global\n{{literal}}\n",
			wantHost: "# Global\n{{literal}}\n",
		},
		{
			name:       "GlobalWithAppend",
			global:     new("Global"),
			appendText: "CLI",
			want:       "Global\n\nCLI",
			wantHost:   "Global",
		},
		{
			name:     "GlobalAndProject",
			global:   new("Global"),
			policy:   new("Project"),
			want:     "Global\n\nProject",
			wantHost: "Global",
		},
		{
			name:       "All",
			global:     new("Global"),
			policy:     new("Project"),
			appendText: "CLI",
			want:       "Global\n\nProject\n\nCLI",
			wantHost:   "Global",
		},
		{
			name:       "EmptyGlobal",
			global:     new(""),
			policy:     new("Project"),
			appendText: "CLI",
			want:       "Project\n\nCLI",
		},
		{
			name:       "EmptyProject",
			global:     new("Global"),
			policy:     new(""),
			appendText: "CLI",
			want:       "Global\n\nCLI",
			wantHost:   "Global",
		},
		{
			name:   "AllEmpty",
			global: new(""),
			policy: new(""),
		},
		{
			name:       "GlobalTemplate",
			global:     new(tmpl),
			policy:     new("{{literal}}"),
			appendText: tmpl,
			want:       "false\n\n{{literal}}\n\n" + tmpl,
			wantHost:   "true",
		},
		{
			name:       "InteractiveMainWorkerOnlyHost",
			global:     new(marker + "\n{{if .Headless}}Worker host{{end}}"),
			policy:     new(tmpl),
			appendText: "CLI {{literal}}",
			want:       "false\n\nCLI {{literal}}",
			wantHost:   "Worker host",
		},
		{
			name:     "HeadlessMainAndWorkerHost",
			global:   new(tmpl),
			headless: true,
			want:     "true",
			wantHost: "true",
		},
		{
			name:     "ProjectTemplate",
			global:   new("{{literal}}"),
			policy:   new(tmpl),
			headless: true,
			want:     "{{literal}}\n\ntrue",
			wantHost: "{{literal}}",
		},
		{
			name:   "EmptyTemplate",
			global: new(marker),
			policy: new("Project"),
			want:   "Project",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, project := t.TempDir(), t.TempDir()
			if tc.global != nil {
				path := filepath.Join(home, ".config", "yah", "system.md")
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatalf("create global config: %v", err)
				}
				if err := os.WriteFile(path, []byte(*tc.global), 0o600); err != nil {
					t.Fatalf("write global policy: %v", err)
				}
			}
			if tc.policy != nil {
				path, _, err := policyPath(home, project)
				if err != nil {
					t.Fatalf("policyPath: %v", err)
				}
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatalf("create config: %v", err)
				}
				if err := os.WriteFile(path, []byte(*tc.policy), 0o600); err != nil {
					t.Fatalf("write policy: %v", err)
				}
			}
			got, err := loadStandingPolicy(home, project, tc.appendText, tc.headless)
			if err != nil {
				t.Fatalf("loadStandingPolicy: %v", err)
			}
			if text := got.workerHost; text != tc.wantHost {
				t.Errorf("host instructions = %q, want %q", text, tc.wantHost)
			}
			if text := got.String(); text != tc.want {
				t.Errorf("instructions = %q, want %q", text, tc.want)
			}
		})
	}
}

func TestStandingPolicyReadError(t *testing.T) {
	for _, scope := range []string{"Global", "Project"} {
		t.Run(scope, func(t *testing.T) {
			home, project := t.TempDir(), t.TempDir()
			path, _, err := policyPath(home, project)
			if err != nil {
				t.Fatalf("policyPath: %v", err)
			}
			if scope == "Global" {
				path = filepath.Join(home, ".config", "yah", "system.md")
			}
			if err := os.MkdirAll(path, 0o700); err != nil {
				t.Fatalf("create unreadable policy: %v", err)
			}
			got, err := loadStandingPolicy(home, project, "CLI", false)
			var pathErr *os.PathError
			if !errors.As(err, &pathErr) {
				t.Fatalf("load policy error = %v, want *os.PathError", err)
			}
			if pathErr.Path != path || len(got.fragments) != 0 || got.workerHost != "" {
				t.Errorf("load policy = %v, path %q, want empty and path %q", got, pathErr.Path, path)
			}
		})
	}
}

func TestStandingPolicyTemplateError(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	path := filepath.Join(home, ".config", "yah", "system.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("<!-- yah:template -->\npartial {{.Tools}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := loadStandingPolicy(home, project, "CLI", false)
	var execErr template.ExecError
	if !errors.As(err, &execErr) {
		t.Fatalf("loadStandingPolicy error = %v, want template.ExecError", err)
	}
	if execErr.Name != path || len(got.fragments) != 0 || got.workerHost != "" {
		t.Errorf("loadStandingPolicy = %v, source %q, want empty and source %q", got, execErr.Name, path)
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
	one, _, err := policyPath(home, first)
	if err != nil {
		t.Fatalf("first policy path: %v", err)
	}
	want := filepath.Join(home, ".config", "yah", strings.ReplaceAll(first, string(filepath.Separator), "-"), "system.md")
	if one != want {
		t.Errorf("policy path = %q, want %q", one, want)
	}
	got, _, err := policyPath(home, alias)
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
	got, _, err = policyPath(home, subdir)
	if err != nil {
		t.Fatalf("subdirectory policy path: %v", err)
	}
	if got != one {
		t.Errorf("subdirectory policy path = %q, want %q", got, one)
	}
}

func TestEditPolicy(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "Missing"
		if existing {
			name = "Existing"
		}
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name    string
				editor  string
				args    []string
				failure error
				remove  bool
			}{
				{
					name:   "Success",
					editor: "editor --wait",
					args:   []string{"editor", "--wait"},
				},
				{name: "Default", args: []string{"vi"}},
				{
					name:   "Whitespace",
					editor: " \t",
					args:   []string{"vi"},
				},
				{
					name:    "Cancel",
					editor:  "vi",
					args:    []string{"vi"},
					failure: &exec.ExitError{},
				},
				{
					name:    "ReadFailure",
					editor:  "vi",
					args:    []string{"vi"},
					failure: os.ErrNotExist,
					remove:  true,
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					home, project := t.TempDir(), t.TempDir()
					path, _, err := policyPath(home, project)
					if err != nil {
						t.Fatalf("policyPath: %v", err)
					}
					initial := ""
					var original os.FileInfo
					if existing {
						initial = "# Existing policy\n{{literal}}\n"
						if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
							t.Fatalf("create config: %v", err)
						}
						if err := os.WriteFile(path, []byte(initial), 0o600); err != nil {
							t.Fatalf("write policy: %v", err)
						}
						original, err = os.Stat(path)
						if err != nil {
							t.Fatalf("stat original policy: %v", err)
						}
					}
					var buffer string
					calls := 0
					edited := "# Edited policy\n\n{{literal}}\n"
					run := func(cmd *exec.Cmd) error {
						calls++
						if len(cmd.Args) != len(tc.args)+1 {
							t.Fatalf("editor args = %q, want %d arguments", cmd.Args, len(tc.args)+1)
						}
						buffer = cmd.Args[len(cmd.Args)-1]
						if got := cmd.Args[:len(cmd.Args)-1]; !reflect.DeepEqual(got, tc.args) {
							t.Errorf("editor args = %q, want %q", got, tc.args)
						}
						if filepath.Dir(buffer) != filepath.Clean(os.TempDir()) || buffer == path {
							t.Errorf("buffer = %q, want temporary file in %q", buffer, os.TempDir())
						}
						if cmd.Stdin != os.Stdin || cmd.Stdout != os.Stdout || cmd.Stderr != os.Stderr {
							t.Errorf("editor streams = %v, %v, %v, want terminal streams", cmd.Stdin, cmd.Stdout, cmd.Stderr)
						}
						body, err := os.ReadFile(buffer)
						if err != nil {
							t.Fatalf("read editor buffer: %v", err)
						}
						if string(body) != initial {
							t.Errorf("initial buffer = %q, want %q", body, initial)
						}
						if !existing {
							if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
								t.Errorf("config before save = %v, want %v", err, os.ErrNotExist)
							}
						}
						if tc.remove {
							return os.Remove(buffer)
						}
						if err := os.WriteFile(buffer, []byte(edited), 0o600); err != nil {
							t.Fatalf("edit buffer: %v", err)
						}
						return tc.failure
					}
					if err := editPolicy(t.Context(), path, tc.editor, run); !errors.Is(err, tc.failure) {
						t.Errorf("edit error = %v, want %v", err, tc.failure)
					}
					if calls != 1 {
						t.Errorf("editor calls = %d, want 1", calls)
					}
					if _, err := os.Stat(buffer); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("buffer after edit = %v, want %v", err, os.ErrNotExist)
					}
					if tc.failure != nil && !existing {
						if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
							t.Errorf("config after failed edit = %v, want %v", err, os.ErrNotExist)
						}
						return
					}
					want := edited
					if tc.failure != nil {
						want = initial
					}
					body, err := os.ReadFile(path)
					if err != nil {
						t.Fatalf("read saved policy: %v", err)
					}
					if string(body) != want {
						t.Errorf("saved policy = %q, want %q", body, want)
					}
					info, err := os.Stat(path)
					if err != nil {
						t.Fatalf("stat saved policy: %v", err)
					}
					if got, want := info.Mode().Perm(), os.FileMode(0o600); got != want {
						t.Errorf("policy permissions = %o, want %o", got, want)
					}
					if existing {
						if got, want := os.SameFile(original, info), tc.failure != nil; got != want {
							t.Errorf("same policy file = %v, want %v", got, want)
						}
					}
					entries, err := os.ReadDir(filepath.Dir(path))
					if err != nil {
						t.Fatalf("read policy directory: %v", err)
					}
					if len(entries) != 1 {
						t.Errorf("policy directory entries = %v, want only system.md", entries)
					}
				})
			}
		})
	}
}

func TestEditPolicyReplaceFailure(t *testing.T) {
	home, project := t.TempDir(), t.TempDir()
	path, _, err := policyPath(home, project)
	if err != nil {
		t.Fatalf("policyPath: %v", err)
	}
	var buffer string
	run := func(cmd *exec.Cmd) error {
		buffer = cmd.Args[len(cmd.Args)-1]
		if err := os.WriteFile(buffer, []byte("# Edited policy\n"), 0o600); err != nil {
			t.Fatalf("edit buffer: %v", err)
		}
		return os.MkdirAll(path, 0o700)
	}
	if err := editPolicy(t.Context(), path, "vi", run); !errors.Is(err, store.ErrReplace) {
		t.Errorf("edit error = %v, want %v", err, store.ErrReplace)
	}
	if _, err := os.Stat(buffer); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("buffer after failed save = %v, want %v", err, os.ErrNotExist)
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatalf("read policy directory: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("policy directory entries = %v, want only system.md", entries)
	}
	if got, want := entries[0].Name(), "system.md"; got != want {
		t.Errorf("remaining entry = %q, want %q", got, want)
	}
	if got := entries[0].IsDir(); !got {
		t.Errorf("destination is directory = %v, want true", got)
	}
}
