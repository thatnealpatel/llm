package llm

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// testSampling holds optional sampling
// knobs for [mustOpenAI].
type testSampling struct {
	TopP *float64
	TopK *int
	MinP *float64
}

// mustOpenAI builds an [OpenAI] client, failing the test on an unknown backend
// so call sites stay terse. The trailing backend/effort select the router
// [NewOpenAI] builds internally.
func mustOpenAI(t *testing.T, client *http.Client, baseURL, model string, temperature float64, sp testSampling, backoffBase time.Duration, backend Backend, effort Effort) *OpenAI {
	t.Helper()
	m := &Model{
		URI:             baseURL,
		Backend:         backend,
		ModelID:         model,
		Temperature:     temperature,
		TopP:            sp.TopP,
		TopK:            sp.TopK,
		MinP:            sp.MinP,
		MaxOutputTokens: 4096,
		ContextWindow:   32768,
		Effort:          effort,
		RetryBackoff:    Duration(backoffBase),
	}
	o, err := NewOpenAI(&OpenAIParams{
		HTTPClient: client,
		Model:      m,
		Sampling: Sampling{
			Temperature: new(temperature),
			TopP:        sp.TopP,
			TopK:        sp.TopK,
			MinP:        sp.MinP,
		},
	})
	if err != nil {
		t.Fatalf("NewOpenAI: %v", err)
	}
	return o
}

// sseServer spins up a test server whose /v1/chat/completions endpoint emits
// the given pre-built SSE event payloads (one "data:" frame per element).
func sseServer(t *testing.T, frames []string, generationID ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(generationID) > 0 {
			w.Header().Set(GenerationIDHeader, generationID[0])
		}
		writeSSE(t, w, frames)
	}))

	return srv
}

func writeSSE(t *testing.T, w http.ResponseWriter, frames []string) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	fl, ok := w.(http.Flusher)
	if !ok {
		t.Errorf("response writer is not a flusher")
		return
	}
	for _, f := range frames {
		if _, err := fmt.Fprintf(w, "data: %s\n\n", f); err != nil {
			t.Errorf("write frame: %v", err)
			return
		}
		fl.Flush()
	}
	if _, err := fmt.Fprint(w, "data: [DONE]\n\n"); err != nil {
		t.Errorf("write done: %v", err)
	}
}

func writeJSON(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	if _, err := fmt.Fprint(w, body); err != nil {
		t.Errorf("write body: %v", err)
	}
}

// requestCounter records how many
// streaming and non-streaming requests
// a test server received.
type requestCounter struct {
	mu        sync.Mutex
	streams   int
	completes int
}

func (c *requestCounter) record(stream bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if stream {
		c.streams++
		return
	}
	c.completes++
}

func (c *requestCounter) counts() (streams, completes int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.streams, c.completes
}

// countingProviderServer dispatches on the request's stream flag, counting
// attempts per mode so tests can assert how many the client issued.
func countingProviderServer(t *testing.T, onStream, onJSON func(w http.ResponseWriter)) (*httptest.Server, *requestCounter) {
	t.Helper()
	counter := new(requestCounter)
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			return
		}
		var body struct {
			Stream bool `json:"stream"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Errorf("unmarshal request body: %v", err)
			return
		}
		counter.record(body.Stream)
		if body.Stream {
			onStream(w)
			return
		}
		onJSON(w)
	}))
	return srv, counter
}

func sseTripServer(t *testing.T, frames []string) *httptest.Server {
	t.Helper()
	return httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl := w.(http.Flusher)
		for _, f := range frames {
			if _, err := fmt.Fprintf(w, "data: %s\n\n", f); err != nil {
				return
			}
			fl.Flush()
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
}

// jsonServer spins up a test server returning a fixed JSON body.
func jsonServer(t *testing.T, body string, generationID ...string) *httptest.Server {
	t.Helper()
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(generationID) > 0 {
			w.Header().Set(GenerationIDHeader, generationID[0])
		}
		writeJSON(t, w, body)
	}))

	return srv
}

func contentFrame(s string) string {
	return fmt.Sprintf(`{"choices":[{"delta":{"role":"assistant","content":%q}}]}`, s)
}

func reasoningFrame(s string) string {
	return fmt.Sprintf(`{"choices":[{"delta":{"role":"assistant","reasoning_content":%q}}]}`, s)
}

func ollamaReasoningFrame(s string) string {
	return fmt.Sprintf(`{"choices":[{"delta":{"role":"assistant","reasoning":%q}}]}`, s)
}

func finishFrame() string {
	return `{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":5}}`
}

func TestXBackendHeader(t *testing.T) {
	cases := []struct {
		name    string
		backend Backend
		want    string
	}{
		{"OpenRouter", OpenRouter, "openrouter"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotHeader string
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotHeader = r.Header.Get("X-Backend")
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
			}))

			o := mustOpenAI(t, srv.Client(), srv.URL, "test-model", 0.7, testSampling{}, 0, tc.backend, "")
			if _, err := o.Complete(t.Context(), &Request{MaxTokens: 8}); err != nil {
				t.Fatalf("Complete: %v", err)
			}
			if got, want := gotHeader, tc.want; got != want {
				t.Errorf("X-Backend = %q, want %q", got, want)
			}
		})
	}
}

func TestProviderIgnoreWireRequest(t *testing.T) {
	for _, tc := range []struct {
		name     string
		backend  Backend
		modelID  string
		ignored  []string
		want     []string
		wantBody bool
	}{
		{
			name:     "ConfiguredDeepSeek",
			backend:  OpenRouter,
			modelID:  "deepseek/deepseek-v4.1-flash",
			ignored:  []string{"makora", "open-inference"},
			want:     []string{"makora", "open-inference"},
			wantBody: true,
		},
		{
			name:     "EmptyDeepSeek",
			backend:  OpenRouter,
			modelID:  "deepseek/deepseek-v4.1-flash",
			wantBody: true,
		},
		{
			name:     "OtherModel",
			backend:  OpenRouter,
			modelID:  "vendor/model",
			ignored:  []string{"sail-research"},
			want:     []string{"sail-research"},
			wantBody: true,
		},
		{
			name:    "NonOpenRouter",
			backend: OpenCode,
			modelID: "vendor/model",
			ignored: []string{"makora"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var provider *providerConfig
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Provider *providerConfig `json:"provider"`
				}
				if err := json.UnmarshalRead(r.Body, &body); err != nil {
					t.Errorf("decode request: %v", err)
					return
				}
				provider = body.Provider
				writeJSON(t, w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
			}))
			client := srv.Client()
			m := &Model{
				URI:             srv.URL,
				Backend:         tc.backend,
				ModelID:         tc.modelID,
				Temperature:     0.7,
				MaxOutputTokens: 4096,
				ContextWindow:   32768,
			}
			o, err := NewOpenAI(&OpenAIParams{
				HTTPClient:       client,
				Model:            m,
				Sampling:         Sampling{Temperature: new(0.7)},
				IgnoredProviders: tc.ignored,
			})
			if err != nil {
				t.Fatalf("NewOpenAI: %v", err)
			}
			if _, err := o.Complete(t.Context(), &Request{MaxTokens: 8}); err != nil {
				t.Fatalf("Complete: %v", err)
			}
			if got := provider != nil; got != tc.wantBody {
				t.Fatalf("provider present = %t, want %t", got, tc.wantBody)
			}
			if provider != nil && !slices.Equal(provider.Ignore, tc.want) {
				t.Errorf("provider ignore = %v, want %v", provider.Ignore, tc.want)
			}
		})
	}
}

func TestOpenRouterVariantWireModel(t *testing.T) {
	for _, tc := range []struct {
		name    string
		backend Backend
		variant string
		want    string
	}{
		{
			name:    "OpenRouterDefault",
			backend: OpenRouter,
			want:    "vendor/model",
		},
		{
			name:    "OpenRouterExacto",
			backend: OpenRouter,
			variant: "exacto",
			want:    "vendor/model:exacto",
		},
		{
			name:    "OpenRouterNitro",
			backend: OpenRouter,
			variant: "nitro",
			want:    "vendor/model:nitro",
		},
		{
			name:    "VLLMDefault",
			backend: OpenCode,
			want:    "vendor/model",
		},
		{
			name:    "VLLMWithVariant",
			backend: OpenCode,
			variant: "nitro",
			want:    "vendor/model",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wireModel string
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Model string `json:"model"`
				}
				if err := json.UnmarshalRead(r.Body, &body); err != nil {
					t.Errorf("decode request: %v", err)
					return
				}
				wireModel = body.Model
				fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
			}))

			client := srv.Client()
			m := &Model{
				URI: srv.URL, Backend: tc.backend, ModelID: "vendor/model",
				OpenRouterVariant: tc.variant, Temperature: 0.7,
				MaxOutputTokens: 4096, ContextWindow: 32768,
			}
			o, err := NewOpenAI(&OpenAIParams{
				HTTPClient: client,
				Model:      m,
				Sampling:   Sampling{Temperature: new(0.7)},
			})
			if err != nil {
				t.Fatalf("NewOpenAI: %v", err)
			}
			if _, err := o.Complete(t.Context(), &Request{MaxTokens: 8}); err != nil {
				t.Fatalf("Complete: %v", err)
			}
			if got := wireModel; got != tc.want {
				t.Errorf("wire model = %q, want %q", got, tc.want)
			}
			if got, want := o.model, "vendor/model"; got != want {
				t.Errorf("base model = %q, want %q", got, want)
			}
		})
	}
}

func TestXSessionAtConstruction(t *testing.T) {
	t.Run("Present", func(t *testing.T) {
		var gotSession string
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotSession = r.Header.Get("X-Session")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
		}))

		client := srv.Client()
		m := &Model{
			URI:             srv.URL,
			Backend:         OpenCode,
			ModelID:         "m",
			Temperature:     0.7,
			MaxOutputTokens: 4096,
			ContextWindow:   32768,
		}
		o, err := NewOpenAI(&OpenAIParams{
			HTTPClient: client,
			Model:      m,
			Sampling:   Sampling{Temperature: new(0.7)},
			Session:    "sess-abc",
		})
		if err != nil {
			t.Fatalf("NewOpenAI: %v", err)
		}
		if _, err := o.Complete(t.Context(), &Request{MaxTokens: 8}); err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if got, want := gotSession, "sess-abc"; got != want {
			t.Errorf("X-Session = %q, want %q", got, want)
		}
	})

	t.Run("Absent", func(t *testing.T) {
		var gotSession string
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotSession = r.Header.Get("X-Session")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
		}))

		o := mustOpenAI(t, srv.Client(), srv.URL, "m", 0.7, testSampling{}, 0, OpenCode, "")
		if _, err := o.Complete(t.Context(), &Request{MaxTokens: 8}); err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if gotSession != "" {
			t.Errorf("X-Session = %q, want absent", gotSession)
		}
	})
}

func TestSamplingReflectedInRequestBody(t *testing.T) {
	var captured openAIRequest
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			return
		}
		if err := json.Unmarshal(data, &captured); err != nil {
			t.Errorf("unmarshal body: %v", err)
			return
		}
		if _, err := fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`); err != nil {
			t.Errorf("write body: %v", err)
		}
	}))

	o := mustOpenAI(t, srv.Client(), srv.URL, "glm-5.2", 0.1, testSampling{
		TopP: new(0.3),
		TopK: new(7),
		MinP: new(0.05),
	}, 0, OpenCode, "")

	if _, err := o.Complete(t.Context(), &Request{MaxTokens: 8}); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if captured.Temperature == nil || *captured.Temperature != 0.1 {
		t.Errorf("request Temperature = %v, want 0.1", captured.Temperature)
	}
	if captured.TopP == nil || *captured.TopP != 0.3 {
		t.Errorf("request TopP = %v, want 0.3", captured.TopP)
	}
	if captured.TopK == nil || *captured.TopK != 7 {
		t.Errorf("request TopK = %v, want 7", captured.TopK)
	}
	if captured.MinP == nil || *captured.MinP != 0.05 {
		t.Errorf("request MinP = %v, want 0.05", captured.MinP)
	}
}

// toolCallFrame builds a single streamed delta carrying one
// tool-call fragment. An empty id/name/args is omitted from
// that sub-object so the frame mirrors what a backend actually
// sends (argument-only continuation deltas drop id and name).
func toolCallFrame(index int, id, name, args string) string {
	var fn strings.Builder
	if name != "" {
		fmt.Fprintf(&fn, `"name":%q`, name)
	}
	if args != "" {
		if fn.Len() > 0 {
			fn.WriteString(",")
		}
		fmt.Fprintf(&fn, `"arguments":%q`, args)
	}
	var tc strings.Builder
	fmt.Fprintf(&tc, `"index":%d`, index)
	if id != "" {
		fmt.Fprintf(&tc, `,"id":%q,"type":"function"`, id)
	}
	fmt.Fprintf(&tc, `,"function":{%s}`, fn.String())
	return fmt.Sprintf(`{"choices":[{"delta":{"role":"assistant","tool_calls":[{%s}]}}]}`, tc.String())
}

func toolFinishFrame() string {
	return `{"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":11,"completion_tokens":22}}`
}

func TestStreamOllamaParallelToolCalls(t *testing.T) {
	frames := []string{
		toolCallFrame(0, "call_a", "bash", `{"cmd":"ls"}`),
		toolCallFrame(0, "call_b", "patch", `{"file":"x.go"}`),
		toolFinishFrame(),
	}
	srv := sseServer(t, frames)
	o := mustOpenAI(t, srv.Client(), srv.URL, "glm-5.2", 1.0, testSampling{}, 0, OpenCode, "")

	resp, err := o.StreamComplete(t.Context(), &Request{MaxTokens: 16}, nil)
	if err != nil {
		t.Fatalf("StreamComplete: %v", err)
	}
	if len(resp.ToolCalls) != 2 {
		t.Fatalf("len(resp.ToolCalls) = %d, want 2: %+v", len(resp.ToolCalls), resp.ToolCalls)
	}
	if resp.ToolCalls[0].ID != "call_a" || resp.ToolCalls[0].Name != "bash" {
		t.Errorf("call[0] = {ID:%q Name:%q}, want {call_a bash}", resp.ToolCalls[0].ID, resp.ToolCalls[0].Name)
	}
	if string(resp.ToolCalls[0].Input) != `{"cmd":"ls"}` {
		t.Errorf("call[0].Input = %s, want {\"cmd\":\"ls\"}", resp.ToolCalls[0].Input)
	}
	if resp.ToolCalls[1].ID != "call_b" || resp.ToolCalls[1].Name != "patch" {
		t.Errorf("call[1] = {ID:%q Name:%q}, want {call_b patch}", resp.ToolCalls[1].ID, resp.ToolCalls[1].Name)
	}
	if string(resp.ToolCalls[1].Input) != `{"file":"x.go"}` {
		t.Errorf("call[1].Input = %s, want {\"file\":\"x.go\"}", resp.ToolCalls[1].Input)
	}
	for _, tc := range resp.ToolCalls {
		if strings.Contains(tc.Name, "bashpatch") || strings.Contains(tc.Name, "patchbash") {
			t.Errorf("names concatenated: %q", tc.Name)
		}
	}
}

func TestStreamVLLMParallelToolCalls(t *testing.T) {
	frames := []string{
		toolCallFrame(0, "id0", "search", ""),
		toolCallFrame(1, "id1", "write", ""),
		toolCallFrame(0, "", "", `{"q":`),
		toolCallFrame(1, "", "", `{"path":`),
		toolCallFrame(0, "", "", `"go"}`),
		toolCallFrame(1, "", "", `"a.go"}`),
		toolFinishFrame(),
	}
	srv := sseServer(t, frames)
	o := mustOpenAI(t, srv.Client(), srv.URL, "glm-5.2", 1.0, testSampling{}, 0, OpenCode, "")

	resp, err := o.StreamComplete(t.Context(), &Request{MaxTokens: 16}, nil)
	if err != nil {
		t.Fatalf("StreamComplete: %v", err)
	}
	if len(resp.ToolCalls) != 2 {
		t.Fatalf("len(resp.ToolCalls) = %d, want 2: %+v", len(resp.ToolCalls), resp.ToolCalls)
	}
	if resp.ToolCalls[0].Name != "search" || string(resp.ToolCalls[0].Input) != `{"q":"go"}` {
		t.Errorf("call[0] = {Name:%q Input:%s}, want {search {\"q\":\"go\"}}", resp.ToolCalls[0].Name, resp.ToolCalls[0].Input)
	}
	if resp.ToolCalls[1].Name != "write" || string(resp.ToolCalls[1].Input) != `{"path":"a.go"}` {
		t.Errorf("call[1] = {Name:%q Input:%s}, want {write {\"path\":\"a.go\"}}", resp.ToolCalls[1].Name, resp.ToolCalls[1].Input)
	}
}

func TestStreamSingleToolCall(t *testing.T) {
	frames := []string{
		toolCallFrame(0, "only", "run", `{"a"`),
		toolCallFrame(0, "", "", `:1}`),
		toolFinishFrame(),
	}
	srv := sseServer(t, frames)
	o := mustOpenAI(t, srv.Client(), srv.URL, "glm-5.2", 1.0, testSampling{}, 0, OpenCode, "")

	resp, err := o.StreamComplete(t.Context(), &Request{MaxTokens: 16}, nil)
	if err != nil {
		t.Fatalf("StreamComplete: %v", err)
	}
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("len(resp.ToolCalls) = %d, want 1: %+v", len(resp.ToolCalls), resp.ToolCalls)
	}
	if resp.ToolCalls[0].ID != "only" || resp.ToolCalls[0].Name != "run" || string(resp.ToolCalls[0].Input) != `{"a":1}` {
		t.Errorf("call = {ID:%q Name:%q Input:%s}, want {only run {\"a\":1}}", resp.ToolCalls[0].ID, resp.ToolCalls[0].Name, resp.ToolCalls[0].Input)
	}
	if resp.StopReason != StopToolUse {
		t.Errorf("StopReason = %v, want StopToolUse", resp.StopReason)
	}
}

func TestCleanToolName(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"clean", "tool_bash", "tool_bash"},
		{"harmony", "tool_search<|channel|>commentary", "tool_search"},
		{"garbage", "<|channel|>commentary", "<|channel|>commentary"},
		{"empty", "", ""},
		{"trailingspace", "tool_bash ", "tool_bash"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := cleanToolName(tt.in); got != tt.want {
				t.Errorf("cleanToolName(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestCompleteAndStreamFraming(t *testing.T) {
	tests := []struct {
		name          string
		backend       Backend
		model         string
		body          string
		frames        []string
		wantText      string
		wantReasoning string
		wantToolName  string
		wantToolInput string
		wantCJKFree   bool
	}{
		{
			name:          "LeadingThink",
			backend:       OpenCode,
			model:         "glm-5.2",
			body:          `{"choices":[{"message":{"role":"assistant","content":"<think>secret reasoning</think>The answer."},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":9}}`,
			frames:        []string{contentFrame("<th"), contentFrame("ink>secret "), contentFrame("reasoning"), contentFrame("</thi"), contentFrame("nk>The "), contentFrame("answer."), finishFrame()},
			wantText:      "The answer.",
			wantReasoning: "secret reasoning",
		},
		{
			name:     "MidContentThink",
			backend:  OpenCode,
			model:    "glm-5.2",
			body:     `{"choices":[{"message":{"role":"assistant","content":"Here <think>kept</think> ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":9}}`,
			frames:   []string{contentFrame("Here <think>kept</think> ok"), finishFrame()},
			wantText: "Here <think>kept</think> ok",
		},
		{
			name:          "OllamaReasoning",
			backend:       OpenCode,
			model:         "qwen3-12k",
			body:          `{"choices":[{"message":{"role":"assistant","reasoning":"ollama is thinking","content":"Hello, world!"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":9}}`,
			frames:        []string{ollamaReasoningFrame("ollama is "), ollamaReasoningFrame("thinking"), contentFrame("Hello, "), contentFrame("world!"), finishFrame()},
			wantText:      "Hello, world!",
			wantReasoning: "ollama is thinking",
		},
		{
			name:          "ToolCallNilContent",
			backend:       OpenCode,
			model:         "m",
			body:          `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"1","type":"function","function":{"name":"bash","arguments":"{}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":3}}`,
			frames:        []string{`{"choices":[{"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"1","type":"function","function":{"name":"bash","arguments":""}}]}}]}`, `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{}"}}]}}]}`, `{"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":3}}`},
			wantToolName:  "bash",
			wantToolInput: "{}",
		},
		{
			name:          "ToolCallEmptyArguments",
			backend:       OpenCode,
			model:         "glm-5.2",
			body:          `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"only","type":"function","function":{"name":"now","arguments":""}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":3}}`,
			frames:        []string{toolCallFrame(0, "only", "now", ""), toolFinishFrame()},
			wantToolName:  "now",
			wantToolInput: "{}",
		},
		{
			name:          "ToolCallSpaceArguments",
			backend:       OpenCode,
			model:         "glm-5.2",
			body:          `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"only","type":"function","function":{"name":"now","arguments":"   "}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":3}}`,
			frames:        []string{toolCallFrame(0, "only", "now", "   "), toolFinishFrame()},
			wantToolName:  "now",
			wantToolInput: "{}",
		},
		{
			name:          "ToolCallLineTabArguments",
			backend:       OpenCode,
			model:         "glm-5.2",
			body:          `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"only","type":"function","function":{"name":"now","arguments":"\n\t"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":3}}`,
			frames:        []string{toolCallFrame(0, "only", "now", "\n\t"), toolFinishFrame()},
			wantToolName:  "now",
			wantToolInput: "{}",
		},
		{
			name:          "ToolNameHarmonyLeak",
			backend:       OpenRouter,
			model:         "gpt-oss-120b",
			body:          `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_0","type":"function","function":{"name":"tool_search<|channel|>commentary","arguments":"{\"q\":\"test\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":11,"completion_tokens":22}}`,
			frames:        []string{toolCallFrame(0, "call_0", "tool_search", ""), toolCallFrame(0, "", "<|channel|>commentary", `{"q":"test"}`), toolFinishFrame()},
			wantToolName:  "tool_search",
			wantToolInput: `{"q":"test"}`,
		},
		{
			name:        "StripsCJK",
			backend:     OpenCode,
			model:       "glm-5.2",
			body:        `{"choices":[{"message":{"role":"assistant","content":"答案: done 世界"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":5}}`,
			frames:      []string{contentFrame("答案: "), contentFrame("done 世界"), finishFrame()},
			wantCJKFree: true,
		},
	}
	modes := []string{"Complete", "Stream"}
	for _, tt := range tests {
		for _, mode := range modes {
			t.Run(tt.name+mode, func(t *testing.T) {
				var (
					streamed strings.Builder
					resp     *Response
					err      error
				)
				if mode == "Complete" {
					srv := jsonServer(t, tt.body)
					o := mustOpenAI(t, srv.Client(), srv.URL, tt.model, 1.0, testSampling{}, 0, tt.backend, "")
					resp, err = o.Complete(t.Context(), &Request{MaxTokens: 16})
				} else {
					srv := sseServer(t, tt.frames)
					o := mustOpenAI(t, srv.Client(), srv.URL, tt.model, 1.0, testSampling{}, 0, tt.backend, "")
					resp, err = o.StreamComplete(t.Context(), &Request{MaxTokens: 16}, func(delta string) { streamed.WriteString(delta) })
				}
				if err != nil {
					t.Fatalf("%s: %v", mode, err)
				}
				if tt.wantCJKFree {
					if got, want := hasCJK(resp.Text), false; got != want {
						t.Errorf("hasCJK(Text) = %t, want %t", got, want)
					}
					if got, want := strings.Contains(resp.Text, "done"), true; got != want {
						t.Errorf("Text contains done = %t, want %t", got, want)
					}
				} else if got, want := resp.Text, tt.wantText; got != want {
					t.Errorf("Text = %q, want %q", got, want)
				}
				if got, want := resp.Message.Text, resp.Text; got != want {
					t.Errorf("Message.Text = %q, want %q", got, want)
				}
				if got, want := resp.Reasoning, tt.wantReasoning; got != want {
					t.Errorf("Reasoning = %q, want %q", got, want)
				}
				if mode == "Stream" && !tt.wantCJKFree {
					if got, want := streamed.String(), tt.wantText; got != want {
						t.Errorf("streamed = %q, want %q", got, want)
					}
				}
				if tt.wantToolName != "" {
					if got, want := len(resp.ToolCalls), 1; got != want {
						t.Fatalf("ToolCalls = %d, want %d", got, want)
					}
					if got, want := resp.ToolCalls[0].Name, tt.wantToolName; got != want {
						t.Errorf("tool name = %q, want %q", got, want)
					}
					if got, want := string(resp.ToolCalls[0].Input), tt.wantToolInput; got != want {
						t.Errorf("tool input = %q, want %q", got, want)
					}
				}
			})
		}
	}
}

func TestOpenAIStopReason(t *testing.T) {
	tests := []struct {
		finish string
		want   StopReason
	}{
		{"tool_calls", StopToolUse},
		{"function_call", StopToolUse},
		{"length", StopMaxTokens},
		{"stop", StopEndTurn},
		{"content_filter", StopOther},
		{"", StopOther},
	}
	for _, tt := range tests {
		if got := openAIStopReason(tt.finish); got != tt.want {
			t.Errorf("openAIStopReason(%q) = %v, want %v", tt.finish, got, tt.want)
		}
	}
}

func TestCompleteIncompleteBodyRetainsIdentity(t *testing.T) {
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(GenerationIDHeader, "yah-123")
		w.Header().Set("X-Generation-ID", "gen-123")
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"gen-123"`))
	}))
	o := mustOpenAI(t, srv.Client(), srv.URL, "model", 1, testSampling{}, 0, OpenRouter, "")
	resp, err := o.Complete(t.Context(), &Request{MaxTokens: 16})
	if err == nil {
		t.Fatalf("complete error = nil, want incomplete body error")
	}
	if resp == nil || resp.Provenance == nil {
		t.Fatalf("response provenance = %v, want identity", resp)
	}
	if got, want := resp.Provenance.GenerationID, "gen-123"; got != want {
		t.Errorf("generation ID = %q, want %q", got, want)
	}
	if got, want := resp.Provenance.YahGenerationID, "yah-123"; got != want {
		t.Errorf("yah generation ID = %q, want %q", got, want)
	}
}

func TestCompleteDecodeFailureRetainsIdentity(t *testing.T) {
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(GenerationIDHeader, "yah-decode")
		w.Header().Set("X-Generation-ID", "gen-decode")
		_, _ = w.Write([]byte(`{"choices":`))
	}))
	o := mustOpenAI(t, srv.Client(), srv.URL, "model", 1, testSampling{}, 0, OpenRouter, "")
	resp, err := o.Complete(t.Context(), &Request{MaxTokens: 16})
	if err == nil {
		t.Fatalf("complete error = nil, want decode error")
	}
	if resp == nil || resp.Provenance == nil {
		t.Fatalf("response provenance = %v, want identity", resp)
	}
	if got, want := resp.Provenance.GenerationID, "gen-decode"; got != want {
		t.Errorf("generation ID = %q, want %q", got, want)
	}
	if got, want := resp.Provenance.YahGenerationID, "yah-decode"; got != want {
		t.Errorf("yah generation ID = %q, want %q", got, want)
	}
}

func TestCompleteUsageDecodeFailureRetainsResponse(t *testing.T) {
	body := `{"id":"gen-usage","provider":"Novita","choices":[{"message":{"role":"assistant","content":"partial answer","reasoning_content":"thought","refusal":"declined","tool_calls":[{"id":"call-1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},"finish_reason":"stop","native_finish_reason":"eos"}],"usage":{"prompt_tokens":"invalid"}}`
	srv := jsonServer(t, body, "yah-usage")
	o := mustOpenAI(t, srv.Client(), srv.URL, "model", 1, testSampling{}, 0, OpenRouter, "")
	resp, err := o.Complete(t.Context(), &Request{MaxTokens: 16})
	if err == nil {
		t.Fatalf("complete error = nil, want usage decode error")
	}
	if resp == nil || resp.Provenance == nil {
		t.Fatalf("response provenance = %v, want populated", resp)
	}
	if got, want := resp.Provenance.Provider, "Novita"; got != want {
		t.Errorf("provider = %q, want %q", got, want)
	}
	if got, want := resp.Provenance.GenerationID, "gen-usage"; got != want {
		t.Errorf("generation id = %q, want %q", got, want)
	}
	if got, want := resp.Provenance.YahGenerationID, "yah-usage"; got != want {
		t.Errorf("yah generation id = %q, want %q", got, want)
	}
	if got, want := resp.Provenance.NativeFinishReason, "eos"; got != want {
		t.Errorf("native finish reason = %q, want %q", got, want)
	}
	if got, want := resp.Provenance.Refusal, "declined"; got != want {
		t.Errorf("refusal = %q, want %q", got, want)
	}
	if got, want := resp.Text, "partial answer"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
	if got, want := resp.Message.Text, resp.Text; got != want {
		t.Errorf("message text = %q, want %q", got, want)
	}
	if got, want := resp.Reasoning, "thought"; got != want {
		t.Errorf("reasoning = %q, want %q", got, want)
	}
	if got, want := len(resp.ToolCalls), 1; got != want {
		t.Fatalf("tool calls = %d, want %d", got, want)
	}
	if got, want := len(resp.Message.ToolCalls), 1; got != want {
		t.Fatalf("message tool calls = %d, want %d", got, want)
	}
	if got, want := resp.Message.ToolCalls[0], resp.ToolCalls[0]; got.ID != want.ID || got.Name != want.Name {
		t.Errorf("message tool call = %+v, want %+v", got, want)
	}
}

func TestCompleteNoChoicesRetainsResponse(t *testing.T) {
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(GenerationIDHeader, "yah-empty")
		w.Header().Set(openRouterGenerationIDHeader, "gen-empty")
		writeJSON(t, w, `{"provider":"Novita","error":{"code":401,"message":"denied"},"choices":[]}`)
	}))
	o := mustOpenAI(t, srv.Client(), srv.URL, "model", 1, testSampling{}, 0, OpenRouter, "")
	resp, err := o.Complete(t.Context(), &Request{MaxTokens: 16})
	if err == nil {
		t.Fatalf("complete error = nil, want provider error")
	}
	if resp == nil || resp.Provenance == nil {
		t.Fatalf("response provenance = %v, want populated", resp)
	}
	if got, want := resp.Provenance.Provider, "Novita"; got != want {
		t.Errorf("provider = %q, want %q", got, want)
	}
	if got, want := resp.Provenance.GenerationID, "gen-empty"; got != want {
		t.Errorf("generation id = %q, want %q", got, want)
	}
	if got, want := resp.Provenance.YahGenerationID, "yah-empty"; got != want {
		t.Errorf("yah generation id = %q, want %q", got, want)
	}
	if resp.Provenance.Error == nil {
		t.Fatalf("provider detail = nil, want populated")
	}
	if got, want := resp.Provenance.Error.Code, 401; got != want {
		t.Errorf("provider code = %d, want %d", got, want)
	}
}

type cancelOnRead struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (r *cancelOnRead) Read(p []byte) (int, error) {
	r.cancel()
	return r.ReadCloser.Read(p)
}

func TestCompleteCanceledBodyRetainsIdentity(t *testing.T) {
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(GenerationIDHeader, "yah-456")
		w.Header().Set("X-Generation-ID", "gen-456")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := srv.Client()
	base := client.Transport
	client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := base.RoundTrip(req)
		if resp != nil {
			resp.Body = &cancelOnRead{ReadCloser: resp.Body, cancel: cancel}
		}
		return resp, err
	})
	o := mustOpenAI(t, client, srv.URL, "model", 1, testSampling{}, 0, OpenRouter, "")
	resp, err := o.Complete(ctx, &Request{MaxTokens: 16})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("complete error = %v, want %v", err, context.Canceled)
	}
	if resp == nil || resp.Provenance == nil {
		t.Fatalf("response provenance = %v, want identity", resp)
	}
	if got, want := resp.Provenance.GenerationID, "gen-456"; got != want {
		t.Errorf("generation ID = %q, want %q", got, want)
	}
	if got, want := resp.Provenance.YahGenerationID, "yah-456"; got != want {
		t.Errorf("yah generation ID = %q, want %q", got, want)
	}
}

func TestCompleteCapturesProvenance(t *testing.T) {
	body := `{
		"id": "gen-abc123",
		"provider": "Novita",
		"choices": [{
			"message": {
				"role": "assistant",
				"content": "",
				"refusal": "declined"
			},
			"finish_reason": "stop",
			"native_finish_reason": "eos",
			"error": {
				"code": 502,
				"message": "endpoint fault",
				"metadata": {"error_type": "server", "provider_code": 9007199254740993}
			}
		}],
		"usage": {"prompt_tokens": 7, "completion_tokens": 1}
	}`
	srv := jsonServer(t, body, "yah-json")
	o := mustOpenAI(t, srv.Client(), srv.URL, "deepseek/deepseek-v4-flash-0731", 1.0, testSampling{}, 0, OpenRouter, "")

	resp, err := o.Complete(t.Context(), &Request{MaxTokens: 16})
	if !errors.Is(err, ErrProviderResponse) {
		t.Fatalf("Complete error = %v, want ErrProviderResponse", err)
	}
	p := resp.Provenance
	if p == nil {
		t.Fatal("resp.Provenance = nil, want populated")
	}
	if got, want := p.Provider, "Novita"; got != want {
		t.Errorf("Provider = %q, want %q", got, want)
	}
	if got, want := p.GenerationID, "gen-abc123"; got != want {
		t.Errorf("GenerationID = %q, want %q", got, want)
	}
	if got, want := p.YahGenerationID, "yah-json"; got != want {
		t.Errorf("YahGenerationID = %q, want %q", got, want)
	}
	if got, want := p.NativeFinishReason, "eos"; got != want {
		t.Errorf("NativeFinishReason = %q, want %q", got, want)
	}
	if got, want := p.Refusal, "declined"; got != want {
		t.Errorf("Refusal = %q, want %q", got, want)
	}
	if p.Error == nil {
		t.Fatal("Provenance.Error = nil, want populated")
	}
	if got, want := p.Error.Code, 502; got != want {
		t.Errorf("Error.Code = %d, want %d", got, want)
	}
	if got, want := p.Error.Type, "server"; got != want {
		t.Errorf("Error.Type = %q, want %q", got, want)
	}
	if got, want := p.Error.Upstream, "9007199254740993"; got != want {
		t.Errorf("Error.Upstream = %q, want %q", got, want)
	}
}

func TestInBandProviderErrorReturnsPartialResponse(t *testing.T) {
	body := `{
		"id": "gen-failed",
		"provider": "Fireworks",
		"choices": [{
			"message": {"role": "assistant", "content": "partial answer"},
			"finish_reason": "stop",
			"error": {"code": 502, "message": "upstream failed", "metadata": {"error_type": "provider_unavailable"}}
		}],
		"usage": {"prompt_tokens": 7, "completion_tokens": 3}
	}`
	srv := jsonServer(t, body)
	o := mustOpenAI(t, srv.Client(), srv.URL, "deepseek/deepseek-v4-flash-0731", 1.0, testSampling{}, 0, OpenRouter, "")

	resp, err := o.Complete(t.Context(), &Request{MaxTokens: 16})
	if !errors.Is(err, ErrProviderResponse) {
		t.Fatalf("Complete error = %v, want ErrProviderResponse", err)
	}
	providerErr, ok := errors.AsType[*ProviderResponseError](err)
	if !ok {
		t.Fatalf("Complete error type = %T, want *ProviderResponseError", err)
	}
	if got, want := providerErr.Detail.Type, "provider_unavailable"; got != want {
		t.Errorf("provider error type = %q, want %q", got, want)
	}
	if resp == nil {
		t.Fatalf("Complete response = nil, want partial response")
	}
	if got, want := resp.Text, "partial answer"; got != want {
		t.Errorf("response text = %q, want %q", got, want)
	}
	if resp.Provenance == nil || resp.Provenance.Error == nil {
		t.Errorf("response provenance = %#v, want provider error", resp.Provenance)
	}
}

func TestCompleteNilProvenanceWhenAbsent(t *testing.T) {
	body := `{
		"choices": [{
			"message": {"role": "assistant", "content": "Final answer."},
			"finish_reason": "stop"
		}],
		"usage": {"prompt_tokens": 7, "completion_tokens": 9}
	}`
	srv := jsonServer(t, body)
	o := mustOpenAI(t, srv.Client(), srv.URL, "glm-5.2", 1.0, testSampling{}, 0, OpenCode, "")

	resp, err := o.Complete(t.Context(), &Request{MaxTokens: 16})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if resp.Provenance != nil {
		t.Errorf("resp.Provenance = %+v, want nil", resp.Provenance)
	}
}

func TestStreamCapturesProvenance(t *testing.T) {
	frames := []string{
		`{"id":"gen-str9","provider":"DeepInfra","choices":[{"delta":{"role":"assistant","content":"hi"}}]}`,
		`{"id":"gen-str9","provider":"DeepInfra","choices":[{"delta":{},"finish_reason":"stop","native_finish_reason":"eos","error":{"code":500,"message":"mid-stream fault","metadata":{"error_type":"server","provider_code":"upstream_502"}}}],"usage":{"prompt_tokens":3,"completion_tokens":5}}`,
	}
	srv := sseServer(t, frames, "yah-stream")
	o := mustOpenAI(t, srv.Client(), srv.URL, "deepseek/deepseek-v4-flash-0731", 1.0, testSampling{}, 0, OpenRouter, "")

	resp, err := o.StreamComplete(t.Context(), &Request{MaxTokens: 16}, nil)
	if !errors.Is(err, ErrProviderResponse) {
		t.Fatalf("StreamComplete error = %v, want ErrProviderResponse", err)
	}
	p := resp.Provenance
	if p == nil {
		t.Fatal("resp.Provenance = nil, want populated")
	}
	if got, want := p.Provider, "DeepInfra"; got != want {
		t.Errorf("Provider = %q, want %q", got, want)
	}
	if got, want := p.GenerationID, "gen-str9"; got != want {
		t.Errorf("GenerationID = %q, want %q", got, want)
	}
	if got, want := p.YahGenerationID, "yah-stream"; got != want {
		t.Errorf("YahGenerationID = %q, want %q", got, want)
	}
	if got, want := p.NativeFinishReason, "eos"; got != want {
		t.Errorf("NativeFinishReason = %q, want %q", got, want)
	}
	if p.Error == nil {
		t.Fatal("Provenance.Error = nil, want populated")
	}
	if got, want := p.Error.Upstream, "upstream_502"; got != want {
		t.Errorf("Error.Upstream = %q, want %q", got, want)
	}
}

const recoveredBody = `{
	"id": "gen-ok",
	"provider": "Together",
	"choices": [{
		"message": {"role": "assistant", "content": "recovered"},
		"finish_reason": "stop"
	}],
	"usage": {"prompt_tokens": 5, "completion_tokens": 2}
}`

// inBandErrorFrame is the #1139 shape:
// a mid-stream error object on an HTTP
// 200 stream.
func inBandErrorFrame(code int) string {
	return fmt.Sprintf(`{"id":"gen-err","provider":"Together","choices":[{"delta":{},"finish_reason":"error","error":{"code":%d,"message":"upstream failed","metadata":{"error_type":"provider_unavailable"}}}]}`, code)
}

func inBandErrorBody(code int, text string) string {
	return fmt.Sprintf(`{
		"id": "gen-err",
		"provider": "Together",
		"choices": [{
			"message": {"role": "assistant", "content": %q},
			"finish_reason": "error",
			"error": {"code": %d, "message": "upstream failed", "metadata": {"error_type": "provider_unavailable"}}
		}],
		"usage": {"prompt_tokens": 5, "completion_tokens": 0}
	}`, text, code)
}

func TestStreamFinishReasonErrorWithoutErrorObject(t *testing.T) {
	// #1143: finish_reason "error" alone
	// must not pass as reasoning-only
	// completion.
	frames := []string{
		reasoningFrame("weighing the options"),
		`{"id":"gen-1143","provider":"Together","choices":[{"delta":{},"finish_reason":"error"}]}`,
	}
	srv, counter := countingProviderServer(t, func(w http.ResponseWriter) {
		writeSSE(t, w, frames)
	}, func(w http.ResponseWriter) {
		writeJSON(t, w, recoveredBody)
	})
	o := mustOpenAI(t, srv.Client(), srv.URL, "deepseek/deepseek-v4-pro-0813", 1.0, testSampling{}, time.Millisecond, OpenRouter, "")

	resp, err := o.StreamComplete(t.Context(), &Request{MaxTokens: 16}, nil)
	if !errors.Is(err, ErrProviderResponse) {
		t.Fatalf("StreamComplete error = %v, want ErrProviderResponse", err)
	}
	if resp.Provenance == nil || resp.Provenance.Error == nil {
		t.Fatalf("resp.Provenance = %#v, want provider error", resp.Provenance)
	}
	if got, want := resp.Provenance.Error.Message, "finish_reason=error"; got != want {
		t.Errorf("Error.Message = %q, want %q", got, want)
	}
	if got, want := resp.Provenance.Error.Code, 0; got != want {
		t.Errorf("Error.Code = %d, want %d", got, want)
	}
	if got, want := resp.Text, ""; got != want {
		t.Errorf("resp.Text = %q, want %q", got, want)
	}
	if streams, completes := counter.counts(); streams != 1 || completes != 0 {
		t.Errorf("attempts = %d streams, %d completes; want 1, 0", streams, completes)
	}
}

func TestCompleteFinishReasonErrorWithoutErrorObject(t *testing.T) {
	body := `{
		"id": "gen-1143",
		"provider": "Together",
		"choices": [{
			"message": {"role": "assistant", "content": ""},
			"finish_reason": "error"
		}],
		"usage": {"prompt_tokens": 5, "completion_tokens": 0}
	}`
	srv, counter := countingProviderServer(t, func(w http.ResponseWriter) {
		t.Errorf("unexpected streaming request")
	}, func(w http.ResponseWriter) {
		writeJSON(t, w, body)
	})
	o := mustOpenAI(t, srv.Client(), srv.URL, "deepseek/deepseek-v4-pro-0813", 1.0, testSampling{}, time.Millisecond, OpenRouter, "")

	resp, err := o.Complete(t.Context(), &Request{MaxTokens: 16})
	if !errors.Is(err, ErrProviderResponse) {
		t.Fatalf("Complete error = %v, want ErrProviderResponse", err)
	}
	if resp.Provenance == nil || resp.Provenance.Error == nil {
		t.Fatalf("resp.Provenance = %#v, want provider error", resp.Provenance)
	}
	if got, want := resp.Provenance.Error.Message, "finish_reason=error"; got != want {
		t.Errorf("Error.Message = %q, want %q", got, want)
	}
	if _, completes := counter.counts(); completes != 1 {
		t.Errorf("attempts = %d, want 1", completes)
	}
}

func TestRetryableProviderResponse(t *testing.T) {
	providerErr := func(code int) error {
		return &ProviderResponseError{Detail: ProviderError{Code: code, Message: "upstream failed"}}
	}
	cases := []struct {
		name string
		resp *Response
		err  error
		want bool
	}{
		{name: "NilResponse", err: providerErr(502)},
		{name: "NoError", resp: new(Response)},
		{
			name: "OtherError",
			resp: new(Response),
			err:  ErrIncompleteStream,
		},
		{
			name: "TextEmitted",
			resp: &Response{Text: " partial "},
			err:  providerErr(502),
		},
		{
			name: "ToolCallEmitted",
			resp: &Response{ToolCalls: []ToolCall{{Name: "read"}}},
			err:  providerErr(502),
		},
		{
			name: "SynthesizedNoCode",
			resp: new(Response),
			err:  &ProviderResponseError{Detail: ProviderError{Message: "finish_reason=error"}},
		},
		{
			name: "ClientError",
			resp: new(Response),
			err:  providerErr(400),
		},
		{
			name: "TooManyRequests",
			resp: new(Response),
			err:  providerErr(429),
			want: true,
		},
		{
			name: "ServerError",
			resp: new(Response),
			err:  providerErr(503),
			want: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := retryableProviderResponse(tc.resp, tc.err); got != tc.want {
				t.Errorf("retryableProviderResponse = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestStreamCompleteRetriesNonStreaming(t *testing.T) {
	cases := []struct {
		name          string
		frames        []string
		wantProvider  bool
		wantStreams   int
		wantCompletes int
		wantText      string
		wantEmitted   bool
	}{
		{
			name:          "RetryableBeforeOutput",
			frames:        []string{inBandErrorFrame(502)},
			wantStreams:   1,
			wantCompletes: 1,
			wantText:      "recovered",
		},
		{
			name:          "IncompleteStream",
			frames:        []string{contentFrame("partial answer")},
			wantStreams:   1,
			wantCompletes: 1,
			wantText:      "recovered",
			wantEmitted:   true,
		},
		{
			name:          "NonRetryable",
			frames:        []string{inBandErrorFrame(400)},
			wantProvider:  true,
			wantStreams:   1,
			wantCompletes: 0,
		},
		{
			name:          "AfterVisibleText",
			frames:        []string{contentFrame("partial answer"), inBandErrorFrame(502)},
			wantProvider:  true,
			wantStreams:   1,
			wantCompletes: 0,
			wantText:      "partial answer",
			wantEmitted:   true,
		},
		{
			// The stripped text is not what the
			// callback saw: CJK output reaches the
			// TUI and leaves resp.Text empty, so
			// the retry must be refused on emission
			// rather than on resp.Text.
			name:          "AfterStrippedVisibleText",
			frames:        []string{contentFrame("日本語"), inBandErrorFrame(502)},
			wantProvider:  true,
			wantStreams:   1,
			wantCompletes: 0,
			wantEmitted:   true,
		},
		{
			name: "AfterToolCall",
			frames: []string{
				`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}}]}}]}`,
				inBandErrorFrame(502),
			},
			wantProvider:  true,
			wantStreams:   1,
			wantCompletes: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, counter := countingProviderServer(t, func(w http.ResponseWriter) {
				writeSSE(t, w, tc.frames)
			}, func(w http.ResponseWriter) {
				writeJSON(t, w, recoveredBody)
			})
			o := mustOpenAI(t, srv.Client(), srv.URL, "deepseek/deepseek-v4-pro-0813", 1.0, testSampling{}, time.Millisecond, OpenRouter, "")

			var deltas []string
			cb := func(delta string) { deltas = append(deltas, delta) }
			resp, err := o.StreamComplete(t.Context(), &Request{MaxTokens: 16}, cb)
			if got := errors.Is(err, ErrProviderResponse); got != tc.wantProvider {
				t.Errorf("ErrProviderResponse = %v, want %v (err = %v)", got, tc.wantProvider, err)
			}
			if got := resp.Text; got != tc.wantText {
				t.Errorf("resp.Text = %q, want %q", got, tc.wantText)
			}
			if got := len(deltas) > 0; got != tc.wantEmitted {
				t.Errorf("callback emitted = %v, want %v (deltas = %q)", got, tc.wantEmitted, deltas)
			}
			if streams, completes := counter.counts(); streams != tc.wantStreams || completes != tc.wantCompletes {
				t.Errorf("attempts = %d streams, %d completes; want %d, %d", streams, completes, tc.wantStreams, tc.wantCompletes)
			}
		})
	}
}

func TestStreamCompleteFailedFallbackDoesNotReissue(t *testing.T) {
	var completes int
	srv, counter := countingProviderServer(t, func(w http.ResponseWriter) {
		writeSSE(t, w, []string{inBandErrorFrame(502)})
	}, func(w http.ResponseWriter) {
		completes++
		if completes > 1 {
			writeJSON(t, w, recoveredBody)
			return
		}
		writeJSON(t, w, inBandErrorBody(502, ""))
	})
	o := mustOpenAI(t, srv.Client(), srv.URL, "deepseek/deepseek-v4-pro-0813", 1.0, testSampling{}, time.Millisecond, OpenRouter, "")

	resp, err := o.StreamComplete(t.Context(), &Request{MaxTokens: 16}, nil)
	// In-band failures cost one stream and one completion; return the fallback
	// response.
	if streams, completions := counter.counts(); streams != 1 || completions != 1 {
		t.Errorf("attempts = %d streams, %d completions; want 1, 1", streams, completions)
	}
	if !errors.Is(err, ErrProviderResponse) {
		t.Errorf("StreamComplete error = %v, want ErrProviderResponse", err)
	}
	if got, want := resp.Text, ""; got != want {
		t.Errorf("resp.Text = %q, want %q", got, want)
	}
}

func TestCompleteRetriesInBandProviderError(t *testing.T) {
	cases := []struct {
		name         string
		first        string
		wantProvider bool
		wantAttempts int
		wantText     string
	}{
		{
			name:         "RetryableBeforeOutput",
			first:        inBandErrorBody(502, ""),
			wantAttempts: 2,
			wantText:     "recovered",
		},
		{
			name:         "NonRetryable",
			first:        inBandErrorBody(400, ""),
			wantProvider: true,
			wantAttempts: 1,
		},
		{
			name:         "AfterVisibleText",
			first:        inBandErrorBody(502, "partial answer"),
			wantProvider: true,
			wantAttempts: 1,
			wantText:     "partial answer",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts int
			srv, counter := countingProviderServer(t, func(w http.ResponseWriter) {
				t.Errorf("unexpected streaming request")
			}, func(w http.ResponseWriter) {
				attempts++
				if attempts == 1 {
					writeJSON(t, w, tc.first)
					return
				}
				writeJSON(t, w, recoveredBody)
			})
			o := mustOpenAI(t, srv.Client(), srv.URL, "deepseek/deepseek-v4-pro-0813", 1.0, testSampling{}, time.Millisecond, OpenRouter, "")

			resp, err := o.Complete(t.Context(), &Request{MaxTokens: 16})
			if got := errors.Is(err, ErrProviderResponse); got != tc.wantProvider {
				t.Errorf("ErrProviderResponse = %v, want %v (err = %v)", got, tc.wantProvider, err)
			}
			if got := resp.Text; got != tc.wantText {
				t.Errorf("resp.Text = %q, want %q", got, tc.wantText)
			}
			if _, completes := counter.counts(); completes != tc.wantAttempts {
				t.Errorf("attempts = %d, want %d", completes, tc.wantAttempts)
			}
		})
	}
}

func TestCompleteSurfacesErrorBody(t *testing.T) {
	body := `{"error":{"message":"upstream overloaded","type":"server_error"}}`
	srv := jsonServer(t, body)
	o := mustOpenAI(t, srv.Client(), srv.URL, "glm-5.2", 1.0, testSampling{}, 0, OpenCode, "")

	_, err := o.Complete(t.Context(), &Request{MaxTokens: 16})
	if err == nil {
		t.Fatal("Complete: want error, got nil")
	}
	var ae *apiBodyError
	if !errors.As(err, &ae) {
		t.Fatalf("errors.As: want *apiBodyError, got %T", err)
	}
	if ae.Message != "upstream overloaded" {
		t.Errorf("Message = %q, want %q", ae.Message, "upstream overloaded")
	}
}

func TestStreamCapturesReasoningContent(t *testing.T) {
	frames := []string{
		reasoningFrame("let me think about this"),
		reasoningFrame(" carefully"),
		contentFrame("Hello, "),
		contentFrame("world!"),
		finishFrame(),
	}
	srv := sseServer(t, frames)
	o := mustOpenAI(t, srv.Client(), srv.URL, "glm-5.2", 1.0, testSampling{}, 0, OpenCode, "")

	var streamed strings.Builder
	resp, err := o.StreamComplete(t.Context(), &Request{MaxTokens: 16}, func(d string) {
		streamed.WriteString(d)
	})
	if err != nil {
		t.Fatalf("StreamComplete: %v", err)
	}
	if resp.Text != "Hello, world!" {
		t.Errorf("resp.Text = %q, want %q", resp.Text, "Hello, world!")
	}
	if streamed.String() != "Hello, world!" {
		t.Errorf("streamed = %q, want %q", streamed.String(), "Hello, world!")
	}
	if resp.Reasoning != "let me think about this carefully" {
		t.Errorf("resp.Reasoning = %q, want %q", resp.Reasoning, "let me think about this carefully")
	}
}

// captureRequest spins up a server that records the raw request
// body sent to /v1/chat/completions and replies with a minimal
// valid completion so the caller's Complete returns cleanly.
func captureRequest(t *testing.T) (*httptest.Server, *[]byte) {
	t.Helper()
	var captured []byte
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			return
		}
		captured = data
		if _, err := fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`); err != nil {
			t.Errorf("write body: %v", err)
		}
	}))

	return srv, &captured
}

// captureSSERequest records the request body and then emits a
// single finish frame, for asserting the request shape of a
// streaming call.
func captureSSERequest(t *testing.T) (*httptest.Server, *[]byte) {
	t.Helper()
	var captured []byte
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			return
		}
		captured = data
		w.Header().Set("Content-Type", "text/event-stream")
		fl, ok := w.(http.Flusher)
		if !ok {
			t.Errorf("response writer is not a flusher")
			return
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", finishFrame()); err != nil {
			t.Errorf("write frame: %v", err)
			return
		}
		fl.Flush()
		if _, err := fmt.Fprint(w, "data: [DONE]\n\n"); err != nil {
			t.Errorf("write done: %v", err)
		}
	}))

	return srv, &captured
}

func TestOpenRouterRequestBody(t *testing.T) {
	srv, captured := captureRequest(t)
	o := mustOpenAI(t, srv.Client(), srv.URL, "qwen-think", 0.7, testSampling{}, 0, OpenRouter, "high")

	if _, err := o.Complete(t.Context(), &Request{MaxTokens: 8}); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	var body map[string]jsontext.Value
	if err := json.Unmarshal(*captured, &body); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	if got, want := dataCollection(t, body), "deny"; got != want {
		t.Errorf("provider.data_collection = %q, want %q", got, want)
	}
	if r := string(body["reasoning"]); r != `{"effort":"high"}` {
		t.Errorf("reasoning = %s, want {\"effort\":\"high\"}", r)
	}
	if _, ok := body["thinking"]; ok {
		t.Errorf("openrouter request carries thinking key: %s", *captured)
	}
}

// dataCollection extracts provider.data_collection from a decoded request
// body, the OpenRouter privacy flag. It returns "" when the provider object
// or the field is absent so callers can assert presence.
func dataCollection(t *testing.T, body map[string]jsontext.Value) string {
	t.Helper()
	raw, ok := body["provider"]
	if !ok {
		return ""
	}
	var prov struct {
		DataCollection string `json:"data_collection"`
	}
	if err := json.Unmarshal(raw, &prov); err != nil {
		t.Fatalf("unmarshal provider: %v", err)
	}
	return prov.DataCollection
}

func TestOpenRouterRequestBodyNoThinking(t *testing.T) {
	srv, captured := captureRequest(t)
	o := mustOpenAI(t, srv.Client(), srv.URL, "qwen-think", 0.7, testSampling{}, 0, OpenRouter, "")

	if _, err := o.Complete(t.Context(), &Request{MaxTokens: 8}); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	var body map[string]jsontext.Value
	if err := json.Unmarshal(*captured, &body); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	if got, want := dataCollection(t, body), "deny"; got != want {
		t.Errorf("provider.data_collection = %q, want %q", got, want)
	}
	if _, ok := body["reasoning"]; ok {
		t.Errorf("reasoning emitted with reasoning off: %s", *captured)
	}
}

func TestOpenRouterRequireParametersWire(t *testing.T) {
	cases := []struct {
		name     string
		sampling testSampling
		want     bool
	}{
		{
			name:     "TopK",
			sampling: testSampling{TopK: new(20)},
			want:     true,
		},
		{
			name:     "MinP",
			sampling: testSampling{MinP: new(0.05)},
			want:     true,
		},
		{
			name:     "TopPOnly",
			sampling: testSampling{TopP: new(0.9)},
			want:     false,
		},
		{
			name:     "None",
			sampling: testSampling{},
			want:     false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, captured := captureRequest(t)
			o := mustOpenAI(t, srv.Client(), srv.URL, "glm-5.2", 0.7, c.sampling, 0, OpenRouter, "")
			if _, err := o.Complete(t.Context(), &Request{MaxTokens: 8}); err != nil {
				t.Fatalf("Complete: %v", err)
			}
			body := unmarshalBody(t, *captured)
			if got, want := requireParameters(t, body), c.want; got != want {
				t.Errorf("provider.require_parameters = %v, want %v", got, want)
			}
		})
	}
}

// requireParameters extracts provider.require_parameters from a decoded
// request body. It returns false when the provider object or the field is
// absent, which is the omitempty-off state callers assert against.
func requireParameters(t *testing.T, body map[string]jsontext.Value) bool {
	t.Helper()
	raw, ok := body["provider"]
	if !ok {
		return false
	}
	var prov struct {
		RequireParameters bool `json:"require_parameters"`
	}
	if err := json.Unmarshal(raw, &prov); err != nil {
		t.Fatalf("unmarshal provider: %v", err)
	}
	return prov.RequireParameters
}

func unmarshalBody(t *testing.T, captured []byte) map[string]jsontext.Value {
	t.Helper()
	var body map[string]jsontext.Value
	if err := json.Unmarshal(captured, &body); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	return body
}

func TestMaxTokensField(t *testing.T) {
	srv, captured := captureRequest(t)
	o := mustOpenAI(t, srv.Client(), srv.URL, "qwen3-12k", 0.7, testSampling{}, 0, OpenCode, "")

	if _, err := o.Complete(t.Context(), &Request{MaxTokens: 4096}); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	var body map[string]jsontext.Value
	if err := json.Unmarshal(*captured, &body); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	if got, want := string(body["max_tokens"]), "4096"; got != want {
		t.Errorf("max_tokens = %s, want %s", got, want)
	}
}

func TestStreamMidDropRetriesThenSucceeds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls == 1 {
				// First attempt: stream drops without finish_reason.
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set(GenerationIDHeader, "yah-stream-attempt")
				w.WriteHeader(http.StatusOK)
				fl := w.(http.Flusher)
				fmt.Fprintf(w, "data: %s\n\n", contentFrame("partial"))
				fl.Flush()
				return
			}
			// Retry arrives as non-streaming Complete; return
			// valid JSON.
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(GenerationIDHeader, "yah-json-fallback")
			fmt.Fprint(w, `{"id":"gen-json-fallback","choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1}}`)
		}))
		o := mustOpenAI(t, srv.Client(), srv.URL, "glm-5.2", 1.0, testSampling{}, time.Millisecond, OpenCode, "")

		resp, err := o.StreamComplete(t.Context(), &Request{MaxTokens: 16}, nil)
		if err != nil {
			t.Fatalf("StreamComplete: got %v, want nil", err)
		}
		if got, want := calls, 2; got != want {
			t.Errorf("request attempts: got %d, want %d", got, want)
		}
		if got, want := resp.Text, "ok"; got != want {
			t.Errorf("resp.Text = %q, want %q", got, want)
		}
		if resp.Provenance == nil {
			t.Fatalf("resp.Provenance = nil, want populated")
		}
		if got, want := resp.Provenance.GenerationID, "gen-json-fallback"; got != want {
			t.Errorf("GenerationID = %q, want %q", got, want)
		}
		if got, want := resp.Provenance.YahGenerationID, "yah-json-fallback"; got != want {
			t.Errorf("YahGenerationID = %q, want %q", got, want)
		}
	})
}

func TestStreamMidDropWithToolCallsRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if calls == 1 {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				fl := w.(http.Flusher)
				fmt.Fprintf(w, "data: %s\n\n", contentFrame("prefix"))
				fmt.Fprintf(w, "data: %s\n\n", toolCallFrame(0, "call_a", "bash", `{"cmd":"ls`))
				fl.Flush()
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_b","type":"function","function":{"name":"bash","arguments":"{\"cmd\":\"ls\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":5,"completion_tokens":3}}`)
		}))
		o := mustOpenAI(t, srv.Client(), srv.URL, "glm-5.2", 1.0, testSampling{}, time.Millisecond, OpenCode, "")

		resp, err := o.StreamComplete(t.Context(), &Request{MaxTokens: 16}, nil)
		if err != nil {
			t.Fatalf("StreamComplete: got %v, want nil", err)
		}
		if got, want := calls, 2; got != want {
			t.Errorf("request attempts: got %d, want %d", got, want)
		}
		if len(resp.ToolCalls) != 1 {
			t.Fatalf("len(resp.ToolCalls) = %d, want 1", len(resp.ToolCalls))
		}
		if got, want := resp.ToolCalls[0].Name, "bash"; got != want {
			t.Errorf("ToolCalls[0].Name = %q, want %q", got, want)
		}
	})
}

type wireMsg struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

func decodeMessages(t *testing.T, captured []byte) []wireMsg {
	t.Helper()
	var body struct {
		Messages []wireMsg `json:"messages"`
	}
	if err := json.Unmarshal(captured, &body); err != nil {
		t.Fatalf("unmarshal body: %v", err)
	}
	return body.Messages
}

func TestUsageCost(t *testing.T) {
	checkOpenRouter := func(t *testing.T, u Usage) {
		t.Helper()
		if got, want := u.Cost, 0.0123; got != want {
			t.Errorf("Cost = %v, want %v", got, want)
		}
		if got, want := u.CostDetails.UpstreamInferenceCost, 0.0058929; got != want {
			t.Errorf("UpstreamInferenceCost = %v, want %v", got, want)
		}
		if got, want := u.ReasoningTokens, 17; got != want {
			t.Errorf("ReasoningTokens = %d, want %d", got, want)
		}
		if got, want := u.CacheWrite, 13; got != want {
			t.Errorf("CacheWrite = %d, want %d", got, want)
		}
	}

	t.Run("Complete", func(t *testing.T) {
		body := `{
			"choices": [{"message": {"role": "assistant", "content": "ok"}, "finish_reason": "stop"}],
			"usage": {
				"prompt_tokens": 31,
				"completion_tokens": 42,
				"prompt_tokens_details": {"cached_tokens": 7, "cache_write_tokens": 13},
				"completion_tokens_details": {"reasoning_tokens": 17},
				"cost": 0.0123,
				"cost_details": {"upstream_inference_cost": 0.0058929}
			}
		}`
		srv := jsonServer(t, body)
		o := mustOpenAI(t, srv.Client(), srv.URL, "glm-5.2", 1.0, testSampling{}, 0, OpenRouter, "")

		resp, err := o.Complete(t.Context(), &Request{MaxTokens: 16})
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		checkOpenRouter(t, resp.Usage)
	})

	t.Run("Stream", func(t *testing.T) {
		final := `{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{` +
			`"prompt_tokens":31,"completion_tokens":42,` +
			`"prompt_tokens_details":{"cached_tokens":7,"cache_write_tokens":13},` +
			`"completion_tokens_details":{"reasoning_tokens":17},` +
			`"cost":0.0123,"cost_details":{"upstream_inference_cost":0.0058929}}}`
		srv := sseServer(t, []string{contentFrame("ok"), final})
		o := mustOpenAI(t, srv.Client(), srv.URL, "glm-5.2", 1.0, testSampling{}, 0, OpenRouter, "")

		resp, err := o.StreamComplete(t.Context(), &Request{MaxTokens: 16}, nil)
		if err != nil {
			t.Fatalf("StreamComplete: %v", err)
		}
		checkOpenRouter(t, resp.Usage)
	})

	t.Run("NoCostOllama", func(t *testing.T) {
		body := `{
			"choices": [{"message": {"role": "assistant", "content": "ok"}, "finish_reason": "stop"}],
			"usage": {"prompt_tokens": 7, "completion_tokens": 9}
		}`
		srv := jsonServer(t, body)
		o := mustOpenAI(t, srv.Client(), srv.URL, "qwen3-12k", 0.7, testSampling{}, 0, OpenCode, "")

		resp, err := o.Complete(t.Context(), &Request{MaxTokens: 16})
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if got, want := resp.Usage.Cost, 0.0; got != want {
			t.Errorf("Cost = %v, want %v", got, want)
		}
		if got, want := resp.Usage.CostDetails.UpstreamInferenceCost, 0.0; got != want {
			t.Errorf("UpstreamInferenceCost = %v, want %v", got, want)
		}
		if got, want := resp.Usage.ReasoningTokens, 0; got != want {
			t.Errorf("ReasoningTokens = %d, want %d", got, want)
		}
		if got, want := resp.Usage.CacheWrite, 0; got != want {
			t.Errorf("CacheWrite = %d, want %d", got, want)
		}
	})
}

func hasCJK(s string) bool { return StripCJK(s) != s }

func TestCompleteLeavesToolCallInputCJK(t *testing.T) {
	body := `{
		"choices": [{
			"message": {
				"role": "assistant",
				"content": "写入 done",
				"tool_calls": [{
					"id": "call_1",
					"type": "function",
					"function": {"name": "tool_write", "arguments": "{\"path\":\"a.txt\",\"content\":\"你好世界\"}"}
				}]
			},
			"finish_reason": "tool_calls"
		}],
		"usage": {"prompt_tokens": 3, "completion_tokens": 5}
	}`
	srv := jsonServer(t, body)
	o := mustOpenAI(t, srv.Client(), srv.URL, "glm-5.2", 1.0, testSampling{}, 0, OpenCode, "")

	resp, err := o.Complete(t.Context(), &Request{MaxTokens: 16})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if hasCJK(resp.Text) {
		t.Errorf("resp.Text = %q, want CJK-free", resp.Text)
	}
	if len(resp.ToolCalls) != 1 {
		t.Fatalf("len(resp.ToolCalls) = %d, want 1", len(resp.ToolCalls))
	}
	if in := string(resp.ToolCalls[0].Input); !strings.Contains(in, "你好世界") {
		t.Errorf("ToolCall.Input = %q, want CJK preserved", in)
	}
}

func reasoningDetailFrame(text string, index int) string {
	return fmt.Sprintf(`{"choices":[{"delta":{"role":"assistant","reasoning":%q,"reasoning_details":[{"type":"reasoning.text","text":%q,"format":"unknown","index":%d}]}}]}`, text, text, index)
}

func detailAsMap(t *testing.T, raw jsontext.Value) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal detail block: %v", err)
	}
	return m
}

func TestStreamReasoningDetailsMerge(t *testing.T) {
	t.Run("FragmentsMergeToCanonical", func(t *testing.T) {
		frames := []string{
			reasoningDetailFrame("The", 0),
			reasoningDetailFrame(" user", 0),
			reasoningDetailFrame(" wants", 0),
			contentFrame("answer"),
			finishFrame(),
		}
		srv := sseServer(t, frames)
		o := mustOpenAI(t, srv.Client(), srv.URL, "deepseek/deepseek-v4-flash-0731", 1.0, testSampling{}, 0, OpenRouter, EffortHigh)

		resp, err := o.StreamComplete(t.Context(), &Request{MaxTokens: 16}, nil)
		if err != nil {
			t.Fatalf("StreamComplete: %v", err)
		}
		if got, want := resp.Reasoning, "The user wants"; got != want {
			t.Errorf("resp.Reasoning = %q, want %q", got, want)
		}
		if got, want := len(resp.Message.Reasoning), 1; got != want {
			t.Fatalf("reasoning blocks: got %d, want %d", got, want)
		}
		block := resp.Message.Reasoning[0]
		if got, want := block.Model, "deepseek/deepseek-v4-flash-0731"; got != want {
			t.Errorf("block model = %q, want %q", got, want)
		}
		if block.Text != "" {
			t.Errorf("block Text = %q, want empty when Detail is present", block.Text)
		}
		got := detailAsMap(t, block.Detail)
		want := map[string]any{"type": "reasoning.text", "text": "The user wants", "format": "unknown", "index": float64(0)}
		if !maps.Equal(got, want) {
			t.Errorf("merged detail = %v, want %v", got, want)
		}
	})

	t.Run("UnknownFieldSurvives", func(t *testing.T) {
		frames := []string{
			reasoningDetailFrame("thinking", 0),
			`{"choices":[{"delta":{"reasoning_details":[{"type":"reasoning.text","signature":"sig\u0031","opaque":{"counter":9007199254740993},"index":0}]}}]}`,
			finishFrame(),
		}
		srv := sseServer(t, frames)
		o := mustOpenAI(t, srv.Client(), srv.URL, "m", 1.0, testSampling{}, 0, OpenRouter, EffortHigh)

		resp, err := o.StreamComplete(t.Context(), &Request{MaxTokens: 16}, nil)
		if err != nil {
			t.Fatalf("StreamComplete: %v", err)
		}
		if got, want := len(resp.Message.Reasoning), 1; got != want {
			t.Fatalf("reasoning blocks: got %d, want %d", got, want)
		}
		var got map[string]jsontext.Value
		if err := json.Unmarshal(resp.Message.Reasoning[0].Detail, &got); err != nil {
			t.Fatalf("Unmarshal detail: %v", err)
		}
		for name, want := range map[string]string{
			"signature": `"sig\u0031"`,
			"opaque":    `{"counter":9007199254740993}`,
			"text":      `"thinking"`,
		} {
			if field := string(got[name]); field != want {
				t.Errorf("merged %s = %s, want %s", name, field, want)
			}
		}
	})

	t.Run("MultiIndexAscending", func(t *testing.T) {
		frames := []string{
			reasoningDetailFrame("first", 0),
			reasoningDetailFrame("second", 1),
			reasoningDetailFrame(" block", 1),
			finishFrame(),
		}
		srv := sseServer(t, frames)
		o := mustOpenAI(t, srv.Client(), srv.URL, "m", 1.0, testSampling{}, 0, OpenRouter, EffortHigh)

		resp, err := o.StreamComplete(t.Context(), &Request{MaxTokens: 16}, nil)
		if err != nil {
			t.Fatalf("StreamComplete: %v", err)
		}
		if got, want := len(resp.Message.Reasoning), 2; got != want {
			t.Fatalf("reasoning blocks: got %d, want %d", got, want)
		}
		if got, want := detailAsMap(t, resp.Message.Reasoning[0].Detail)["text"], "first"; got != want {
			t.Errorf("block[0] text = %v, want %q", got, want)
		}
		if got, want := detailAsMap(t, resp.Message.Reasoning[1].Detail)["text"], "second block"; got != want {
			t.Errorf("block[1] text = %v, want %q", got, want)
		}
		chat := toChatMessages([]Message{resp.Message}, "other-model", OpenRouter)
		if got, want := chat[0].Content, "<yah type=\"reasoning\" model=\"m\">first\nsecond block</yah>"; got != want {
			t.Errorf("foreign-model content = %q, want %q", got, want)
		}
	})

	t.Run("PlaintextOnlyMintsTextBlock", func(t *testing.T) {
		frames := []string{
			reasoningFrame("vllm chain"),
			reasoningFrame(" of thought"),
			contentFrame("done"),
			finishFrame(),
		}
		srv := sseServer(t, frames)
		o := mustOpenAI(t, srv.Client(), srv.URL, "glm-5.2", 1.0, testSampling{}, 0, OpenCode, EffortHigh)

		resp, err := o.StreamComplete(t.Context(), &Request{MaxTokens: 16}, nil)
		if err != nil {
			t.Fatalf("StreamComplete: %v", err)
		}
		if got, want := len(resp.Message.Reasoning), 1; got != want {
			t.Fatalf("reasoning blocks: got %d, want %d", got, want)
		}
		block := resp.Message.Reasoning[0]
		if got, want := block.Text, "vllm chain of thought"; got != want {
			t.Errorf("block Text = %q, want %q", got, want)
		}
		if got, want := block.Model, "glm-5.2"; got != want {
			t.Errorf("block model = %q, want %q", got, want)
		}
		if len(block.Detail) != 0 {
			t.Errorf("block Detail = %s, want empty for plaintext channel", block.Detail)
		}
	})

	t.Run("NoReasoningNoBlocks", func(t *testing.T) {
		frames := []string{contentFrame("plain answer"), finishFrame()}
		srv := sseServer(t, frames)
		o := mustOpenAI(t, srv.Client(), srv.URL, "m", 1.0, testSampling{}, 0, OpenCode, "")

		resp, err := o.StreamComplete(t.Context(), &Request{MaxTokens: 16}, nil)
		if err != nil {
			t.Fatalf("StreamComplete: %v", err)
		}
		if got, want := len(resp.Message.Reasoning), 0; got != want {
			t.Errorf("reasoning blocks: got %d, want %d", got, want)
		}
	})
}

func TestReplayReasoningOnContinuation(t *testing.T) {
	const (
		model     = "deepseek/deepseek-v4-flash-0731"
		detail    = `{"type":"reasoning.text","text":"I should run ls.","format":"unknown","index":0,"signature":"sig_\u0031"}`
		encrypted = `{"type":"reasoning.encrypted","data":"SECRET","index":1}`
	)
	history := func(t *testing.T, blockModel string) []Message {
		t.Helper()
		body := fmt.Sprintf(`{"choices":[{"message":{"role":"assistant","content":"","reasoning":"I should run ls.","reasoning_details":[%s,%s],"tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"cmd\":\"ls\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`, detail, encrypted)
		srv := jsonServer(t, body)
		o := mustOpenAI(t, srv.Client(), srv.URL, blockModel, 1.0, testSampling{}, 0, OpenRouter, EffortHigh)
		resp, err := o.Complete(t.Context(), &Request{MaxTokens: 16, Messages: []Message{UserMessage("list the files")}})
		if err != nil {
			t.Fatalf("Complete history: %v", err)
		}
		persisted, err := json.Marshal(resp.Message, jsontext.PreserveRawStrings(true))
		if err != nil {
			t.Fatal(err)
		}
		var loaded Message
		if err := json.Unmarshal(persisted, &loaded); err != nil {
			t.Fatal(err)
		}
		return []Message{UserMessage("list the files"), loaded, ToolMessage("call_1", "a.go b.go")}
	}
	capture := func(t *testing.T, blockModel string) []map[string]jsontext.Value {
		t.Helper()
		var captured struct {
			Messages []map[string]jsontext.Value `json:"messages"`
		}
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
				return
			}
			if err := json.Unmarshal(data, &captured); err != nil {
				t.Errorf("unmarshal body: %v", err)
				return
			}
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
		}))
		o := mustOpenAI(t, srv.Client(), srv.URL, model, 1.0, testSampling{}, 0, OpenRouter, EffortHigh)
		if _, err := o.Complete(t.Context(), &Request{MaxTokens: 16, Messages: history(t, blockModel)}); err != nil {
			t.Fatalf("Complete: %v", err)
		}
		return captured.Messages
	}

	t.Run("SameModelReplays", func(t *testing.T) {
		messages := capture(t, model)
		if got, want := len(messages), 3; got != want {
			t.Fatalf("wire messages: got %d, want %d", got, want)
		}
		if got, want := string(messages[1]["reasoning_details"]), `[`+detail+`,`+encrypted+`]`; got != want {
			t.Errorf("continuation reasoning_details = %s, want %s", got, want)
		}
	})

	t.Run("ForeignModelPreservesPlaintext", func(t *testing.T) {
		messages := capture(t, "some-other-model")
		if got, want := len(messages), 3; got != want {
			t.Fatalf("wire messages: got %d, want %d", got, want)
		}
		var content string
		if err := json.Unmarshal(messages[1]["content"], &content); err != nil {
			t.Fatal(err)
		}
		if want := "<yah type=\"reasoning\" model=\"some-other-model\">I should run ls.</yah>"; content != want {
			t.Errorf("continuation content = %q, want %q", content, want)
		}
		if got, ok := messages[1]["reasoning_details"]; ok {
			t.Errorf("continuation reasoning_details = %s, want absent for foreign-model blocks", got)
		}
		var calls []openAIToolCall
		if err := json.Unmarshal(messages[1]["tool_calls"], &calls); err != nil {
			t.Fatal(err)
		}
		if len(calls) != 1 || calls[0].ID != "call_1" || calls[0].Function.Name != "bash" || calls[0].Function.Arguments != `{"cmd":"ls"}` {
			t.Errorf("continuation tool calls = %+v", calls)
		}
	})
}

func TestStreamLoopGuardContentTrip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cycle := "abcde"
		total := guardTail + guardScanEvery
		chunk := 64
		loop := strings.Repeat(cycle, total/len(cycle)+1)
		var frames []string
		for sent := 0; sent < total; sent += chunk {
			n := chunk
			if sent+n > total {
				n = total - sent
			}
			frames = append(frames, contentFrame(loop[sent:sent+n]))
		}
		// Extra frames after guard should
		// trip — server keeps writing until
		// disconnect.
		for range 200 {
			frames = append(frames, contentFrame(strings.Repeat(cycle, 20)))
		}
		frames = append(frames, finishFrame())

		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl := w.(http.Flusher)
			for _, f := range frames {
				if _, err := fmt.Fprintf(w, "data: %s\n\n", f); err != nil {
					return
				}
				fl.Flush()
			}
			fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		o := mustOpenAI(t, srv.Client(), srv.URL, "test", 0.7, testSampling{}, 0, OpenCode, "")

		resp, err := o.StreamComplete(t.Context(), &Request{MaxTokens: 4096}, nil)
		if !errors.Is(err, ErrGeneratedLoop) {
			t.Fatalf("err = %v, want ErrGeneratedLoop", err)
		}
		var loopErr *GeneratedLoopError
		if !errors.As(err, &loopErr) {
			t.Fatalf("errors.As failed")
		}
		if got, want := loopErr.Period, len(cycle); got != want {
			t.Errorf("Period = %d, want %d", got, want)
		}
		if resp == nil || resp.Text == "" {
			t.Fatalf("partial response missing; resp=%v", resp)
		}
	})
}

func TestStreamLoopGuardReasoningTrip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cycle := "think "
		total := guardTail + guardScanEvery
		chunk := 80
		loop := strings.Repeat(cycle, total/len(cycle)+1)
		var frames []string
		for sent := 0; sent < total; sent += chunk {
			n := chunk
			if sent+n > total {
				n = total - sent
			}
			frames = append(frames, reasoningFrame(loop[sent:sent+n]))
		}
		// Interleave some clean content so content guard stays quiet.
		frames = append(frames, contentFrame("Normal output here."))
		frames = append(frames, finishFrame())

		srv := sseTripServer(t, frames)
		o := mustOpenAI(t, srv.Client(), srv.URL, "test", 0.7, testSampling{}, 0, OpenCode, "")

		_, err := o.StreamComplete(t.Context(), &Request{MaxTokens: 4096}, nil)
		if !errors.Is(err, ErrGeneratedLoop) {
			t.Fatalf("err = %v, want ErrGeneratedLoop", err)
		}
		var loopErr *GeneratedLoopError
		if !errors.As(err, &loopErr) {
			t.Fatalf("errors.As failed")
		}
		if got, want := loopErr.Channel, "reasoning"; got != want {
			t.Errorf("Channel = %q, want %q", got, want)
		}
	})
}

func TestStreamCeilingTrip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		maxTokens := 256
		ceiling := 8 * maxTokens // 2048 bytes
		// Emit non-periodic content that exceeds the ceiling.
		var frames []string
		sent := 0
		for i := 0; sent < ceiling+512; i++ {
			chunk := fmt.Sprintf("line %d of non-periodic output. ", i)
			frames = append(frames, contentFrame(chunk))
			sent += len(chunk)
		}
		frames = append(frames, finishFrame())

		srv := sseTripServer(t, frames)
		o := mustOpenAI(t, srv.Client(), srv.URL, "test", 0.7, testSampling{}, 0, OpenCode, "")

		_, err := o.StreamComplete(t.Context(), &Request{MaxTokens: maxTokens}, nil)
		if !errors.Is(err, ErrGeneratedLoop) {
			t.Fatalf("err = %v, want ErrGeneratedLoop", err)
		}
		var loopErr *GeneratedLoopError
		if !errors.As(err, &loopErr) {
			t.Fatalf("errors.As failed")
		}
		if got, want := loopErr.Ceiling, true; got != want {
			t.Errorf("Ceiling = %v, want %v", got, want)
		}
	})
}

func TestChatToolRestrictions(t *testing.T) {
	for _, test := range []struct {
		name    string
		allowed []string
		names   []string
	}{
		{name: "Ordinary", names: []string{"read", "tool_message"}},
		{name: "Final", allowed: []string{}},
		{
			name:    "Coordinate",
			allowed: []string{"tool_message"},
			names:   []string{"tool_message"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				requests := make(chan openAIRequest, 1)
				srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var req openAIRequest
					if err := json.UnmarshalRead(r.Body, &req); err != nil {
						t.Errorf("decode request: %v", err)
						return
					}
					requests <- req
					writeJSON(t, w, `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
				}))
				client := mustOpenAI(t, srv.Client(), srv.URL, "model", 0.5, testSampling{}, 0, OpenRouter, EffortNone)
				defs := []ToolDef{{Name: "read", Schema: jsontext.Value(`{"type":"object"}`)}, {Name: "tool_message", Schema: jsontext.Value(`{"type":"object"}`)}}
				if _, err := client.Complete(t.Context(), &Request{
					Tools:        defs,
					AllowedTools: test.allowed,
					Messages: []Message{{
						Role:        RoleAssistant,
						Text:        "typed",
						CodexOutput: &CodexOutput{Model: "model", Items: []jsontext.Value{jsontext.Value(`{"type":"reasoning","encrypted_content":"SECRET"}`)}},
					}},
				}); err != nil {
					t.Fatalf("Complete: %v", err)
				}
				req := <-requests
				if got, want := req.Messages[0].Content, "typed"; got != want {
					t.Errorf("assistant text = %q, want %q", got, want)
				}
				wire, err := json.Marshal(req)
				if err != nil {
					t.Fatalf("marshal request: %v", err)
				}
				if strings.Contains(string(wire), "SECRET") {
					t.Errorf("chat request = %s, want no Codex output", wire)
				}
				var names []string
				for _, tool := range req.Tools {
					names = append(names, tool.Function.Name)
				}
				if got, want := names, test.names; !slices.Equal(got, want) {
					t.Errorf("tool definitions = %v, want %v", got, want)
				}
			})
		})
	}
}

func TestPaperInstrumentsWire(t *testing.T) {
	model := PIUltramarine1Flash
	caps, err := NewCatalog(nil).Capabilities(t.Context(), model)
	if err != nil {
		t.Fatalf("capabilities: %v", err)
	}
	if !caps.Mandatory || caps.SupportsBudget {
		t.Errorf("caps = %+v, want mandatory reasoning without budget", caps)
	}
	for _, tc := range []struct {
		name   string
		effort Effort
		want   string
	}{
		{"Default", "", "max"}, {"Override", EffortHigh, "high"},
		{"None", EffortNone, "low"}, {"Minimal", EffortMinimal, "low"},
		{"Medium", EffortMedium, "low"}, {"XHigh", EffortXHigh, "high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.UnmarshalRead(r.Body, &body); err != nil {
					t.Errorf("decode: %v", err)
					w.WriteHeader(400)
					return
				}
				for key, want := range map[string]any{"model": model.ModelID, "max_completion_tokens": float64(32768), "reasoning_effort": tc.want, "temperature": float64(1), "top_p": .95} {
					if got := body[key]; got != want {
						t.Errorf("%s = %v, want %v", key, got, want)
					}
				}
				for _, key := range []string{"max_tokens", "reasoning", "provider"} {
					if got, ok := body[key]; ok {
						t.Errorf("%s = %v, want omitted", key, got)
					}
				}
				writeJSON(t, w, `{"choices":[{"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
			}))
			o := mustOpenAI(t, srv.Client(), srv.URL, model.ModelID, model.Temperature, testSampling{TopP: model.TopP}, 0, PaperInstruments, model.Effort)
			_, err := o.Complete(t.Context(), &Request{
				Messages:        []Message{UserMessage("hello")},
				MaxTokens:       model.MaxOutputTokens,
				ReasoningEffort: Clamp(tc.effort, caps),
				ThinkingBudget:  4096,
			})
			if err != nil {
				t.Fatalf("complete: %v", err)
			}
		})
	}
}
