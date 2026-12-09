package tailreturn

import (
	"golang.org/x/tools/go/analysis/analysistest"
	"testing"
)

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"fixture/p.go": `package fixture
func test() bool { return true }
func f() {
 if test() { return }
 if ok := test(); ok { return } // want "redundant conditional return"
}
var g = func() { if test() { return } } // want "redundant conditional return"
func named() (r int) { if test() { return }; return }
func action() { if test() { test(); return } }
func alternate() { if test() { return } else { test() } }
func empty()
`,
		"fixture/p_test.go": `package fixture
func helper() { if test() { return } }
`,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "fixture")
}
