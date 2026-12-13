package vet

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/checker"
	"golang.org/x/tools/go/analysis/passes/printf"
	"golang.org/x/tools/go/packages"

	"patel.codes/llm/internal/vet/deaderr"
)

func loadExemptionFixtures(t *testing.T, srcs map[string]string) map[string][]*packages.Package {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{"go.mod": "module example.com/exemptions\n\ngo 1.26\n"}
	for name, src := range srcs {
		files[name+"/fixture.go"] = src
		files[name+"/fixture_test.go"] = "package fixture\nimport \"testing\"\nfunc TestFixture(t *testing.T) {}\n"
	}
	for name, text := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatalf("create fixture directory: %v", err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
	}
	pkgs, err := packages.Load(&packages.Config{
		Context: t.Context(), Dir: dir, Mode: packages.LoadAllSyntax, Tests: true,
	}, "./...")
	if err != nil {
		t.Fatalf("load fixture: %v", err)
	}
	byName := make(map[string][]*packages.Package)
	for _, pkg := range pkgs {
		name, _, _ := strings.Cut(strings.TrimPrefix(pkg.PkgPath, "example.com/exemptions/"), ".")
		byName[name] = append(byName[name], pkg)
	}
	return byName
}

func TestExemptions(t *testing.T) {
	fixtures := loadExemptionFixtures(t, map[string]string{
		"filter": `package fixture
import (
 "fmt"
 "errors"
)
var ErrTagged = errors.New("tagged") //yah:exempt free text
var ErrVisible = errors.New("visible")
func report() {
 fmt.Printf("%d", "bare"); fmt.Printf("%s", 1) //yah:exempt
 fmt.Printf("%d", "free") //yah:exempt good reason
 fmt.Printf("%d", "legacy") //yah:exempt tctx: old format
 //yah:exempt
 fmt.Printf("%d", "adjacent")
 _ = "//yah:exempt"; fmt.Printf("%d", "string")
 fmt.Printf("%d", "longer") //yah:exemption
 fmt.Printf("%d", "block") /* //yah:exempt */
 fmt.Println("no finding") //yah:exempt
}
`,
		"tagged": `package fixture
import "fmt"
func report() { fmt.Printf("%d", "tagged") } //yah:exempt
`,
		"visible": `package fixture
import "fmt"
func report() { fmt.Printf("%d", "visible") }
`,
	})
	t.Run("Filter", func(t *testing.T) {
		t.Parallel()
		pkgs := fixtures["filter"]
		graph, err := checker.Analyze([]*analysis.Analyzer{printf.Analyzer}, pkgs, nil)
		if err != nil {
			t.Fatalf("analyze: %v", err)
		}
		exemptions := NewExemptions(pkgs)
		exemptions.Filter(graph)
		var visible []string
		for _, root := range graph.Roots {
			for _, d := range root.Diagnostics {
				visible = append(visible, d.Message)
			}
		}
		for _, label := range []string{"adjacent", "string", "longer", "block"} {
			found := false
			for _, message := range visible {
				found = found || strings.Contains(message, label)
			}
			if !found {
				t.Errorf("visible finding for %q = %v, want %v", label, found, true)
			}
		}
		if got, want := len(visible), 8; got != want {
			t.Errorf("visible diagnostics = %d, want %d", got, want)
		}
		if got, want := AnalysisExitCode(graph), 3; got != want {
			t.Errorf("exit code = %d, want %d", got, want)
		}
		var facts []*deaderr.Facts
		for _, pkg := range pkgs {
			if !strings.HasSuffix(pkg.PkgPath, ".test") {
				facts = append(facts, deaderr.Extract(pkg.Fset, pkg.Types, pkg.TypesInfo, pkg.Syntax))
			}
		}
		findings := deaderr.Report(facts)
		if got, want := len(findings), 2; got != want {
			t.Fatalf("deaderr findings = %d, want %d", got, want)
		}
		var names []string
		for _, f := range findings {
			if !exemptions.Suppress("deaderr", f.Pos, f.Text()) {
				names = append(names, f.Name)
			}
		}
		if got, want := strings.Join(names, ","), "ErrVisible"; got != want {
			t.Errorf("visible sentinels = %q, want %q", got, want)
		}
		var counts bytes.Buffer
		if err := exemptions.PrintCounts(&counts); err != nil {
			t.Fatalf("print counts: %v", err)
		}
		if got, want := counts.String(), "yet: deaderr: suppressed 1 findings\nyet: printf: suppressed 4 findings\n"; got != want {
			t.Errorf("counts = %q, want %q", got, want)
		}
	})
	failure := errors.New("analysis failed")
	broken := &analysis.Analyzer{
		Name: "broken", Doc: "reports an analysis failure",
		Run: func(*analysis.Pass) (any, error) { return nil, failure },
	}
	for _, tt := range []struct {
		name       string
		fixture    string
		analyzers  []*analysis.Analyzer
		want       int
		wantOutput bool
	}{
		{"Suppressed", "tagged", []*analysis.Analyzer{printf.Analyzer}, 0, false},
		{"AnalyzerFailure", "tagged", []*analysis.Analyzer{printf.Analyzer, broken}, 1, true},
		{"GatingDiagnostics", "visible", []*analysis.Analyzer{printf.Analyzer}, 3, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pkgs := fixtures[tt.fixture]
			graph, err := checker.Analyze(tt.analyzers, pkgs, nil)
			if err != nil {
				t.Fatalf("analyze: %v", err)
			}
			NewExemptions(pkgs).Filter(graph)
			if got, want := AnalysisExitCode(graph), tt.want; got != want {
				t.Errorf("exit code = %d, want %d", got, want)
			}
			var output bytes.Buffer
			if err := graph.PrintText(&output, 0); err != nil {
				t.Fatalf("print diagnostics: %v", err)
			}
			if got, want := output.Len() > 0, tt.wantOutput; got != want {
				t.Errorf("output present = %v, want %v", got, want)
			}
			for act := range graph.All() {
				if act.Analyzer == broken && !errors.Is(act.Err, failure) {
					t.Errorf("analysis error = %v, want %v", act.Err, failure)
				}
			}
		})
	}
}
