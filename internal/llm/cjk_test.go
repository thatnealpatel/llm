package llm

import "testing"

func TestStripCJK(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"Empty", "", ""},
		{"ASCIIOnly", "hello world", "hello world"},
		{"Mixed", "before 世界 after", "before  after"},
		{"Fullwidth", "ＡＢＣ symbols ∑", "ABC symbols ∑"},
		{"Han", "今日は天気", ""},
		{"Hiragana", "あいうえお", ""},
		{"Katakana", "アイウエオ", ""},
		{"Hangul", "안녕하세요", ""},
		{"Bopomofo", "ㄅㄆㄇㄈ", ""},
		{"FullwidthASCIINormalized", "ＡＢＣ１２３", "ABC123"},
		{"HalfwidthKatakana", "ｱｲｳ", ""},
		{"CJKPunctuation", "「」、。", ""},
		{"CodeUntouched", `func main() { fmt.Println("hi") }`, `func main() { fmt.Println("hi") }`},
		{"IdentifierUntouched", "snake_case_v2", "snake_case_v2"},
		{"EmojiPreserved", "ok 🚀 go", "ok 🚀 go"},
		{"MathPreserved", "∑∫√π ≤ ≥ ∞", "∑∫√π ≤ ≥ ∞"},
		{"CurrencyPreserved", "$5 €4 £3 ¥2", "$5 €4 £3 ¥2"},
		{"PunctuationPreserved", "a, b; c. d!", "a, b; c. d!"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			first := StripCJK(c.in)
			if got := first; got != c.want {
				t.Errorf("StripCJK(%q) = %q, want %q", c.in, got, c.want)
			}
			if twice := StripCJK(first); twice != first {
				t.Errorf("StripCJK(StripCJK(%q)) = %q, want %q", c.in, twice, first)
			}
		})
	}
}
