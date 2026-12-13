package testdoc

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"fixture/docs_test.go": `package fixture
import "testing"
// TestDocumented describes a test.
func TestDocumented(t *testing.T) {} // want "omit doc comments on test and benchmark functions"
/* BenchmarkDocumented describes a benchmark. */
func BenchmarkDocumented(b *testing.B) {} // want "omit doc comments on test and benchmark functions"
func TestClean(t *testing.T) {
 // This is an ordinary body comment.
}
// helper documents a helper.
func helper() {}
// This is unattached commentary.

func TestUnattached(t *testing.T) {}
type helperType struct{}
// TestMethod documents a method, not a test function.
func (helperType) TestMethod() {}
`,
		"fixture/docs.go": `package fixture
// TestProduction is not in a test file.
func TestProduction() {}
// BenchmarkProduction is not in a test file.
func BenchmarkProduction() {}
`,
		"fixture/external_test.go": `package fixture_test
import "testing"
// TestExternal documents an external test.
func TestExternal(t *testing.T) {} // want "omit doc comments on test and benchmark functions"
`,
		"patel.codes/llm/internal/vet/fixture/docs_test.go": `package fixture
import "testing"
// TestSelf documents a fixture.
func TestSelf(t *testing.T) {}
`,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "fixture", "patel.codes/llm/internal/vet/fixture")
}
