package agent

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/tools"
)

func TestSpillMetadataEnrichesResults(t *testing.T) {
	for _, mode := range []string{"Foreground", "Task"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				classifier := &spillMetadataProvider{response: spillMetadataResponse(`{"summary":"repository search results"}`)}
				content := `{"matches":[{"path":"internal/agent/task.go"}]}`
				worker := &testTool{
					Name: "spill", Background: true, Schema: tools.Parameters{}, SpillThreshold: 0.00001,
					RunFunc: func(context.Context, jsontext.Value) tools.Result { return tools.Result{Output: content} },
				}
				events := make(chan Event, 4)
				running := startLaneAgent(t, Params{
					Root:       t.TempDir(),
					SessionID:  testArtifactSession(t, "spill-enrich"),
					Tools:      []tools.Tool{worker},
					Models:     testModels(t),
					Catalog:    stubCatalog(),
					Sink:       func(event Event) { events <- event },
					HTTPClient: testClient(t, &fixtureRouter{spill: scriptHandler{complete: classifier.respond}}),
				})
				var output string
				if mode == "Foreground" {
					executor := newToolExecutor(running.agent, turnInput{
						model:    *laneModel(),
						provider: running.agent.provider,
					})
					path, result, _ := executor.runTool(t.Context(), toolRequest{
						AgentID: running.agent.id,
						Tool:    "spill",
						Input:   jsontext.Value(`{}`),
					})
					output = result.Output
					stored, err := os.ReadFile(path)
					if err != nil {
						t.Fatalf("read spill: %v", err)
					}
					if got, want := string(stored), content; got != want {
						t.Errorf("spill content = %q, want %q", got, want)
					}
				} else {
					if response := laneTask(t, running.agent, tools.TaskRequest{
						Op:    "start",
						Tool:  "spill",
						Slug:  "metadata",
						Input: jsontext.Value(`{}`),
					}); response.Error != nil {
						t.Fatalf("start spill task: %v", response.Error)
					}
					synctest.Wait()
					messages := laneTakeBus(t, running.agent)
					if got, want := len(messages), 1; got != want {
						t.Fatalf("task results = %d, want %d", got, want)
					}
					output = messages[0].Content
				}
				assertSpillMetadata(t, output, "json", "repository search results")
				for {
					event := <-events
					if event.Kind == EventTool && event.Tool.Phase == ToolDone {
						assertSpillMetadata(t, event.Tool.Output, "json", "repository search results")
						break
					}
				}
				requests := classifier.Requests()
				if got, want := len(requests), 1; got != want {
					t.Fatalf("classifier requests = %d, want %d", got, want)
				}
				assertHarnessRequest(t, requests[0], running.agent.harnessContext)
				if got, want := requests[0].ReasoningEffort, llm.EffortNone; got != want {
					t.Errorf("reasoning effort = %q, want %q", got, want)
				}
				if got, want := len(requests[0].Tools), 0; got != want {
					t.Errorf("tools = %d, want %d", got, want)
				}
			})
		})
	}
}

func TestNonJSONSpillMetadata(t *testing.T) {
	for _, test := range []struct{ name, response, format, summary string }{
		{"Enriched", `{"format":"diagnostics","summary":"compiler errors"}`, "diagnostics", "compiler errors"},
		{"Invalid", `not JSON`, "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			classifier := &spillMetadataProvider{response: spillMetadataResponse(test.response)}
			owner := mustNew(t, &Params{
				SessionID:  testArtifactSession(t, "spill-text"),
				Inference:  laneInference("system"),
				Models:     testModels(t),
				Catalog:    stubCatalog(),
				HTTPClient: testClient(t, scriptHandler{complete: classifier.respond}),
			})
			executor := &toolExecutor{owner: owner}
			suffix := executor.enrichSpill(t.Context(), "compile: undefined name")
			if test.format == "" {
				if got, want := suffix, ""; got != want {
					t.Errorf("metadata suffix = %q, want %q", got, want)
				}
			} else {
				assertSpillMetadata(t, "base"+suffix, test.format, test.summary)
			}
		})
	}
}

func TestSpillMetadataLocalFallback(t *testing.T) {
	tests := []struct {
		name     string
		provider *spillMetadataProvider
		content  string
	}{
		{name: "ProviderError", provider: &spillMetadataProvider{err: errors.New("provider failed")}},
		{name: "InvalidResponse", provider: &spillMetadataProvider{response: spillMetadataResponse(`{"summary":`)}},
		{
			name:     "InputLimit",
			provider: &spillMetadataProvider{},
			content:  `{"items":"` + strings.Repeat("x", spillMetadataInputCap) + `"}`,
		},
		{name: "Cancelled", provider: &spillMetadataProvider{}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			content := test.content
			if content == "" {
				content = `{"items":[1]}`
			}
			params := Params{
				SessionID:  testArtifactSession(t, "spill-fallback"),
				Inference:  laneInference("system"),
				Models:     testModels(t),
				Catalog:    stubCatalog(),
				Tools:      []tools.Tool{&testTool{Name: "spill", SpillThreshold: 0.00001}},
				HTTPClient: testClient(t, scriptHandler{complete: test.provider.respond}),
			}
			owner := mustNew(t, &params)
			executor := newToolExecutor(owner, turnInput{model: *laneModel(), provider: owner.provider})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if test.name == "Cancelled" {
				cancel()
			}
			completed := executor.completeToolCall(toolCall{}, toolRequest{Tool: "spill"}, tools.Result{Output: content}, nil, ctx)
			assertSpillMetadata(t, completed.result.Output, "json", "")
		})
	}
}

func TestBugReportInvocationUsesAssignedSlugAndModel(t *testing.T) {
	t.Parallel()
	var body string
	report := tools.BugReportTool(&tools.BugReportParams{File: func(_ context.Context, _, got string) (int, string, error) {
		body = got
		return 1, "https://example.test/1", nil
	}})
	executor := newToolExecutor(&Agent{
		tools:   []registeredTool{registerTool(report)},
		scope:   tools.NewScope(t.TempDir()),
		session: testSessionID,
		slug:    "named-worker",
		id:      "worker-id",
	}, turnInput{model: *laneModel()})
	input := jsontext.Value(`{"content":"# report\nbody"}`)
	if result, err := executor.executeToolResult(t.Context(), newToolCall("worker-id", "", report.Definition().Name, input, 0)); err != nil {
		t.Fatalf("execute bug report: %v", err)
	} else if result.Error != nil {
		t.Fatalf("bug report: %v", result.Error)
	}
	for _, want := range []string{"| Model | `" + laneModel().ModelID + "` |", "| Subagent | `named-worker` |"} {
		if !strings.Contains(body, want) {
			t.Errorf("bug report contains %q = false, want true", want)
		}
	}
}

func TestOpenAlexMetadataResults(t *testing.T) {
	for _, test := range []struct {
		name      string
		threshold float64
	}{
		{"Inline", 1}, {"Spilled", 0.00001},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				content := `{"operation":"search","results":[{"id":"W1","abstract_state":"complete","abstract":"A supplied abstract","retrieval_refs":[{"kind":"arxiv","id":"2401.00001"}]}],"provider_responses":[{"results":[{"id":"W1","extra":"` + strings.Repeat("x", 32<<10) + `"}]}]}`
				metadata := `{"summary":"One work with an abstract and retrieval handoff","fields":[{"path":"/results/0/retrieval_refs","description":"Typed retrieval handoffs"},{"path":"/provider_responses/0","description":"Raw provider response"}]}`
				classifier := &spillMetadataProvider{response: spillMetadataResponse(metadata)}
				worker := &testTool{
					Name:           tools.OpenAlexName,
					Schema:         tools.Parameters{},
					SpillThreshold: test.threshold,
					RunFunc:        func(context.Context, jsontext.Value) tools.Result { return tools.Result{Output: content} },
				}
				owner := mustNew(t, &Params{
					SessionID:  testArtifactSession(t, "openalex-metadata"),
					Tools:      []tools.Tool{worker},
					Inference:  laneInference("system"),
					Models:     testModels(t),
					Catalog:    stubCatalog(),
					HTTPClient: testClient(t, scriptHandler{complete: classifier.respond}),
				})
				executor := newToolExecutor(owner, turnInput{
					model:    *laneModel(),
					provider: owner.provider,
				})
				path, result, _ := executor.runTool(t.Context(), toolRequest{Tool: tools.OpenAlexName, Input: jsontext.Value(`{}`)})
				if result.Error != nil {
					t.Fatalf("run OpenAlex: %v", result.Error)
				}
				output := result.Output
				if test.name == "Spilled" {
					if path == "" {
						t.Fatalf("spill path = %q, want nonempty", path)
					}
					if !strings.Contains(output, "; metadata: "+metadata) {
						t.Errorf("spill metadata present = %v, want true", false)
					}
					stored, err := os.ReadFile(path)
					if err != nil {
						t.Fatalf("read spill: %v", err)
					}
					output = string(stored)
				} else if path != "" {
					t.Errorf("spill path = %q, want empty", path)
				}
				var got, want map[string]any
				if err := json.Unmarshal([]byte(output), &got); err != nil {
					t.Fatalf("decode output: %v", err)
				}
				if err := json.Unmarshal([]byte(content), &want); err != nil {
					t.Fatalf("decode input: %v", err)
				}
				var wantMetadata any
				if err := json.Unmarshal([]byte(metadata), &wantMetadata); err != nil {
					t.Fatalf("decode metadata: %v", err)
				}
				want["metadata"] = wantMetadata
				if !reflect.DeepEqual(got, want) {
					t.Errorf("envelope preserved with metadata = %v, want true", false)
				}
				requests := classifier.Requests()
				if got, want := len(requests), 1; got != want {
					t.Fatalf("classifier requests = %d, want %d", got, want)
				}
				if got, want := requests[0].ReasoningEffort, llm.EffortNone; got != want {
					t.Errorf("reasoning effort = %q, want %q", got, want)
				}
				if got, want := len(requests[0].Tools), 0; got != want {
					t.Errorf("tools = %d, want %d", got, want)
				}
				found := false
				for _, message := range requests[0].Messages {
					if strings.Contains(message.Text, content) {
						found = true
					}
				}
				if !found {
					t.Errorf("full classifier input present = %v, want true", found)
				}
			})
		})
	}
}

func TestOpenAlexMetadataFallback(t *testing.T) {
	for _, test := range []struct {
		name, response                    string
		providerError, timeout, oversized bool
	}{
		{name: "InvalidPath", response: `{"summary":"Works","fields":[{"path":"/results/9/id","description":"Identity"}]}`},
		{name: "InvalidSchema", response: `{"summary":"Works","fields":[],"command":"jq"}`},
		{name: "ProviderFailure", providerError: true},
		{name: "Timeout", timeout: true},
		{name: "InputLimit", oversized: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				content := `{"operation":"search","results":[{"id":"W1"}],"provider_responses":[]}`
				if test.oversized {
					content = `{"results":[],"provider_responses":[{"raw":"` + strings.Repeat("x", spillMetadataInputCap) + `"}]}`
				}
				classifier := &spillMetadataProvider{response: spillMetadataResponse(test.response)}
				if test.providerError {
					classifier.err = errors.New("provider failed")
				}
				complete := classifier.respond
				if test.timeout {
					complete = func(ctx context.Context, request *llm.Request) (*llm.Response, error) {
						classifier.respond(ctx, request)
						<-ctx.Done()
						return nil, ctx.Err()
					}
				}
				worker := &testTool{
					Name:           tools.OpenAlexName,
					Schema:         tools.Parameters{},
					SpillThreshold: 0.00001,
					RunFunc:        func(context.Context, jsontext.Value) tools.Result { return tools.Result{Output: content} },
				}
				params := Params{
					SessionID:  testArtifactSession(t, "openalex-fallback"),
					Tools:      []tools.Tool{worker},
					Inference:  laneInference("system"),
					Models:     testModels(t),
					Catalog:    stubCatalog(),
					HTTPClient: testClient(t, scriptHandler{complete: complete}),
				}
				owner := mustNew(t, &params)
				executor := newToolExecutor(owner, turnInput{
					model:    *laneModel(),
					provider: owner.provider,
				})
				started := time.Now()
				path, result, _ := executor.runTool(t.Context(), toolRequest{Tool: tools.OpenAlexName, Input: jsontext.Value(`{}`)})
				if result.Error != nil {
					t.Fatalf("run OpenAlex: %v", result.Error)
				}
				if got := time.Since(started); got > openAlexMetadataTimeout {
					t.Errorf("classification elapsed = %v, want <= %v", got, openAlexMetadataTimeout)
				}
				stored, err := os.ReadFile(path)
				if err != nil {
					t.Fatalf("read spill: %v", err)
				}
				if got, want := string(stored), content; got != want {
					t.Errorf("fallback output unchanged = %v, want true", false)
				}
				assertSpillMetadata(t, result.Output, "json", "")
				wantRequests := 1
				if test.oversized {
					wantRequests = 0
				}
				if got, want := len(classifier.Requests()), wantRequests; got != want {
					t.Errorf("classifier requests = %d, want %d", got, want)
				}
			})
		})
	}
}
