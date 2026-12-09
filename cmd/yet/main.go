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

	"patel.codes/yah/internal/vet"
	"patel.codes/yah/internal/vet/antisynctest"
	"patel.codes/yah/internal/vet/argfunc"
	"patel.codes/yah/internal/vet/bindall"
	"patel.codes/yah/internal/vet/cmdtest"
	"patel.codes/yah/internal/vet/compactlit"
	"patel.codes/yah/internal/vet/contextfield"
	"patel.codes/yah/internal/vet/copyname"
	"patel.codes/yah/internal/vet/deadcase"
	"patel.codes/yah/internal/vet/deaderr"
	"patel.codes/yah/internal/vet/deadguard"
	"patel.codes/yah/internal/vet/deadparam"
	"patel.codes/yah/internal/vet/errprose"
	"patel.codes/yah/internal/vet/exectest"
	"patel.codes/yah/internal/vet/exttest"
	"patel.codes/yah/internal/vet/fatalgoroutine"
	"patel.codes/yah/internal/vet/funcvar"
	"patel.codes/yah/internal/vet/gotwant"
	"patel.codes/yah/internal/vet/httpstate"
	"patel.codes/yah/internal/vet/leafatal"
	"patel.codes/yah/internal/vet/module"
	"patel.codes/yah/internal/vet/newserver"
	"patel.codes/yah/internal/vet/nolatest"
	"patel.codes/yah/internal/vet/stalecapture"
	"patel.codes/yah/internal/vet/stdguard"
	"patel.codes/yah/internal/vet/tablerow"
	"patel.codes/yah/internal/vet/tailreturn"
	"patel.codes/yah/internal/vet/tctx"
	"patel.codes/yah/internal/vet/testdoc"
	"patel.codes/yah/internal/vet/testnow"
	"patel.codes/yah/internal/vet/testonly"
	"patel.codes/yah/internal/vet/testseam"
	"patel.codes/yah/internal/vet/testset"
	"patel.codes/yah/internal/vet/testsleep"
	"patel.codes/yah/internal/vet/testtransport"
	"patel.codes/yah/internal/vet/varblock"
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
			path == "patel.codes/yah/cmd/yet"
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
