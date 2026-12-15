package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// PublishFork copies the main and dispatch journals while the caller holds the
// quiescent main owner. The copy ends with runtime and its announcement.
func (j *Journal) PublishFork(runtime *Runtime, announcement string) (_ string, err error) {
	if j.scope != ScopeMain {
		return "", invalidf("fork requires main journal")
	}
	main, err := parseJournal(j.path, ScopeMain, j.id, j.id)
	if err != nil {
		return "", err
	}
	through := uint64(len(main.records))
	if !slices.Contains(main.boundaries, through) {
		return "", ErrBoundary
	}
	captured := Record{
		Seq:          through + 1,
		Type:         RecordRuntime,
		Runtime:      runtime,
		Announcement: announcement,
	}
	if err := validateRecord(captured, ScopeMain); err != nil {
		return "", err
	}
	sourceDir := filepath.Dir(j.path)
	agents, err := os.ReadDir(filepath.Join(sourceDir, agentsDir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	dispatches := make(map[string]parsedJournal)
	for _, entry := range agents {
		if !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		if !entry.Type().IsRegular() {
			return "", invalidf("agent journal is not a regular file")
		}
		id := strings.TrimSuffix(entry.Name(), ".jsonl")
		p, err := parseJournal(filepath.Join(sourceDir, agentsDir, entry.Name()), ScopeDispatch, id, j.id)
		if err != nil {
			return "", err
		}
		dispatches[id] = p
	}
	id := newSessionID()
	staging, err := os.MkdirTemp(j.store.root, ".fork-")
	if err != nil {
		return "", err
	}
	committed := false
	defer func() {
		if committed {
			return
		}
		err = errors.Join(err, os.RemoveAll(staging))
	}()
	main.header.Session = id
	main.header.Origin = &Origin{
		Session: j.id,
		Through: through,
		Cause:   CauseFork,
	}
	main.records = append(main.records, captured)
	if err := writeForkJournal(filepath.Join(staging, mainFile), main, ScopeMain, id, id); err != nil {
		return "", err
	}
	for dispatch, p := range dispatches {
		for i := range p.records {
			r := &p.records[i]
			if r.DispatchBaseline == nil {
				continue
			}
			r.DispatchBaseline.Session = id
		}
		if err := writeForkJournal(filepath.Join(staging, agentsDir, dispatch+".jsonl"), p, ScopeDispatch, dispatch, id); err != nil {
			return "", err
		}
		if err := createLockFile(dispatchLockPath(j.store.root, filepath.Base(staging), dispatch)); err != nil {
			return "", err
		}
	}
	if len(dispatches) > 0 {
		if err := syncDir(filepath.Join(staging, agentsDir)); err != nil {
			return "", err
		}
	}
	if err := syncDir(staging); err != nil {
		return "", err
	}
	if err := os.Rename(staging, filepath.Join(j.store.root, id)); err != nil {
		return "", fmt.Errorf("%w: %w", ErrPublished, err)
	}
	committed = true
	if err := syncDir(j.store.root); err != nil {
		return id, fmt.Errorf("%w: fork %s published but directory sync failed: %w", ErrPublished, id, err)
	}
	return id, nil
}

func writeForkJournal(path string, p parsedJournal, scope JournalScope, owner, session string) error {
	data, err := encodeHeader(p.header)
	if err != nil {
		return err
	}
	for _, r := range p.records {
		if r.DispatchBaseline == nil && r.Raw != nil {
			data = append(data, r.Raw...)
			continue
		}
		line, err := encodeRecord(r)
		if err != nil {
			return err
		}
		data = append(data, line...)
	}
	if _, err := parseJournalBytes(data, scope, owner, session); err != nil {
		return err
	}
	return createJournalFile(path, data)
}
