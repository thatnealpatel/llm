package llm

import (
	"strings"
	"unicode"
)

// StripCJK drops every run of CJK runes
// from s, returning the remainder
// unchanged. A string with no CJK is
// returned as-is (no allocation), so the
// function is idempotent.
//
// CJK characters undercount in the token
// estimator — one chunk decomposes
// into multiple `byte` tokens — and a
// BPE-level fix is not reachable, so
// model output is stripped rather than
// tokenized. Symbols, math, currency, and
// general punctuation outside the CJK
// scripts and blocks are intentionally
// preserved.
func StripCJK(s string) string {
	if !strings.ContainsFunc(s, func(r rune) bool { return isCJK(r) || isFullwidthASCII(r) }) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if isFullwidthASCII(r) {
			b.WriteRune(r - 0xFEE0)
			continue
		}
		if isCJK(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func isFullwidthASCII(r rune) bool {
	return r >= 0xFF01 && r <= 0xFF5E
}

func isCJK(r rune) bool {
	return unicode.In(r,
		unicode.Han,
		unicode.Hiragana,
		unicode.Katakana,
		unicode.Hangul,
		unicode.Bopomofo,
		cjkBlocks,
	)
}

var cjkBlocks = &unicode.RangeTable{
	R16: []unicode.Range16{
		{
			Lo:     0x3000,
			Hi:     0x303F,
			Stride: 1,
		}, // CJK Symbols and Punctuation
		{
			Lo:     0xFF5F,
			Hi:     0xFF60,
			Stride: 1,
		}, // Fullwidth brackets
		{
			Lo:     0xFF61,
			Hi:     0xFFDC,
			Stride: 1,
		}, // Halfwidth Katakana + Hangul
		{
			Lo:     0xFFE0,
			Hi:     0xFFEF,
			Stride: 1,
		}, // Halfwidth/fullwidth symbols
	},
}
