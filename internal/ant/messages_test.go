package ant

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
)

func toolStream() string {
	var s strings.Builder
	s.WriteString(frame("message_start", `{"message":{"id":"tools"}}`))
	for _, b := range []string{
		`{"type":"thinking","thinking":"plan","signature":"sig"}`,
		`{"type":"text","text":"Be"}`,
		`{"type":"tool_use","id":"call_one","name":"read","input":{}}`,
		`{"type":"redacted_thinking","data":"secret"}`,
		`{"type":"text","text":""}`,
		`{"type":"thinking","thinking":"","signature":"next"}`,
		`{"type":"tool_use","id":"call_two","name":"write","input":{}}`,
	} {
		s.WriteString(frame("content_block_start", `{"content_block":`+b+`}`))
		if b == `{"type":"text","text":"Be"}` {
			s.WriteString(frame("content_block_delta", `{"delta":{"type":"text_delta","text":"fore<&>"}}`))
		}
		if b == `{"type":"text","text":""}` {
			s.WriteString(frame("content_block_delta", `{"delta":{"type":"text_delta","text":"Af"}}`))
			s.WriteString(frame("content_block_delta", `{"delta":{"type":"text_delta","text":"ter"}}`))
		}
		if strings.Contains(b, `"call_one"`) {
			s.WriteString(frame("content_block_delta", `{"delta":{"type":"input_json_delta","partial_json":"{ \"path\" : "}}`))
			s.WriteString(frame("content_block_delta", `{"delta":{"type":"input_json_delta","partial_json":"\"file\",\"limit\":9007199254740993}"}}`))
		}
		if strings.Contains(b, `"signature":"sig"`) {
			s.WriteString(frame("content_block_delta", `{"delta":{"type":"signature_delta","signature":"-end"}}`))
		}
		s.WriteString(frame("content_block_stop", `{}`))
	}
	s.WriteString(frame("message_delta", `{"delta":{"stop_reason":"tool_use"}}`))
	s.WriteString(frame("message_stop", `{}`))
	return s.String()
}

func TestToolRoundTrip(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.Header.Get("anthropic-beta"), thinkingBindingBeta; got != want {
			t.Errorf("beta = %q, want %q", got, want)
		}
		if calls.Add(1) == 1 {
			fmt.Fprint(w, toolStream())
			return
		}
		var req struct {
			Thinking Thinking `json:"thinking"`
			Messages []struct {
				Role    string         `json:"role"`
				Content jsontext.Value `json:"content"`
			} `json:"messages"`
		}
		if err := json.UnmarshalRead(r.Body, &req); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		if got, want := req.Thinking.BlockBinding, (&BlockBinding{PrefixMismatchBehavior: "drop_block"}); !reflect.DeepEqual(got, want) {
			t.Errorf("binding = %v, want %v", got, want)
		}
		if got, want := len(req.Messages), 3; got != want {
			t.Errorf("messages = %d, want %d", got, want)
			return
		}
		var blocks []map[string]any
		if err := json.Unmarshal(req.Messages[1].Content, &blocks); err != nil {
			t.Errorf("decode assistant: %v", err)
			return
		}
		var types []string
		for _, b := range blocks {
			types = append(types, b["type"].(string))
		}
		want := []string{"thinking", "text", "tool_use", "redacted_thinking", "text", "thinking", "tool_use"}
		if !reflect.DeepEqual(types, want) {
			t.Errorf("types = %v, want %v", types, want)
		}
		for i, want := range map[int]string{1: "Before<&>", 4: "After"} {
			if got := blocks[i]["text"]; got != want {
				t.Errorf("block text = %q, want %q", got, want)
			}
		}
		if got, want := blocks[0]["signature"], any("sig-end"); got != want {
			t.Errorf("signature = %v, want %v", got, want)
		}
		if !strings.Contains(string(req.Messages[1].Content), `"input":{"path":"file","limit":9007199254740993}`) {
			t.Errorf("assistant = %s, want exact tool input", req.Messages[1].Content)
		}
		if got, want := blocks[6]["input"], any(map[string]any{}); !reflect.DeepEqual(got, want) {
			t.Errorf("empty input = %v, want %v", got, want)
		}
		if err := json.Unmarshal(req.Messages[2].Content, &blocks); err != nil {
			t.Errorf("decode results: %v", err)
			return
		}
		if got, want := len(blocks), 3; got != want {
			t.Errorf("results = %d, want %d", got, want)
			return
		}
		if got, want := blocks[0]["tool_use_id"], any("call_one"); got != want {
			t.Errorf("result id = %v, want %v", got, want)
		}
		if got, want := blocks[1]["is_error"], any(true); got != want {
			t.Errorf("is_error = %v, want %v", got, want)
		}
		if got, want := blocks[2]["text"], any("notice"); got != want {
			t.Errorf("notice = %v, want %v", got, want)
		}
		fmt.Fprint(w, textStream("end_turn"))
	}))
	c := testClient(t, srv)
	c.effort = llm.EffortHigh
	req := &llm.Request{
		Messages:  []llm.Message{llm.UserMessage("question")},
		MaxTokens: 2048,
		Tools:     []llm.ToolDef{{Name: "read", Schema: jsontext.Value(`{"type":"object"}`)}, {Name: "write", Schema: jsontext.Value(`{"type":"object"}`)}},
	}
	var deltas strings.Builder
	out, err := c.StreamComplete(t.Context(), req, func(s string) { deltas.WriteString(s) })
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if got, want := out.StopReason, llm.StopToolUse; got != want {
		t.Errorf("stop = %q, want %q", got, want)
	}
	if got, want := len(out.ToolCalls), 2; got != want {
		t.Fatalf("calls = %d, want %d", got, want)
	}
	if !reflect.DeepEqual(out.ToolCalls, out.Message.ToolCalls) {
		t.Errorf("message calls = %v, want %v", out.Message.ToolCalls, out.ToolCalls)
	}
	if err := store.ValidateAssistantMessage(out.Message); err != nil {
		t.Fatalf("ValidateAssistantMessage: %v", err)
	}
	if got, want := deltas.String(), out.Text; got != want {
		t.Errorf("deltas = %q, want %q", got, want)
	}
	if got, want := out.Text, "Before<&>\n\nAfter"; got != want {
		t.Errorf("text = %q, want %q", got, want)
	}
	data, err := json.Marshal(out.Message)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	st, err := store.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	const session = "11111111-1111-4111-8111-111111111111"
	journal, err := st.CreateMain(session, store.RuntimeBaseline{
		Inference: store.InferenceSettings{
			Model: llm.Model{
				ModelID:         c.model,
				Backend:         llm.Ant,
				URI:             srv.URL,
				MaxOutputTokens: 2048,
				ContextWindow:   1000000,
			},
			SystemPrompt: "system",
		},
	})
	if err != nil {
		t.Fatalf("CreateMain: %v", err)
	}
	if _, err := journal.CommitMessage(store.MessageInput{Role: llm.RoleUser, Msg: jsontext.Value(`{"role":"user","text":"question"}`)}); err != nil {
		t.Fatalf("CommitMessage: %v", err)
	}
	if _, err := journal.CommitAssistantToolUnit(store.MessageInput{Role: llm.RoleAssistant, Msg: data},
		store.MessageInput{Role: llm.RoleTool, Msg: jsontext.Value(`{"role":"tool","tool_id":"call_one","text":"file"}`)},
		store.MessageInput{Role: llm.RoleTool, Msg: jsontext.Value(`{"role":"tool","tool_id":"call_two","text":"denied","is_error":true}`)},
	); err != nil {
		t.Fatalf("CommitAssistantToolUnit: %v", err)
	}
	reopened, err := st.OpenMain(session)
	if err != nil {
		t.Fatalf("OpenMain: %v", err)
	}
	snapshot, err := reopened.SnapshotContext()
	if err != nil {
		t.Fatalf("SnapshotContext: %v", err)
	}
	if got, want := len(snapshot.Projection.Suffix), 4; got != want {
		t.Fatalf("suffix messages = %d, want %d", got, want)
	}
	replay := snapshot.Projection.Suffix[1].Message
	var wantReplay llm.Message
	if err := json.Unmarshal(data, &wantReplay); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if !reflect.DeepEqual(replay, wantReplay) {
		t.Errorf("replay = %#v, want %#v", replay, wantReplay)
	}
	req.Messages = append(req.Messages, replay, llm.UserMessage("notice"), llm.ToolMessage("call_one", "file"), llm.Message{
		Role:    llm.RoleTool,
		ToolID:  "call_two",
		Text:    "denied",
		IsError: true,
	})
	if _, err := c.Complete(t.Context(), req); err != nil {
		t.Fatalf("tool continuation: %v", err)
	}
	for _, tc := range []struct {
		name string
		edit func(*llm.Message)
	}{
		{"Text", func(m *llm.Message) { m.Text = "cutoff" }},
		{"ClearText", func(m *llm.Message) { m.Text = "" }},
		{"ClearLayout", func(m *llm.Message) { m.AntOutput = nil }},
		{"Call", func(m *llm.Message) { m.ToolCalls[0].Input = jsontext.Value(`{"path":"edited"}`) }},
		{"ClearCalls", func(m *llm.Message) { m.ToolCalls = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var edited llm.Message
			if err := json.Unmarshal(data, &edited); err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}
			tc.edit(&edited)
			blocks := c.messageBlocks(edited)
			var (
				text  strings.Builder
				tools []llm.ToolCall
			)
			for _, value := range blocks {
				b := value.(block)
				switch b.Type {
				case "thinking", "redacted_thinking":
					t.Errorf("edited replay type = %q, want unsigned content", b.Type)
				case "text":
					text.WriteString(b.Text)
				case "tool_use":
					tools = append(tools, llm.ToolCall{
						ID:    b.ID,
						Name:  b.Name,
						Input: b.Input,
					})
				}
			}
			if got, want := text.String(), edited.Text; got != want {
				t.Errorf("text = %q, want %q", got, want)
			}
			if !reflect.DeepEqual(tools, edited.ToolCalls) {
				t.Errorf("tools = %v, want %v", tools, edited.ToolCalls)
			}
		})
	}
	foreign := &Client{model: "foreign"}
	body, err := foreign.requestBody(&llm.Request{Messages: []llm.Message{replay}})
	if err != nil {
		t.Fatalf("foreign request: %v", err)
	}
	if strings.Contains(string(body), "sig-end") || strings.Contains(string(body), "secret") {
		t.Errorf("foreign body = %s, want no opaque reasoning", body)
	}
	if !strings.Contains(string(body), `yah type=\"reasoning\"`) || !strings.Contains(string(body), "plan") {
		t.Errorf("foreign body = %s, want readable reasoning", body)
	}
}

func TestRequestToolsAndEffort(t *testing.T) {
	defs := []llm.ToolDef{{Name: "read", Schema: jsontext.Value(`{"type":"object"}`)}, {Name: "write", Schema: jsontext.Value(`{"type":"object"}`)}}
	for _, tc := range []struct {
		name    string
		allowed []string
		want    int
		none    bool
	}{{"All", nil, 2, false}, {"None", []string{}, 2, true}, {"Subset", []string{"write"}, 1, false}} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Client{model: "claude-haiku-5-5", effort: llm.EffortXHigh}
			body, err := c.requestBody(&llm.Request{
				Tools:           defs,
				AllowedTools:    tc.allowed,
				ReasoningEffort: llm.EffortNone,
				Messages:        []llm.Message{llm.UserMessage("go")},
			})
			if err != nil {
				t.Fatalf("requestBody: %v", err)
			}
			var req struct {
				Tools      []toolDefinition `json:"tools"`
				ToolChoice *struct {
					Type string `json:"type"`
				} `json:"tool_choice"`
				Thinking     Thinking `json:"thinking"`
				OutputConfig any      `json:"output_config"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}
			if got, want := len(req.Tools), tc.want; got != want {
				t.Errorf("tools = %d, want %d", got, want)
			}
			if got, want := req.ToolChoice != nil, tc.none; got != want {
				t.Errorf("none = %t, want %t", got, want)
			}
			if got, want := req.Thinking.Type, "disabled"; got != want {
				t.Errorf("thinking = %q, want %q", got, want)
			}
			if got, want := req.OutputConfig, any(nil); got != want {
				t.Errorf("output_config = %v, want %v", got, want)
			}
			if tc.name == "Subset" && req.Tools[0].Name != "write" {
				t.Errorf("tool = %q, want write", req.Tools[0].Name)
			}
			for _, effort := range []llm.Effort{"", llm.EffortHigh} {
				b, err := c.requestBody(&llm.Request{ReasoningEffort: effort})
				if err != nil {
					t.Fatalf("requestBody: %v", err)
				}
				var wire struct {
					OutputConfig struct {
						Effort llm.Effort `json:"effort"`
					} `json:"output_config"`
					Thinking Thinking `json:"thinking"`
				}
				if err := json.Unmarshal(b, &wire); err != nil {
					t.Fatalf("Unmarshal: %v", err)
				}
				want := effort
				if want == "" {
					want = llm.EffortXHigh
				}
				if got := wire.OutputConfig.Effort; got != want {
					t.Errorf("effort = %q, want %q", got, want)
				}
			}
		})
	}
}

func TestForeignToolIDs(t *testing.T) {
	c := &Client{model: "model"}
	for _, id := range []string{"call_ok-1", "call:foreign/123", ""} {
		req := &llm.Request{Messages: []llm.Message{{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
			ID:    id,
			Name:  "read",
			Input: jsontext.Value(`{}`),
		}}}, llm.ToolMessage(id, "done")}}
		body, err := c.requestBody(req)
		if err != nil {
			t.Fatalf("requestBody: %v", err)
		}
		var wire struct {
			Messages []struct {
				Content []struct {
					ID        string `json:"id"`
					ToolUseID string `json:"tool_use_id"`
				} `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &wire); err != nil {
			t.Fatalf("Unmarshal: %v", err)
		}
		got := wire.Messages[0].Content[0].ID
		if !validToolID.MatchString(got) {
			t.Errorf("id = %q, want API pattern", got)
		}
		if want := wire.Messages[1].Content[0].ToolUseID; got != want {
			t.Errorf("call id = %q, want %q", got, want)
		}
		if id == "call_ok-1" && got != id {
			t.Errorf("valid id = %q, want %q", got, id)
		}
		if got := req.Messages[0].ToolCalls[0].ID; got != id {
			t.Errorf("typed id = %q, want %q", got, id)
		}
	}
}

func TestContextCapacity(t *testing.T) {
	for _, tc := range []struct {
		name, kind, message string
		status              int
		want                bool
	}{
		{"Capacity", "invalid_request_error", "prompt is too long: 1001 tokens > 1000 maximum", 400, true},
		{"OtherType", "api_error", "prompt is too long: 1001 tokens > 1000 maximum", 400, false},
		{"OtherStatus", "invalid_request_error", "prompt is too long: 1001 tokens > 1000 maximum", 500, false},
		{"OtherMessage", "invalid_request_error", "unrelated prompt is too long: example", 400, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				fmt.Fprintf(w, `{"error":{"type":%q,"message":%q}}`, tc.kind, tc.message)
			}))
			_, err := testClient(t, srv).Complete(t.Context(), &llm.Request{MaxTokens: 128, Messages: []llm.Message{llm.UserMessage("go")}})
			if got := errors.Is(err, llm.ErrContextCapacity); got != tc.want {
				t.Errorf("capacity = %t, want %t (error %v)", got, tc.want, err)
			}
		})
	}
}

func TestThinkingBindingTransitions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		effort   llm.Effort
		disabled bool
	}{
		{name: "Effort", effort: llm.EffortHigh},
		{
			name:     "Disabled",
			effort:   llm.EffortNone,
			disabled: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				expectedTools int
				expectedNone  bool
				calls         atomic.Int32
			)
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Thinking   Thinking         `json:"thinking"`
					Tools      []toolDefinition `json:"tools"`
					ToolChoice *struct {
						Type string `json:"type"`
					} `json:"tool_choice"`
					Messages []struct {
						Role    llm.Role       `json:"role"`
						Content jsontext.Value `json:"content"`
					} `json:"messages"`
				}
				if err := json.UnmarshalRead(r.Body, &req); err != nil {
					t.Errorf("decode request: %v", err)
					return
				}
				first := calls.Add(1) == 1
				wantBeta := thinkingBindingBeta
				wantBinding := &BlockBinding{PrefixMismatchBehavior: "drop_block"}
				if tc.disabled && !first {
					wantBeta, wantBinding = "", nil
				}
				if got := r.Header.Get("anthropic-beta"); got != wantBeta {
					t.Errorf("beta = %q, want %q", got, wantBeta)
				}
				if got := req.Thinking.BlockBinding; !reflect.DeepEqual(got, wantBinding) {
					t.Errorf("binding = %v, want %v", got, wantBinding)
				}
				if first {
					fmt.Fprint(w, toolStream())
					return
				}
				if got, want := len(req.Tools), expectedTools; got != want {
					t.Errorf("tools = %d, want %d", got, want)
				}
				if got, want := req.ToolChoice != nil && req.ToolChoice.Type == "none", expectedNone; got != want {
					t.Errorf("none = %t, want %t", got, want)
				}
				var types []string
				for _, m := range req.Messages {
					if m.Role != llm.RoleAssistant {
						continue
					}
					var blocks []block
					if err := json.Unmarshal(m.Content, &blocks); err != nil {
						t.Errorf("decode assistant: %v", err)
						return
					}
					for _, b := range blocks {
						types = append(types, b.Type)
					}
				}
				wantTypes := []string{"thinking", "text", "tool_use", "redacted_thinking", "text", "thinking", "tool_use"}
				if tc.disabled {
					wantTypes = []string{"text", "tool_use", "text", "tool_use"}
				}
				if !reflect.DeepEqual(types, wantTypes) {
					t.Errorf("types = %v, want %v", types, wantTypes)
				}
				fmt.Fprint(w, textStream("end_turn"))
			}))
			c := testClient(t, srv)
			c.effort = tc.effort
			if tc.disabled {
				c.model, c.effort = "claude-haiku-5-5", llm.EffortHigh
			}
			defs := []llm.ToolDef{{Name: "read", Schema: jsontext.Value(`{"type":"object"}`)}, {Name: "write", Schema: jsontext.Value(`{"type":"object"}`)}}
			prefix := []llm.Message{llm.UserMessage("earlier turn"), llm.UserMessage("transient harness notice"), llm.UserMessage("question")}
			out, err := c.Complete(t.Context(), &llm.Request{
				SystemPrompt: "original",
				Messages:     prefix,
				Tools:        defs,
				MaxTokens:    2048,
			})
			if err != nil {
				t.Fatalf("Complete: %v", err)
			}
			c.effort = tc.effort
			for _, transition := range []struct {
				name    string
				prefix  []llm.Message
				allowed []string
			}{
				{"NoticeRemoved", []llm.Message{prefix[0], prefix[2]}, nil},
				{"Compacted", []llm.Message{llm.UserMessage("continuation seed")}, nil},
				{"Restricted", []llm.Message{prefix[0], prefix[2]}, []string{"read"}},
				{"NoTools", []llm.Message{prefix[0], prefix[2]}, []string{}},
			} {
				t.Run(transition.name, func(t *testing.T) {
					expectedTools, expectedNone = 2, transition.allowed != nil && len(transition.allowed) == 0
					if len(transition.allowed) > 0 {
						expectedTools = 1
					}
					messages := append(transition.prefix, out.Message, llm.ToolMessage("call_one", "file"), llm.ToolMessage("call_two", "done"))
					if _, err := c.Complete(t.Context(), &llm.Request{
						SystemPrompt: "updated",
						Messages:     messages,
						Tools:        defs,
						AllowedTools: transition.allowed,
						MaxTokens:    2048,
					}); err != nil {
						t.Fatalf("continuation: %v", err)
					}
				})
			}
		})
	}
}
