package tools

import (
	"errors"
	"strings"
	"testing"

	"mvdan.cc/sh/v3/syntax"
)

func parseBash(t *testing.T, s string) *syntax.File {
	t.Helper()
	f, err := syntax.NewParser().Parse(strings.NewReader(s), "")
	if err != nil {
		t.Fatalf("parse bash fixture %q: %v", s, err)
	}
	return f
}

func TestCheckBashRejects(t *testing.T) {
	bad := []string{
		"rm -rf ~",
		"rm -rf ~/",
		"rm -rf /",
		"rm -rf $HOME",
		"rm -rf .git",
		"git add -A",
		"git add .",
		"git add --all",
		"git add *",
		"git push --no-verify",
	}
	for _, script := range bad {
		if err := checkBashFile(parseBash(t, script)); err == nil {
			t.Errorf("checkBashFile(%q) = nil, want rejection", script)
		}
	}
}

func TestCheckBashCommitBypassDefersToUser(t *testing.T) {
	for _, script := range []string{
		"git commit --no-verify -m 'skip hooks'",
		"git commit -n -m 'skip hooks'",
	} {
		if err := checkBashFile(parseBash(t, script)); !errors.Is(err, errUserMustCommit) {
			t.Errorf("checkBashFile(%q) error = %v, want %v", script, err, errUserMustCommit)
		}
	}
}

func TestCheckBashAllows(t *testing.T) {
	ok := []string{
		"echo hi",
		"ls -la",
		"rm -rf ./build",
		"rm -f tmp.txt",
		"git add main.go internal/foo.go",
		"git commit -m 'message'",
		"git commit -m 'no verify in message is fine'",
		"git push -n",
		"go test ./...",
		"curl https://example.com",
	}
	for _, script := range ok {
		if err := checkBashFile(parseBash(t, script)); err != nil {
			t.Errorf("checkBashFile(%q) = %v, want nil", script, err)
		}
	}
}
