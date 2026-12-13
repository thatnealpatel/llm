package testsleep_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
	"patel.codes/llm/internal/vet/testsleep"
)

const outsideBubble = `package outside

import "time"

func helper() {
	time.Sleep(50 * time.Millisecond) // want "time.Sleep in test outside synctest.Test bubble"
}
`

const insideBubble = `package inside

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestOK(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Second)
	})
}
`

const nestedFuncLit = `package nested

import (
	"testing"
	"testing/synctest"
	"time"
)

func TestNested(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := func() {
			time.Sleep(time.Second)
		}
		f()
	})
}
`

const fileScopeMethod = `package filescope

import "time"

type fake struct{ delay time.Duration }

func (f *fake) Do() {
	time.Sleep(f.delay) // want "time.Sleep in test outside synctest.Test bubble"
}
`

const escapingClosure = `package escaping

import (
	"testing"
	"testing/synctest"
	"time"
)

type fake struct{ hook func() }

func (f *fake) do() {
	if f.hook != nil {
		f.hook()
	}
}

func repeat(g func()) { g() }

func TestFieldEscape(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fake{hook: func() {
			time.Sleep(time.Second) // want "time.Sleep in closure escaping its synctest.Test bubble"
		}}
		f.do()
	})
}

func TestAssignEscape(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fake{}
		f.hook = func() {
			time.Sleep(time.Second) // want "time.Sleep in closure escaping its synctest.Test bubble"
		}
		f.do()
	})
}

func TestArgEscape(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		repeat(func() {
			time.Sleep(time.Second) // want "time.Sleep in closure escaping its synctest.Test bubble"
		})
	})
}

func TestNestedGoInsideEscape(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fake{hook: func() {
			go func() {
				time.Sleep(time.Second) // want "time.Sleep in closure escaping its synctest.Test bubble"
			}()
		}}
		f.do()
	})
}

func TestPacerClean(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		f := &fake{hook: func() { close(started); <-release }}
		go func() {
			<-started
			time.Sleep(time.Second)
			close(release)
		}()
		f.do()
	})
}
`

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"example.com/m/outside/outside_test.go":     outsideBubble,
		"example.com/m/inside/inside_test.go":       insideBubble,
		"example.com/m/nested/nested_test.go":       nestedFuncLit,
		"example.com/m/filescope/filescope_test.go": fileScopeMethod,
		"example.com/m/escaping/escaping_test.go":   escapingClosure,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()

	analysistest.Run(t, dir, testsleep.Analyzer,
		"example.com/m/outside",
		"example.com/m/inside",
		"example.com/m/nested",
		"example.com/m/filescope",
		"example.com/m/escaping",
	)
}
