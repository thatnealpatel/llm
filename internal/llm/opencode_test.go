package llm

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestChatReasoningReplay(t *testing.T) {
	for _, model := range []string{"opencode/glm-5.4", "opencode/minimax-m4", "opencode/glm-5.3", "opencode/glm-5.3-flash", "opencode/kimi-k3.1-pro", "opencode/gemini-4-argon", "ultramarine-1-flash"} {
		backend := OpenCode
		if model == "ultramarine-1-flash" {
			backend = PaperInstruments
		}
		for _, field := range []string{"reasoning_content", "reasoning"} {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", model, field, stream), func(t *testing.T) {
					const thought = "I should list the files."
					requests := make(chan []map[string]jsontext.Value, 2)
					srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						var body struct {
							Model    string                      `json:"model"`
							Messages []map[string]jsontext.Value `json:"messages"`
						}
						if err := json.UnmarshalRead(r.Body, &body); err != nil {
							t.Errorf("decode request: %v", err)
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						if want := strings.TrimPrefix(model, "opencode/"); body.Model != want {
							t.Errorf("wire model = %q, want %q", body.Model, want)
						}
						requests <- body.Messages
						if len(body.Messages) > 1 {
							if stream {
								writeSSE(t, w, []string{`{"choices":[{"delta":{"content":"done"},"finish_reason":"stop"}]}`})
							} else {
								writeJSON(t, w, `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
							}
							return
						}
						toolCall := `{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"cmd\":\"ls\"}"}}`
						if stream {
							writeSSE(t, w, []string{
								fmt.Sprintf(`{"choices":[{"delta":{"role":"assistant",%q:%q}}]}`, field, thought),
								fmt.Sprintf(`{"choices":[{"delta":{"tool_calls":[{"index":0,%s}]},"finish_reason":"tool_calls"}]}`, toolCall[1:len(toolCall)-1]),
								`{"choices":[],"usage":{"prompt_tokens":20,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":5},"completion_tokens_details":{"reasoning_tokens":3}}}`,
							})
							return
						}
						writeJSON(t, w, fmt.Sprintf(`{"choices":[{"message":{"role":"assistant",%q:%q,"tool_calls":[%s]},"finish_reason":"tool_calls"}]}`, field, thought, toolCall))
					}))
					o := mustOpenAI(t, srv.Client(), srv.URL, model, 1, testSampling{}, 0, backend, EffortHigh)
					req := &Request{Messages: []Message{UserMessage("list the files")}, MaxTokens: 128}
					var (
						resp *Response
						err  error
					)
					if stream {
						resp, err = o.StreamComplete(t.Context(), req, func(string) {})
					} else {
						resp, err = o.Complete(t.Context(), req)
					}
					if err != nil {
						t.Fatalf("initial completion: %v", err)
					}
					if stream {
						if got, want := resp.Usage, (Usage{
							In:              20,
							Out:             10,
							CacheRead:       5,
							ReasoningTokens: 3,
						}); got != want {
							t.Errorf("usage = %+v, want %+v", got, want)
						}
					}
					<-requests
					if len(resp.Message.Reasoning) != 1 || resp.Message.Reasoning[0].Model != model || resp.Message.Reasoning[0].Text != thought {
						t.Fatalf("decoded reasoning = %+v", resp.Message.Reasoning)
					}
					if len(resp.Message.ToolCalls) != 1 || resp.Message.ToolCalls[0].ID != "call_1" {
						t.Fatalf("decoded tool calls = %+v", resp.Message.ToolCalls)
					}
					req.Messages = append(req.Messages, resp.Message, ToolMessage("call_1", "a.go b.go"))
					if stream {
						_, err = o.StreamComplete(t.Context(), req, func(string) {})
					} else {
						_, err = o.Complete(t.Context(), req)
					}
					if err != nil {
						t.Fatalf("continuation: %v", err)
					}
					messages := <-requests
					if len(messages) != 3 {
						t.Fatalf("wire messages = %d, want 3", len(messages))
					}
					var replay string
					if err := json.Unmarshal(messages[1]["reasoning_content"], &replay); err != nil {
						t.Fatalf("decode replay reasoning_content: %v (assistant message: %s)", err, messages[1])
					}
					if replay != thought {
						t.Errorf("replay reasoning_content = %q, want %q", replay, thought)
					}
					for _, field := range []string{"reasoning", "reasoning_details"} {
						if value, ok := messages[1][field]; ok {
							t.Errorf("unexpected replay %s = %s", field, value)
						}
					}
				})
			}
		}
	}
}

func TestOpenCodeChatWire(t *testing.T) {
	for _, tc := range []struct {
		id     string
		effort string
		output int
	}{
		{"opencode/glm-5.4", "high", 131072},
		{"opencode/minimax-m4", "max", 262144},
	} {
		t.Run(tc.id, func(t *testing.T) {
			registry, err := newRegistry(startupModels("", ""), "http://proxy.test")
			if err != nil {
				t.Fatalf("newRegistry: %v", err)
			}
			model, err := registry.Lookup(tc.id)
			if err != nil {
				t.Fatalf("Lookup: %v", err)
			}
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got, want := r.URL.Path, "/v1/chat/completions"; got != want {
					t.Errorf("path = %q, want %q", got, want)
				}
				var body map[string]any
				if err := json.UnmarshalRead(r.Body, &body); err != nil {
					t.Errorf("decode: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				for key, want := range map[string]any{
					"model":                 strings.TrimPrefix(tc.id, "opencode/"),
					"reasoning_effort":      tc.effort,
					"temperature":           float64(1),
					"max_tokens":            float64(tc.output),
					"max_completion_tokens": float64(tc.output),
				} {
					if got := body[key]; got != want {
						t.Errorf("%s = %v, want %v", key, got, want)
					}
				}
				for _, key := range []string{"reasoning", "provider", "top_p", "top_k", "min_p", "thinking", "thinking_budget"} {
					if got, ok := body[key]; ok {
						t.Errorf("%s = %v, want omitted", key, got)
					}
				}
				writeJSON(t, w, `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
			}))
			client := srv.Client()
			model.URI = srv.URL
			o, err := NewOpenAI(&OpenAIParams{
				HTTPClient: client,
				Model:      model,
				Sampling: Sampling{
					Temperature: new(model.Temperature),
					TopP:        model.TopP,
					TopK:        model.TopK,
					MinP:        model.MinP,
				},
			})
			if err != nil {
				t.Fatalf("NewOpenAI: %v", err)
			}
			if _, err := o.Complete(t.Context(), &Request{
				Messages:       []Message{UserMessage("hello")},
				MaxTokens:      model.MaxOutputTokens,
				ThinkingBudget: 4096,
			}); err != nil {
				t.Fatalf("Complete: %v", err)
			}
		})
	}
}
