package supermarket

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/yfspath"
)

var (
	errYFSMapping  = errors.New("malformed YFS Gerrit mapping")
	errYFSMapScope = errors.New("checkout path must be under a published YFS root")
)

// yfsPolicy is immutable after publication.
type yfsPolicy struct {
	managed   map[string]string
	mapFile   string
	directory string
}

func loadYFSPolicy(home string) (*yfsPolicy, error) {
	base := filepath.Join(home, ".yfs")
	p := &yfsPolicy{
		directory: base,
		mapFile:   filepath.Join(base, "gerrit"),
	}
	mapping, err := os.ReadFile(p.mapFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	p.managed, err = parseYFSMap(string(mapping))
	if err != nil {
		return nil, err
	}
	return p, nil
}

func parseYFSMap(mapping string) (map[string]string, error) {
	managed := make(map[string]string)
	if mapping != "" {
		for line := range strings.SplitSeq(strings.TrimSuffix(mapping, "\n"), "\n") {
			if err := addYFSMapping(managed, line, false); err != nil {
				return nil, err
			}
		}
	}
	return managed, nil
}

func addYFSMapping(managed map[string]string, line string, withinRoots bool) error {
	name, project, ok := strings.Cut(line, "\t")
	if !ok || !yfspath.Valid(name) || !yfspath.Project(project) {
		return errYFSMapping
	}
	if withinRoots && !yfspath.Allows(nil, name, true) {
		return errYFSMapScope
	}
	if _, ok := managed[name]; ok {
		return fmt.Errorf("%w: duplicate YFS mapping for %q", errYFSConflict, name)
	}
	if yfspath.Allows(nil, name, false) {
		for other := range managed {
			if strings.HasPrefix(other, name+"/") || strings.HasPrefix(name, other+"/") {
				return fmt.Errorf("%w: overlapping YFS mappings %q and %q", errYFSConflict, name, other)
			}
		}
	}
	managed[name] = project
	return nil
}

func (a *yfsAuthority) appendMapping(line string) error {
	// Serialize the durable append and
	// policy swap with replica write
	// acceptance.
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.policy.Load()
	mapping, err := os.ReadFile(p.mapFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	managed, err := parseYFSMap(string(mapping))
	if err != nil {
		return err
	}
	if err := addYFSMapping(managed, line, true); err != nil {
		return err
	}
	if len(mapping) > 0 && mapping[len(mapping)-1] != '\n' {
		mapping = append(mapping, '\n')
	}
	mapping = append(append(mapping, line...), '\n')
	if err := store.WriteFile(p.mapFile, mapping); err != nil {
		return err
	}
	next := *p
	next.managed = managed
	a.policy.Store(&next)
	ctx := context.Background()
	for name := range managed {
		if _, alreadyMapped := p.managed[name]; alreadyMapped {
			continue
		}
		if err := a.dropMapping(ctx, name); err != nil {
			return err
		}
	}
	return nil
}

func (a *yfsAuthority) removeMapping(name string) (string, error) {
	if !yfspath.Valid(name) {
		return "", errYFSMapping
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.policy.Load()
	mapping, err := os.ReadFile(p.mapFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	managed, err := parseYFSMap(string(mapping))
	if err != nil {
		return "", err
	}
	project, ok := managed[name]
	if !ok {
		return "", fmt.Errorf("%w: no exact YFS mapping for %q", errYFSConflict, name)
	}
	var kept strings.Builder
	for line := range strings.SplitSeq(strings.TrimSuffix(string(mapping), "\n"), "\n") {
		key, _, _ := strings.Cut(line, "\t")
		if key != name {
			kept.WriteString(line)
			kept.WriteByte('\n')
		}
	}
	if err := store.WriteFile(p.mapFile, []byte(kept.String())); err != nil {
		return "", err
	}
	delete(managed, name)
	next := *p
	next.managed = managed
	a.policy.Store(&next)
	for added := range managed {
		if _, existed := p.managed[added]; !existed {
			if err := a.dropMapping(context.Background(), added); err != nil {
				return "", err
			}
		}
	}
	return project, nil
}

func (p *yfsPolicy) allows(name string, write bool) bool {
	return yfspath.Allows(p.managed, name, write) || yfspath.AllowsPolicy(name)
}

// projects reports only the Gerrit mappings in scope.
func (p *yfsPolicy) projects() map[string]string {
	m := make(map[string]string)
	for name, project := range p.managed {
		if yfspath.Allows(p.managed, name, false) {
			m[name] = project
		}
	}
	return m
}
