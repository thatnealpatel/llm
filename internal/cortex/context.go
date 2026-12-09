package cortex

// NewBudget builds a budget from the live context window
// and the tokens reserved for the model's reply. A window
// of zero (unknown) yields a disabled budget.
func NewBudget(contextWindow, reserveTokens int) Budget {
	return Budget{Tokens: contextWindow - reserveTokens}
}

// Budget holds the usable context window
// for a session. Zero or negative Tokens
// disables trimming.
type Budget struct {
	Tokens int
}

func (b Budget) Enabled() bool { return b.Tokens > 0 }

// Fill returns the fill ratio in [0, 1].
func (b Budget) Fill(fillTokens int) float64 {
	if !b.Enabled() {
		return 0
	}
	r := float64(fillTokens) / float64(b.Tokens)
	if r < 0 {
		return 0
	}
	if r > 1 {
		return 1
	}
	return r
}
