package check

import (
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"

	"patel.codes/llm/internal/vet"
	"patel.codes/llm/internal/vet/deadcase"
	"patel.codes/llm/internal/vet/deaderr"
	"patel.codes/llm/internal/vet/deadguard"
	"patel.codes/llm/internal/vet/deadparam"
	"patel.codes/llm/internal/vet/module"
	"patel.codes/llm/internal/vet/testonly"
	"patel.codes/llm/internal/vet/testset"
)

func TestModule(t *testing.T) {
	const root = "../../.."
	if err := trackDirectoriesForTestCache(root); err != nil {
		t.Fatal(err)
	}
	pkgs, err := packages.Load(&packages.Config{
		Context: t.Context(),
		Dir:     root,
		Mode:    packages.LoadAllSyntax | packages.NeedModule,
		Tests:   true,
	}, "./...")
	if err != nil {
		t.Fatal(err)
	}
	if len(pkgs) == 0 || packages.PrintErrors(pkgs) != 0 {
		t.Fatal("cannot load yah packages")
	}

	var facts []*deaderr.Facts
	for _, pkg := range pkgs {
		if pkg.Module == nil || !pkg.Module.Main || strings.HasSuffix(pkg.PkgPath, ".test") {
			continue
		}
		if vet.IsSelfPath(pkg.PkgPath) {
			facts = append(facts, &deaderr.Facts{Uses: deaderr.ExtractUses(pkg.Fset, pkg.TypesInfo)})
			continue
		}
		facts = append(facts, deaderr.Extract(pkg.Fset, pkg.Types, pkg.TypesInfo, pkg.Syntax))
	}
	dead := make(map[token.Position]bool)
	for _, f := range deaderr.Report(facts) {
		dead[f.Pos] = true
		t.Errorf("%s: deaderr: %s", f.Pos, f.Text())
	}
	idx := &module.Index{Pkgs: pkgs}
	for _, f := range testonly.Run(idx) {
		if !dead[f.Pos] {
			t.Errorf("%s: testonly: %s", f.Pos, f.Text)
		}
	}
	report := func(name string, findings []module.Finding) {
		for _, f := range findings {
			t.Errorf("%s: %s: %s", f.Pos, name, f.Text)
		}
	}
	calls := module.BuildCalls(idx)
	report("deadparam", deadparam.Run(idx, calls))
	report("deadguard", deadguard.Run(idx, calls))
	report("testset", testset.Run(idx))
	report("deadcase", deadcase.Run(idx))
}

func trackDirectoriesForTestCache(root string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() || path == root {
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "testdata" {
			return fs.SkipDir
		}
		return nil
	})
}
