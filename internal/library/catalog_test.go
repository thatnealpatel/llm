package library

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/fstest"

	"patel.codes/llm/internal/security"
)

func TestDirectoryReplacement(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	const dir = "internal/cortex/templates/profiles"
	shipped := fstest.MapFS{"templates/profiles/default.md": {Data: []byte("shipped")}}
	c := New("internal/cortex", "templates/profiles", shipped, nil)
	load := func() {
		t.Helper()
		if err := c.Load(home); err != nil {
			t.Fatal(err)
		}
	}
	load()
	if got, ok := c.Lookup("default"); !ok || got != "shipped" {
		t.Fatalf("missing directory: got %q, want shipped", got)
	}
	path := filepath.Join(home, "y/lib", dir)
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	load()
	if names := c.Names(); len(names) != 0 {
		t.Errorf("empty directory: got %v, want no names", names)
	}
	if err := os.WriteFile(filepath.Join(path, "review.md"), []byte("review"), 0600); err != nil {
		t.Fatal(err)
	}
	load()
	if got := c.Names(); !slices.Equal(got, []string{"review"}) {
		t.Errorf("replacement: got %v, want only review", got)
	}
	if _, ok := c.Lookup("default"); ok {
		t.Error("missing file inherited the shipped baseline")
	}
}

func TestExperimentGroups(t *testing.T) {
	arm := "default--exp-arm-" + security.NewLowEntropyID() + ".md"
	files := fstest.MapFS{}
	for _, name := range []string{"default--control.md", arm, "solo--control.md", "plain.md", "conflict.md", "conflict--control.md", "mixed.md", "mixed--exp-arm-AbCdEfG.md", "orphan--exp-arm-AbCdEfG.md", "bad--exp-arm-1234567.md", "blank--control.md", "nested.md/file.md", "notes.txt"} {
		files[name] = &fstest.MapFile{Data: []byte(name)}
	}
	files["blank--exp-arm-AbCdEfG.md"] = &fstest.MapFile{Data: []byte("  ")}
	c := new(Catalog)
	var err error
	c.selected, err = c.scan("test", files)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := c.Names(), []string{"default", "plain", "solo"}; !slices.Equal(got, want) {
		t.Errorf("names = %v, want %v", got, want)
	}
	first, _ := c.Lookup("default")
	if first != "default--control.md" && first != arm {
		t.Errorf("choice = %q, want control or arm", first)
	}
	clear(files)
	if got, _ := c.Lookup("default"); got != first {
		t.Errorf("choice after removal = %q, want %q", got, first)
	}
}
