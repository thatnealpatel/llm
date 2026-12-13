package security

import "testing"

func TestValidatePublishTarget(t *testing.T) {
	for _, target := range []string{"github.com.example/o/r", "github.com/o/..", "github.com/o/r.git"} {
		if ValidatePublishTarget(target) == nil {
			t.Errorf("accepted target %q", target)
		}
	}
}
