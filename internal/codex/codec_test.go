package codex

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"testing"

	"patel.codes/llm/internal/llm"
)

func encodeMessages(t *testing.T, msgs []llm.Message, model, conversation string) []jsontext.Value {
	t.Helper()
	items, err := encodeInput(&llm.Request{Messages: msgs}, model, conversation)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

type encodedProbe struct {
	Type      string
	Role      llm.Role
	Text      string
	ID        string
	CallID    string
	Name      string
	Arguments string
	Output    string
}

func probeEncoded(t *testing.T, raw jsontext.Value) encodedProbe {
	t.Helper()
	var item struct {
		Type      string        `json:"type"`
		Role      llm.Role      `json:"role"`
		Content   []contentPart `json:"content"`
		ID        string        `json:"id"`
		CallID    string        `json:"call_id"`
		Name      string        `json:"name"`
		Arguments string        `json:"arguments"`
		Output    string        `json:"output"`
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		t.Fatalf("unmarshal encoded item: %v", err)
	}
	probe := encodedProbe{
		Type: item.Type, Role: item.Role, ID: item.ID, CallID: item.CallID,
		Name: item.Name, Arguments: item.Arguments, Output: item.Output,
	}
	if len(item.Content) > 0 {
		probe.Type = item.Content[0].Type
		probe.Text = item.Content[0].Text
	}
	return probe
}

func probeEncodedContent(t *testing.T, raw jsontext.Value) encodedProbe {
	t.Helper()
	probe := probeEncoded(t, raw)
	switch probe.Type {
	case typeInputText, typeOutputText, typeFunctionCallOutput:
		assertNoInputID(t, raw)
	}
	return probe
}

func assertNoInputID(t *testing.T, raw jsontext.Value) {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("unmarshal input: %v", err)
	}
	if id, present := fields["id"]; present {
		t.Errorf("input id: got %v, want field absent", id)
	}
}

func TestEncodeMessages(t *testing.T) {
	tests := []struct {
		name string
		msg  llm.Message
		want []encodedProbe
	}{
		{
			name: "User",
			msg:  llm.UserMessage("hello"),
			want: []encodedProbe{{
				Type: typeInputText,
				Role: llm.RoleUser,
				Text: "hello",
			}},
		},
		{
			name: "ToolResult",
			msg:  llm.ToolMessage("call_1", "result"),
			want: []encodedProbe{{
				Type:   typeFunctionCallOutput,
				CallID: "call_1",
				Output: "result",
			}},
		},
		{
			name: "AssistantText",
			msg: llm.Message{
				Role:      llm.RoleAssistant,
				Text:      "done",
				ToolCalls: nil,
			},
			want: []encodedProbe{{
				Type: typeOutputText,
				Role: llm.RoleAssistant,
				Text: "done",
			}},
		},
		{name: "AssistantEmptyDrops", msg: llm.Message{Role: llm.RoleAssistant}},
		{name: "UserEmptyDrops", msg: llm.Message{Role: llm.RoleUser}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			raw := encodeMessages(t, []llm.Message{test.msg}, "gpt-5.5", "conversation")
			got := make([]encodedProbe, len(raw))
			for i, item := range raw {
				got[i] = probeEncodedContent(t, item)
			}
			if !slices.Equal(got, test.want) {
				t.Errorf("encoded items = %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestEncodeTypedCanonicalOrderReasoningLast(t *testing.T) {
	// Arrival order: message, function_call, reasoning
	out := parsedOutput(t,
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}`,
		`{"type":"function_call","id":"fc_1","call_id":"call_1","name":"search","arguments":"{\"q\":\"cats\"}"}`,
		`{"type":"reasoning","id":"rs_1","encrypted_content":"ENC-BLOB","summary":[]}`,
	)

	msg := decodeResponseMessage(out, "gpt-5.5")
	msg.CodexOutput = nil
	got := encodeMessages(t, []llm.Message{msg}, "gpt-5.5", "conversation")

	// Canonical order: reasoning, message, function_call
	if len(got) != 3 {
		t.Fatalf("items: got %d, want 3", len(got))
	}
	var probes [3]struct {
		Type             string `json:"type"`
		Role             string `json:"role"`
		ID               string `json:"id"`
		CallID           string `json:"call_id"`
		EncryptedContent string `json:"encrypted_content"`
	}
	for i, raw := range got {
		if err := json.Unmarshal(raw, &probes[i]); err != nil {
			t.Fatalf("unmarshal item %d: %v", i, err)
		}
	}
	if got, want := probes[0].Type, typeReasoning; got != want {
		t.Errorf("item 0 type: got %q, want %q", got, want)
	}
	if got, want := probes[0].ID, "rs_1"; got != want {
		t.Errorf("reasoning id: got %q, want %q", got, want)
	}
	if got, want := probes[0].EncryptedContent, "ENC-BLOB"; got != want {
		t.Errorf("invalidated raw encrypted content = %q, want %q", got, want)
	}
	if got, want := probes[1].Role, string(llm.RoleAssistant); got != want {
		t.Errorf("item 1 role: got %q, want %q", got, want)
	}
	if got, want := probes[2].Type, typeFunctionCall; got != want {
		t.Errorf("item 2 type: got %q, want %q", got, want)
	}
	if got, want := probes[2].CallID, "call_1"; got != want {
		t.Errorf("function_call call_id: got %q, want %q", got, want)
	}
}

func TestEncodeForeignChatReasoning(t *testing.T) {
	msg := llm.Message{
		Role: llm.RoleAssistant,
		Reasoning: []llm.ReasoningBlock{{
			Model:  "deepseek/deepseek-v4-flash-0731",
			Detail: jsontext.Value(`{"type":"reasoning.text","text":"I should read x.","signature":"SECRET"}`),
		}},
		ToolCalls: []llm.ToolCall{{
			ID:    "call_1",
			Name:  "read",
			Input: jsontext.Value(`{"path":"x"}`),
		}},
	}
	items := encodeMessages(t, []llm.Message{msg}, "gpt-5.5", "conversation")
	if len(items) != 2 {
		t.Fatalf("items: got %d, want text + function_call", len(items))
	}
	if got, want := probeEncoded(t, items[0]).Text, "<yah type=\"reasoning\" model=\"deepseek/deepseek-v4-flash-0731\">I should read x.</yah>"; got != want {
		t.Errorf("foreign-model text = %q, want %q", got, want)
	}
	call := probeEncoded(t, items[1])
	if call.Type != typeFunctionCall || call.CallID != "call_1" || call.Name != "read" || call.Arguments != `{"path":"x"}` {
		t.Errorf("tool call = %+v", call)
	}
}

func TestEncodeEmptyModelReasoningKept(t *testing.T) {
	msg := llm.Message{
		Role: llm.RoleAssistant,
		Text: "ok",
		Reasoning: []llm.ReasoningBlock{
			{ID: "rs_1", Encrypted: "ENC"},
		},
	}
	items := encodeMessages(t, []llm.Message{msg}, "gpt-5.5", "conversation")
	if got, want := len(items), 2; got != want {
		t.Errorf("items: got %d, want %d (reasoning + text)", got, want)
	}
}

func TestEncodeNilSummaryMarshalsAsEmptyArray(t *testing.T) {
	msg := llm.Message{
		Role: llm.RoleAssistant,
		Reasoning: []llm.ReasoningBlock{
			{
				Model:     "gpt-5.6-terra",
				ID:        "rs_1",
				Encrypted: "ENC",
			},
		},
	}
	items := encodeMessages(t, []llm.Message{msg}, "gpt-5.6-terra", "conversation")
	if len(items) == 0 {
		t.Fatal("expected reasoning item")
	}
	var ri reasoningItem
	if err := json.Unmarshal(items[0], &ri); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	raw, err := json.Marshal(ri)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if bytes.Contains(raw, []byte(`"summary":null`)) {
		t.Fatalf("summary marshaled as null; want empty array")
	}
	if !bytes.Contains(raw, []byte(`"summary":[]`)) {
		t.Errorf("summary not empty array: %s", raw)
	}
}

func TestEncodeFunctionCallIDs(t *testing.T) {
	generatedID := regexp.MustCompile(`^fc_[0-9a-f]{32}$`)
	for _, test := range []struct {
		name, callID, itemID string
		retained             bool
	}{
		{name: "ChatCompletions", callID: "chatcmpl-tool-3656b658bf84436b9470fb5aa68ea2c7"},
		{name: "Call", callID: "call_1b85280ae03e476c8e58be74"},
		{name: "ToolBash", callID: "tool_bash:8"},
		{
			name:   "WrongPrefix",
			callID: "call_1",
			itemID: "msg_1",
		},
		{
			name:   "Colon",
			callID: "call_1",
			itemID: "fc_tool:8",
		},
		{
			name:   "Space",
			callID: "call_1",
			itemID: "fc_ ",
		},
		{
			name:   "Slash",
			callID: "call_1",
			itemID: "fc_/",
		},
		{
			name:   "Unicode",
			callID: "call_1",
			itemID: "fc_é",
		},
		{
			name:   "Control",
			callID: "call_1",
			itemID: "fc_\n",
		},
		{
			name:   "UppercasePrefix",
			callID: "call_1",
			itemID: "FC_1",
		},
		{
			name:     "Native",
			callID:   "call_1",
			itemID:   "fc_1",
			retained: true,
		},
		{
			name:     "AllowedCharacters",
			callID:   "call_1",
			itemID:   "fcAZaz09_-",
			retained: true,
		},
		{
			name:     "BarePrefix",
			callID:   "call_1",
			itemID:   "fc",
			retained: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			msg := llm.Message{
				Role: llm.RoleAssistant,
				ToolCalls: []llm.ToolCall{{
					ID: test.callID, ItemID: test.itemID, Name: "read", Input: jsontext.Value(`{"path":"<x>&"}`),
				}},
			}
			messages := []llm.Message{msg, llm.ToolMessage(test.callID, "result")}
			items := encodeMessages(t, messages, "gpt-5.5", "conversation")
			if got, want := len(items), 2; got != want {
				t.Fatalf("items: got %d, want %d", got, want)
			}
			call := probeEncoded(t, items[0])
			if test.retained {
				if got, want := call.ID, test.itemID; got != want {
					t.Errorf("id: got %q, want %q", got, want)
				}
			} else if !generatedID.MatchString(call.ID) {
				t.Errorf("id: got %q, want fc_ followed by 32 hex digits", call.ID)
			}
			wantCall := encodedProbe{
				Type:      typeFunctionCall,
				ID:        call.ID,
				CallID:    test.callID,
				Name:      "read",
				Arguments: `{"path":"<x>&"}`,
			}
			if call != wantCall {
				t.Errorf("call: got %+v, want %+v", call, wantCall)
			}
			if got, want := probeEncodedContent(t, items[1]), (encodedProbe{
				Type:   typeFunctionCallOutput,
				CallID: test.callID,
				Output: "result",
			}); got != want {
				t.Errorf("result: got %+v, want %+v", got, want)
			}
			if got, want := encodeMessages(t, messages, "gpt-5.5", "conversation"), items; !reflect.DeepEqual(got, want) {
				t.Errorf("repeated encoding: got %s, want %s", got, want)
			}
			appended := encodeMessages(t, append(messages, msg), "gpt-5.5", "conversation")
			if got, want := appended[:len(items)], items; !reflect.DeepEqual(got, want) {
				t.Errorf("appended prefix: got %s, want %s", got, want)
			}
			if !test.retained {
				if got := probeEncoded(t, appended[2]).ID; got == call.ID {
					t.Errorf("duplicate item id: got %q, want distinct from %q", got, call.ID)
				}
				other := encodeMessages(t, messages, "gpt-5.5", "other conversation")
				if got := probeEncoded(t, other[0]).ID; got == call.ID {
					t.Errorf("other conversation id: got %q, want distinct from %q", got, call.ID)
				}
			}
		})
	}
}

func TestEncodeFunctionCallRawReplay(t *testing.T) {
	raw := jsontext.Value(`{"type":"function_call", "id":"fc_opaque:8", "call_id":"call_1", "name":"read", "arguments":"{}", "status":"completed"}`)
	msg := decodeResponseMessage(parsedOutput(t, string(raw)), "gpt-5.5")
	msg.CodexOutput.Items = []jsontext.Value{raw}
	items := encodeMessages(t, []llm.Message{msg}, "gpt-5.5", "conversation")
	if got, want := items, []jsontext.Value{raw}; !reflect.DeepEqual(got, want) {
		t.Errorf("native replay: got %s, want %s", got, want)
	}
	items = encodeMessages(t, []llm.Message{msg}, "other-model", "conversation")
	if got, want := len(items), 1; got != want {
		t.Fatalf("typed items: got %d, want %d", got, want)
	}
	if got := probeEncoded(t, items[0]).ID; !regexp.MustCompile(`^fc_[0-9a-f]{32}$`).MatchString(got) {
		t.Errorf("typed id: got %q, want fc_ followed by 32 hex digits", got)
	}
}

func TestDecodeResponseMessage(t *testing.T) {
	out := parsedOutput(t,
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Hello"}]}`,
		`{"type":"function_call","id":"fc_1","call_id":"call_1","name":"search","arguments":"{\"q\":\"cats\"}"}`,
		`{"type":"reasoning","id":"rs_1","encrypted_content":"ENC","summary":[{"type":"summary_text","text":"thinking"}]}`,
	)
	msg := decodeResponseMessage(out, "gpt-5.5")

	if got, want := msg.Role, llm.RoleAssistant; got != want {
		t.Errorf("role: got %v, want %v", got, want)
	}
	if got, want := msg.Text, "Hello"; got != want {
		t.Errorf("text: got %q, want %q", got, want)
	}
	if got, want := len(msg.ToolCalls), 1; got != want {
		t.Fatalf("tool calls: got %d, want %d", got, want)
	}
	tc := msg.ToolCalls[0]
	if got, want := tc.ID, "call_1"; got != want {
		t.Errorf("tool call id: got %q, want %q", got, want)
	}
	if got, want := tc.ItemID, "fc_1"; got != want {
		t.Errorf("tool call item id: got %q, want %q", got, want)
	}
	if got, want := len(msg.Reasoning), 1; got != want {
		t.Fatalf("reasoning blocks: got %d, want %d", got, want)
	}
	rb := msg.Reasoning[0]
	if got, want := rb.Model, "gpt-5.5"; got != want {
		t.Errorf("reasoning model: got %q, want %q", got, want)
	}
	if got, want := rb.Encrypted, "ENC"; got != want {
		t.Errorf("reasoning encrypted: got %q, want %q", got, want)
	}
}

func TestResumeUnderChangedConfig(t *testing.T) {
	codexMsg := llm.Message{
		Role: llm.RoleAssistant,
		Text: "found it",
		ToolCalls: []llm.ToolCall{{
			ID: "call_1", ItemID: "fc_1", Name: "read",
			Input: jsontext.Value(`{"path":"x"}`),
		}},
		Reasoning: []llm.ReasoningBlock{{
			Model: "gpt-5.5", ID: "rs_1", Encrypted: "ENC",
			Summary: []string{"thinking"},
		}},
	}

	// Round-trip through the store's JSON persistence.
	persisted, err := json.Marshal(codexMsg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var loaded llm.Message
	if err := json.Unmarshal(persisted, &loaded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	// Re-serialize under codex: reasoning survives for matching model.
	codexItems := encodeMessages(t, []llm.Message{loaded}, "gpt-5.5", "conversation")
	// reasoning + text + function_call = 3
	if got, want := len(codexItems), 3; got != want {
		t.Fatalf("codex items: got %d, want %d", got, want)
	}
	reason, ok := findInput(t, codexItems, func(p inputProbe) bool { return p.Type == typeReasoning })
	if !ok {
		t.Fatal("reasoning item missing from codex re-serialization")
	}
	if got, want := reason.EncryptedContent, "ENC"; got != want {
		t.Errorf("encrypted_content: got %q, want %q", got, want)
	}

	// Re-serialize under a different model: only readable reasoning survives.
	codexItems2 := encodeMessages(t, []llm.Message{loaded}, "gpt-4o", "conversation")
	// text + function_call = 2 (structured reasoning dropped)
	if got, want := len(codexItems2), 2; got != want {
		t.Fatalf("codex items under new model: got %d, want %d", got, want)
	}
	if got, want := probeEncoded(t, codexItems2[0]).Text, "<yah type=\"reasoning\" model=\"gpt-5.5\">thinking</yah>\n\nfound it"; got != want {
		t.Errorf("foreign-model text = %q, want %q", got, want)
	}
	for _, raw := range codexItems2 {
		var p inputProbe
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if p.Type == typeReasoning {
			t.Errorf("reasoning item survived under mismatched model")
		}
	}
}

func TestReasoningSummaryRoundTrip(t *testing.T) {
	// The Responses API rejects a reasoning
	// item replayed into input without
	// its summary array. A reasoning
	// output_item.done carrying summary
	// parts must survive stream collection
	// into the typed Message.
	frames := []string{
		frame(eventOutputItemDone, `{"item":{"type":"reasoning","id":"rs_1","encrypted_content":"ENC","summary":[{"type":"summary_text","text":"weighing options"}]}}`),
		frame(eventCompleted, `{"response":{"status":"completed"}}`),
	}
	out, _, err := collect(t, frames)
	if err != nil {
		t.Fatalf("parseStream: %v", err)
	}
	msg := decodeResponseMessage(out, "gpt-5.5")
	if got, want := len(msg.Reasoning), 1; got != want {
		t.Fatalf("reasoning blocks: got %d, want %d", got, want)
	}
	if got, want := len(msg.Reasoning[0].Summary), 1; got != want {
		t.Fatalf("summary entries: got %d, want %d", got, want)
	}
	if got, want := msg.Reasoning[0].Summary[0], "weighing options"; got != want {
		t.Errorf("summary text: got %q, want %q", got, want)
	}
}

func parsedOutput(t *testing.T, items ...string) output {
	t.Helper()
	frames := make([]string, 0, len(items)+1)
	for i, item := range items {
		frames = append(frames, frame(eventOutputItemDone, fmt.Sprintf(`{"output_index":%d,"item":%s}`, i, item)))
	}
	frames = append(frames, frame(eventCompleted, `{"response":{"status":"completed"}}`))
	out, _, err := collect(t, frames)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	return out
}

func TestDecodeNoOutput(t *testing.T) {
	msg := decodeResponseMessage(output{}, "model")
	if got, want := msg, (llm.Message{Role: llm.RoleAssistant}); !reflect.DeepEqual(got, want) {
		t.Errorf("message = %#v, want %#v", got, want)
	}
}
