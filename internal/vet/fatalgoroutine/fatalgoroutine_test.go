package fatalgoroutine

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"fixture/callbacks_test.go": `package fixture
import (
 check "testing"
 group "sync"
 web "net/http"
)
type testAlias = check.T
type groupAlias = group.WaitGroup
type handlerAlias = web.HandlerFunc
type fakeGroup struct{}
func (fakeGroup) Go(func()) {}
type fakeHTTP struct{}
func (fakeHTTP) HandlerFunc(func(web.ResponseWriter, *web.Request)) {}
type logger struct{}
func (logger) Fatal(...any) {}
func (logger) Fatalf(string, ...any) {}
func (logger) FailNow() {}
func aliasCallbacks(t *testAlias) {
 t.Fatal("ordinary synchronous setup")
 t.Fatalf("ordinary synchronous setup")
 t.FailNow()
 go (func() {
  t.Fatal("failed") // want "do not call testing fatal methods from goroutine callbacks"
  t.Fatalf("failed %v", 1) // want "do not call testing fatal methods from goroutine callbacks"
  t.FailNow() // want "do not call testing fatal methods from goroutine callbacks"
  t.Errorf("got %v, want %v", 1, 2)
  logger{}.Fatal("not testing")
  logger{}.Fatalf("not testing")
  logger{}.FailNow()
  t.Run("Child", func(t *check.T) { t.Fatal("subtest setup") })
  func() { t.Fatal("nested literal is outside the bounded predicate") }()
 })()
 var wg groupAlias
 wg.Go(func() {
  t.Fatalf("failed") // want "do not call testing fatal methods from goroutine callbacks"
  t.Run("Child", func(t *check.T) { t.FailNow() })
 })
 (*group.WaitGroup).Go(&wg, func() {
  t.FailNow() // want "do not call testing fatal methods from goroutine callbacks"
 })
 _ = web.HandlerFunc(func(web.ResponseWriter, *web.Request) {
  t.Fatal("failed") // want "do not call testing fatal methods from goroutine callbacks"
  t.Run("Child", func(t *check.T) { t.Fatalf("subtest setup") })
 })
 _ = handlerAlias(func(web.ResponseWriter, *web.Request) {
  t.FailNow() // want "do not call testing fatal methods from goroutine callbacks"
 })
 fakeGroup{}.Go(func() { t.Fatal("not a sync callback") })
 fakeHTTP{}.HandlerFunc(func(web.ResponseWriter, *web.Request) { t.Fatal("not an HTTP conversion") })
 callback := func() { t.Fatal("stored callback") }
 go callback()
 wg.Go(callback)
 func() { t.Fatal("synchronous literal") }()
 t.Run("Child", func(t *check.T) { t.Fatal("ordinary subtest setup") })
}
func BenchmarkCallbacks(b *check.B) {
 go func() { b.FailNow() }() // want "do not call testing fatal methods from goroutine callbacks"
}
`,
		"fixture/callbacks.go": `package fixture
import "testing"
func production(t *testing.T) { go func() { t.Fatal("failed") }() }
`,
		"patel.codes/llm/internal/vet/fixture/callbacks_test.go": `package fixture
import "testing"
func TestSelf(t *testing.T) { go func() { t.Fatal("failed") }() }
`,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "fixture", "patel.codes/llm/internal/vet/fixture")
}
