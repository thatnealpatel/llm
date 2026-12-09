package llm

import (
	"testing"
)

func TestSpeedModeSupport(t *testing.T) {
	tests := []struct {
		name  string
		model Model
		mode  SpeedMode
		want  bool
	}{
		{"CodexFast", Model{Backend: Codex}, Fast, true},
		{"CodexUltraFast", Model{Backend: Codex}, UltraFast, true},
		{"OpusStandard", Model{Backend: Ant, ModelID: "claude-opus-5-5"}, Standard, true},
		{"OpusFast", Model{Backend: Ant, ModelID: "claude-opus-5-5"}, Fast, true},
		{"OpusUltraFast", Model{Backend: Ant, ModelID: "claude-opus-5-5"}, UltraFast, false},
		{"SonnetFast", Model{Backend: Ant, ModelID: "claude-sonnet-5-5"}, Fast, false},
		{"HaikuFast", Model{Backend: Ant, ModelID: "claude-haiku-5-5"}, Fast, false},
		{"FableFast", Model{Backend: Ant, ModelID: "claude-fable-5-1"}, Fast, false},
		{"OtherStandard", Model{Backend: OpenRouter}, Standard, false},
		{"OtherFast", Model{Backend: OpenRouter}, Fast, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := test.model.SupportsSpeedMode(test.mode); got != test.want {
				t.Errorf("SupportsSpeedMode(%v) = %t, want %t", test.mode, got, test.want)
			}
		})
	}
}

func TestDecodeOpenAIUsagePreservesNullableFields(t *testing.T) {
	metadata, err := DecodeOpenAIUsage([]byte(`{
		"id":"generation-id","model":"returned","provider":"route","service_tier":"priority",
		"choices":[{"finish_reason":"stop","native_finish_reason":"eos"}],
		"usage":{"prompt_tokens":0,"input_tokens":9,"output_tokens":4,"total_tokens":null,
			"prompt_tokens_details":{"cached_tokens":null,"cache_write_tokens":2,"audio_tokens":1},
			"completion_tokens_details":{"reasoning_tokens":3,"image_tokens":5}}
	}`))
	if err != nil {
		t.Fatalf("DecodeOpenAIUsage: %v", err)
	}
	if metadata.Usage == nil {
		t.Fatalf("usage = nil, want populated")
	}
	if got, want := metadata.ProviderGenerationID, "generation-id"; got != want {
		t.Errorf("provider generation ID = %q, want %q", got, want)
	}
	if got, want := metadata.FinishReason, "stop"; got != want {
		t.Errorf("finish reason = %q, want %q", got, want)
	}
	if metadata.Usage.InputTokens == nil || *metadata.Usage.InputTokens != 0 {
		t.Errorf("input tokens = %v, want pointer to 0", metadata.Usage.InputTokens)
	}
	if metadata.Usage.TotalTokens != nil {
		t.Errorf("total tokens = %v, want nil", metadata.Usage.TotalTokens)
	}
	if metadata.Usage.CacheReadTokens != nil {
		t.Errorf("cache read tokens = %v, want nil", metadata.Usage.CacheReadTokens)
	}
	if metadata.Usage.CacheWriteTokens == nil || *metadata.Usage.CacheWriteTokens != 2 {
		t.Errorf("cache write tokens = %v, want pointer to 2", metadata.Usage.CacheWriteTokens)
	}
}

func TestDecodeOpenAIUsageOpenCodeCacheRead(t *testing.T) {
	tests := []struct {
		name string
		data string
		want *int64
	}{
		{
			name: "MissingOpenCode",
			data: `{"usage":{"prompt_tokens":35,"completion_tokens":5}}`,
		},
		{
			name: "MissingCacheRead",
			data: `{"usage":{"opencode":{"tokens":{"input":35,"output":5}}}}`,
		},
		{
			name: "Zero",
			data: `{"usage":{"prompt_tokens":35,"completion_tokens":5,"total_tokens":40,"opencode":{"billing_source":"go","tokens":{"input":35,"output":5,"reasoning":0,"cache_read":0,"cache_write_5m":0,"cache_write_1h":0}}}}`,
			want: new(int64(0)),
		},
		{
			name: "Nonzero",
			data: `{"usage":{"opencode":{"tokens":{"cache_read":17}}}}`,
			want: new(int64(17)),
		},
		{
			name: "StandardWins",
			data: `{"usage":{"prompt_tokens_details":{"cached_tokens":7},"opencode":{"tokens":{"cache_read":17}}}}`,
			want: new(int64(7)),
		},
		{
			name: "StandardZeroWins",
			data: `{"usage":{"prompt_tokens_details":{"cached_tokens":0},"opencode":{"tokens":{"cache_read":17}}}}`,
			want: new(int64(0)),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			metadata, err := DecodeOpenAIUsage([]byte(tt.data))
			if err != nil {
				t.Fatalf("DecodeOpenAIUsage: %v", err)
			}
			if metadata.Usage == nil {
				t.Fatal("usage = nil, want populated")
			}
			got := metadata.Usage.CacheReadTokens
			if tt.want == nil {
				if got != nil {
					t.Errorf("cache read tokens = %d, want nil", *got)
				}
				return
			}
			if got == nil {
				t.Fatalf("cache read tokens = nil, want %d", *tt.want)
			}
			if *got != *tt.want {
				t.Errorf("cache read tokens = %d, want %d", *got, *tt.want)
			}
		})
	}
}
