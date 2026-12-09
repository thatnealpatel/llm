package ant

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/llm"
)

func frame(event, data string) string { return fmt.Sprintf("event: %s\ndata: %s\n\n", event, data) }

func textStream(reason string) string {
	return frame("message_start", `{"type":"message_start","message":{"id":"msg123","usage":{"input_tokens":10,"output_tokens":1,"cache_read_input_tokens":20,"cache_creation_input_tokens":30}}}`) +
		frame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
		frame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}`) +
		frame("content_block_stop", `{"type":"content_block_stop","index":0}`) +
		frame("message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%q},"usage":{"output_tokens":9}}`, reason)) +
		frame("message_stop", `{"type":"message_stop"}`)
}

func testClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	c, err := New(Config{
		Model:       "requested-slug",
		BaseURL:     srv.URL,
		HTTPClient:  srv.Client(),
		Session:     "session123",
		BackoffBase: time.Nanosecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func TestCompletion(t *testing.T) {
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.URL.Path, "/v1/messages"; got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
		for key, want := range map[string]string{"Content-Type": "application/json", "Accept": "text/event-stream", "Anthropic-Version": "2023-06-01", "X-Backend": "ant", "X-Session": "session123", "X-Api-Key": "", "Authorization": ""} {
			if got := r.Header.Get(key); got != want {
				t.Errorf("%s = %q, want %q", key, got, want)
			}
		}
		var got map[string]any
		if err := json.UnmarshalRead(r.Body, &got); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		want := map[string]any{"cache_control": map[string]any{"type": "ephemeral"}, "model": "requested-slug", "max_tokens": float64(2048), "stream": true, "system": "system prompt", "messages": []any{map[string]any{"role": "user", "content": "question"}}, "thinking": map[string]any{"type": "adaptive", "display": "summarized", "block_binding": map[string]any{"prefix_mismatch_behavior": "drop_block"}}, "output_config": map[string]any{"effort": "high"}}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("request = %v, want %v", got, want)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set(llm.GenerationIDHeader, "yah123")
		fmt.Fprint(w, textStream("end_turn"))
	}))
	c := testClient(t, srv)
	var deltas strings.Builder
	out, err := c.StreamComplete(t.Context(), &llm.Request{
		SystemPrompt:    "system prompt",
		Messages:        []llm.Message{llm.UserMessage("question")},
		MaxTokens:       2048,
		ReasoningEffort: llm.EffortHigh,
	}, func(s string) { deltas.WriteString(s) })
	if err != nil {
		t.Fatalf("StreamComplete: %v", err)
	}
	if got, want := out.Text, "Hello"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
	if got, want := deltas.String(), out.Text; got != want {
		t.Errorf("deltas = %q, want %q", got, want)
	}
	if got, want := out.Message, (llm.Message{Role: llm.RoleAssistant, Text: out.Text}); !reflect.DeepEqual(got, want) {
		t.Errorf("message = %v, want %v", got, want)
	}
	if got, want := out.Usage, (llm.Usage{
		In:         60,
		Out:        9,
		CacheRead:  20,
		CacheWrite: 30,
	}); got != want {
		t.Errorf("usage = %v, want %v", got, want)
	}
	if got, want := out.StopReason, llm.StopEndTurn; got != want {
		t.Errorf("stop = %q, want %q", got, want)
	}
	if got, want := out.Provenance, (&llm.Provenance{
		Provider:           "anthropic",
		GenerationID:       "msg123",
		YahGenerationID:    "yah123",
		NativeFinishReason: "end_turn",
	}); !reflect.DeepEqual(got, want) {
		t.Errorf("provenance = %v, want %v", got, want)
	}
}

func TestCompletionSpeed(t *testing.T) {
	for _, test := range []struct {
		name    string
		mode    llm.SpeedMode
		want    string
		present bool
	}{
		{"Standard", llm.Standard, "", false},
		{"Fast", llm.Fast, "fast", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := make(chan map[string]any, 1)
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.UnmarshalRead(r.Body, &body); err != nil {
					t.Errorf("decode request: %v", err)
					return
				}
				request <- body
				fmt.Fprint(w, textStream("end_turn"))
			}))
			_, err := testClient(t, srv).Complete(t.Context(), &llm.Request{SpeedMode: test.mode})
			if err != nil {
				t.Fatalf("Complete: %v", err)
			}
			body := <-request
			got, present := body["speed"]
			if present != test.present {
				t.Errorf("speed present = %t, want %t", present, test.present)
			}
			if present && got != test.want {
				t.Errorf("speed = %v, want %q", got, test.want)
			}
		})
	}
}

func TestUsageSpeed(t *testing.T) {
	stream := frame("message_start", `{"message":{"id":"msg123","usage":{"speed":"fast"}}}`) +
		frame("message_delta", `{"delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`) +
		frame("message_stop", `{}`)
	out, err := parseStream(t.Context(), strings.NewReader(stream), "claude-opus-5-5", nil)
	if err != nil {
		t.Fatalf("parseStream: %v", err)
	}
	if got, want := out.ServiceTier, "fast"; got != want {
		t.Errorf("service tier = %q, want %q", got, want)
	}

	stream = frame("message_start", `{"message":{"id":"msg123","usage":{"input_tokens":1}}}`) +
		frame("message_delta", `{"delta":{"stop_reason":"end_turn"},"usage":{"speed":"fast"}}`) +
		frame("message_stop", `{}`)
	out, err = parseStream(t.Context(), strings.NewReader(stream), "claude-opus-5-5", nil)
	if err != nil {
		t.Fatalf("parseStream delta: %v", err)
	}
	if got, want := out.ServiceTier, "fast"; got != want {
		t.Errorf("delta service tier = %q, want %q", got, want)
	}
}

func TestStopReason(t *testing.T) {
	for _, tt := range []struct {
		native string
		stop   llm.StopReason
	}{
		{"end_turn", llm.StopEndTurn}, {"stop_sequence", llm.StopEndTurn}, {"max_tokens", llm.StopMaxTokens}, {"refusal", llm.StopOther}, {"tool_use", llm.StopToolUse}, {"model_context_window_exceeded", llm.StopMaxTokens},
	} {
		t.Run(tt.native, func(t *testing.T) {
			out, err := parseStream(t.Context(), strings.NewReader(textStream(tt.native)), "requested-slug", nil)
			if err != nil {
				t.Fatalf("parseStream: %v", err)
			}
			if got, want := out.Provenance.Refusal != "", tt.native == "refusal"; got != want {
				t.Errorf("refusal = %t, want %t", got, want)
			}
			if got, want := out.StopReason, tt.stop; got != want {
				t.Errorf("stop = %q, want %q", got, want)
			}
		})
	}
}

func TestThinking(t *testing.T) {
	for _, summary := range []string{"Consider this.", ""} {
		name := "Summarized"
		if summary == "" {
			name = "Omitted"
		}
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.UnmarshalRead(r.Body, &body); err != nil {
					t.Errorf("decode request: %v", err)
					return
				}
				for _, key := range []string{"thinking", "output_config"} {
					if got, want := body[key], any(nil); got != want {
						t.Errorf("%s = %v, want %v", key, got, want)
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, frame("message_start", `{"message":{"id":"msgThinking","usage":{"input_tokens":11}}}`),
					frame("content_block_start", `{"index":0,"content_block":{"type":"thinking","thinking":""}}`),
					frame("content_block_delta", fmt.Sprintf(`{"index":0,"delta":{"type":"thinking_delta","thinking":%q}}`, summary)),
					frame("content_block_delta", `{"index":0,"delta":{"type":"signature_delta","signature":"signed"}}`),
					frame("content_block_delta", `{"index":0,"delta":{"type":"signature_delta","signature":"-payload"}}`),
					frame("content_block_stop", `{"index":0}`),
					frame("ping", `{"type":"ping"}`),
					frame("content_block_start", `{"index":1,"content_block":{"type":"text","text":""}}`),
					frame("content_block_delta", `{"index":1,"delta":{"type":"text_delta","text":"Answer"}}`),
					frame("content_block_stop", `{"index":1}`),
					frame("message_delta", `{"delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":42}}`),
					frame("message_stop", `{"type":"message_stop"}`))
			}))
			out, err := testClient(t, srv).Complete(t.Context(), &llm.Request{Messages: []llm.Message{llm.UserMessage("question")}, MaxTokens: 1024})
			if err != nil {
				t.Fatalf("Complete: %v", err)
			}
			if got, want := out.Text, "Answer"; got != want {
				t.Errorf("text = %q, want %q", got, want)
			}
			if got, want := out.Reasoning, summary; got != want {
				t.Errorf("reasoning = %q, want %q", got, want)
			}
			if got, want := len(out.Message.Reasoning), 1; got != want {
				t.Fatalf("blocks = %d, want %d", got, want)
			}
			rb := out.Message.Reasoning[0]
			if got, want := rb.Model, "requested-slug"; got != want {
				t.Errorf("model = %q, want %q", got, want)
			}
			wantReplay := "Answer"
			if summary != "" {
				wantReplay = "<yah type=\"reasoning\" model=\"requested-slug\">" + summary + "</yah>\n\nAnswer"
			}
			if got, want := out.Message.ReplayText("another-model"), wantReplay; got != want {
				t.Errorf("replay = %q, want %q", got, want)
			}
			if got, want := out.Usage, (llm.Usage{In: 11, Out: 42}); got != want {
				t.Errorf("usage = %v, want %v", got, want)
			}
		})
	}
}

func TestRetry(t *testing.T) {
	for _, status := range []int{400, 429, 529} {
		t.Run(fmt.Sprintf("HTTP%d", status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if calls.Add(1) == 1 {
						w.Header().Set("Retry-After", "1")
						w.WriteHeader(status)
						fmt.Fprint(w, `{"error":{"type":"api_error","message":"upstream failure"}}`)
						return
					}
					fmt.Fprint(w, textStream("end_turn"))
				}))
				_, err := testClient(t, srv).Complete(t.Context(), &llm.Request{MaxTokens: 128, Messages: []llm.Message{llm.UserMessage("question")}})
				wantCalls := int32(1)
				if llm.IsRetryable(status) {
					wantCalls = 2
				}
				if got := calls.Load(); got != wantCalls {
					t.Errorf("calls = %d, want %d", got, wantCalls)
				}
				if got, want := err == nil, llm.IsRetryable(status); got != want {
					t.Errorf("success = %t, want %t", got, want)
				}
			})
		})
	}
}

func TestStreamFailures(t *testing.T) {
	for _, tt := range []struct {
		name, stream string
		want         error
	}{
		{"Error", frame("error", `{"error":{"type":"overloaded_error","message":"overloaded"}}`), llm.ErrProviderResponse},
		{"InvalidJSON", frame("message_start", `{`), nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); fmt.Fprint(w, tt.stream) }))
			_, err := testClient(t, srv).Complete(t.Context(), &llm.Request{MaxTokens: 128, Messages: []llm.Message{llm.UserMessage("question")}})
			if err == nil {
				t.Fatalf("Complete error = %v, want failure", err)
			}
			if tt.want != nil && !errors.Is(err, tt.want) {
				t.Errorf("error = %v, want %v", err, tt.want)
			}
			if got, want := calls.Load(), int32(1); got != want {
				t.Errorf("calls = %d, want %d", got, want)
			}
		})
	}
}

func TestIncompleteStream(t *testing.T) {
	for _, tt := range []struct {
		name          string
		recoverStream bool
		want          error
		calls         int32
	}{
		{"Recovery", true, nil, 2},
		{"Exhausted", false, llm.ErrIncompleteStream, 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				stream := textStream("end_turn")
				if n == 1 || !tt.recoverStream {
					stream = strings.TrimSuffix(stream, frame("message_stop", `{"type":"message_stop"}`))
				}
				fmt.Fprint(w, stream)
			}))
			var deltas strings.Builder
			out, err := testClient(t, srv).StreamComplete(t.Context(), &llm.Request{MaxTokens: 128, Messages: []llm.Message{llm.UserMessage("question")}}, func(s string) { deltas.WriteString(s) })
			if !errors.Is(err, tt.want) {
				t.Fatalf("StreamComplete error = %v, want %v", err, tt.want)
			}
			if got, want := deltas.String(), "Hello"; got != want {
				t.Errorf("deltas = %q, want %q", got, want)
			}
			if got, want := out.Text, "Hello"; got != want {
				t.Errorf("text = %q, want %q", got, want)
			}
			if got, want := calls.Load(), tt.calls; got != want {
				t.Errorf("calls = %d, want %d", got, want)
			}
		})
	}
}

func TestCancellation(t *testing.T) {
	started := make(chan struct{})
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, frame("message_start", `{"message":{"id":"msgCancel"}}`))
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { <-started; cancel() }()
	_, err := testClient(t, srv).Complete(ctx, &llm.Request{MaxTokens: 128, Messages: []llm.Message{llm.UserMessage("question")}})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want %v", err, context.Canceled)
	}
}
