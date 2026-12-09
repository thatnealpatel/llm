package tools

import (
	"path/filepath"
	"testing"
)

func TestResolvePathTilde(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	t.Run("TildeSlash", func(t *testing.T) {
		got, err := resolvePathFrom("", "~/sub/f.txt")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if want := filepath.Join(home, "sub/f.txt"); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("BareTilde", func(t *testing.T) {
		got, err := resolvePathFrom("", "~")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != home {
			t.Errorf("got %q, want %q", got, home)
		}
	})
}
