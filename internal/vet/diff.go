package vet

import (
	"os"
	"os/exec"
	"path/filepath"
)

func DiffCommand(dir string, protected bool) (*exec.Cmd, error) {
	name := "git"
	for parent := dir; ; parent = filepath.Dir(parent) {
		_, err := os.Stat(filepath.Join(parent, ".jj"))
		if err == nil {
			name = "jj"
			break
		}
		if !os.IsNotExist(err) {
			return nil, err
		}
		_, err = os.Stat(filepath.Join(parent, ".git"))
		if err == nil {
			break
		}
		if !os.IsNotExist(err) {
			return nil, err
		}
		if filepath.Dir(parent) == parent {
			break
		}
	}

	args := []string{"diff", "--no-ext-diff", "--no-textconv", "--no-color", "HEAD"}
	if name == "jj" {
		args = []string{"--ignore-working-copy", "diff", "--git", "--color=never"}
	}
	if protected {
		if name == "jj" {
			args = append(args, "--", "root:cmd/yet", "root:internal/vet")
		} else {
			args = append(args, "--", ":(top)cmd/yet", ":(top)internal/vet")
		}
	} else if name == "jj" {
		args = append(args, "--context=0")
	} else {
		args = append(args, "--unified=0")
	}
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	return cmd, nil
}
