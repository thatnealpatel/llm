package store

import (
	"fmt"
	"slices"

	"patel.codes/llm/internal/llm"
)

func validateCompactionEnd(r Record) error {
	if r.Curator == nil || r.Curator.SystemPrompt == "" {
		return invalidf("compaction curator system prompt is empty")
	}
	if err := r.Curator.Validate(); err != nil {
		return invalidf("compaction curator: %v", err)
	}
	if r.CompactionMessages < 1 {
		return invalidf("compaction end has no messages")
	}
	return nil
}

type ContextProjection struct {
	JournalPath string
	StartSeq    uint64
	EndSeq      uint64
	Suffix      []MessageRecord
}

type JournalHead struct {
	NextSeq uint64
}

type ContextSnapshot struct {
	StartSeq           uint64
	Projection         ContextProjection
	CompactionOverride *int // nil means no explicit override
}

// Returns the suffix records after the one at cutSeq.
func retainedSuffix(suffix []MessageRecord, cutSeq uint64) ([]MessageRecord, bool) {
	i := slices.IndexFunc(suffix, func(m MessageRecord) bool { return m.Seq == cutSeq })
	return suffix[i+1:], i >= 0
}

// Rejects a retained suffix that starts inside an
// assistant/tool-result unit.
func validateSpliceBoundary(retained []MessageRecord) error {
	if len(retained) > 0 && retained[0].Role == llm.RoleTool {
		return fmt.Errorf("%w: compaction splice splits assistant/tool unit", ErrUnit)
	}
	return nil
}
