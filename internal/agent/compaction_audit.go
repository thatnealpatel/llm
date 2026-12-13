package agent

import (
	"context"
	_ "embed"
	"encoding/json/jsontext"
	"encoding/json/v2"

	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/store"
)

//go:embed templates/compaction_audit_system_prompt.md
var compactionAuditSystemPrompt string

type compactionAuditInput struct {
	JournalPath       string           `json:"journal_path"`
	StartSeq          uint64           `json:"compaction_start_seq"`
	EndSeq            uint64           `json:"compaction_end_seq"`
	CompactThroughSeq uint64           `json:"compact_through_seq"`
	Seed              continuationSeed `json:"continuation_seed"`
}

type compactionAuditEvidence struct {
	compactionAuditInput
	Source   []jsontext.Value `json:"source_history"`
	Retained []jsontext.Value `json:"retained_evidence"`
}

func (a *Agent) startCompactionAudit(ctx context.Context, result compactionResult) {
	if a.id != "" || result.response.Outcome != ContextOutcomeCommitted || result.audit == nil || result.audit.JournalPath == "" {
		return
	}
	reader, ok := a.persister.(nudgeRecordReader)
	if !ok {
		return
	}
	input := *result.audit
	facts := a.nudgeFacts(a.contextFill, "compaction-contradiction")
	a.nudgeWorkers++
	go func() {
		finding := a.evaluateCompactionAudit(ctx, reader, input, facts)
		if finding == nil {
			a.inbox <- nudgeEvaluationFinished{}
			return
		}
		a.inbox <- wakingNudgeEvaluated{result: finding}
	}()
}

func (a *Agent) evaluateCompactionAudit(ctx context.Context, reader nudgeRecordReader, input compactionAuditInput, facts store.NudgeFacts) *nudgeResult {
	records, err := reader.Records()
	if err != nil || ctx.Err() != nil {
		return nil
	}
	var (
		evidence         = compactionAuditEvidence{compactionAuditInput: input}
		source, retained []store.Record
		from             uint64
		foundEnd         bool
	)
	for _, record := range records {
		if record.Seq > input.EndSeq {
			break
		}
		if from == 0 {
			from = record.Seq
		}
		if record.Seq == input.EndSeq && record.Type == store.RecordCompactionEnd {
			foundEnd = true
			retained = retained[:len(retained)-record.CompactionMessages]
		}
		if record.Seq <= input.CompactThroughSeq {
			source = append(source, record)
		} else if record.Type != store.RecordCompactionStart && record.Type != store.RecordCompactionEnd {
			retained = append(retained, record)
		}
	}
	if !foundEnd || len(source) == 0 {
		return nil
	}
	evidence.Source = nudgeWindow(source)
	evidence.Retained = nudgeWindow(retained)
	encoded, err := json.Marshal(evidence)
	if err != nil {
		return nil
	}
	payload := string(encoded)
	if cortex.EstimateTokens(payload) > nudgeWindowTokenLimit {
		return nil
	}
	return a.evaluateNudge(ctx, "compaction-contradiction", facts, from, input.EndSeq, payload, compactionAuditSystemPrompt)
}
