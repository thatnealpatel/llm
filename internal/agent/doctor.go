package agent

import (
	"context"
	_ "embed"
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
)

var (
	errDoctorResponse = errors.New("agent: invalid doctor response")
	rewindCommand     = regexp.MustCompile(`(?i)/(r|re|rew|rewi|rewin|rewind)( |$)`)

	//go:embed templates/doctor_system_prompt.md
	doctorSystemPrompt string
)

// Doctor suggests a rewind point without changing the session.
func (a *Agent) Doctor(ctx context.Context) (string, error) {
	select {
	case <-ctx.Done():
		return "", context.Cause(ctx)
	case <-a.done:
		return "", ErrClosed
	default:
	}
	journal, ok := a.persister.(*store.Journal)
	if !ok {
		return "", errors.New("agent: doctor requires a main journal")
	}
	replay, err := journal.Replay()
	if err != nil {
		return "", err
	}
	evidence, cuts := doctorEvidence(replay)
	if len(cuts) == 0 {
		if len(replay.RewindCuts) > 1 {
			return "Recent history is too large for /doctor to evaluate a complete rewind point.", nil
		}
		return "No rewind recommended. No earlier complete point in the available history.", nil
	}
	if a.models == nil {
		return "", ErrModelsUnavailable
	}
	model, err := a.models.Lookup(llm.ORDeepSeekV41Flash.ModelID)
	if err != nil {
		return "", err
	}
	userPrompt, err := commandPrompt("doctor_user_prompt")
	if err != nil {
		return "", err
	}
	settings := inferenceSettings(model, doctorSystemPrompt)
	provider, err := buildProvider(settings, a.session, a.cacheDispatch, a.responsesConversationID, a.httpClient, a.ignoredProviders)
	if err != nil {
		return "", err
	}
	input := turnInput{
		model:    settings.Model,
		provider: provider,
	}
	response, err := a.completeInvocation(ctx, input, &llm.Request{
		SystemPrompt:    settings.SystemPrompt,
		Messages:        []llm.Message{llm.UserMessage(strings.TrimSpace(userPrompt) + "\n\n" + evidence)},
		MaxTokens:       8192,
		ReasoningEffort: settings.Effort,
		ThinkingBudget:  settings.ThinkingBudget,
	}, nil)
	if err != nil {
		return "", err
	}
	return doctorAnswer(response, cuts)
}

const doctorEvidenceBytes = 192 << 10

// Walk back by complete cuts so the budget never separates a
// call from its results or a compaction from its summary.
func doctorEvidence(replay *store.Replay) (string, []uint64) {
	cuts := replay.RewindTargets()
	records, messages := replay.Records, replay.Messages
	if len(cuts) == 0 {
		return "", nil
	}
	var lines []string
	envelope := func(targets []uint64, journal string) string {
		return llm.YahHarness(fmt.Sprintf("Eligible targets: %v", targets)) + "\n\n" + llm.YahExternal("session journal", "\n"+journal)
	}
	remaining := doctorEvidenceBytes - len(envelope(nil, ""))
	first := len(cuts)
	for i, seq := range slices.Backward(cuts) {
		start := len(lines)
		remaining -= len(fmt.Sprint(seq)) + 1
		for len(records) != 0 && records[len(records)-1].Seq >= seq {
			r := records[len(records)-1]
			records = records[:len(records)-1]
			var message llm.Message
			if n := len(messages); n > 0 && messages[n-1].Seq == r.Seq {
				message = messages[n-1].Message
				messages = messages[:n-1]
			}
			line := fmt.Sprintf("%d %s\n", r.Seq, doctorEvent(r, message))
			// Count escaped bytes without wrapping
			// each record in the final prompt.
			if strings.ContainsAny(line, "<&") {
				remaining -= len(llm.YahExternal("", line)) - len(llm.YahExternal("", ""))
			} else {
				remaining -= len(line)
			}
			if remaining < 0 {
				break
			}
			lines = append(lines, line)
		}
		if remaining < 0 {
			lines = lines[:start]
			break
		}
		first = i
	}
	slices.Reverse(lines)
	targets := cuts[first:]
	return envelope(targets, strings.Join(lines, "")), targets
}

func doctorEvent(r store.Record, message llm.Message) string {
	switch r.Type {
	case store.RecordMessage:
		var b strings.Builder
		fmt.Fprintf(&b, "%s %q", r.Role, doctorExcerpt(message.Text))
		if message.IsError {
			b.WriteString(" (error)")
		}
		for _, call := range message.ToolCalls {
			fmt.Fprintf(&b, " %q %q", doctorExcerpt(call.Name), doctorExcerpt(string(call.Input)))
		}
		return b.String()
	case store.RecordDiagnostic:
		switch r.Name {
		case "notice":
			var notice struct {
				Kind string `json:"kind"`
				Text string `json:"text"`
			}
			if json.Unmarshal(r.Data, &notice) == nil {
				return fmt.Sprintf("notice %s %q", notice.Kind, doctorExcerpt(notice.Text))
			}
		case completionAnomalyDiagnostic:
			var d completionAnomaly
			if json.Unmarshal(r.Data, &d) == nil {
				text := fmt.Sprintf("%s reason=%s stop=%s partial=%t recovery=%t", r.Name, d.Reason, d.StopReason, d.Partial, d.Recovery)
				if d.Error != nil {
					text += " error=" + string(d.Error.Identity)
				}
				return text
			}
		}
		return "diagnostic " + doctorExcerpt(r.Name)
	case store.RecordRewind:
		return fmt.Sprintf("rewound; last entry kept: %d", r.RewindThrough)
	case store.RecordRuntime:
		if r.Announcement != "" {
			return fmt.Sprintf("%s %q", r.Type, doctorExcerpt(r.Announcement))
		}
		return "runtime " + r.Runtime.String()
	case store.RecordCompactionStart:
		return fmt.Sprintf("compacting through %d", r.CompactThroughSeq)
	}
	return string(r.Type)
}

func doctorExcerpt(text string) string {
	const limit = 1024
	if len(text) <= limit {
		return text
	}
	end := limit
	for !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end] + "…"
}

func doctorAnswer(response *llm.Response, cuts []uint64) (string, error) {
	if !validPlainResponse(response) || response.StopReason != llm.StopEndTurn {
		return "", errDoctorResponse
	}
	if p := response.Provenance; p != nil && (p.Refusal != "" || p.Error != nil) {
		return "", errDoctorResponse
	}
	var answer struct {
		Before *uint64 `json:"before"`
		Why    string  `json:"why"`
	}
	if err := json.Unmarshal([]byte(response.Text), &answer, json.RejectUnknownMembers(true)); err != nil || answer.Before == nil {
		return "", errDoctorResponse
	}
	why := strings.Join(strings.Fields(security.SanitizeOutput(answer.Why)), " ")
	if why == "" || rewindCommand.MatchString(why) {
		return "", errDoctorResponse
	}
	before := *answer.Before
	if before == 0 {
		return "No rewind recommended. " + why, nil
	}
	if _, ok := slices.BinarySearch(cuts, before); !ok {
		return "", errDoctorResponse
	}
	return fmt.Sprintf("/rewind %d\n\n%s\n\nFiles, commands, and other external effects are not undone.", before, why), nil
}
