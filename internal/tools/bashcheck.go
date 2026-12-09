package tools

// AST-based convenience safety
// checks over bash scripts using
// mvdan.cc/sh/v3/syntax. These checks are
// NOT a security barrier. The harness
// fully trusts the model and runs without
// a sandbox; they exist only to catch
// straightforward mistakes the model was
// instructed to avoid.

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

func checkBashFile(file *syntax.File) error {
	if file == nil {
		return nil
	}
	var checkErr error
	syntax.Walk(file, func(node syntax.Node) bool {
		if checkErr != nil {
			return false
		}
		call, ok := node.(*syntax.CallExpr)
		if !ok {
			return true
		}
		if err := noBlindGitAdd(call); err != nil {
			checkErr = err
			return false
		}
		if err := noDangerousRmRf(call); err != nil {
			checkErr = err
			return false
		}
		if err := noDeniedFlags(call); err != nil {
			checkErr = err
			return false
		}
		return true
	})
	return checkErr
}

func wordLit(word *syntax.Word) string {
	var b strings.Builder
	for _, part := range word.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			b.WriteString(p.Value)
		case *syntax.SglQuoted:
			b.WriteString(p.Value)
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				lit, ok := inner.(*syntax.Lit)
				if !ok {
					return ""
				}
				b.WriteString(lit.Value)
			}
		default:
			return ""
		}
	}
	return b.String()
}

func noBlindGitAdd(cmd *syntax.CallExpr) error {
	if isBlindGitAdd(cmd) {
		return errors.New("permission denied: blind git add commands (git add -A, git add ., git add --all, git add *) are not allowed, specify files explicitly")
	}
	return nil
}

func isBlindGitAdd(cmd *syntax.CallExpr) bool {
	if len(cmd.Args) < 2 {
		return false
	}
	if cmd.Args[0].Lit() != "git" {
		return false
	}

	addIndex := -1
	for i, arg := range cmd.Args {
		if arg.Lit() == "add" {
			addIndex = i
			break
		}
	}
	if addIndex < 0 {
		return false
	}

	for i := addIndex + 1; i < len(cmd.Args); i++ {
		lit := cmd.Args[i].Lit()
		if lit == "-A" || lit == "--all" || lit == "." || lit == "*" {
			return true
		}
	}
	return false
}

func noDangerousRmRf(cmd *syntax.CallExpr) error {
	if isDangerousRmRf(cmd) {
		return errors.New("permission denied: this rm command could delete critical data (.git, home directory, or root). If you really need to run this command, spell out the full path explicitly (no wildcards, ~, or $HOME). Consider confirming with the user before running destructive cleanup commands")
	}
	return nil
}

func isDangerousRmRf(cmd *syntax.CallExpr) bool {
	if len(cmd.Args) < 1 {
		return false
	}
	if cmd.Args[0].Lit() != "rm" {
		return false
	}

	hasRecursive := false
	hasForce := false
	for _, arg := range cmd.Args[1:] {
		lit := arg.Lit()
		if strings.HasPrefix(lit, "-") && !strings.HasPrefix(lit, "--") {
			if strings.ContainsAny(lit, "rR") {
				hasRecursive = true
			}
			if strings.Contains(lit, "f") {
				hasForce = true
			}
		}
		if lit == "--recursive" {
			hasRecursive = true
		}
		if lit == "--force" {
			hasForce = true
		}
	}
	if !hasRecursive || !hasForce {
		return false
	}

	for _, arg := range cmd.Args[1:] {
		lit := arg.Lit()
		if strings.HasPrefix(lit, "-") {
			continue
		}

		if lit == ".git" || strings.HasSuffix(lit, "/.git") ||
			strings.Contains(lit, ".git/") || strings.Contains(lit, ".git ") {
			return true
		}

		if lit == "~" || lit == "~/" || strings.HasPrefix(lit, "~/") {
			return true
		}

		if lit == "/" {
			return true
		}

		if lit == ".*" || strings.HasSuffix(lit, "/.*") {
			return true
		}

		if lit == "*" || lit == "/*" {
			return true
		}
	}

	return slices.ContainsFunc(cmd.Args[1:], referencesHome)
}

var (
	errUserMustCommit = errors.New("the USER must review the hook failure and commit the changes")

	denyFlags = map[string][]string{
		"git": {"--no-verify"},
	}
)

func noDeniedFlags(call *syntax.CallExpr) error {
	if len(call.Args) < 2 {
		return nil
	}
	cmd := wordLit(call.Args[0])
	subcmd := gitSubcmd(call)
	denied, ok := denyFlags[cmd]
	if !ok {
		return nil
	}
	for _, arg := range call.Args[1:] {
		lit := wordLit(arg)
		if slices.Contains(denied, lit) {
			if cmd == "git" && subcmd == "commit" {
				return fmt.Errorf("blocked: %s %s is not allowed; %w", cmd, lit, errUserMustCommit)
			}
			return fmt.Errorf("blocked: %s %s is not allowed", cmd, lit)
		}
	}
	// -n means --no-verify for git-commit
	// but --dry-run for git-push.
	if cmd == "git" && subcmd == "commit" {
		for _, arg := range call.Args[1:] {
			if wordLit(arg) == "-n" {
				return fmt.Errorf("blocked: git -n is not allowed; %w", errUserMustCommit)
			}
		}
	}
	return nil
}

func gitSubcmd(call *syntax.CallExpr) string {
	for _, arg := range call.Args[1:] {
		lit := wordLit(arg)
		if lit != "" && !strings.HasPrefix(lit, "-") {
			return lit
		}
	}
	return ""
}

func referencesHome(word *syntax.Word) bool {
	for _, part := range word.Parts {
		switch p := part.(type) {
		case *syntax.ParamExp:
			if p.Param != nil && p.Param.Value == "HOME" {
				return true
			}
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				if pe, ok := inner.(*syntax.ParamExp); ok {
					if pe.Param != nil && pe.Param.Value == "HOME" {
						return true
					}
				}
			}
		}
	}
	return false
}
