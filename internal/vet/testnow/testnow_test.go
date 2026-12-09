package testnow

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

const outsideBubble = `package outside

import "time"

func helper() {
	_ = time.Now() // want "time.Now in test outside synctest.Test bubble"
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
		_ = time.Now()
	})
}
`

const nonTestFile = `package prod

import "time"

func stamp() {
	_ = time.Now()
}
`

const aliasedImport = `package aliased

import t "time"

func helper() {
	_ = t.Now() // want "time.Now in test outside synctest.Test bubble"
}
`

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"example.com/m/outside/outside_test.go": outsideBubble,
		"example.com/m/inside/inside_test.go":   insideBubble,
		"example.com/m/prod/prod.go":            nonTestFile,
		"example.com/m/aliased/aliased_test.go": aliasedImport,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()

	analysistest.Run(t, dir, Analyzer,
		"example.com/m/outside",
		"example.com/m/inside",
		"example.com/m/prod",
		"example.com/m/aliased",
	)
}
