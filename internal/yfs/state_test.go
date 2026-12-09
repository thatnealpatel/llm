package yfs

import (
	"path/filepath"
	"testing"

	"patel.codes/llm/internal/yfspath"
)

func TestForgetManagedRecords(t *testing.T) {
	home := t.TempDir()
	d, err := openDisk(home)
	if err != nil {
		t.Fatalf("open disk: %v", err)
	}
	defer d.close()
	policyName := yfspath.PolicyFile(filepath.Join(home, "a", "project"))
	keep := []string{"a/project-other/file", "a/local", policyName}
	drop := []string{"a/project", "a/project/file", "a/project/deep/file"}
	r := Replica{
		disk:     d,
		state:    state{Files: make(map[string]record)},
		cache:    make(map[string]cached),
		reported: make(map[string]bool),
	}
	for _, name := range append(keep, drop...) {
		r.state.Files[name] = record{Fingerprint: fingerprint{Hash: "old"}}
		r.cache[name] = cached{}
		r.reported[name] = true
	}
	p := policy{Projects: map[string]string{"a/project": "remote"}}
	if err := r.forgetManaged(p); err != nil {
		t.Fatalf("forget managed records: %v", err)
	}
	var saved state
	if err := d.load(&saved); err != nil {
		t.Fatalf("load state: %v", err)
	}
	for _, name := range drop {
		if r.reported[name] {
			t.Errorf("managed reported entry %q retained", name)
		}
		if _, ok := r.cache[name]; ok {
			t.Errorf("managed cache entry %q retained", name)
		}
		if _, ok := saved.Files[name]; ok {
			t.Errorf("managed durable entry %q retained", name)
		}
	}
	for _, name := range keep {
		if !r.reported[name] {
			t.Errorf("unmanaged reported entry %q lost", name)
		}
		if _, ok := r.cache[name]; !ok {
			t.Errorf("unmanaged cache entry %q lost", name)
		}
		if _, ok := saved.Files[name]; !ok {
			t.Errorf("unmanaged durable entry %q lost", name)
		}
	}
}
