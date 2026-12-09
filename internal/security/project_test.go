package security

import (
	"errors"
	"testing"
)

func TestValidateEnrollmentProject(t *testing.T) {
	for _, tc := range []struct {
		project string
		noHuman bool
		want    error
	}{
		{"agent/go-exp", false, ErrInvalidProject},
		{"agent/go-exp", true, nil},
		{"agent/tools/go-exp", false, ErrInvalidProject},
		{"agents/go-exp", false, nil},
		{"org/go-exp", true, nil},
		{"agent/../go-exp", true, ErrInvalidProject},
	} {
		if err := ValidateEnrollmentProject(tc.project, tc.noHuman); !errors.Is(err, tc.want) {
			t.Errorf("ValidateEnrollmentProject(%q, %t) = %v, want %v", tc.project, tc.noHuman, err, tc.want)
		}
	}
}
