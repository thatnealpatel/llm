package llm

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"reflect"
	"testing"
)

func TestToChatMessagesWire(t *testing.T) {
	tests := []struct {
		name string
		msg  Message
		want string
	}{
		{
			name: "AssistantText",
			msg:  Message{Role: RoleAssistant, Text: "hello world"},
			want: `{"role":"assistant","content":"hello world"}`,
		},
		{
			name: "AssistantWithToolCalls",
			msg: Message{Role: RoleAssistant, Text: "checking", ToolCalls: []ToolCall{{
				ID: "call_1", Name: "bash", Input: jsontext.Value(`{"cmd":"ls"}`),
			}}},
			want: `{"role":"assistant","content":"checking","tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"cmd\":\"ls\"}"}}]}`,
		},
		{
			name: "User",
			msg:  UserMessage("hi there"),
			want: `{"role":"user","content":"hi there"}`,
		},
		{
			name: "ToolResult",
			msg:  ToolMessage("call_xyz", "output here"),
			want: `{"role":"tool","content":"output here","tool_call_id":"call_xyz"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chat := toChatMessages([]Message{tt.msg}, "glm-5.2", OpenCode)
			if got, want := len(chat), 1; got != want {
				t.Fatalf("messages = %d, want %d", got, want)
			}
			got, err := json.Marshal(chat[0])
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			if string(got) != tt.want {
				t.Errorf("message = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestBuildChatMessages(t *testing.T) {
	t.Run("NoFold", func(t *testing.T) {
		msgs := []Message{UserMessage("hello")}
		got := buildChatMessages("sys prompt", msgs, "glm-5.2", OpenCode)
		if len(got) != 2 {
			t.Fatalf("got %d messages, want 2", len(got))
		}
		if got, want := got[0].Role, "system"; got != want {
			t.Errorf("first role = %q, want %q", got, want)
		}
		if got, want := got[0].Content, "sys prompt"; got != want {
			t.Errorf("system content = %q, want %q", got, want)
		}
		if got, want := got[1].Role, "user"; got != want {
			t.Errorf("second role = %q, want %q", got, want)
		}
	})

	t.Run("NoFoldEmptyPrompt", func(t *testing.T) {
		msgs := []Message{UserMessage("hello")}
		got := buildChatMessages("", msgs, "glm-5.2", OpenCode)
		if len(got) != 1 {
			t.Fatalf("got %d messages, want 1", len(got))
		}
		if got, want := got[0].Role, "user"; got != want {
			t.Errorf("role = %q, want %q", got, want)
		}
		if got, want := got[0].Content, "hello"; got != want {
			t.Errorf("content = %q, want %q", got, want)
		}
	})
}

func TestBuildChatMessageHistory(t *testing.T) {
	toolCall := openAIToolCall{ID: "call_1", Type: "function"}
	toolCall.Function.Name = "read"
	toolCall.Function.Arguments = `{"path":"a.go"}`
	tests := []struct {
		name    string
		prompt  string
		history []Message
		model   string
		backend Backend
		want    []chatMessage
	}{
		{
			name:   "ToolHistory",
			prompt: "you are helpful",
			history: []Message{
				UserMessage("show me file a.go"),
				{
					Role: RoleAssistant,
					Text: "I found it",
					ToolCalls: []ToolCall{{
						ID: "call_1", ItemID: "fc_1", Name: "read", Input: jsontext.Value(`{"path":"a.go"}`),
					}},
				},
				ToolMessage("call_1", "package main"),
				UserMessage("what's in it?"),
			},
			model:   "glm-5.2",
			backend: OpenCode,
			want: []chatMessage{
				{Role: "system", Content: "you are helpful"},
				{Role: "user", Content: "show me file a.go"},
				{
					Role:      "assistant",
					Content:   "I found it",
					ToolCalls: []openAIToolCall{toolCall},
				},
				{
					Role:       "tool",
					Content:    "package main",
					ToolCallID: "call_1",
				},
				{Role: "user", Content: "what's in it?"},
			},
		},
		{
			name: "CodexHistoryOnChangedChatModel",
			history: []Message{{
				Role: RoleAssistant,
				Text: "found it",
				ToolCalls: []ToolCall{{
					ID:     "call_1",
					ItemID: "fc_1",
					Name:   "read",
					Input:  jsontext.Value(`{"path":"a.go"}`),
				}},
				Reasoning: []ReasoningBlock{{
					Model:     "gpt-5.5",
					ID:        "rs_1",
					Encrypted: "ENC",
					Summary:   []string{"thinking"},
				}},
			}},
			model:   "deepseek/deepseek-v4-flash-0731",
			backend: OpenRouter,
			want: []chatMessage{{
				Role:      "assistant",
				Content:   "<yah type=\"reasoning\" model=\"gpt-5.5\">thinking</yah>\n\nfound it",
				ToolCalls: []openAIToolCall{toolCall},
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildChatMessages(tt.prompt, tt.history, tt.model, tt.backend)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("buildChatMessages = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestReasoningReplayChat(t *testing.T) {
	const model = "deepseek/deepseek-v4-flash-0731"
	detail0 := jsontext.Value(`{"type":"reasoning.text","text":"The user wants","format":"unknown","index":0}`)
	detail1 := jsontext.Value(`{"type":"reasoning.text","text":" a fix.","format":"unknown","index":1}`)

	wire := func(t *testing.T, m Message, backend Backend) map[string]jsontext.Value {
		t.Helper()
		chat := toChatMessages([]Message{m}, model, backend)
		b, err := json.Marshal(chat[0])
		if err != nil {
			t.Fatalf("marshal chat message: %v", err)
		}
		var probe map[string]jsontext.Value
		if err := json.Unmarshal(b, &probe); err != nil {
			t.Fatalf("unmarshal probe: %v", err)
		}
		return probe
	}

	t.Run("OpenRouterDetails", func(t *testing.T) {
		probe := wire(t, Message{
			Role: RoleAssistant, Text: "answer",
			Reasoning: []ReasoningBlock{
				{Model: model, Detail: detail0},
				{Model: model, Detail: detail1},
			},
		}, OpenRouter)
		want, _ := json.Marshal([]jsontext.Value{detail0, detail1})
		if got := string(probe["reasoning_details"]); got != string(want) {
			t.Errorf("reasoning_details = %s, want %s", got, want)
		}
		if _, ok := probe["reasoning"]; ok {
			t.Errorf("reasoning present alongside reasoning_details, want details only")
		}
		if _, ok := probe["reasoning_content"]; ok {
			t.Errorf("reasoning_content present on OpenRouter wire, want absent")
		}
	})

	t.Run("OpenRouterTextFallback", func(t *testing.T) {
		probe := wire(t, Message{
			Role: RoleAssistant, Text: "answer",
			Reasoning: []ReasoningBlock{{Model: model, Text: "thinking hard"}},
		}, OpenRouter)
		if got, want := string(probe["reasoning"]), `"thinking hard"`; got != want {
			t.Errorf("reasoning = %s, want %s", got, want)
		}
		if _, ok := probe["reasoning_details"]; ok {
			t.Errorf("reasoning_details present without Detail blocks, want absent")
		}
	})

	t.Run("OpenRouterDetailsWinOverText", func(t *testing.T) {
		probe := wire(t, Message{
			Role: RoleAssistant, Text: "answer",
			Reasoning: []ReasoningBlock{
				{Model: model, Text: "plain"},
				{Model: model, Detail: detail0},
				{Model: "other-model", Text: "foreign thinking"},
			},
		}, OpenRouter)
		want, _ := json.Marshal([]jsontext.Value{detail0})
		if got := string(probe["reasoning_details"]); got != string(want) {
			t.Errorf("reasoning_details = %s, want %s", got, want)
		}
		if _, ok := probe["reasoning"]; ok {
			t.Errorf("reasoning present alongside reasoning_details, want details only")
		}
		var content string
		if err := json.Unmarshal(probe["content"], &content); err != nil {
			t.Fatal(err)
		}
		if want := "<yah type=\"reasoning\" model=\"other-model\">foreign thinking</yah>\n\nanswer"; content != want {
			t.Errorf("content = %q, want %q", content, want)
		}
	})

	t.Run("ForeignModelPreservesPlaintext", func(t *testing.T) {
		cases := []struct {
			name   string
			blocks []ReasoningBlock
			want   string
		}{
			{"Text", []ReasoningBlock{{Model: "other-model", Text: "foreign thinking"}}, "foreign thinking"},
			{"Details", []ReasoningBlock{{Model: "other-model", Detail: detail0}, {Model: "other-model", Detail: detail1}}, "The user wants\n a fix."},
			{"SeparatedBlocks", []ReasoningBlock{
				{Model: "other-model", Detail: jsontext.Value(`{"type":"reasoning.text","text":"First thought","index":0}`)},
				{Model: "other-model", Detail: jsontext.Value(`{"type":"reasoning.encrypted","data":"SECRET","index":1}`)},
				{Model: "other-model", Detail: jsontext.Value(`{"type":"reasoning.text","text":"Second thought","index":2}`)},
			}, "First thought\nSecond thought"},
			{"SummaryDetail", []ReasoningBlock{{Model: "other-model", Detail: jsontext.Value(`{"type":"reasoning.summary","summary":"weighing options","signature":"SECRET"}`)}}, "weighing options"},
			{"CodexSummary", []ReasoningBlock{{
				Model:     "other-model",
				ID:        "rs_1",
				Encrypted: "SECRET",
				Summary:   []string{"first", "second"},
			}}, "first\nsecond"},
			{"Opaque", []ReasoningBlock{
				{
					Model:     "other-model",
					ID:        "rs_1",
					Encrypted: "SECRET",
				},
				{Model: "other-model", Detail: jsontext.Value(`{"type":"reasoning.encrypted","data":"SECRET"}`)},
				{Model: "other-model", Detail: jsontext.Value(`{"type":"reasoning.redacted","text":"SECRET"}`)},
			}, ""},
		}
		for _, backend := range []Backend{OpenRouter, OpenCode} {
			for _, tc := range cases {
				t.Run(string(backend)+"/"+tc.name, func(t *testing.T) {
					probe := wire(t, Message{
						Role:      RoleAssistant,
						Text:      "answer",
						Reasoning: tc.blocks,
					}, backend)
					for _, key := range []string{"reasoning", "reasoning_content", "reasoning_details"} {
						if _, ok := probe[key]; ok {
							t.Errorf("%s present for foreign-model blocks, want absent", key)
						}
					}
					want := "answer"
					if tc.want != "" {
						want = "<yah type=\"reasoning\" model=\"other-model\">" + tc.want + "</yah>\n\nanswer"
					}
					var content string
					if err := json.Unmarshal(probe["content"], &content); err != nil {
						t.Fatal(err)
					}
					if content != want {
						t.Errorf("content = %q, want %q", content, want)
					}
				})
			}
		}
	})

	t.Run("ForeignModelsKeepTheirSource", func(t *testing.T) {
		message := Message{
			Role: RoleAssistant, Text: "answer",
			Reasoning: []ReasoningBlock{
				{Model: "first-model", Text: "one"},
				{Model: "second-model", Text: "two"},
				{Model: "first-model", Text: "three"},
			},
		}
		want := "<yah type=\"reasoning\" model=\"first-model\">one\nthree</yah>\n\n" +
			"<yah type=\"reasoning\" model=\"second-model\">two</yah>\n\nanswer"
		if got := message.ReplayText("live-model"); got != want {
			t.Errorf("replay = %q, want %q", got, want)
		}
	})

	t.Run("UntaggedReplays", func(t *testing.T) {
		// Parity with the codex gate: an
		// untagged block belongs to whichever
		// model is live.
		probe := wire(t, Message{
			Role: RoleAssistant, Text: "answer",
			Reasoning: []ReasoningBlock{{Text: "untagged"}},
		}, OpenRouter)
		if got, want := string(probe["reasoning"]), `"untagged"`; got != want {
			t.Errorf("reasoning = %s, want %s", got, want)
		}
	})

	t.Run("NonAssistantNeverReplays", func(t *testing.T) {
		for _, blockModel := range []string{model, "other-model", ""} {
			t.Run("Model="+blockModel, func(t *testing.T) {
				probe := wire(t, Message{
					Role: RoleUser, Text: "question",
					Reasoning: []ReasoningBlock{{Model: blockModel, Text: "stray"}},
				}, OpenRouter)
				if _, ok := probe["reasoning"]; ok {
					t.Errorf("reasoning present on user message, want absent")
				}
				if got, want := string(probe["content"]), `"question"`; got != want {
					t.Errorf("content = %s, want %s", got, want)
				}
			})
		}
	})

	t.Run("CodexEncryptedNeverOnChatWire", func(t *testing.T) {
		probe := wire(t, Message{
			Role: RoleAssistant, Text: "answer",
			Reasoning: []ReasoningBlock{{
				Model:     model,
				ID:        "rs_1",
				Encrypted: "ENC",
				Summary:   []string{"s"},
			}},
		}, OpenRouter)
		for _, key := range []string{"reasoning", "reasoning_content", "reasoning_details", "encrypted"} {
			if _, ok := probe[key]; ok {
				t.Errorf("%s present for encrypted-only block, want absent", key)
			}
		}
	})
}

func TestGPTReasoningReplayBlindsSourceWithoutChangingIdentity(t *testing.T) {
	message := Message{
		Role:      RoleAssistant,
		Text:      "answer",
		Reasoning: []ReasoningBlock{{Model: "gpt-6.1-sol", Text: "analysis"}},
	}
	got := message.ReplayText("gpt-6.2-sol")
	want := YahReasoning("gpt-sol", "analysis") + "\n\nanswer"
	if got != want {
		t.Errorf("foreign replay = %q, want %q", got, want)
	}
	if got, want := message.ReplayText("gpt-6.1-sol"), "answer"; got != want {
		t.Errorf("same-model replay = %q, want %q", got, want)
	}
	if got, want := message.Reasoning[0].Model, "gpt-6.1-sol"; got != want {
		t.Errorf("internal identity = %q, want %q", got, want)
	}
}
