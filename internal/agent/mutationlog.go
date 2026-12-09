package agent

import (
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
)

const mutationLogFile = "mutations.jsonl"

type mutationRecord struct {
	Time          time.Time `json:"time"`
	Tool          string    `json:"tool"`
	Model         string    `json:"model"`
	Backend       string    `json:"backend"`
	Effort        string    `json:"effort"`
	CompletionSeq int       `json:"completion_seq"`
	ToolCallSeq   int       `json:"tool_call_seq"`
	Format        string    `json:"format"`
	EditCount     int       `json:"edit_count"`
	SourceBytes   int       `json:"source_bytes"`
	ReplBytes     int       `json:"repl_bytes"`
	Success       bool      `json:"success"`
	FailReason    string    `json:"fail_reason,omitempty"`
	EpisodeID     string    `json:"episode_id,omitempty"`
	FirstAttempt  bool      `json:"first_attempt,omitzero"`
}

type mutationEpisode struct {
	id string
}

// mutationEpisodeTracker manages
// per-path recovery episodes within a
// single agent loop.
type mutationEpisodeTracker struct {
	episodes map[string]*mutationEpisode // keyed by canonical path
	next     int
}

func newMutationEpisodeTracker() *mutationEpisodeTracker {
	return &mutationEpisodeTracker{episodes: make(map[string]*mutationEpisode)}
}

func (t *mutationEpisodeTracker) record(canonicalPath string, success bool) (episodeID string, firstAttempt bool) {
	ep, open := t.episodes[canonicalPath]
	if !open {
		t.next++
		ep = &mutationEpisode{id: fmt.Sprintf("ep-%d", t.next)}
		t.episodes[canonicalPath] = ep
		if success {
			firstAttempt = true
			delete(t.episodes, canonicalPath)
			return ep.id, firstAttempt
		}
		return ep.id, false
	}
	id := ep.id
	if success {
		delete(t.episodes, canonicalPath)
	}
	return id, false
}

func logMutationFailure(rec mutationRecord) {
	if rec.Success {
		return
	}
	slog.Debug("agent: mutation failed",
		"tool", rec.Tool,
		"fail_reason", rec.FailReason,
		"episode_id", rec.EpisodeID,
		"completion_seq", rec.CompletionSeq,
		"tool_call_seq", rec.ToolCallSeq)
}

func appendMutationLog(rec mutationRecord) error {
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal mutation record: %w", err)
	}
	path := filepath.Join(security.SessionOutDir, mutationLogFile)
	if err := store.AppendFile(path, append(line, '\n')); err != nil {
		return fmt.Errorf("append mutation record: %w", err)
	}
	return nil
}
