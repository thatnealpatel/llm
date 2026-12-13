package ant

import (
	"encoding/json/v2"

	"patel.codes/llm/internal/llm"
)

// UsageDecoder accumulates streaming
// Messages usage and identity across
// SSE events. Each decoder belongs to
// one upstream response; nonstreaming
// responses are not supported.
type UsageDecoder struct {
	total    usage
	metadata llm.GenerationMetadata
}

// Decode returns cumulative metadata for message_start and message_delta
// events. Other events return nil metadata.
func (d *UsageDecoder) Decode(data []byte) (*llm.GenerationMetadata, error) {
	var e struct {
		Type    string `json:"type"`
		Message struct {
			ID    string `json:"id"`
			Model string `json:"model"`
			Usage usage  `json:"usage"`
		} `json:"message"`
		Delta struct {
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
		Usage usage `json:"usage"`
	}
	if err := json.Unmarshal(data, &e); err != nil {
		return nil, err
	}
	switch e.Type {
	case "message_start":
		d.metadata.ProviderGenerationID = e.Message.ID
		d.metadata.ReturnedModel = e.Message.Model
		d.metadata.ServingProvider = "anthropic"
		d.total.merge(e.Message.Usage)
	case "message_delta":
		d.total.merge(e.Usage)
		d.metadata.NativeFinishReason = e.Delta.StopReason
	default:
		return nil, nil
	}
	u := d.total.tokens()
	wire := &llm.GenerationUsage{}
	if d.total.Input != nil {
		n := int64(u.In)
		wire.InputTokens = &n
	}
	if d.total.Output != nil {
		n := int64(u.Out)
		wire.OutputTokens = &n
	}
	if d.total.CacheRead != nil {
		n := int64(u.CacheRead)
		wire.CacheReadTokens = &n
	}
	if d.total.CacheWrite != nil {
		n := int64(u.CacheWrite)
		wire.CacheWriteTokens = &n
	}
	if wire.InputTokens != nil && wire.OutputTokens != nil {
		n := int64(u.In + u.Out)
		wire.TotalTokens = &n
	}
	d.metadata.Usage = wire
	out := d.metadata
	return &out, nil
}
