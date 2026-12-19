package security

import "testing"

func TestValidatePublishTarget(t *testing.T) {
	for _, target := range []string{"github.com.example/o/r", "github.com/o/..", "github.com/o/r.git"} {
		if ValidatePublishTarget(target) == nil {
			t.Errorf("accepted target %q", target)
		}
	}
}

func TestPublishBranchConsistency(t *testing.T) {
	for _, tc := range []struct {
		submitter, project, status, ref string
		consistent                      bool
	}{
		{"Agent", "other", "NEW", "", true},
		{"Human", "other", "MERGED", "refs/heads/main", false},
		{"Human", "project", "NEW", "refs/heads/main", false},
		{"Human", "project", "MERGED", "refs/tags/main", false},
		{"Human", "project", "MERGED", "refs/heads/", false},
	} {
		change := PublishChange{
			Project:    tc.project,
			Status:     tc.status,
			FullBranch: tc.ref,
		}
		change.Submitter.Username = tc.submitter
		if branch, ok := change.PublishBranch("project"); branch != "" || ok != tc.consistent {
			t.Errorf("PublishBranch(%v) = %q, %t, want empty branch, %t", change, branch, ok, tc.consistent)
		}
	}
}
