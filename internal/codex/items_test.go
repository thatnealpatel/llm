package codex

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"reflect"
	"slices"
	"testing"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/tools"
)

// buildJSON marshals the wire request for req under model
// "gpt-5.5" and decodes it into a generic map for scoped-field
// assertions.
func buildJSON(t *testing.T, req *llm.Request) map[string]any {
	t.Helper()
	wire, err := buildRequest("gpt-5.5", req, "")
	if err != nil {
		t.Fatalf("buildRequest: %v", err)
	}
	raw, err := json.Marshal(wire)
	if err != nil {
		t.Fatalf("marshal wire: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal wire: %v", err)
	}
	return m
}

func TestBuildRequest(t *testing.T) {
	t.Run("Envelope", func(t *testing.T) {
		m := buildJSON(t, &llm.Request{SystemPrompt: "steer"})

		if got, want := m["stream"], true; got != want {
			t.Errorf("stream: got %v, want %v", got, want)
		}
		if got, want := m["store"], false; got != want {
			t.Errorf("store: got %v, want %v", got, want)
		}
		if got, want := m["tool_choice"], "auto"; got != want {
			t.Errorf("tool_choice: got %v, want %v", got, want)
		}
		reasoning, ok := m["reasoning"].(map[string]any)
		if !ok {
			t.Fatalf("reasoning: got %T, want object", m["reasoning"])
		}
		if got, want := reasoning["summary"], "auto"; got != want {
			t.Errorf("reasoning.summary: got %v, want %v", got, want)
		}
		include, ok := m["include"].([]any)
		if !ok || len(include) != 1 || include[0] != "reasoning.encrypted_content" {
			t.Errorf("include: got %v, want [reasoning.encrypted_content]", m["include"])
		}
	})
}

func TestBuildRequestEffort(t *testing.T) {
	cases := []struct {
		effort  llm.Effort
		present bool
	}{
		{"", false},
		{llm.EffortNone, true},
		{llm.EffortMinimal, true},
		{llm.EffortLow, true},
		{llm.EffortMedium, true},
		{llm.EffortHigh, true},
		{llm.EffortXHigh, true},
		{llm.EffortMax, true},
	}
	for _, tc := range cases {
		t.Run(string(tc.effort), func(t *testing.T) {
			m := buildJSON(t, &llm.Request{ReasoningEffort: tc.effort})
			reasoning := m["reasoning"].(map[string]any)
			got, ok := reasoning["effort"]
			if ok != tc.present {
				t.Fatalf("effort present: got %v, want %v", ok, tc.present)
			}
			if tc.present {
				if want := string(tc.effort); got != want {
					t.Errorf("effort: got %v, want %v", got, want)
				}
			}
		})
	}
}

func TestBuildToolsSchema(t *testing.T) {
	schema := jsontext.Value(`{"type":"object","properties":{"path":{"type":"string"},"line":{"type":"integer"}},"required":["path"]}`)
	wire, err := buildRequest("gpt-5.5", &llm.Request{
		Tools: []llm.ToolDef{{
			Name:        "read",
			Description: "read a file",
			Schema:      schema,
		}},
	}, "")
	if err != nil {
		t.Fatalf("buildRequest: %v", err)
	}
	if got, want := len(wire.Tools), 1; got != want {
		t.Fatalf("tools: got %d, want %d", got, want)
	}
	tool := wire.Tools[0]
	if got, want := tool.Type, "function"; got != want {
		t.Errorf("type: got %v, want %v", got, want)
	}
	if got, want := tool.Name, "read"; got != want {
		t.Errorf("name: got %v, want %v", got, want)
	}
	if got, want := string(tool.Parameters), string(schema); got != want {
		t.Errorf("parameters: got %v, want %v", got, want)
	}

	// The tool must be flat and explicitly
	// opt out of strict mode so Responses
	// preserves optional parameters.
	raw, err := json.Marshal(tool)
	if err != nil {
		t.Fatalf("marshal tool: %v", err)
	}
	var probe map[string]jsontext.Value
	if err := json.Unmarshal(raw, &probe); err != nil {
		t.Fatalf("unmarshal tool: %v", err)
	}
	if got := string(probe["strict"]); got != "false" {
		t.Errorf("strict = %q, want explicit false", got)
	}
}

func TestBuildToolsStrict(t *testing.T) {
	cases := []struct {
		name   string
		strict bool
	}{
		{"tool_edit", true},
		{"tool_write", true},
		{"tool_bash", true},
		{"tool_fetch", true},
		{"tool_arxiv", true},
		{"tool_bug_report", true},
		{"tool_openalex", false},
		{tools.MessageName, true},
		{"tool_think", false},
		{"tool_nudge", true},
		{"tool_read", false},
		{"tool_search", false},
		{"tool_subagent", false},
		{"tool_task", false},
		{"tool_ytop", false},
		{"tool_yield", false},
	}
	message := tools.MessageTool().Definition()
	schema, err := json.Marshal(message.Schema)
	if err != nil {
		t.Fatalf("marshal %s schema: %v", message.Name, err)
	}
	defs := make([]llm.ToolDef, len(cases))
	for i, tc := range cases {
		if tc.name == message.Name {
			defs[i] = llm.ToolDef{
				Name:        message.Name,
				Description: message.Description,
				Schema:      schema,
			}
			continue
		}
		defs[i] = llm.ToolDef{Name: tc.name, Schema: jsontext.Value(`{"type":"object"}`)}
	}
	request := buildJSON(t, &llm.Request{Tools: defs})
	encoded, ok := request["tools"].([]any)
	if !ok {
		t.Fatalf("tools = %T, want array", request["tools"])
	}
	if got, want := len(encoded), len(cases); got != want {
		t.Fatalf("tools length = %d, want %d", got, want)
	}
	for i, tc := range cases {
		tool, ok := encoded[i].(map[string]any)
		if !ok {
			t.Errorf("tool %q = %T, want object", tc.name, encoded[i])
			continue
		}
		if got, ok := tool["strict"].(bool); !ok || got != tc.strict {
			t.Errorf("tool %q strict = %v, want %v", tc.name, tool["strict"], tc.strict)
		}
		if tc.name != tools.MessageName {
			continue
		}
		parameters, ok := tool["parameters"].(map[string]any)
		if !ok {
			t.Fatalf("%s parameters = %T, want object", tc.name, tool["parameters"])
		}
		if got, want := parameters["additionalProperties"], false; got != want {
			t.Errorf("%s additionalProperties = %v, want %v", tc.name, got, want)
		}
		required, _ := parameters["required"].([]any)
		if len(required) != 2 || !slices.Contains(required, "target") || !slices.Contains(required, "body") {
			t.Errorf("%s required = %v, want exactly target and body", tc.name, parameters["required"])
		}
		properties, _ := parameters["properties"].(map[string]any)
		if len(properties) != 2 || properties["target"] == nil || properties["body"] == nil {
			t.Errorf("%s properties = %v, want exactly target and body", tc.name, parameters["properties"])
		}
	}
}

func TestDecodeUsagePreservesNullableFields(t *testing.T) {
	metadata, err := DecodeUsage([]byte(`{"response":{"id":"response-id","model":"returned","status":"incomplete","service_tier":"priority","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":8,"output_tokens":null,"total_tokens":null,"input_tokens_details":{"cached_tokens":3,"cache_write_tokens":2},"output_tokens_details":{"reasoning_tokens":1}}}}`))
	if err != nil {
		t.Fatalf("DecodeUsage: %v", err)
	}
	if metadata.Usage == nil {
		t.Fatalf("usage = nil, want populated")
	}
	if got, want := metadata.ProviderGenerationID, "response-id"; got != want {
		t.Errorf("provider generation ID = %q, want %q", got, want)
	}
	if got, want := metadata.NativeFinishReason, "max_output_tokens"; got != want {
		t.Errorf("native finish reason = %q, want %q", got, want)
	}
	if metadata.Usage.OutputTokens != nil {
		t.Errorf("output tokens = %v, want nil", metadata.Usage.OutputTokens)
	}
	if metadata.Usage.TotalTokens != nil {
		t.Errorf("total tokens = %v, want nil", metadata.Usage.TotalTokens)
	}
	if metadata.Usage.CacheWriteTokens == nil || *metadata.Usage.CacheWriteTokens != 2 {
		t.Errorf("cache write tokens = %v, want pointer to 2", metadata.Usage.CacheWriteTokens)
	}
}

func TestStopReason(t *testing.T) {
	cases := []struct {
		status      string
		hasToolCall bool
		want        llm.StopReason
	}{
		{"completed", false, llm.StopEndTurn},
		{"completed", true, llm.StopToolUse},
		{"incomplete", false, llm.StopMaxTokens},
		{"failed", false, llm.StopOther},
	}
	for _, tc := range cases {
		if got := stopReason(tc.status, tc.hasToolCall); got != tc.want {
			t.Errorf("stopReason(%q, %v): got %v, want %v", tc.status, tc.hasToolCall, got, tc.want)
		}
	}
}

func TestBuildRequestToolRestrictions(t *testing.T) {
	defs := []llm.ToolDef{
		{
			Name:        tools.ReadName,
			Description: "read",
			Schema:      jsontext.Value(`{"type":"object","properties":{}}`),
		},
		{
			Name:        tools.MessageName,
			Description: "steer",
			Schema:      jsontext.Value(`{"type":"object","properties":{}}`),
		},
	}
	unrestricted := buildJSON(t, &llm.Request{Tools: defs})
	for _, test := range []struct {
		name    string
		allowed []string
		choice  any
	}{
		{name: "Ordinary", choice: "auto"},
		{
			name:    "Final",
			allowed: []string{},
			choice:  "none",
		},
		{
			name:    "Coordinate",
			allowed: []string{tools.MessageName},
			choice:  map[string]any{"type": "allowed_tools", "mode": "auto", "tools": []any{map[string]any{"type": "function", "name": tools.MessageName}}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			wire := buildJSON(t, &llm.Request{Tools: defs, AllowedTools: test.allowed})
			if got, want := wire["tools"], unrestricted["tools"]; !reflect.DeepEqual(got, want) {
				t.Errorf("tools = %v, want %v", got, want)
			}
			if got, want := wire["tool_choice"], test.choice; !reflect.DeepEqual(got, want) {
				t.Errorf("tool choice = %v, want %v", got, want)
			}
		})
	}
}

func TestBuildRequestInputIDs(t *testing.T) {
	for _, test := range []struct {
		name, model, conversation, system, harness string
	}{
		{
			name:         "Repeated",
			model:        "model",
			conversation: "conversation",
			system:       "instructions",
			harness:      "harness",
		},
		{
			name:         "ModelChanged",
			model:        "other",
			conversation: "conversation",
			system:       "instructions",
			harness:      "harness",
		},
		{
			name:         "ConversationChanged",
			model:        "model",
			conversation: "other",
			system:       "instructions",
			harness:      "harness",
		},
		{
			name:         "InstructionsChanged",
			model:        "model",
			conversation: "conversation",
			system:       "other instructions",
			harness:      "harness",
		},
		{
			name:         "HarnessChanged",
			model:        "model",
			conversation: "conversation",
			system:       "instructions",
			harness:      "other harness",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			wire, err := buildRequest(test.model, &llm.Request{SystemPrompt: test.system, Messages: []llm.Message{llm.UserMessage(test.harness)}}, test.conversation)
			if err != nil {
				t.Fatalf("buildRequest: %v", err)
			}
			if got, want := len(wire.Input), 2; got != want {
				t.Fatalf("input items = %d, want %d", got, want)
			}
			if got := probeEncoded(t, wire.Input[0]); got.Role != "developer" || got.Type != typeInputText || got.Text != test.system {
				t.Errorf("leading developer prompt: got %+v", got)
			}
			if got := probeEncoded(t, wire.Input[1]); got.Role != llm.RoleUser || got.Text != test.harness {
				t.Errorf("harness message: got %+v", got)
			}
			for _, raw := range wire.Input {
				assertNoInputID(t, raw)
			}
		})
	}
}

func TestAuthoredWireIdentity(t *testing.T) {
	messages := []llm.Message{
		llm.UserMessage("same"), llm.UserMessage("same"),
		llm.ToolMessage("call", "result"),
		{
			Role:      llm.RoleAssistant,
			Text:      "answer",
			Reasoning: []llm.ReasoningBlock{{Model: "foreign", Text: "thought"}},
		},
	}
	build := func(messages []llm.Message) wireRequest {
		t.Helper()
		wire, err := buildRequest("model", &llm.Request{Messages: messages}, "conversation")
		if err != nil {
			t.Fatalf("buildRequest: %v", err)
		}
		return wire
	}
	first := build(messages)
	if got, want := string(first.Input[0]) == string(first.Input[1]), true; got != want {
		t.Errorf("equal payload inputs match = %t, want %t", got, want)
	}
	changed := slices.Clone(messages)
	changed[2].IsError = true
	if got, want := build(changed).Input, first.Input; !reflect.DeepEqual(got, want) {
		t.Errorf("storage-only change input = %s, want %s", got, want)
	}
	appended := build(append(slices.Clone(messages), llm.UserMessage("next")))
	if got, want := appended.Input[:len(first.Input)], first.Input; !reflect.DeepEqual(got, want) {
		t.Errorf("appended prefix = %s, want %s", got, want)
	}
	changed[3].Reasoning = []llm.ReasoningBlock{{Model: "foreign", Text: "different thought"}}
	if got, want := string(build(changed).Input[3]) == string(first.Input[3]), false; got != want {
		t.Errorf("projected text inputs match = %t, want %t", got, want)
	}
}

func TestBuildRequestSpeedModes(t *testing.T) {
	for _, tc := range []struct {
		mode llm.SpeedMode
		tier string
	}{
		{llm.Standard, ""}, {llm.Fast, "priority"}, {llm.UltraFast, "ultrafast"},
	} {
		t.Run(tc.mode.String(), func(t *testing.T) {
			wire, err := buildRequest("subscription-model", &llm.Request{SpeedMode: tc.mode}, "")
			if err != nil {
				t.Fatalf("buildRequest: %v", err)
			}
			if got, want := wire.ServiceTier, tc.tier; got != want {
				t.Errorf("tier got %q, want %q", got, want)
			}
			raw, err := json.Marshal(wire)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var fields map[string]any
			if err := json.Unmarshal(raw, &fields); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if tc.mode == llm.Standard {
				if _, present := fields["service_tier"]; present {
					t.Errorf("tier present got true, want false")
				}
			} else if got, want := fields["service_tier"], tc.tier; got != want {
				t.Errorf("wire tier got %v, want %q", got, want)
			}
		})
	}
	if _, err := buildRequest("model", &llm.Request{SpeedMode: llm.SpeedMode(255)}, ""); !errors.Is(err, llm.ErrInvalidSpeedMode) {
		t.Errorf("invalid mode got %v, want %v", err, llm.ErrInvalidSpeedMode)
	}
}
