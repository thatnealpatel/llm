package codex

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"patel.codes/llm/internal/llm"
)

var (
	errStreamTruncated  = fmt.Errorf("codex: stream ended before a terminal event: %w", llm.ErrIncompleteStream)
	errDegenerateStream = errors.New("codex: unfinished function call exceeded argument delta limit")
)

const (
	maxFunctionCallArgumentDeltas = 10_000
	maxOtherEventTypes            = 16
)

// Responses SSE event discriminators.
// Only events the reference CLI acts
// on are named; everything else is
// skip-tolerated. The backend is unstable
// and undocumented, so an unknown event
// must not break a complete turn.
const (
	eventCreated    = "response.created"
	eventInProgress = "response.in_progress"
	eventCompleted  = "response.completed"
	eventIncomplete = "response.incomplete"
	eventFailed     = "response.failed"

	eventOutputItemAdded            = "response.output_item.added"
	eventOutputItemDone             = "response.output_item.done"
	eventOutputTextDelta            = "response.output_text.delta"
	eventFunctionCallArgumentsDelta = "response.function_call_arguments.delta"

	eventReasoningSummaryPartAdded = "response.reasoning_summary_part.added"
	eventReasoningSummaryTextDelta = "response.reasoning_summary_text.delta"
	eventReasoningTextDelta        = "response.reasoning_text.delta"
)

type streamMetadata struct {
	Bytes              int64
	EventCount         int
	EventCounts        streamEventCounts
	FirstEventElapsed  time.Duration
	FirstOutputElapsed time.Duration
	Elapsed            time.Duration
	TerminalEvent      string
	OtherEvents        []string
}

type streamEventCounts struct {
	Created                    int
	InProgress                 int
	Completed                  int
	Incomplete                 int
	Failed                     int
	OutputItemAdded            int
	OutputItemDone             int
	OutputTextDelta            int
	FunctionCallArgumentsDelta int
	ReasoningSummaryPartAdded  int
	ReasoningSummaryTextDelta  int
	ReasoningTextDelta         int
	Other                      int
}

func (c *streamEventCounts) add(event string) bool {
	switch event {
	case eventCreated:
		c.Created++
	case eventInProgress:
		c.InProgress++
	case eventCompleted:
		c.Completed++
	case eventIncomplete:
		c.Incomplete++
	case eventFailed:
		c.Failed++
	case eventOutputItemAdded:
		c.OutputItemAdded++
	case eventOutputItemDone:
		c.OutputItemDone++
	case eventOutputTextDelta:
		c.OutputTextDelta++
	case eventFunctionCallArgumentsDelta:
		c.FunctionCallArgumentsDelta++
	case eventReasoningSummaryPartAdded:
		c.ReasoningSummaryPartAdded++
	case eventReasoningSummaryTextDelta:
		c.ReasoningSummaryTextDelta++
	case eventReasoningTextDelta:
		c.ReasoningTextDelta++
	default:
		c.Other++
		return false
	}
	return true
}

type countingReader struct {
	reader io.Reader
	bytes  int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.bytes += int64(n)
	return n, err
}

type StreamError struct {
	Code     string
	Message  string
	PlanType string
	ResetsAt int64
	Fields   []string
}

func (e *StreamError) Error() string {
	var b strings.Builder
	b.WriteString("codex: ")
	if e.Code != "" {
		fmt.Fprintf(&b, "%s: ", e.Code)
	}
	if e.Message != "" {
		b.WriteString(e.Message)
	} else {
		b.WriteString("stream failed")
	}
	if e.PlanType != "" {
		fmt.Fprintf(&b, " (plan %s)", e.PlanType)
	}
	if e.ResetsAt != 0 {
		fmt.Fprintf(&b, " (resets_at %d)", e.ResetsAt)
	}
	return b.String()
}

// IsCyberPolicy reports an exact typed
// Codex cybersecurity policy rejection.
func IsCyberPolicy(err error) bool {
	var policy *StreamError
	return errors.As(err, &policy) && policy.Code == "cyber_policy"
}

func (e *StreamError) Unwrap() error {
	if e.Code == "context_length_exceeded" {
		return llm.ErrContextCapacity
	}
	return nil
}

func parseStreamSince(ctx context.Context, r io.Reader, cb llm.StreamCallback, started time.Time) (output, error) {
	counted := &countingReader{reader: r}
	acc := &streamAccumulator{}
	done, err := llm.ReadSSE(ctx, counted, 0, func(event string, payload []byte) (bool, error) {
		if event == "" {
			var err error
			event, err = payloadType(payload)
			if err != nil {
				return false, fmt.Errorf("codex: decode SSE event: %w", err)
			}
		}
		acc.observe(event, time.Since(started))
		return acc.handle(event, payload, cb)
	})
	if err == nil && !done {
		err = errStreamTruncated
	}
	return acc.finish(counted.bytes, started), err
}

type streamAccumulator struct {
	out            output
	reasoning      strings.Builder
	argumentDeltas map[int]int
}

func (a *streamAccumulator) finish(bytes int64, started time.Time) output {
	a.out.Stream.Bytes = bytes
	a.out.Stream.Elapsed = time.Since(started)
	slices.SortStableFunc(a.out.Items, func(a, b outputItem) int { return cmp.Compare(a.Index, b.Index) })
	return a.out
}

func (a *streamAccumulator) observe(event string, elapsed time.Duration) {
	if a.out.Stream.EventCount == 0 {
		a.out.Stream.FirstEventElapsed = elapsed
	}
	if a.out.Stream.FirstOutputElapsed == 0 && strings.HasPrefix(event, "response.output_") {
		a.out.Stream.FirstOutputElapsed = elapsed
	}
	a.out.Stream.EventCount++
	if !a.out.Stream.EventCounts.add(event) {
		other := &a.out.Stream.OtherEvents
		if len(*other) < maxOtherEventTypes && !slices.Contains(*other, event) {
			*other = append(*other, event)
		}
	}
	switch event {
	case eventCompleted, eventIncomplete, eventFailed:
		a.out.Stream.TerminalEvent = event
	}
}

func (a *streamAccumulator) handle(event string, payload []byte, cb llm.StreamCallback) (bool, error) {
	switch event {
	case eventCompleted, eventIncomplete:
		return true, a.complete(event, payload)
	case eventFailed:
		return false, newStreamError(payload)
	case eventOutputItemDone:
		return false, a.outputItemDone(payload)
	case eventFunctionCallArgumentsDelta:
		return false, a.functionCallArgumentsDelta(payload)
	case eventOutputTextDelta:
		return false, a.textDelta(payload, cb)
	case eventReasoningSummaryTextDelta, eventReasoningTextDelta:
		return false, a.reasoningDelta(payload)
	case eventReasoningSummaryPartAdded:
		a.reasoningPartBreak()
		return false, nil
	case eventCreated:
		a.created(payload)
		return false, nil
	default:
		// response.in_progress,
		// .output_item.added,
		// .metadata, and the advisory
		// .custom_tool_call_input.delta are
		// skip-tolerated, as is any unknown
		// event. A bare error-shaped payload
		// without the response.failed wrapper
		// still terminates: the backend
		// sometimes signals failure that way.
		if isErrorPayload(payload) {
			a.out.Stream.TerminalEvent = event
			return false, newStreamError(payload)
		}
		return false, nil
	}
}

func (a *streamAccumulator) complete(event string, payload []byte) error {
	metadata, err := DecodeUsage(payload)
	if err != nil {
		return fmt.Errorf("codex: parse %s: %w", event, err)
	}
	a.out.Usage = usageFromMetadata(metadata.Usage)
	a.out.GenerationID = cmp.Or(metadata.ProviderGenerationID, a.out.GenerationID)
	a.out.Status = metadata.FinishReason
	a.out.ServiceTier = metadata.ServiceTier
	if a.out.Status == "" {
		a.out.Status = statusFromEvent(event)
	}
	a.out.Reasoning = a.reasoning.String()
	return nil
}

func (a *streamAccumulator) created(payload []byte) {
	if metadata, err := DecodeUsage(payload); err == nil {
		a.out.GenerationID = metadata.ProviderGenerationID
	}
}

// outputItemDone is the authoritative source for function-call
// items, which arrive only here, never as deltas; message text
// comes from the item rather than re-accumulated deltas.
func (a *streamAccumulator) outputItemDone(payload []byte) error {
	var env struct {
		Index int            `json:"output_index"`
		Item  jsontext.Value `json:"item"`
	}
	if err := json.Unmarshal(payload, &env); err != nil {
		return fmt.Errorf("codex: parse output_item.done: %w", err)
	}
	var it struct {
		Type      string        `json:"type"`
		ID        string        `json:"id"`
		CallID    string        `json:"call_id"`
		Name      string        `json:"name"`
		Arguments string        `json:"arguments"`
		Encrypted string        `json:"encrypted_content"`
		Summary   []contentPart `json:"summary"`
		Content   []contentPart `json:"content"`
	}
	if err := json.Unmarshal(env.Item, &it); err != nil {
		return fmt.Errorf("codex: parse output item: %w", err)
	}
	a.out.Items = append(a.out.Items, outputItem{
		Raw: env.Item, Index: env.Index, Type: it.Type, ID: it.ID,
		Text: joinText(it.Content), CallID: it.CallID, Name: it.Name,
		Arguments: it.Arguments, Encrypted: it.Encrypted, Summary: it.Summary,
	})
	delete(a.argumentDeltas, env.Index)
	return nil
}

func (a *streamAccumulator) functionCallArgumentsDelta(payload []byte) error {
	var env struct {
		Index int `json:"output_index"`
	}
	if err := json.Unmarshal(payload, &env); err != nil {
		return fmt.Errorf("codex: parse function_call_arguments.delta: %w", err)
	}
	if a.argumentDeltas == nil {
		a.argumentDeltas = make(map[int]int)
	}
	a.argumentDeltas[env.Index]++
	if a.argumentDeltas[env.Index] > maxFunctionCallArgumentDeltas {
		return fmt.Errorf("%w: output_index %d, limit %d", errDegenerateStream, env.Index, maxFunctionCallArgumentDeltas)
	}
	return nil
}

func (a *streamAccumulator) textDelta(payload []byte, cb llm.StreamCallback) error {
	var env struct {
		Delta string `json:"delta"`
	}
	if err := json.Unmarshal(payload, &env); err != nil {
		return fmt.Errorf("codex: parse output_text.delta: %w", err)
	}
	if env.Delta != "" && cb != nil {
		cb(env.Delta)
	}
	return nil
}

func (a *streamAccumulator) reasoningDelta(payload []byte) error {
	var env struct {
		Delta string `json:"delta"`
	}
	if err := json.Unmarshal(payload, &env); err != nil {
		return fmt.Errorf("codex: parse reasoning delta: %w", err)
	}
	a.reasoning.WriteString(env.Delta)
	return nil
}

func (a *streamAccumulator) reasoningPartBreak() {
	if a.reasoning.Len() > 0 {
		a.reasoning.WriteString("\n\n")
	}
}

type errPayload struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	PlanType string `json:"plan_type"`
	ResetsAt int64  `json:"resets_at"`
}

func newStreamError(payload []byte) error {
	var env struct {
		Error    *errPayload `json:"error"`
		Response struct {
			Error *errPayload `json:"error"`
		} `json:"response"`
	}
	if err := json.Unmarshal(payload, &env); err != nil {
		return fmt.Errorf("codex: parse error frame: %w", err)
	}
	ep := env.Error
	if ep == nil {
		ep = env.Response.Error
	}
	if ep == nil {
		return &StreamError{Message: "stream failed without an error payload"}
	}
	return &StreamError{
		Code:     ep.Code,
		Message:  ep.Message,
		PlanType: ep.PlanType,
		ResetsAt: ep.ResetsAt,
		Fields:   errorFields(payload),
	}
}

func errorObject(payload []byte) jsontext.Value {
	var env struct {
		Error    jsontext.Value `json:"error"`
		Response struct {
			Error jsontext.Value `json:"error"`
		} `json:"response"`
	}
	if json.Unmarshal(payload, &env) != nil {
		return nil
	}
	if nonNullJSON(env.Error) {
		return env.Error
	}
	if nonNullJSON(env.Response.Error) {
		return env.Response.Error
	}
	return nil
}

func errorFields(payload []byte) []string {
	var fields map[string]jsontext.Value
	if object := errorObject(payload); object == nil || json.Unmarshal(object, &fields) != nil {
		return nil
	}
	return slices.Sorted(maps.Keys(fields))
}

func isErrorPayload(payload []byte) bool {
	return errorObject(payload) != nil
}

func nonNullJSON(raw jsontext.Value) bool {
	return len(raw) > 0 && string(raw) != "null"
}

func payloadType(payload []byte) (string, error) {
	var env struct {
		Type string `json:"type"`
	}
	err := json.Unmarshal(payload, &env)
	return env.Type, err
}

func statusFromEvent(event string) string {
	if event == eventIncomplete {
		return "incomplete"
	}
	return "completed"
}

func joinText(parts []contentPart) string {
	var b strings.Builder
	for _, p := range parts {
		if p.Type == typeOutputText {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}
