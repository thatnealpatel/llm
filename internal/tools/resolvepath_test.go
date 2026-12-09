package tools

import (
	"errors"
	"path/filepath"
	"testing"
)

func TestResolvePath(t *testing.T) {
	want, err := filepath.Abs("sub/f.txt")
	if err != nil {
		t.Fatalf("filepath.Abs: %v", err)
	}
	for _, test := range []struct{ name, path, want string }{
		{"Absolute", "/etc/hosts", "/etc/hosts"},
		{"Relative", "sub/f.txt", want},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := resolvePathFrom("", test.path)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != test.want {
				t.Errorf("got %q, want %q", got, test.want)
			}
		})
	}
}

func TestResolvePathTildeUserUnsupported(t *testing.T) {
	_, err := resolvePathFrom("", "~other/f.txt")
	if err == nil {
		t.Fatalf("got nil, want error for ~user form")
	}
	if !errors.Is(err, errTildeUser) {
		t.Errorf("got %v, want %v", err, errTildeUser)
	}
}

func TestResolvePathHomeUnavailable(t *testing.T) {
	// os.UserHomeDir consults $HOME on
	// unix; clearing it forces a lookup
	// failure so we can assert the error
	// hints at the tilde.
	t.Setenv("HOME", "")
	_, err := resolvePathFrom("", "~/f.txt")
	if err == nil {
		t.Fatalf("got nil, want error when home dir is unavailable")
	}
	if !errors.Is(err, errTildeUnavailable) {
		t.Errorf("got %v, want %v", err, errTildeUnavailable)
	}
}
