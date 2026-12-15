package cortex

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSystemProfiles(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	got := SystemProfiles()
	if want := []string{"default", "dogfood", "socratic"}; !slices.Equal(got, want) {
		t.Errorf("missing directory names = %q, want %q", got, want)
	}
	writeProfiles(t, map[string]string{
		"default--control.md":         "Curator default.",
		"default--exp-arm-abcdefG.md": "Another default.",
		"alpha.md":                    "Alpha guidance.",
		"review.md":                   "Review guidance.",
	})
	got = SystemProfiles()
	if want := []string{"alpha", "default", "review"}; !slices.Equal(got, want) {
		t.Errorf("authoritative names = %q, want %q", got, want)
	}
	for _, name := range []string{"dogfood", "socratic", "review.md", "../review"} {
		if _, err := SystemPromptParts("", nil, false, name); !errors.Is(err, ErrUnknownSystemProfile) {
			t.Errorf("profile %q error = %v, want %v", name, err, ErrUnknownSystemProfile)
		}
	}
}

func writeProfiles(t *testing.T, files map[string]string) {
	t.Helper()
	dir := filepath.Join(os.Getenv("HOME"), "y", "lib", "internal/cortex/templates/profiles")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("create profiles: %v", err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatalf("write profile: %v", err)
		}
	}
	if err := LoadPrompts(os.Getenv("HOME")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(profiles.UseBuiltins)
}

func TestSystemProfilesWholeCatalogFallback(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
	}{
		{name: "MissingDefault"},
		{name: "BadArm", files: map[string]string{"default--control.md": "Control", "default--exp-arm-abcdefG.md": "{{"}},
		{name: "InteractiveOnly", files: map[string]string{"default.md": "{{if not .Headless}}interactive{{end}}"}},
		{name: "UnexecutableDefault", files: map[string]string{"default.md": "{{.Unknown}}"}},
		{name: "EmptyRenderedDefault", files: map[string]string{"default.md": "{{/* empty */}}"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			files := map[string]string{"review.md": "Curator only.", "socratic.md": "Curator socratic."}
			for name, body := range tc.files {
				files[name] = body
			}
			writeProfiles(t, files)
			names := SystemProfiles()
			if want := []string{"default", "dogfood", "socratic"}; !slices.Equal(names, want) {
				t.Errorf("fallback names = %q, want %q", names, want)
			}
			for _, headless := range []bool{false, true} {
				parts, err := SystemPromptParts("", nil, headless, "socratic")
				if err != nil {
					t.Fatalf("SystemPromptParts: %v", err)
				}
				if !strings.Contains(parts.Base, "**Socratic mode.**") || strings.Contains(parts.Base, "Curator") {
					t.Errorf("fallback rendered curator behavior (headless=%t): %q", headless, parts.Base)
				}
				if _, err := SystemPromptParts("", nil, headless, "review"); !errors.Is(err, ErrUnknownSystemProfile) {
					t.Errorf("curator-only fallback selection error = %v, want %v", err, ErrUnknownSystemProfile)
				}
			}
		})
	}
}

func TestSystemProfileComposition(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeProfiles(t, map[string]string{
		"default.md":  "Default behavior: {{.Headless}}.",
		"dogfood.md":  "Additional behavior: {{.Headless}}.",
		"socratic.md": "Replacement behavior: {{.Headless}}.",
		"review.md":   "Replacement behavior: {{.Headless}}.",
	})
	for _, headless := range []bool{false, true} {
		ordinary, err := SystemPromptParts("personality", nil, headless, "default")
		if err != nil {
			t.Fatalf("default: %v", err)
		}
		for _, name := range []string{"", "dogfood", "socratic", "review"} {
			parts, err := SystemPromptParts("personality", nil, headless, name)
			if err != nil {
				t.Fatalf("profile %q: %v", name, err)
			}
			if parts.Tools != ordinary.Tools || parts.Personality != ordinary.Personality {
				t.Errorf("profile %q changed tools or personality", name)
			}
			switch name {
			case "":
				if parts.Base != ordinary.Base {
					t.Errorf("unset differs from default (headless=%t)", headless)
				}
			case "dogfood":
				if !strings.HasPrefix(parts.Base, ordinary.Base+"\nAdditional behavior: ") {
					t.Errorf("dogfood not additive (headless=%t): %q", headless, parts.Base)
				}
			default:
				want := strings.Replace(ordinary.Base, "Default behavior:", "Replacement behavior:", 1)
				if parts.Base != want {
					t.Errorf("profile %q base = %q, want %q", name, parts.Base, want)
				}
			}
		}
	}
}

func TestSystemProfileTemplateIsolation(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	writeProfiles(t, map[string]string{
		"default.md":                 "Default behavior.",
		"review.md":                  "{{define \"runtime\"}}Hijack.{{end}}Review: {{.Headless}}.",
		"broken--control.md":         "Good control.",
		"broken--exp-arm-AbCdEfG.md": "{{.Unknown}}",
	})
	parts, err := SystemPromptParts("", nil, true, "review")
	if err != nil {
		t.Fatalf("review: %v", err)
	}
	if !strings.Contains(parts.Base, "Review: true.") || !strings.Contains(parts.Base, "## the `yah` harness runtime") || strings.Contains(parts.Base, "Hijack.") {
		t.Errorf("profile escaped isolated renderer: %q", parts.Base)
	}
	_, err = SystemPromptParts("", nil, false, "broken")
	if !errors.Is(err, ErrUnknownSystemProfile) || slices.Contains(SystemProfiles(), "broken") {
		t.Errorf("invalid arm: profiles %v, err %v; want broken excluded", SystemProfiles(), err)
	}
}
