// Package library resolves shipped Markdown directories and their curator-owned replacements.
package library

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// Catalog holds one choice per purpose
// for the lifetime of the harness.
type Catalog struct {
	dir      string
	validate func(string, string) error
	shipped  map[string]choice
	selected map[string]choice
}

type choice struct {
	path string
	text string
}

// New starts with the shipped Markdown. The directory paths mirror the
// checkout.
func New(pkg, dir string, files fs.FS, validate func(string, string) error) *Catalog {
	shipped, err := fs.Sub(files, dir)
	if err != nil {
		panic(err)
	}
	c := &Catalog{dir: pkg + "/" + dir, validate: validate}
	c.shipped, err = c.scan("embedded:"+c.dir, shipped)
	if err != nil {
		panic(err)
	}
	c.UseBuiltins()
	return c
}

// Load reads an entire replacement at
// startup, before any concurrent use.
func (c *Catalog) Load(home string) error {
	path := filepath.Join(home, "y/lib", c.dir)
	selected, err := c.scan(path, os.DirFS(path))
	if errors.Is(err, fs.ErrNotExist) {
		c.UseBuiltins()
		return nil
	}
	if err != nil {
		return fmt.Errorf("load %s: %w", path, err)
	}
	c.selected = selected
	return nil
}

func (c *Catalog) UseBuiltins() { c.selected = c.shipped }

var arm = regexp.MustCompile(`^exp-arm-[A-Za-z]{7}$`)

func (c *Catalog) scan(dir string, files fs.FS) (map[string]choice, error) {
	entries, err := fs.ReadDir(files, ".")
	if err != nil {
		return nil, err
	}
	groups := make(map[string][]string)
	for _, entry := range entries {
		base, ok := strings.CutSuffix(entry.Name(), ".md")
		if !ok || !entry.Type().IsRegular() {
			continue
		}
		name, suffix, variant := strings.Cut(base, "--")
		if strings.TrimSpace(name) == "" || variant && suffix != "control" && !arm.MatchString(suffix) {
			slog.Warn("ignoring malformed library filename", "dir", dir, "file", entry.Name())
			continue
		}
		groups[name] = append(groups[name], entry.Name())
	}
	selected := make(map[string]choice)
nextGroup:
	for name, candidates := range groups {
		plain := slices.Contains(candidates, name+".md")
		control := slices.Contains(candidates, name+"--control.md")
		if plain && len(candidates) != 1 || !plain && !control {
			slog.Warn("ignoring invalid library experiment", "dir", dir, "name", name)
			continue
		}
		var valid []choice
		for _, file := range candidates {
			data, err := fs.ReadFile(files, file)
			text := string(data)
			if err == nil && (!utf8.ValidString(text) || strings.TrimSpace(text) == "") {
				err = errors.New("blank or invalid UTF-8")
			}
			if err == nil && c.validate != nil {
				err = c.validate(name, text)
			}
			if err != nil {
				slog.Warn("ignoring invalid library group", "dir", dir, "file", file, "error", err)
				continue nextGroup
			}
			valid = append(valid, choice{path: filepath.Join(dir, file), text: text})
		}
		selected[name] = valid[rand.IntN(len(valid))]
	}
	return selected, nil
}

func (c *Catalog) Names() []string { return slices.Sorted(maps.Keys(c.selected)) }

// Lookup logs only choices used to construct a prompt,
// not those merely listed.
func (c *Catalog) Lookup(name string) (string, bool) {
	selected, ok := c.selected[name]
	if ok {
		slog.Info("selected library prompt", "path", selected.path, "sha256", fmt.Sprintf("%x", sha256.Sum256([]byte(selected.text))))
	}
	return selected.text, ok
}
