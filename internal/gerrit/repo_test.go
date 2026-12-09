package gerrit

import (
	"errors"
	"strings"
	"testing"
)

func TestParseRemoteBranch(t *testing.T) {
	oid := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name   string
		output string
		branch string
		commit string
		err    error
	}{
		{
			name:   "MainOnly",
			output: oid + "\trefs/heads/main\n",
			branch: "main",
			commit: oid,
		},
		{
			name:   "MasterOnly",
			output: oid + "\trefs/heads/master\n",
			branch: "master",
			commit: oid,
		},
		{
			name:   "Both",
			output: oid + "\trefs/heads/main\n" + oid + "\trefs/heads/master\n",
			err:    ErrBranch,
		},
		{
			name: "Neither",
			err:  ErrBranch,
		},
		{
			name:   "InvalidCommit",
			output: "not-a-hash\trefs/heads/main\n",
			err:    ErrBranch,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			branch, commit, err := parseRemoteBranch(tc.output, "tools/yah")
			if !errors.Is(err, tc.err) {
				t.Errorf("parseRemoteBranch error = %v, want %v", err, tc.err)
			}
			if err != nil && !strings.Contains(err.Error(), "tools/yah") { //yah:exempt errprose: The error must name the project; ErrBranch is checked above.
				t.Errorf("parseRemoteBranch error = %v, want project name", err)
			}
			if branch != tc.branch {
				t.Errorf("branch = %q, want %q", branch, tc.branch)
			}
			if commit != tc.commit {
				t.Errorf("commit = %q, want %q", commit, tc.commit)
			}
		})
	}
}
