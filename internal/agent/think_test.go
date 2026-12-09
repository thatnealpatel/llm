package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
)

type thinkWireRequest struct {
	Model string `json:"model"`
	Input []struct {
		Role    string `json:"role"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	} `json:"input"`
	Tools     []any `json:"tools"`
	Reasoning struct {
		Effort    string `json:"effort"`
		MaxTokens int    `json:"max_tokens"`
	} `json:"reasoning"`
	ServiceTier string `json:"service_tier"`
}

func readThinkRequest(t *testing.T, r *http.Request) thinkWireRequest {
	t.Helper()
	var request thinkWireRequest
	if err := json.UnmarshalRead(r.Body, &request); err != nil {
		t.Errorf("decode think request: %v", err)
	}
	return request
}

func writeThinkResponse(t *testing.T, w http.ResponseWriter, text, finish string) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set(llm.GenerationIDHeader, "yah-1")
	item, err := json.Marshal(map[string]any{"item": map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": text}}}})
	if err != nil {
		t.Errorf("encode output item: %v", err)
		return
	}
	response, err := json.Marshal(map[string]any{"response": map[string]any{"id": "gen-1", "status": finish, "usage": map[string]any{"input_tokens": 11, "output_tokens": 7, "output_tokens_details": map[string]any{"reasoning_tokens": 5}}}})
	if err != nil {
		t.Errorf("encode response: %v", err)
		return
	}
	if _, err := fmt.Fprintf(w, "event: response.created\ndata: {\"response\":{\"id\":\"gen-1\"}}\n\nevent: response.reasoning_summary_text.delta\ndata: {\"delta\":\"weighing options\"}\n\nevent: response.output_item.done\ndata: %s\n\nevent: response.completed\ndata: %s\n\n", item, response); err != nil {
		t.Errorf("write think response: %v", err)
	}
}

func thinkModels(t *testing.T) *llm.Registry {
	t.Helper()
	return testModels(t)
}

func runThink(t *testing.T, tool tools.Tool, system, message string) tools.Result {
	t.Helper()
	input, err := json.Marshal(thinkInput{SystemPrompt: system, Message: message})
	if err != nil {
		t.Fatalf("marshal think input: %v", err)
	}
	return tool.Run(t.Context(), input)
}

func TestThinkCallsExecuteSeriallyInParentLoop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		requests := make(chan thinkWireRequest, 2)
		var thinkCalls, antCalls, parentCalls atomic.Int32
		server := httptest.NewTestServer(t, sseOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Backend") == "ant" {
				antCalls.Add(1)
				writeThinkAntResponse(t, w, "fable answer")
				return
			}
			request := readThinkRequest(t, r)
			if request.Model == thinkModel {
				requests <- request
				if thinkCalls.Add(1) == 1 {
					<-release
				}
				writeThinkResponse(t, w, "answer", "completed")
				return
			}
			if parentCalls.Add(1) == 1 {
				calls := []any{}
				for _, name := range []string{"first", "second"} {
					raw, err := json.Marshal(thinkInput{SystemPrompt: "system", Message: name})
					if err != nil {
						t.Errorf("marshal input: %v", err)
					}
					calls = append(calls, map[string]any{"id": name, "type": "function", "function": map[string]any{"name": tools.ThinkName, "arguments": string(raw)}})
				}
				if err := json.MarshalWrite(w, map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "tool_calls": calls}, "finish_reason": "tool_calls"}}}); err != nil {
					t.Errorf("encode response: %v", err)
				}
				return
			}
			if err := json.MarshalWrite(w, map[string]any{"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "done"}, "finish_reason": "stop"}}}); err != nil {
				t.Errorf("write parent response: %v", err)
			}
		})))
		think := ThinkTool("session", server.URL, thinkModels(t), stubCatalog(), server.Client(), nil)
		journals, err := store.NewStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		journal, err := journals.CreateMain(testSessionID, store.RuntimeBaseline{
			Inference: *testParams.Inference,
		})
		if err != nil {
			t.Fatalf("CreateMain: %v", err)
		}
		params := testParams
		params.Persister = journal
		params.HTTPClient = server.Client()
		params.Catalog = stubCatalog()
		params.Tools = []tools.Tool{think}
		parent, err := New(t.Context(), &params)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		runCtx, cancel := context.WithCancel(t.Context())
		runDone := make(chan error, 1)
		go func() { runDone <- parent.Run(runCtx) }()
		defer func() { cancel(); <-runDone }()
		done := make(chan error, 1)
		go func() { _, err := parent.Chat(t.Context(), "reason"); done <- err }()
		synctest.Wait()
		if got, want := thinkCalls.Load(), int32(1); got != want {
			t.Errorf("calls before first returns = %d, want %d", got, want)
		}
		close(release)
		if err := <-done; err != nil {
			t.Errorf("parent chat: %v", err)
		}
		if got, want := thinkCalls.Load(), int32(2); got != want {
			t.Fatalf("final calls = %d, want %d", got, want)
		}
		if got, want := antCalls.Load(), int32(2); got != want {
			t.Errorf("ant calls = %d, want %d", got, want)
		}
		records, err := journal.Records()
		if err != nil {
			t.Fatalf("Records: %v", err)
		}
		comparisons := make(map[string]thinkComparison)
		outputs := make([]thinkOutput, 0, 2)
		for _, record := range records {
			if record.Name == "think_comparison" {
				var comparison thinkComparison
				if err := json.Unmarshal(record.Data, &comparison); err != nil {
					t.Fatalf("decode comparison: %v", err)
				}
				comparisons[comparison.ComparisonID] = comparison
			}
			if record.Role == llm.RoleTool {
				var message llm.Message
				if err := json.Unmarshal(record.Msg, &message); err != nil {
					t.Fatalf("decode message: %v", err)
				}
				outputs = append(outputs, decodeThinkOutput(t, tools.Result{Output: message.Text}))
			}
		}
		if got, want := len(comparisons), 2; got != want {
			t.Fatalf("comparisons = %d, want %d", got, want)
		}
		if got, want := len(outputs), 2; got != want {
			t.Fatalf("tool outputs = %d, want %d", got, want)
		}
		for _, output := range outputs {
			comparison, ok := comparisons[output.ComparisonID]
			if !ok {
				t.Fatalf("comparison %q missing", output.ComparisonID)
			}
			for i, candidate := range output.Candidates {
				if got, want := candidate.Text, comparison.Candidates[slices.Index([]string{"codex", "ant"}, comparison.ViewOrder[i])].Response.Text; got != want {
					t.Errorf("candidate = %q, want %q", got, want)
				}
			}
		}
		first, second := <-requests, <-requests
		if len(first.Input) != 2 || len(second.Input) != 2 {
			t.Fatalf("message counts = %d, %d, want 2, 2", len(first.Input), len(second.Input))
		}
		if got, want := []string{first.Input[1].Content[0].Text, second.Input[1].Content[0].Text}, []string{"first", "second"}; !slices.Equal(got, want) {
			t.Errorf("message order = %q, want %q", got, want)
		}
	})
}

func TestThinkFormatter(t *testing.T) {
	t.Parallel()
	var formatter thinkFormatter
	input := jsontext.Value(`{"system_prompt":"secret system","message":"secret message"}`)
	for _, profile := range []string{"", "maths", "code"} {
		t.Run(profile, func(t *testing.T) {
			input := jsontext.Value(fmt.Sprintf(`{"profile":%q,"system_prompt":"secret system","message":"secret message"}`, profile))
			want := "sys: 2 tokens · msg: 2 tokens"
			if profile != "" {
				want = profile + " · " + want
			}
			if got := formatter.Summary(input, "ignored"); got != want {
				t.Errorf("short formatter = %q, want %q", got, want)
			}
		})
	}
	for _, forbidden := range []string{"secret system", "secret message"} {
		if strings.Contains(formatter.Summary(input, "ignored"), forbidden) {
			t.Errorf("short formatter contains prompt %q = true, want false", forbidden)
		}
	}
	if got, want := formatter.Summary(jsontext.Value(`{`), ""), ""; got != want {
		t.Errorf("invalid short formatter = %q, want %q", got, want)
	}
}

func TestThinkInputLimit(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name  string
		input thinkInput
		want  error
	}{
		{
			name:  "SystemLimit",
			input: thinkInput{SystemPrompt: strings.Repeat("~^", 50_001)},
			want:  errThinkInputLimit,
		},
		{
			name:  "MessageLimit",
			input: thinkInput{Message: strings.Repeat("~^", 50_001)},
			want:  errThinkInputLimit,
		},
		{
			name:  "CombinedLimit",
			input: thinkInput{SystemPrompt: strings.Repeat("~^", 25_001), Message: strings.Repeat("~^", 25_001)},
			want:  errThinkInputLimit,
		},
		{
			name:  "ProfileLimit",
			input: thinkInput{SystemPrompt: strings.Repeat("~^", 49_975), Profile: "maths"},
			want:  errThinkInputLimit,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := tt.input
			if input.SystemPrompt == "" {
				input.SystemPrompt = "system"
			}
			if input.Message == "" {
				input.Message = "question"
			}
			if input.Profile == "maths" {
				rawTokens := cortex.EstimateTokens(input.SystemPrompt) + cortex.EstimateTokens(input.Message)
				prefixedTokens := cortex.EstimateTokens(strings.TrimSpace(thinkMathsSystemPrompt)+"\n\n"+input.SystemPrompt) + cortex.EstimateTokens(input.Message)
				t.Logf("input estimates: raw=%d, prefixed=%d", rawTokens, prefixedTokens)
				if rawTokens >= 100_000 || prefixedTokens <= 100_000 {
					t.Fatalf("got raw %d, prefixed %d tokens, want raw < 100000 < prefixed", rawTokens, prefixedTokens)
				}
			}
			raw, err := json.Marshal(input)
			if err != nil {
				t.Fatalf("marshal input: %v", err)
			}
			tool := ThinkTool("session", "", nil, nil, nil, nil)
			result := tool.Run(t.Context(), raw)
			if !errors.Is(result.Error, tt.want) {
				t.Errorf("error = %v, want %v", result.Error, tt.want)
			}
		})
	}
}

func writeThinkAntResponse(t *testing.T, w http.ResponseWriter, text string) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set(llm.GenerationIDHeader, "yah-ant")
	block, err := json.Marshal(map[string]any{"content_block": map[string]any{"type": "text", "text": text}})
	if err != nil {
		t.Errorf("encode text: %v", err)
		return
	}
	if _, err := fmt.Fprintf(w, `event: message_start
data: {"message":{"id":"msg-ant","usage":{"input_tokens":11}}}

event: content_block_start
data: {"content_block":{"type":"thinking","thinking":"summary"}}

event: content_block_stop
data: {}

event: content_block_start
data: %s

event: content_block_stop
data: {}

event: message_delta
data: {"delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}

event: message_stop
data: {}

`, block); err != nil {
		t.Errorf("write response: %v", err)
	}
}

func decodeThinkOutput(t *testing.T, result tools.Result) thinkOutput {
	t.Helper()
	var out thinkOutput
	if err := json.Unmarshal([]byte(result.Output), &out); err != nil {
		t.Fatalf("decode output: %v", err)
	}
	return out
}

func TestThinkComparison(t *testing.T) {
	t.Parallel()
	const (
		kernel  = " \nCaller kernel.\n\t"
		message = " \nCaller question.\n\t"
	)
	for _, profile := range []string{"", "maths", "code"} {
		name := profile
		if name == "" {
			name = "Empty"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := make(chan string, 2)
				release := make(chan struct{})
				server := httptest.NewTestServer(t, sseOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if got, want := r.Header.Get("X-Session"), "think-session"; got != want {
						t.Errorf("session = %q, want %q", got, want)
					}
					system := kernel
					switch profile {
					case "maths":
						system = strings.TrimSpace(thinkMathsSystemPrompt) + "\n\n" + kernel
					case "code":
						system = strings.TrimSpace(thinkCodeSystemPrompt) + "\n\n" + kernel
					}
					if r.Header.Get("X-Backend") == "ant" {
						var request map[string]any
						if err := json.UnmarshalRead(r.Body, &request); err != nil {
							t.Errorf("decode request: %v", err)
							return
						}
						want := map[string]any{
							"cache_control": map[string]any{"type": "ephemeral"},
							"model":         thinkAntModel, "max_tokens": float64(128000), "stream": true,
							"system":        system,
							"messages":      []any{map[string]any{"role": "user", "content": message}},
							"thinking":      map[string]any{"type": "adaptive", "display": "summarized", "block_binding": map[string]any{"prefix_mismatch_behavior": "drop_block"}},
							"output_config": map[string]any{"effort": "low"},
						}
						if !reflect.DeepEqual(request, want) {
							t.Errorf("request = %v, want %v", request, want)
						}
						started <- "ant"
						<-release
						writeThinkAntResponse(t, w, "fable answer")
						return
					}
					var body map[string]jsontext.Value
					if err := json.UnmarshalRead(r.Body, &body); err != nil {
						t.Errorf("decode request: %v", err)
						return
					}
					if _, present := body["prompt_cache_key"]; present {
						t.Errorf("prompt cache key present = %t, want false", present)
					}
					encoded, err := json.Marshal(body)
					if err != nil {
						t.Errorf("encode request: %v", err)
						return
					}
					var request thinkWireRequest
					if err := json.Unmarshal(encoded, &request); err != nil {
						t.Errorf("decode request: %v", err)
						return
					}
					if got, want := request.Model, thinkModel; got != want {
						t.Errorf("model = %q, want %q", got, want)
					}

					started <- "codex"
					<-release
					if got, want := len(request.Input), 2; got != want {
						t.Errorf("messages = %d, want %d", got, want)
						return
					}
					if p := request.Input[0]; p.Role != "developer" || len(p.Content) != 1 || p.Content[0].Text != system {
						t.Errorf("developer prompt = %+v, want %q", p, system)
					}
					if got, want := request.Input[1].Role, "user"; got != want {
						t.Errorf("role = %q, want %q", got, want)
					}
					if got, want := len(request.Input[1].Content), 1; got != want {
						t.Errorf("content blocks = %d, want %d", got, want)
						return
					}
					if got, want := request.Input[1].Content[0].Text, message; got != want {
						t.Errorf("message = %q, want %q", got, want)
					}
					if got, want := len(request.Tools), 0; got != want {
						t.Errorf("tools = %d, want %d", got, want)
					}
					if got, want := request.Reasoning.Effort, "medium"; got != want {
						t.Errorf("effort = %q, want %q", got, want)
					}
					if got, want := request.Reasoning.MaxTokens, 0; got != want {
						t.Errorf("thinking budget = %d, want %d", got, want)
					}
					writeThinkResponse(t, w, "astra answer < 10", "incomplete")
				})))
				journal := newLaneCompactionJournal(t)
				parent := startLaneAgent(t, Params{SessionID: testSessionID, Persister: journal}).agent
				tool := ThinkTool("think-session", server.URL, thinkModels(t), stubCatalog(), server.Client(), nil)
				raw, err := json.Marshal(thinkInput{
					Profile:      profile,
					SystemPrompt: kernel,
					Message:      message,
				})
				if err != nil {
					t.Fatalf("marshal input: %v", err)
				}
				done := make(chan tools.Result, 1)
				go func() { done <- tool.Run(withToolOwner(t.Context(), parent), raw) }()
				first, second := <-started, <-started
				if first == second {
					t.Errorf("started = %q, %q, want distinct backends", first, second)
				}
				close(release)
				result := <-done
				if result.Error != nil {
					t.Fatalf("think run: %v", result.Error)
				}
				out := decodeThinkOutput(t, result)
				if out.ComparisonID == "" {
					t.Fatalf("comparison ID = %q, want non-empty", out.ComparisonID)
				}
				records, err := journal.Records()
				if err != nil {
					t.Fatalf("Records: %v", err)
				}
				var comparison thinkComparison
				count := 0
				for _, record := range records {
					if record.Name == "think_comparison" {
						count++
						if err := json.Unmarshal(record.Data, &comparison); err != nil {
							t.Fatalf("decode diagnostic: %v", err)
						}
					}
				}
				if got, want := count, 1; got != want {
					t.Fatalf("diagnostics = %d, want %d", got, want)
				}
				if got, want := comparison.ComparisonID, out.ComparisonID; got != want {
					t.Errorf("comparison ID = %q, want %q", got, want)
				}
				if got, want := comparison.Input, (thinkInput{
					Profile:      profile,
					SystemPrompt: kernel,
					Message:      message,
				}); got != want {
					t.Errorf("input = %+v, want %+v", got, want)
				}
				system := kernel
				if profile == "maths" {
					system = strings.TrimSpace(thinkMathsSystemPrompt) + "\n\n" + kernel
				}
				if profile == "code" {
					system = strings.TrimSpace(thinkCodeSystemPrompt) + "\n\n" + kernel
				}
				if got, want := comparison.SystemPrompt, system; got != want {
					t.Errorf("built system = %q, want %q", got, want)
				}
				backends := make([]string, 0, 2)
				for i, candidate := range comparison.Candidates {
					backends = append(backends, candidate.Backend)
					if candidate.Response == nil || candidate.Response.Provenance == nil {
						t.Fatalf("candidate %d missing response or provenance", i)
					}
					wantText, wantID, wantModel, wantEffort, wantReason, wantThinking := "astra answer < 10", "gen-1", thinkModel, thinkEffort, llm.StopMaxTokens, "weighing options"
					if candidate.Backend == "ant" {
						wantText, wantID, wantModel, wantEffort, wantReason, wantThinking = "fable answer", "msg-ant", thinkAntModel+"[1m]", llm.EffortLow, llm.StopEndTurn, "summary"
					}
					if got, want := candidate.Model, wantModel; got != want {
						t.Errorf("model = %q, want %q", got, want)
					}
					if got, want := candidate.Effort, wantEffort; got != want {
						t.Errorf("effort = %q, want %q", got, want)
					}
					if got, want := candidate.Response.Provenance.GenerationID, wantID; got != want {
						t.Errorf("generation = %q, want %q", got, want)
					}
					if got, want := candidate.Response.Reasoning, wantThinking; got != want {
						t.Errorf("reasoning = %q, want %q", got, want)
					}
					if got, want := candidate.Response.Text, wantText; got != want {
						t.Errorf("response text = %q, want %q", got, want)
					}
					viewIndex := slices.Index(comparison.ViewOrder[:], candidate.Backend)
					if viewIndex < 0 {
						t.Fatalf("view order = %q, want backend %q", comparison.ViewOrder, candidate.Backend)
					}
					if got, want := out.Candidates[viewIndex], (thinkCandidate{Text: wantText, StopReason: wantReason}); got != want {
						t.Errorf("candidate = %+v, want %+v", got, want)
					}
				}
				if got, want := backends, []string{"codex", "ant"}; !slices.Equal(got, want) {
					t.Errorf("backends = %q, want %q", got, want)
				}
				var public map[string]jsontext.Value
				if err := json.Unmarshal([]byte(result.Output), &public); err != nil {
					t.Fatalf("decode public output: %v", err)
				}
				if got, want := len(public), 2; got != want {
					t.Errorf("output fields = %d, want %d", got, want)
				}
				var candidates []map[string]jsontext.Value
				if err := json.Unmarshal(public["candidates"], &candidates); err != nil {
					t.Fatalf("decode candidates: %v", err)
				}
				for _, candidate := range candidates {
					if got, want := len(candidate), 2; got != want {
						t.Errorf("candidate fields = %d, want %d", got, want)
					}
				}
				for _, forbidden := range []string{"\\u003c", "provenance", "reasoning", "medium", "claude-", "gpt-", "gen-1", "msg-ant"} {
					if strings.Contains(result.Output, forbidden) {
						t.Errorf("output contains %q, want anonymous unescaped answers", forbidden)
					}
				}
			})
		})
	}
}

func TestThinkFailures(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name                                     string
		failAstra, failAnt, malformed, preflight bool
		wantErr                                  error
	}{
		{name: "AntFailure", failAnt: true},
		{name: "AstraFailure", failAstra: true},
		{name: "AstraPreflight", preflight: true},
		{name: "MalformedAstra", malformed: true},
		{
			name:      "BothFail",
			failAstra: true,
			failAnt:   true,
			wantErr:   errThinkFailed,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewTestServer(t, sseOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Header.Get("X-Backend") == "ant" {
					if tt.failAnt {
						http.Error(w, "anthropic secret failure", http.StatusBadRequest)
						return
					}
					writeThinkAntResponse(t, w, "good ant")
					return
				}
				if tt.failAstra {
					http.Error(w, "codex secret failure", http.StatusBadRequest)
					return
				}
				if tt.malformed {
					writeThinkResponse(t, w, "bad\x00text", "completed")
					return
				}
				writeThinkResponse(t, w, "good astra", "completed")
			})))
			persister := &recordingPersister{}
			parent := startLaneAgent(t, Params{SessionID: testSessionID, Persister: persister}).agent
			cat := stubCatalog()
			if tt.preflight {
				cat = llm.NewFrozenCatalog(nil)
			}
			tool := ThinkTool("session", server.URL, thinkModels(t), cat, server.Client(), nil)
			raw := jsontext.Value(`{"profile":"","system_prompt":"system","message":"question"}`)
			result := tool.Run(withToolOwner(t.Context(), parent), raw)
			if !errors.Is(result.Error, tt.wantErr) {
				t.Errorf("error = %v, want %v", result.Error, tt.wantErr)
			}
			wantCalls := int32(2)
			if tt.preflight {
				wantCalls = 1
			}
			if got, want := calls.Load(), wantCalls; got != want {
				t.Errorf("requests = %d, want %d", got, want)
			}
			out := decodeThinkOutput(t, result)
			var comparison thinkComparison
			for i, name := range persister.diagNames {
				if name == "think_comparison" {
					if err := json.Unmarshal(persister.diagData[i], &comparison); err != nil {
						t.Fatalf("decode diagnostic: %v", err)
					}
				}
			}
			if got, want := comparison.ComparisonID, out.ComparisonID; got != want {
				t.Fatalf("comparison ID = %q, want %q", got, want)
			}
			for _, c := range comparison.Candidates {
				i := slices.Index(comparison.ViewOrder[:], c.Backend)
				if i < 0 {
					t.Fatalf("view order = %q, want backend %q", comparison.ViewOrder, c.Backend)
				}
				failed := (c.Backend == "ant" && tt.failAnt) || (c.Backend == "codex" && (tt.failAstra || tt.malformed || tt.preflight))
				if failed {
					if c.Failure == "" {
						t.Errorf("journal error = %q, want non-empty", c.Failure)
					}
					if got, want := out.Candidates[i], (thinkCandidate{Error: errThinkFailed.Error()}); got != want {
						t.Errorf("candidate = %+v, want %+v", got, want)
					}
				} else {
					if got, want := out.Candidates[i].Text, c.Response.Text; got != want {
						t.Errorf("text = %q, want %q", got, want)
					}
				}
			}
			if strings.Contains(result.Output, "secret") {
				t.Errorf("output = %q, want no raw errors", result.Output)
			}
		})
	}
}

func TestThinkJournalFailure(t *testing.T) {
	t.Parallel()
	server := httptest.NewTestServer(t, sseOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Backend") == "ant" {
			writeThinkAntResponse(t, w, "answer")
			return
		}
		writeThinkResponse(t, w, "answer", "completed")
	})))
	parent := startLaneAgent(t, Params{SessionID: testSessionID, Persister: &recordingPersister{fail: true}}).agent
	tool := ThinkTool("session", server.URL, thinkModels(t), stubCatalog(), server.Client(), nil)
	result := tool.Run(withToolOwner(t.Context(), parent), jsontext.Value(`{"profile":"","system_prompt":"system","message":"question"}`))
	if !errors.Is(result.Error, errThinkJournal) {
		t.Errorf("error = %v, want %v", result.Error, errThinkJournal)
	}
}

func TestThinkCancellationJoinsBoth(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		started, joined := make(chan struct{}, 2), make(chan struct{}, 2)
		server := httptest.NewTestServer(t, sseOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Errorf("read request: %v", err)
			}
			started <- struct{}{}
			<-r.Context().Done()
			joined <- struct{}{}
		})))
		persister := &recordingPersister{}
		parent := startLaneAgent(t, Params{SessionID: testSessionID, Persister: persister}).agent
		tool := ThinkTool("session", server.URL, thinkModels(t), stubCatalog(), server.Client(), nil)
		ctx, cancel := context.WithCancel(withToolOwner(t.Context(), parent))
		done := make(chan tools.Result, 1)
		go func() {
			done <- tool.Run(ctx, jsontext.Value(`{"profile":"","system_prompt":"system","message":"question"}`))
		}()
		<-started
		<-started
		cancel()
		result := <-done
		if !errors.Is(result.Error, errThinkFailed) {
			t.Errorf("error = %v, want %v", result.Error, errThinkFailed)
		}
		<-joined
		<-joined
		count := 0
		for _, name := range persister.diagNames {
			if name == "think_comparison" {
				count++
			}
		}
		if got, want := count, 1; got != want {
			t.Errorf("diagnostics = %d, want %d", got, want)
		}
	})
}

func TestThinkRejectsEmptyPrompts(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ name, system, message string }{
		{
			name:    "System",
			system:  " ",
			message: "question",
		},
		{
			name:    "Message",
			system:  "system",
			message: "\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tool := ThinkTool("session", "", nil, nil, nil, nil)
			result := runThink(t, tool, tt.system, tt.message)
			if !errors.Is(result.Error, errThinkPrompt) {
				t.Errorf("error = %v, want %v", result.Error, errThinkPrompt)
			}
		})
	}
}

func TestThinkRejectsInvalidProfile(t *testing.T) {
	t.Parallel()
	server := httptest.NewTestServer(t, sseOnly(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected inference request")
	})))
	tool := ThinkTool("session", server.URL, thinkModels(t), stubCatalog(), server.Client(), nil)
	result := tool.Run(t.Context(), jsontext.Value(`{"profile":"invalid","system_prompt":"system","message":"question"}`))
	if !errors.Is(result.Error, errThinkProfile) {
		t.Errorf("error = %v, want %v", result.Error, errThinkProfile)
	}
}
