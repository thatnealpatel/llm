package ant

import "testing"

func TestUsageDecoder(t *testing.T) {
	var decoder UsageDecoder
	start, err := decoder.Decode([]byte(`{"type":"message_start","message":{"id":"msg123","model":"returned","usage":{"input_tokens":10,"output_tokens":1,"cache_read_input_tokens":20,"cache_creation_input_tokens":30}}}`))
	if err != nil {
		t.Fatalf("decode start: %v", err)
	}
	if start == nil || start.Usage == nil {
		t.Fatalf("start = %+v, want usage", start)
	}
	for _, event := range []string{
		`{"type":"content_block_delta","delta":{"type":"text_delta","text":"hello"}}`,
		`{"type":"message_delta","usage":{"output_tokens":4}}`,
	} {
		if _, err := decoder.Decode([]byte(event)); err != nil {
			t.Fatalf("decode event: %v", err)
		}
	}
	final, err := decoder.Decode([]byte(`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":7}}`))
	if err != nil {
		t.Fatalf("decode final: %v", err)
	}
	if final == nil || final.Usage == nil {
		t.Fatalf("final = %+v, want usage", final)
	}
	if got, want := final.NativeFinishReason, "end_turn"; got != want {
		t.Errorf("finish = %q, want %q", got, want)
	}
	if got, want := final.ProviderGenerationID, "msg123"; got != want {
		t.Errorf("ID = %q, want %q", got, want)
	}
	if got, want := final.ReturnedModel, "returned"; got != want {
		t.Errorf("model = %q, want %q", got, want)
	}
	for name, check := range map[string]struct {
		got  *int64
		want int64
	}{
		"Input": {final.Usage.InputTokens, 60}, "Output": {final.Usage.OutputTokens, 7}, "Total": {final.Usage.TotalTokens, 67},
		"CacheRead": {final.Usage.CacheReadTokens, 20}, "CacheWrite": {final.Usage.CacheWriteTokens, 30},
	} {
		if check.got == nil {
			t.Errorf("%s = nil, want %d", name, check.want)
		} else if *check.got != check.want {
			t.Errorf("%s = %d, want %d", name, *check.got, check.want)
		}
	}
	if got, want := *start.Usage.OutputTokens, int64(1); got != want {
		t.Errorf("start output = %d, want %d", got, want)
	}
}
