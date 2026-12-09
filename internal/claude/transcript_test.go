package claude

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestTranscriptProjectKey(t *testing.T) {
	for _, tt := range []struct{ name, workspace, want string }{
		{"Workspace", "/home/dev/.yah/jj/00000000-0000-0000-0000-000000000000/workspaces/dispatch-test", "-home-dev--yah-jj-00000000-0000-0000-0000-000000000000-workspaces-dispatch-test"},
		{"Punctuation", "/tmp/a.b_c:d é😀", "-tmp-a-b-c-d----"},
		{"Limit", "/" + strings.Repeat("a", 199), "-" + strings.Repeat("a", 199)},
		{"Long", "/" + strings.Repeat("a", 200), "-" + strings.Repeat("a", 199) + "-b6ymvl"},
		{"LongUnicode", "/" + strings.Repeat("😀", 101), strings.Repeat("-", 200) + "-csymf6"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := transcriptProjectKey(tt.workspace); got != tt.want {
				t.Errorf("project key = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestTranscriptPath(t *testing.T) {
	const session = "c95c4325-9774-4a62-88eb-8dae8e900961"
	workspace := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CODE_PROJECT_DIR_NAME", "")
	for _, tt := range []struct {
		name, config, override, key string
		unset                       bool
	}{
		{name: "Home", unset: true},
		{name: "AbsoluteConfig", config: filepath.Join(home, "custom")},
		{name: "RelativeConfig", config: "custom"},
		{name: "EmptyConfig"},
		{name: "NormalizedConfig", config: filepath.Join(home, "cafe\u0301")},
		{
			name:     "ProjectOverride",
			config:   home,
			override: "native-project",
			key:      "native-project",
		},
		{
			name:     "IgnoredOverride",
			unset:    true,
			override: "native-project",
		},
		{
			name:     "InvalidOverride",
			config:   home,
			override: "../escape",
		},
		{
			name:     "ReservedOverride",
			config:   home,
			override: "CON",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CLAUDE_CONFIG_DIR", tt.config)
			if tt.unset {
				if err := os.Unsetenv("CLAUDE_CONFIG_DIR"); err != nil {
					t.Fatalf("unset config: %v", err)
				}
			}
			t.Setenv("CLAUDE_CODE_PROJECT_DIR_NAME", tt.override)
			config := tt.config
			if tt.unset {
				config = filepath.Join(home, ".claude")
			}
			if tt.name == "NormalizedConfig" {
				config = filepath.Join(home, "café")
			}
			if !filepath.IsAbs(config) {
				config = filepath.Join(workspace, config)
			}
			key := tt.key
			if key == "" {
				key = transcriptProjectKey(workspace)
			}
			if got, want := transcriptPath(session, workspace), filepath.Join(config, "projects", key, session+".jsonl"); got != want {
				t.Errorf("transcript path = %q, want %q", got, want)
			}
		})
	}
}

func TestArchiveSession(t *testing.T) {
	for _, sidecarOnly := range []bool{false, true} {
		name := "TranscriptAndSidecars"
		if sidecarOnly {
			name = "SidecarsWithoutFinalEnvelope"
		}
		t.Run(name, func(t *testing.T) {
			project := t.TempDir()
			const session = "01953ee0-8b8a-77de-9419-f32ead4603c1"
			artifacts := []string{filepath.Join(session, "tool-results", "result.txt"), filepath.Join(session, "subagents", "agent-abc.jsonl")}
			if !sidecarOnly {
				artifacts = append(artifacts, session+".jsonl")
			}
			for _, name := range append(append([]string{}, artifacts...), "other.jsonl", filepath.Join("memory", "MEMORY.md")) {
				path := filepath.Join(project, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatalf("create native directory: %v", err)
				}
				if err := os.WriteFile(path, []byte(name), 0o644); err != nil {
					t.Fatalf("write native artifact: %v", err)
				}
			}
			destination := filepath.Join(t.TempDir(), "claude", session)
			if err := archiveSession(filepath.Join(project, session+".jsonl"), destination); err != nil {
				t.Fatalf("archive session: %v", err)
			}
			var copied []string
			if err := filepath.WalkDir(destination, func(path string, entry os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				info, err := entry.Info()
				if err != nil {
					return err
				}
				wantMode := os.FileMode(0o600)
				if entry.IsDir() {
					wantMode = 0o700
				}
				if got := info.Mode().Perm(); got != wantMode {
					t.Errorf("%s permissions = %o, want %o", path, got, wantMode)
				}
				if !entry.IsDir() {
					relative, err := filepath.Rel(destination, path)
					if err != nil {
						return err
					}
					copied = append(copied, relative)
				}
				return nil
			}); err != nil {
				t.Fatalf("inspect archive: %v", err)
			}
			slices.Sort(copied)
			slices.Sort(artifacts)
			if !slices.Equal(copied, artifacts) {
				t.Errorf("archived artifacts = %q, want %q", copied, artifacts)
			}
			for _, name := range artifacts {
				for _, root := range []string{project, destination} {
					got, err := os.ReadFile(filepath.Join(root, name))
					if err != nil {
						t.Fatalf("read artifact: %v", err)
					}
					if string(got) != name {
						t.Errorf("%s content = %q, want %q", root, got, name)
					}
				}
			}
		})
	}
}

func TestArchiveSessionFailure(t *testing.T) {
	for _, name := range []string{"Missing", "UnsupportedSidecar"} {
		t.Run(name, func(t *testing.T) {
			project := t.TempDir()
			transcript := filepath.Join(project, "session.jsonl")
			if name == "UnsupportedSidecar" {
				if err := os.WriteFile(transcript, []byte("native"), 0o600); err != nil {
					t.Fatalf("write transcript: %v", err)
				}
				if err := os.Symlink(t.TempDir(), filepath.Join(project, "session")); err != nil {
					t.Fatalf("create unsupported sidecar: %v", err)
				}
			}
			parent := t.TempDir()
			err := archiveSession(transcript, filepath.Join(parent, "archive"))
			if err == nil {
				t.Fatal("archive error = nil, want failure")
			}
			if name == "Missing" && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("missing artifacts error = %v, want %v", err, os.ErrNotExist)
			}
			entries, err := os.ReadDir(parent)
			if err != nil {
				t.Fatalf("read archive parent: %v", err)
			}
			if got := len(entries); got != 0 {
				t.Errorf("published or temporary directories = %d, want 0", got)
			}
		})
	}
}

func TestResumeArgument(t *testing.T) {
	config := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	t.Setenv("CLAUDE_CODE_PROJECT_DIR_NAME", "native-project")
	const session = "01953ee0-8b8a-77de-9419-f32ead4603c1"
	workspace := t.TempDir()
	archive := filepath.Join(t.TempDir(), session)
	project := filepath.Join(config, "projects", "native-project")
	if got := ResumeArgument(session, archive, workspace); got != "" {
		t.Errorf("unrecorded resume = %q, want none", got)
	}
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(project, session+".jsonl"), "cached")
	if got, want := ResumeArgument(session, archive, workspace), session; got != want {
		t.Errorf("cached resume = %q, want %q", got, want)
	}
	write(filepath.Join(archive, session+".jsonl"), "archived")
	if got, want := ResumeArgument(session, archive, workspace), filepath.Join(archive, session+".jsonl"); got != want {
		t.Errorf("archived resume = %q, want %q", got, want)
	}
}

func TestRestoreSidecars(t *testing.T) {
	config := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	t.Setenv("CLAUDE_CODE_PROJECT_DIR_NAME", "native-project")
	const session = "01953ee0-8b8a-77de-9419-f32ead4603c1"
	workspace := t.TempDir()
	archive := filepath.Join(t.TempDir(), session)
	if err := RestoreSidecars(session, archive, workspace); err != nil {
		t.Fatalf("restore without sidecars: %v", err)
	}
	result := filepath.Join(session, "tool-results", "result.txt")
	if err := os.MkdirAll(filepath.Dir(filepath.Join(archive, result)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(archive, result), []byte("archived"), 0o600); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(config, "projects", "native-project")
	if err := RestoreSidecars(session, archive, workspace); err != nil {
		t.Fatalf("restore sidecars: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(project, result)); err != nil || string(got) != "archived" {
		t.Errorf("restored sidecar = (%q, %v), want %q", got, err, "archived")
	}
	missing := filepath.Join(session, "tool-results", "missing.txt")
	if err := os.WriteFile(filepath.Join(archive, missing), []byte("archived"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, result), []byte("cached"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RestoreSidecars(session, archive, workspace); err != nil {
		t.Fatalf("restore into existing directory: %v", err)
	}
	for name, want := range map[string]string{result: "cached", missing: "archived"} {
		if got, err := os.ReadFile(filepath.Join(project, name)); err != nil || string(got) != want {
			t.Errorf("%s = (%q, %v), want %q", name, got, err, want)
		}
	}
	if _, err := os.Lstat(filepath.Join(project, session+".jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("restored transcript stat = %v, want %v", err, os.ErrNotExist)
	}
}
