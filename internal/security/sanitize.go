package security

import (
	"strings"
	"unicode/utf8"
)

// SanitizeOutput strips ANSI escape
// sequences (CSI and OSC), C0 control
// characters, and C1 control codes
// (U+0080–U+009F) from s, preserving
// tab and newline. Both 7-bit (ESC [)
// and 8-bit (0x9B) CSI/OSC introducers
// are handled. Untrusted log text must
// never reach the terminal unsanitized.
// See #372.
func SanitizeOutput(s string) string {
	clean := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == 0x1b || (c < 0x20 && c != '\t' && c != '\n') || (c >= 0x80 && c <= 0x9f) {
			clean = false
			break
		}
	}
	if clean {
		return s
	}

	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c == 0x1b {
			i = skipEscape(s, i)
			continue
		}
		if c < 0x20 && c != '\t' && c != '\n' {
			i++
			continue
		}
		if c >= 0x80 {
			r, size := utf8.DecodeRuneInString(s[i:])
			if r >= 0x80 && r <= 0x9f {
				i += size
				continue
			}
			if r == utf8.RuneError && size == 1 {
				if c == 0x9b {
					i = skipCSI(s, i+1)
					continue
				}
				if c == 0x9d {
					i = skipOSC(s, i+1)
					continue
				}
				i++
				continue
			}
			b.WriteString(s[i : i+size])
			i += size
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String()
}

func skipEscape(s string, i int) int {
	if i+1 >= len(s) {
		return i + 1
	}
	switch s[i+1] {
	case '[': // CSI: ESC [ params final (0x40–0x7E)
		j := i + 2
		for j < len(s) && (s[j] < 0x40 || s[j] > 0x7E) {
			j++
		}
		if j < len(s) {
			j++
		}
		return j
	case ']': // OSC: ESC ] ... (BEL | ESC \)
		j := i + 2
		for j < len(s) {
			if s[j] == 0x07 {
				return j + 1
			}
			if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
				return j + 2
			}
			j++
		}
		return j
	default:
		return i + 2
	}
}

// skipCSI skips CSI parameter and final
// bytes starting at s[j], where j is the
// byte after the 8-bit CSI introducer
// (0x9B).
func skipCSI(s string, j int) int {
	for j < len(s) && (s[j] < 0x40 || s[j] > 0x7e) {
		j++
	}
	if j < len(s) {
		j++
	}
	return j
}

// skipOSC skips OSC payload starting at
// s[j], where j is the byte after the
// 8-bit OSC introducer (0x9D). Terminated
// by BEL or ST.
func skipOSC(s string, j int) int {
	for j < len(s) {
		if s[j] == 0x07 {
			return j + 1
		}
		if s[j] == 0x1b && j+1 < len(s) && s[j+1] == '\\' {
			return j + 2
		}
		j++
	}
	return j
}
