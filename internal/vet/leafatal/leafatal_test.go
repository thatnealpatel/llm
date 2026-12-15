package leafatal

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"fixture/assertions_test.go": `package fixture
import check "testing"
type testAlias = check.T
type logger struct{}
func (logger) Fatalf(string, ...any) {}
func aliasFinal(t *testAlias) {
 if true { t.Fatalf("setup got %v, want %v", 1, 2) }
 if true {
  const format = "got %v, " + "want %v"
  t.Fatalf(format, 1, 2) // want "use Errorf for final got/want assertions"
  t.Errorf(format, 1, 2)
 }
}
func BenchmarkFinal(b *check.B) {
 if true { b.Fatalf("got %v, want %v", 1, 2) } // want "use Errorf for final got/want assertions"
}
func setup(t *check.T) {
 t.Helper()
 if true { t.Fatalf("got %v, want %v", 1, 2) }
}
func TestNotFinal(t *check.T) {
 if true { t.Fatalf("got %v, want %v", 1, 2) }
 _ = 1
}
func TestNestedIf(t *check.T) {
 if true {
  if true { t.Fatalf("got %v, want %v", 1, 2) }
 }
}
func TestNestedFunction(t *check.T) {
 if true {
  func() { t.Fatalf("got %v, want %v", 1, 2) }()
  func() {
   if true { t.Fatalf("got %v, want %v", 1, 2) } // want "use Errorf for final got/want assertions"
  }()
 }
}
func TestSubtest(t *check.T) {
 t.Run("Case", func(t *check.T) {
  if true { t.Fatalf("setup got %v, want %v", 1, 2) }
  if true { t.Fatalf("got %v, want %v", 1, 2) } // want "use Errorf for final got/want assertions"
 })
}
func TestOtherFormats(t *check.T) {
 format := "got %v, want %v"
 if true {
  t.Fatalf(format, 1, 2)
  t.Fatalf("setup failed")
  logger{}.Fatalf("got %v, want %v", 1, 2)
 }
}
func TestExpression(t *check.T) {
 if true { (*check.T).Fatalf(t, "got %v, want %v", 1, 2) } // want "use Errorf for final got/want assertions"
}
`,
		"fixture/assertions.go": `package fixture
import "testing"
func production(t *testing.T) {
 if true { t.Fatalf("got %v, want %v", 1, 2) }
}
`,
		"patel.codes/llm/internal/vet/fixture/assertions_test.go": `package fixture
import "testing"
func TestSelf(t *testing.T) {
 if true { t.Fatalf("got %v, want %v", 1, 2) }
}
`,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "fixture", "patel.codes/llm/internal/vet/fixture")
}
