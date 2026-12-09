package tctx_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
	"patel.codes/llm/internal/vet/tctx"
)

const flagBackground = `package consumer

import "context"

func setup() {
	ctx := context.Background() // want "use t.Context"
	_ = ctx
}
`

const flagTODO = `package consumer

import "context"

func setupTODO() {
	ctx := context.TODO() // want "use t.Context"
	_ = ctx
}
`

const cleanNonTest = `package nontest

import "context"

func Setup() {
	ctx := context.Background()
	_ = ctx
}
`

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"example.com/m/consumer/consumer_test.go": flagBackground,
		"example.com/m/consumer/todo_test.go":     flagTODO,
		"example.com/m/nontest/nontest.go":        cleanNonTest,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()

	analysistest.Run(t, dir, tctx.Analyzer,
		"example.com/m/consumer",
		"example.com/m/nontest",
	)
}
