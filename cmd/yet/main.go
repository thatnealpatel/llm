// Command yet runs all custom pre-commit
// checks for the yah codebase.
package main

import (
	"fmt"
	"go/token"
	"log"
	"os"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/packages"

	"patel.codes/llm/internal/vet"
	"patel.codes/llm/internal/vet/antisynctest"
	"patel.codes/llm/internal/vet/argfunc"
	"patel.codes/llm/internal/vet/bindall"
	"patel.codes/llm/internal/vet/cmdtest"
	"patel.codes/llm/internal/vet/compactlit"
	"patel.codes/llm/internal/vet/contextfield"
	"patel.codes/llm/internal/vet/copyname"
	"patel.codes/llm/internal/vet/deadcase"
	"patel.codes/llm/internal/vet/deaderr"
	"patel.codes/llm/internal/vet/deadguard"
	"patel.codes/llm/internal/vet/deadparam"
	"patel.codes/llm/internal/vet/errprose"
	"patel.codes/llm/internal/vet/exectest"
	"patel.codes/llm/internal/vet/exttest"
	"patel.codes/llm/internal/vet/fatalgoroutine"
	"patel.codes/llm/internal/vet/funcvar"
	"patel.codes/llm/internal/vet/gotwant"
	"patel.codes/llm/internal/vet/httpstate"
	"patel.codes/llm/internal/vet/leafatal"
	"patel.codes/llm/internal/vet/module"
	"patel.codes/llm/internal/vet/newserver"
	"patel.codes/llm/internal/vet/nolatest"
	"patel.codes/llm/internal/vet/stalecapture"
	"patel.codes/llm/internal/vet/stdguard"
	"patel.codes/llm/internal/vet/tablerow"
	"patel.codes/llm/internal/vet/tailreturn"
	"patel.codes/llm/internal/vet/tctx"
	"patel.codes/llm/internal/vet/testdoc"
	"patel.codes/llm/internal/vet/testnow"
	"patel.codes/llm/internal/vet/testonly"
	"patel.codes/llm/internal/vet/testseam"
	"patel.codes/llm/internal/vet/testset"
	"patel.codes/llm/internal/vet/testsleep"
	"patel.codes/llm/internal/vet/testtransport"
	"patel.codes/llm/internal/vet/varblock"
)

func main() {
	analyzers := []*analysis.Analyzer{
		antisynctest.Analyzer,
		argfunc.Analyzer,
		bindall.Analyzer,
		cmdtest.Analyzer,
		compactlit.Analyzer,
		contextfield.Analyzer,
		copyname.Analyzer,
		errprose.Analyzer,
		exectest.Analyzer,
		exttest.Analyzer,
		fatalgoroutine.Analyzer,
		funcvar.Analyzer,
		gotwant.Analyzer,
		httpstate.Analyzer,
		leafatal.Analyzer,
		newserver.Analyzer,
		nolatest.Analyzer,
		stalecapture.Analyzer,
		stdguard.Analyzer,
		tablerow.Analyzer,
		tailreturn.Analyzer,
		tctx.Analyzer,
		testdoc.Analyzer,
		testnow.Analyzer,
		testseam.Analyzer,
		testsleep.Analyzer,
		testtransport.Analyzer,
		varblock.Analyzer,
	}

	dir, err := os.Getwd()
	if err != nil {
		log.Fatalf("yet: %v", err)
	}
	cmd, err := vet.DiffCommand(dir, false)
	if err != nil {
		log.Fatalf("yet: select diff: %v", err)
	}
	diff, err := cmd.Output()
	if err != nil {
		log.Fatalf("yet: diff: %v", err)
	}

	patterns := os.Args[1:]
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}

	pkgs, err := packages.Load(&packages.Config{
		Mode:  packages.LoadAllSyntax | packages.NeedModule,
		Tests: true,
	}, patterns...)
	if err != nil {
		log.Fatalf("yet: %v", err)
	}

	if packages.PrintErrors(pkgs) > 0 {
		os.Exit(1)
	}

	graph, err := checker.Analyze(analyzers, pkgs, nil)
	if err != nil {
		log.Fatalf("yet: %v", err)
	}

	exemptions := vet.NewExemptions(pkgs)
	exemptions.Filter(graph)

	if err := graph.PrintText(os.Stderr, 0); err != nil {
		log.Fatalf("yet: %v", err)
	}

	exitCode := vet.AnalysisExitCode(graph)

	skipPkg := func(path string) bool {
		return vet.IsSelfPath(path) ||
			path == "patel.codes/llm/cmd/yet"
	}
	var errFacts []*deaderr.Facts
	for _, pkg := range pkgs {
		if pkg.Module == nil || !pkg.Module.Main || pkg.TypesInfo == nil || strings.HasSuffix(pkg.PkgPath, ".test") {
			continue
		}
		if skipPkg(pkg.PkgPath) {
			errFacts = append(errFacts, &deaderr.Facts{Uses: deaderr.ExtractUses(pkg.Fset, pkg.TypesInfo)})
			continue
		}
		errFacts = append(errFacts, deaderr.Extract(pkg.Fset, pkg.Types, pkg.TypesInfo, pkg.Syntax))
	}
	report := func(rule string, pos token.Position, text string) {
		if exemptions.Suppress(rule, pos, text) {
			return
		}
		fmt.Fprintf(os.Stderr, "%s:%d: %s: %s\n", pos.Filename, pos.Line, rule, text)
		if exitCode != 1 {
			exitCode = 3
		}
	}
	deadPositions := make(map[token.Position]bool)
	for _, f := range deaderr.Report(errFacts) {
		deadPositions[f.Pos] = true
		report("deaderr", f.Pos, f.Text())
	}
	if module.FullRun(dir, patterns, pkgs) {
		idx := &module.Index{Pkgs: pkgs}
		for _, f := range testonly.Run(idx) {
			if !deadPositions[f.Pos] {
				report("testonly", f.Pos, f.Text)
			}
		}
		calls := module.BuildCalls(idx)
		for _, f := range deadparam.Run(idx, calls) {
			report("deadparam", f.Pos, f.Text)
		}
		for _, f := range deadguard.Run(idx, calls) {
			report("deadguard", f.Pos, f.Text)
		}
		for _, f := range testset.Run(idx) {
			report("testset", f.Pos, f.Text)
		}
		for _, f := range deadcase.Run(idx) {
			report("deadcase", f.Pos, f.Text)
		}
	}

	if err := exemptions.PrintCounts(os.Stderr); err != nil {
		log.Fatalf("yet: %v", err)
	}

	notouch := vet.NoTouch(diff)
	for _, f := range notouch {
		fmt.Fprintf(os.Stderr, "%s:%d: %s\n", f.Path, f.Line, f.Text)
	}
	if len(notouch) > 0 && exitCode != 1 {
		exitCode = 3
	}

	cmd, err = vet.DiffCommand(dir, true)
	if err != nil {
		log.Fatalf("yet: select protected diff: %v", err)
	}
	protectedDiff, err := cmd.Output()
	if err != nil {
		log.Fatalf("yet: inspect protected paths: %v", err)
	}
	if len(protectedDiff) > 0 {
		fmt.Fprintln(os.Stderr, "yet: stop: if you intend to make changes to cmd/yet or internal/vet, halt for the USER to review; otherwise, undo these changes if they are not necessary or required")
		if exitCode != 1 {
			exitCode = 3
		}
	}

	os.Exit(exitCode)
}
