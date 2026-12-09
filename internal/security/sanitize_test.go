package security

import (
	"testing"
)

func TestSanitizeOutput(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"Clean", "hello world", "hello world"},
		{"PreservesTab", "col1\tcol2", "col1\tcol2"},
		{"PreservesNewline", "line1\nline2", "line1\nline2"},
		{"StripsCSISGR", "\x1b[31mred\x1b[0m", "red"},
		{"StripsCSICursorMove", "\x1b[2Jclear\x1b[H", "clear"},
		{"StripsCSIWithParams", "\x1b[38;5;196mcolor\x1b[0m", "color"},
		{"StripsOSCBEL", "\x1b]0;evil title\x07safe", "safe"},
		{"StripsOSCST", "\x1b]0;evil\x1b\\safe", "safe"},
		{"StripsBareC0", "a\x00b\x01c\x07d", "abcd"},
		{"StripsBELStandalone", "ding\x07dong", "dingdong"},
		{"StripsCarriageReturn", "over\rwrite", "overwrite"},
		{"StripsBackspace", "ab\x08c", "abc"},
		{"MixedUTF8Preserved", "hello \xe2\x9c\x93 \x1b[1mworld\x1b[m", "hello \xe2\x9c\x93 world"},
		{"Empty", "", ""},
		{"OnlyEscapes", "\x1b[31m\x1b[0m", ""},
		{"BareESCPair", "\x1bXdata", "data"},
		{"StripsC1CSI", "safe\x9b31munstyled", "safeunstyled"},
		{"StripsC1OSC", "safe\x9d0;evil\x07rest", "saferest"},
		{"StripsAllC1Range", "a\x80b\x8fc\x9fd", "abcd"},
		{"StripsValidUTF8C1NEL", "a\xc2\x85b", "ab"},
		{"StripsValidUTF8C1Boundary", "a\xc2\x80z\xc2\x9fw", "azw"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SanitizeOutput(tt.in); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}
