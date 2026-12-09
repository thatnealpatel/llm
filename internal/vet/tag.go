package vet

import (
	"fmt"
	"go/token"
	"io"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"
)

type sourceLine struct {
	filename string
	line     int
}

type suppressedFinding struct {
	analyzer string
	line     sourceLine
	column   int
	message  string
}

// Exemptions filters findings on lines
// with an exemption comment and counts
// distinct suppressed findings across
// package variants.
type Exemptions struct {
	lines    map[sourceLine]bool
	findings map[suppressedFinding]bool
}

// NewExemptions indexes line comments in the loaded
// packages and dependencies.
func NewExemptions(pkgs []*packages.Package) *Exemptions {
	e := &Exemptions{lines: make(map[sourceLine]bool), findings: make(map[suppressedFinding]bool)}
	packages.Visit(pkgs, func(pkg *packages.Package) bool {
		for _, file := range pkg.Syntax {
			for _, group := range file.Comments {
				for _, comment := range group.List {
					after, ok := strings.CutPrefix(comment.Text, "//yah:exempt")
					if !ok || (after != "" && after[0] != ' ' && after[0] != '\t') {
						continue
					}
					pos := pkg.Fset.Position(comment.Pos())
					e.lines[sourceLine{pos.Filename, pos.Line}] = true
				}
			}
		}
		return true
	}, nil)
	return e
}

// Suppress reports whether a finding is exempt and records it for the summary.
func (e *Exemptions) Suppress(analyzer string, pos token.Position, message string) bool {
	line := sourceLine{pos.Filename, pos.Line}
	if !e.lines[line] {
		return false
	}
	e.findings[suppressedFinding{analyzer, line, pos.Column, message}] = true
	return true
}

// Filter removes exempt diagnostics without altering
// analyzer errors.
func (e *Exemptions) Filter(graph *checker.Graph) {
	for act := range graph.All() {
		act.Diagnostics = slices.DeleteFunc(act.Diagnostics, func(d analysis.Diagnostic) bool {
			return e.Suppress(act.Analyzer.Name, act.Package.Fset.Position(d.Pos), d.Message)
		})
	}
}

// PrintCounts prints deterministic per-analyzer counts
// of suppressed findings.
func (e *Exemptions) PrintCounts(w io.Writer) error {
	counts := make(map[string]int)
	for finding := range e.findings {
		counts[finding.analyzer]++
	}
	names := make([]string, 0, len(counts))
	for name := range counts {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if _, err := fmt.Fprintf(w, "yet: %s: suppressed %d findings\n", name, counts[name]); err != nil {
			return err
		}
	}
	return nil
}

// AnalysisExitCode gives errors priority over
// unsuppressed root diagnostics.
func AnalysisExitCode(graph *checker.Graph) int {
	for act := range graph.All() {
		if act.Err != nil {
			return 1
		}
	}
	for _, root := range graph.Roots {
		if len(root.Diagnostics) > 0 {
			return 3
		}
	}
	return 0
}
