package copyname

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"fixture/names.go": `package fixture
var copy int // want "choose a variable name other than copy"
func local() {
 copy := 1 // want "choose a variable name other than copy"
 _ = copy
}
func parameter(copy int) { _ = copy } // want "choose a variable name other than copy"
func result() (copy int) { return } // want "choose a variable name other than copy"
type field struct { copy int } // want "choose a variable name other than copy"
type receiver struct{}
func (copy receiver) method() {} // want "choose a variable name other than copy"
func ranges() {
 for copy := range []int{1} { _ = copy } // want "choose a variable name other than copy"
}
`,
		"clean/names.go": `package clean
// copy in prose is not a declaration.
const prose = "copy"
func useBuiltin(dst, src []byte) { copy(dst, src) }
func nonVariables() {
 const copy = 1
 _ = copy
}
func namedType() {
 type copy int
 var value copy
 _ = value
}
`,
		"function/names.go": `package function
func copy() {}
func use() { copy() }
`,
		"fixture/names_test.go": `package fixture
func testOnly() { copy := 1; _ = copy }
`,
		"patel.codes/llm/internal/vet/fixture/names.go": `package fixture
var copy int
`,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "fixture", "clean", "function", "patel.codes/llm/internal/vet/fixture")
}
