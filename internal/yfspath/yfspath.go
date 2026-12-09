// Package yfspath defines the YFS namespace shared by the authority and replicas.
package yfspath

import (
	"io/fs"
	"strings"
	"unicode"
)

// Allows reports whether name is readable (or, with write, writable) in
// a YFS namespace. The root itself and Gerrit-managed trees, including
// their ancestors, are never writable.
func Allows(managed map[string]string, name string, write bool) bool {
	root, _, _ := strings.Cut(name, "/")
	if !Root(root) || !Valid(name) {
		return false
	}
	if write {
		if name == root {
			return false
		}
		for m := range managed {
			if name == m || strings.HasPrefix(name, m+"/") || strings.HasPrefix(m, name+"/") {
				return false
			}
		}
	}
	return true
}

// Root reports whether name is a
// publishable single-letter tree. ~/s
// is local scratch.
func Root(name string) bool {
	return len(name) == 1 && name[0] >= 'a' && name[0] <= 'z' && name != "s"
}

// Roots yields the eligible home
// directory names, whether or not they
// exist.
func Roots(yield func(string) bool) {
	for c := 'a'; c <= 'z'; c++ {
		name := string(c)
		if Root(name) && !yield(name) {
			return
		}
	}
}

// Valid checks path syntax and excluded
// components, independently of scope.
func Valid(name string) bool {
	if !fs.ValidPath(name) || name == "." || len(name) > 4096 {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if len(part) > 255 || strings.ContainsAny(part, "\\\x00\t\r\n") {
			return false
		}
		for _, r := range part {
			if unicode.IsControl(r) {
				return false
			}
		}
		switch part {
		case ".git", ".jj", ".lake", ".yah", ".yfs":
			return false
		}
		if strings.HasPrefix(part, ".yfs-") && strings.HasSuffix(part, ".swp") {
			return false
		}
	}
	return true
}

// PolicyFile returns the existing
// home-relative standing-policy file key
// for an absolute project directory.
func PolicyFile(project string) string {
	return ".config/yah/" + policyKey(project) + "/system.md"
}

func policyKey(project string) string { return strings.ReplaceAll(project, "/", "-") }

// SharedFiles yields the exact
// home-relative configuration files
// shared by all projects, independently
// of the published roots.
func SharedFiles(yield func(string) bool) {
	for _, name := range [...]string{".config/yah/system.md", ".claude/CLAUDE.md", ".claude/settings.json", ".claude/statusline-command.sh"} {
		if !yield(name) {
			return
		}
	}
}

// AllowsPolicy admits shared
// configuration files, system profiles,
// and keyed project policy.
func AllowsPolicy(name string) bool {
	for shared := range SharedFiles {
		if name == shared {
			return true
		}
	}
	rest, ok := strings.CutPrefix(name, ".config/yah/")
	key, leaf, _ := strings.Cut(rest, "/")
	if !ok || !Valid(name) {
		return false
	}
	if key == "sys" {
		return !strings.Contains(leaf, "/") && strings.HasSuffix(leaf, ".md")
	}
	return key != "system.md" && leaf == "system.md"
}

// Project reports whether name uses the
// Gerrit map's project grammar.
func Project(name string) bool {
	if !fs.ValidPath(name) || name == "." {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-+", r)) {
			return false
		}
	}
	return true
}
