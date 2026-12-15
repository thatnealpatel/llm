package gotwant

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"fixture/formats_test.go": `package fixture
import check "testing"
type testAlias = check.T
type logger struct{}
func (logger) Errorf(string, ...any) {}
func (logger) Fatalf(string, ...any) {}
func aliasFormats(t *testAlias) {
 t.Errorf("expected %v", 1) // want "use got/want formats for testing assertions"
 t.Fatalf("value SHOULD be %v", 1) // want "use got/want formats for testing assertions"
 t.Errorf("Expected: %v", 1) // want "use got/want formats for testing assertions"
 const format = "value " + "should be %v"
 t.Errorf(format, 1) // want "use got/want formats for testing assertions"
 const expected = "EXPECTED %v"
 t.Fatalf(expected, 1) // want "use got/want formats for testing assertions"
 (*check.T).Errorf(t, "expected %v", 1) // want "use got/want formats for testing assertions"
 t.Errorf("got %v, want %v", 1, 2)
 t.Fatalf("decode expected provider: %v", 1)
 t.Fatalf("read expected %s: %v", "response", 1)
 t.Errorf("expected error, got nil") // want "use got/want"
 t.Errorf("expected 3 items, got %d", 2) // want "use got/want"
 t.Errorf("expected=%d", 3) // want "use got/want"
 t.Errorf("got %d, expected 3", 2) // want "use got/want"
 t.Errorf("got %d but expected 3", 2) // want "use got/want"
 t.Errorf("unexpected %v", 1)
 t.Errorf("shoulder %v", 1)
 t.Errorf("expectedValue %v", 1)
 t.Errorf("expected_value %v", 1)
 t.Errorf("should2 %v", 1)
 dynamic := "expected %v"
 t.Errorf(dynamic, 1)
 t.Fatal("expected", 1)
 t.Error("should", 1)
 logger{}.Errorf("expected %v", 1)
 logger{}.Fatalf("should be %v", 1)
}
func BenchmarkFormats(b *check.B) {
 b.Errorf("should be %v", 1) // want "use got/want formats for testing assertions"
 b.Fatalf("expected %v", 1) // want "use got/want formats for testing assertions"
}
`,
		"fixture/formats.go": `package fixture
import "testing"
func production(t *testing.T) { t.Errorf("expected %v", 1) }
`,
		"patel.codes/llm/internal/vet/fixture/formats_test.go": `package fixture
import "testing"
func TestSelf(t *testing.T) { t.Errorf("expected %v", 1) }
`,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "fixture", "patel.codes/llm/internal/vet/fixture")
}
