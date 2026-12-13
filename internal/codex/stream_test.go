package codex

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/llm"
)

// frame renders one SSE event/data frame,
// blank-line terminated, mirroring the
// two-line frames the Codex backend
// emits.
func frame(event, data string) string {
	return fmt.Sprintf("event: %s\ndata: %s\n\n", event, data)
}

// collect parses the joined frames, capturing forwarded text deltas
// so both the returned turn and the live stream can be asserted.
func collect(t *testing.T, frames []string) (output, string, error) {
	t.Helper()
	var seen strings.Builder
	cb := func(delta string) { seen.WriteString(delta) }
	var (
		out output
		err error
	)
	synctest.Test(t, func(t *testing.T) {
		out, err = parseStreamSince(t.Context(), strings.NewReader(strings.Join(frames, "")), cb, time.Now())
	})
	return out, seen.String(), err
}

func TestParseStreamLifecycle(t *testing.T) {
	frames := []string{
		frame(eventCreated, `{"response":{"id":"resp_1"}}`),
		frame(eventReasoningSummaryTextDelta, `{"delta":"weighing options"}`),
		frame(eventOutputTextDelta, `{"delta":"Hel"}`),
		frame(eventOutputTextDelta, `{"delta":"lo"}`),
		frame(eventOutputItemDone, `{"item":{"type":"message","content":[{"type":"output_text","text":"Hello"}]}}`),
		frame(eventCompleted, `{"response":{"status":"completed","service_tier":"fast","usage":{"input_tokens":10,"output_tokens":5,"input_tokens_details":{"cached_tokens":2},"output_tokens_details":{"reasoning_tokens":3}}}}`),
	}
	out, streamed, err := collect(t, frames)
	if err != nil {
		t.Fatalf("parseStream: %v", err)
	}
	if got, want := out.Status, "completed"; got != want {
		t.Errorf("status: got %q, want %q", got, want)
	}
	if got, want := out.GenerationID, "resp_1"; got != want {
		t.Errorf("generation id: got %q, want %q", got, want)
	}
	if got, want := streamed, "Hello"; got != want {
		t.Errorf("streamed deltas: got %q, want %q", got, want)
	}
	if got, want := out.Reasoning, "weighing options"; got != want {
		t.Errorf("reasoning: got %q, want %q", got, want)
	}
	if got, want := len(out.Items), 1; got != want {
		t.Fatalf("items: got %d, want %d", got, want)
	}
	if got, want := out.Items[0].Text, "Hello"; got != want {
		t.Errorf("message text: got %q, want %q", got, want)
	}

	resp, err := buildResponse(out)
	if err != nil {
		t.Fatalf("buildResponse: %v", err)
	}
	if got, want := resp.Text, "Hello"; got != want {
		t.Errorf("resp text: got %q, want %q", got, want)
	}
	if got, want := resp.Reasoning, "weighing options"; got != want {
		t.Errorf("resp reasoning: got %q, want %q", got, want)
	}
	if gotIn, gotCache, gotReason := resp.Usage.In, resp.Usage.CacheRead, resp.Usage.ReasoningTokens; gotIn != 10 || gotCache != 2 || gotReason != 3 {
		t.Errorf("usage: got in=%d cache=%d reason=%d, want in=10 cache=2 reason=3", gotIn, gotCache, gotReason)
	}
	if got, want := resp.ServiceTier, "fast"; got != want {
		t.Errorf("resp service tier: got %q, want %q", got, want)
	}
	if got, want := resp.StopReason, llm.StopEndTurn; got != want {
		t.Errorf("stop reason: got %v, want %v", got, want)
	}
}

func TestParseStreamRejectsMalformedUnnamedEvent(t *testing.T) {
	out, _, err := collect(t, []string{
		"data: {\"type\":\"future.event\"} {}\n\n",
		frame(eventCompleted, `{"response":{"status":"completed"}}`),
	})
	if err == nil || errors.Is(err, llm.ErrIncompleteStream) {
		t.Errorf("stream error = %v, want malformed-document error", err)
	}
	if got := out.Stream.TerminalEvent; got != "" {
		t.Errorf("terminal event = %q, want empty", got)
	}
}

func TestParseStreamArgumentDeltaLimit(t *testing.T) {
	delta0 := frame(eventFunctionCallArgumentsDelta, `{"output_index":0,"delta":"x"}`)
	delta1 := frame(eventFunctionCallArgumentsDelta, `{"output_index":1,"delta":"x"}`)
	done0 := frame(eventOutputItemDone, `{"output_index":0,"item":{"type":"function_call","call_id":"call0","name":"read","arguments":"{}"}}`)
	done1 := frame(eventOutputItemDone, `{"output_index":1,"item":{"type":"function_call","call_id":"call1","name":"read","arguments":"{}"}}`)
	terminal := frame(eventCompleted, `{"response":{"status":"completed"}}`)
	for _, tt := range []struct {
		name    string
		frames  []string
		wantErr error
		items   int
		deltas  int
	}{
		{
			name:   "AtLimit",
			frames: []string{strings.Repeat(delta0, maxFunctionCallArgumentDeltas), done0, terminal},
			items:  1, deltas: maxFunctionCallArgumentDeltas,
		},
		{
			name:    "OverLimitBeforeCompletion",
			frames:  []string{strings.Repeat(delta0, maxFunctionCallArgumentDeltas+1), done0, terminal},
			wantErr: errDegenerateStream, deltas: maxFunctionCallArgumentDeltas + 1,
		},
		{
			name:   "CompletedCallsExceedTotalLimit",
			frames: []string{strings.Repeat(delta0, maxFunctionCallArgumentDeltas-1), done0, strings.Repeat(delta1, maxFunctionCallArgumentDeltas-1), done1, terminal},
			items:  2, deltas: 2 * (maxFunctionCallArgumentDeltas - 1),
		},
		{
			name:    "InterleavedUnrelatedCompletion",
			frames:  []string{strings.Repeat(delta0, maxFunctionCallArgumentDeltas-1), delta1, delta0, done1, delta0, done0, terminal},
			wantErr: errDegenerateStream, items: 1, deltas: maxFunctionCallArgumentDeltas + 2,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, _, err := collect(t, tt.frames)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("parseStream: got %v, want %v", err, tt.wantErr)
			}
			if errors.Is(err, llm.ErrIncompleteStream) {
				t.Errorf("parseStream: got %v, want non-retryable error", err)
			}
			if got, want := len(out.Items), tt.items; got != want {
				t.Errorf("items: got %d, want %d", got, want)
			}
			if got, want := out.Stream.EventCounts.FunctionCallArgumentsDelta, tt.deltas; got != want {
				t.Errorf("argument deltas: got %d, want %d", got, want)
			}
			wantTerminal := eventCompleted
			if tt.wantErr != nil {
				wantTerminal = ""
			}
			if got, want := out.Stream.TerminalEvent, wantTerminal; got != want {
				t.Errorf("terminal event: got %q, want %q", got, want)
			}
		})
	}
}

func TestParseStreamToolCall(t *testing.T) {
	frames := []string{
		frame(eventOutputTextDelta, `{"delta":"reading"}`),
		frame(eventOutputItemDone, `{"item":{"type":"message","content":[{"type":"output_text","text":"reading it"}]}}`),
		frame(eventOutputItemDone, `{"item":{"type":"function_call","id":"fc_1","call_id":"call_1","name":"read","arguments":"{\"path\":\"a\"}"}}`),
		frame(eventCompleted, `{"response":{"status":"completed"}}`),
	}
	out, _, err := collect(t, frames)
	if err != nil {
		t.Fatalf("parseStream: %v", err)
	}
	if got, want := len(out.Items), 2; got != want {
		t.Fatalf("items: got %d, want %d", got, want)
	}
	call := out.Items[1]
	if call.Type != typeFunctionCall || call.CallID != "call_1" || call.Name != "read" {
		t.Fatalf("function call item: got %+v, want function_call/call_1/read", call)
	}
	if got, want := call.Arguments, `{"path":"a"}`; got != want {
		t.Errorf("arguments: got %q, want %q", got, want)
	}

	resp, err := buildResponse(out)
	if err != nil {
		t.Fatalf("buildResponse: %v", err)
	}
	if got, want := len(resp.ToolCalls), 1; got != want {
		t.Fatalf("tool calls: got %d, want %d", got, want)
	}
	if got, want := resp.ToolCalls[0].ID, "call_1"; got != want {
		t.Errorf("tool call id: got %q, want %q", got, want)
	}
	if got, want := resp.StopReason, llm.StopToolUse; got != want {
		t.Errorf("stop reason: got %v, want %v", got, want)
	}
}

func TestParseStreamReasoningParts(t *testing.T) {
	// Two summary parts must be separated
	// by a paragraph break so they do not
	// run together in the assembled trace.
	frames := []string{
		frame(eventReasoningSummaryPartAdded, `{"summary_index":0}`),
		frame(eventReasoningSummaryTextDelta, `{"delta":"first"}`),
		frame(eventReasoningSummaryPartAdded, `{"summary_index":1}`),
		frame(eventReasoningSummaryTextDelta, `{"delta":"second"}`),
		frame(eventReasoningTextDelta, `{"delta":" tail"}`),
		frame(eventCompleted, `{"response":{"status":"completed"}}`),
	}
	out, _, err := collect(t, frames)
	if err != nil {
		t.Fatalf("parseStream: %v", err)
	}
	if got, want := out.Reasoning, "first\n\nsecond tail"; got != want {
		t.Errorf("reasoning: got %q, want %q", got, want)
	}
}

func TestParseStreamFailed(t *testing.T) {
	frames := []string{
		frame(eventOutputTextDelta, `{"delta":"working"}`),
		frame(eventFailed, `{"response":{"status":"failed","error":{"code":"rate_limit_exceeded","message":"slow down","plan_type":"plus","resets_at":1712345678}}}`),
	}
	_, _, err := collect(t, frames)
	if err == nil {
		t.Fatalf("parseStream: got nil error, want streamError")
	}
	var se *streamError
	if !errors.As(err, &se) {
		t.Fatalf("error type: got %T, want *streamError", err)
	}
	if se.Code != "rate_limit_exceeded" || se.PlanType != "plus" || se.ResetsAt != 1712345678 {
		t.Errorf("stream error: got %+v, want rate_limit_exceeded/plus/1712345678", se)
	}
	if got := se.Error(); !strings.Contains(got, "resets_at 1712345678") { //yah:exempt errprose: Reset timestamp visibility is checked separately from typed error fields.
		t.Errorf("error text %q, want it to carry resets_at for Cd4", got)
	}
	if got, want := se.Fields, []string{"code", "message", "plan_type", "resets_at"}; !slices.Equal(got, want) {
		t.Errorf("error fields: got %q, want %q", got, want)
	}
}

func TestParseStreamEmptyErrorFrameIsNotTerminal(t *testing.T) {
	out, _, err := collect(t, []string{frame(eventError, `{}`)})
	if !errors.Is(err, errStreamTruncated) {
		t.Fatalf("parseStream: got %v, want %v", err, errStreamTruncated)
	}
	if got := out.Stream.TerminalEvent; got != "" {
		t.Errorf("terminal event = %q, want empty", got)
	}
	if got, want := out.Stream.OtherEvents, []string{eventError}; !slices.Equal(got, want) {
		t.Errorf("other events: got %q, want %q", got, want)
	}
}

func TestParseStreamErrors(t *testing.T) {
	tests := []struct {
		name         string
		frame        string
		wantCode     string
		wantCapacity bool
	}{
		{
			name:     "Terminal",
			frame:    frame("error", `{"error":{"code":"insufficient_quota","message":"no credits"}}`),
			wantCode: "insufficient_quota",
		},
		{
			name:         "ContextCapacity",
			frame:        frame(eventFailed, `{"response":{"status":"failed","error":{"code":"context_length_exceeded"}}}`),
			wantCode:     "context_length_exceeded",
			wantCapacity: true,
		},
		{
			name:     "InvalidPrompt",
			frame:    frame(eventFailed, `{"response":{"status":"failed","error":{"code":"invalid_prompt"}}}`),
			wantCode: "invalid_prompt",
		},
		{
			name:     "CapacitySubstring",
			frame:    frame(eventFailed, `{"response":{"status":"failed","error":{"code":"context_length_exceeded_extra"}}}`),
			wantCode: "context_length_exceeded_extra",
		},
		{
			name:         "ResponseErrorCapacity",
			frame:        frame("response.error", `{"response":{"error":{"code":"context_length_exceeded"}}}`),
			wantCode:     "context_length_exceeded",
			wantCapacity: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, _, err := collect(t, []string{test.frame})
			var streamErr *streamError
			if !errors.As(err, &streamErr) {
				t.Fatalf("error type = %T, want *streamError", err)
			}
			if got := streamErr.Code; got != test.wantCode {
				t.Errorf("code = %q, want %q", got, test.wantCode)
			}
			if got := llm.IsContextCapacity(err); got != test.wantCapacity {
				t.Errorf("IsContextCapacity = %t, want %t", got, test.wantCapacity)
			}
		})
	}
}

func TestParseStreamUnknownEventSkip(t *testing.T) {
	// in_progress, metadata, the advisory
	// custom_tool_call_input.delta, and a
	// wholly unknown event must be skipped
	// without breaking the turn.
	frames := []string{
		frame("response.in_progress", `{"response":{"status":"in_progress"}}`),
		frame("response.output_item.added", `{"item":{"type":"message"}}`),
		frame("response.metadata", `{"foo":"bar"}`),
		frame("response.custom_tool_call_input.delta", `{"delta":"{\"pa"}`),
		frame("response.frobnicate", `{"whatever":true}`),
		frame(eventOutputItemDone, `{"item":{"type":"message","content":[{"type":"output_text","text":"ok"}]}}`),
		frame(eventCompleted, `{"response":{"status":"completed"}}`),
	}
	out, _, err := collect(t, frames)
	if err != nil {
		t.Fatalf("parseStream: %v", err)
	}
	if got, want := len(out.Items), 1; got != want {
		t.Fatalf("items: got %d, want %d", got, want)
	}
	if got, want := out.Items[0].Text, "ok"; got != want {
		t.Errorf("message text: got %q, want %q", got, want)
	}
}

func TestParseStreamTruncated(t *testing.T) {
	// A stream cut before the terminal
	// event is an error, not a hang: the
	// reader hits EOF and parseStream
	// returns rather than blocking.
	frames := []string{
		frame(eventOutputTextDelta, `{"delta":"partial"}`),
		frame(eventOutputItemDone, `{"item":{"type":"message","content":[{"type":"output_text","text":"partial"}]}}`),
	}
	_, _, err := collect(t, frames)
	if err == nil {
		t.Fatalf("parseStream: got nil error, want truncation error")
	}
	if !errors.Is(err, errStreamTruncated) {
		t.Errorf("got %v, want %v", err, errStreamTruncated)
	}
	if !errors.Is(err, llm.ErrIncompleteStream) {
		t.Errorf("got %v, want %v", err, llm.ErrIncompleteStream)
	}
}

// blockingReader blocks Read until ctx is
// cancelled, then reports the cancellation as a
// read error — the shape a ctx-bound response
// body takes when the request is cancelled
// mid-stream.
type blockingReader struct{ ctx context.Context }

func (b blockingReader) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

func TestParseStreamContextCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := parseStreamSince(ctx, blockingReader{ctx: ctx}, nil, time.Now())
		if !errors.Is(err, context.Canceled) {
			t.Errorf("got %v, want context.Canceled", err)
		}
	})
}

func TestIsCyberPolicy(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"Exact", &streamError{Code: "cyber_policy"}, true},
		{"MessageOnly", &streamError{Message: "cyber_policy"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsCyberPolicy(tc.err); got != tc.want {
				t.Errorf("got %t, want %t", got, tc.want)
			}
		})
	}
	_, _, err := collect(t, []string{frame(eventFailed, `{"response":{"error":{"code":"cyber_policy","message":"blocked"}}}`)})
	if got := IsCyberPolicy(err); !got {
		t.Errorf("SSE policy = %t, want true", got)
	}
	_, err = decodeHTTPError(400, []byte(`{"error":{"code":"cyber_policy","message":"blocked"}}`))
	if got := IsCyberPolicy(err); !got {
		t.Errorf("HTTP policy = %t, want true", got)
	}
}
