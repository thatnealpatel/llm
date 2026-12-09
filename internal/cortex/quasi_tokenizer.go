package cortex

import (
	"patel.codes/yah/internal/tokenizer"
)

// EstimateTokens returns a model-agnostic
// token count for s.
func EstimateTokens(s string) int {
	return tokenizer.Count(s)
}
