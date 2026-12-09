package cortex

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSystemProfiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	check := func(want ...string) {
		t.Helper()
		got, err := SystemProfiles()
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("SystemProfiles() = %q, %v; want %q", got, err, want)
		}
	}
	check("default", "socratic", "dogfood")
	dir := filepath.Join(home, ".config", "yah", "sys")
	if err := os.MkdirAll(filepath.Join(dir, "directory.md"), 0700); err != nil {
		t.Fatal(err)
	}
	const body = "\n{{.Tools}}\n  text\n\n"
	for _, name := range []string{"two words.md", "default.md", "ignore.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check("default", "socratic", "dogfood", "default.md", "two words.md")
	got, err := readSystemProfile("two words.md", false)
	if err != nil || got != body {
		t.Fatalf("readSystemProfile = %q, %v; want literal file", got, err)
	}
	for _, name := range []string{"../sys/default.md", "directory.md", "ignore.txt", "missing.md"} {
		if _, err := readSystemProfile(name, false); err == nil {
			t.Errorf("readSystemProfile(%q) succeeded", name)
		}
	}
	const (
		marker       = "<!-- yah:template -->"
		bodyTemplate = marker + "\r\n\n  {{.Headless}}\n"
	)
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{
			name: "Template",
			body: bodyTemplate,
			want: "\n  true\n",
		},
		{
			name: "MarkerOnSecondLine",
			body: "\n" + marker + "\n{{.Tools}}",
			want: "\n" + marker + "\n{{.Tools}}",
		},
		{
			name: "MarkerWithTrailingSpace",
			body: marker + " \n{{.Tools}}",
			want: marker + " \n{{.Tools}}",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(dir, "default.md"), []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			got, err := readSystemProfile("default.md", true)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("profile = %q, want %q", got, tc.want)
			}
		})
	}

	path := filepath.Join(dir, "broken.md")
	if err := os.WriteFile(path, []byte(marker+"\n{{"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err = readSystemProfile("broken.md", false)
	if err == nil {
		t.Fatalf("readSystemProfile(%q) succeeded, want a parse error", path)
	}
	location, found := strings.CutPrefix(err.Error(), "template: "+path+":")
	if !found {
		t.Fatalf("profile parse diagnostic = %v, want source %q", err, path)
	}
	line, _, _ := strings.Cut(location, ":")
	if want := "2"; line != want {
		t.Errorf("profile parse diagnostic line = %q, want %q", line, want)
	}
}
