package compactlit

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"fixture/literals.go": `package fixture
type record struct { A, B, C int }
type alias = record
type named record
var a = record{A: 1, B: 2, C: 3} // want "put each struct literal field on its own line"
var b = &alias{A: 1, B: 2, C: 3} // want "put each struct literal field on its own line"
var c = named{A: 1, B: 2, C: 3} // want "put each struct literal field on its own line"
var d = []record{{A: 1, B: 2, C: 3}} // want "put each struct literal field on its own line"
var small = record{A: 1, B: 2}
var positional = record{1, 2, 3}
var multiline = record{
 A: 1, B: 2, C: 3,
}
var dictionary = map[string]int{"A": 1, "B": 2, "C": 3}
var array = [3]int{0: 1, 1: 2, 2: 3}
var slice = []int{0: 1, 1: 2, 2: 3}
`,
		"fixture/literals_test.go": `package fixture
var testOnly = record{A: 1, B: 2, C: 3} // want "put each struct literal field on its own line"
`,
		"patel.codes/llm/internal/vet/fixture/literals.go": `package fixture
var self = struct { A, B, C int }{A: 1, B: 2, C: 3}
`,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "fixture", "patel.codes/llm/internal/vet/fixture")
}
