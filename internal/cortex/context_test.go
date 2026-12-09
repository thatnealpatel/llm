package cortex

import "testing"

func TestFillClamp(t *testing.T) {
	tests := []struct {
		name   string
		budget Budget
		fill   int
		want   float64
	}{
		{"UnknownBudget", Budget{Tokens: 0}, 5000, 0},
		{"NegativeBudget", Budget{Tokens: -10}, 5000, 0},
		{"HalfFull", Budget{Tokens: 1000}, 500, 0.5},
		{"ExactlyFull", Budget{Tokens: 1000}, 1000, 1},
		{"OverFull", Budget{Tokens: 1000}, 4000, 1},
		{"NegativeFill", Budget{Tokens: 1000}, -5, 0},
		{"Empty", Budget{Tokens: 1000}, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.budget.Fill(tt.fill); got != tt.want {
				t.Errorf("Fill(%d) = %v, want %v", tt.fill, got, tt.want)
			}
		})
	}
}

func TestNewBudget(t *testing.T) {
	b := NewBudget(8192, 4096)
	if got, want := b.Tokens, 4096; got != want {
		t.Errorf("Tokens = %d, want %d", got, want)
	}
	if got, want := b.Enabled(), true; got != want {
		t.Errorf("Enabled() = %t, want %t", got, want)
	}
	if got, want := NewBudget(0, 4096).Enabled(), false; got != want {
		t.Errorf("zero-window Enabled() = %t, want %t", got, want)
	}
}
