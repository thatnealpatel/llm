package nolatest_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
	"patel.codes/llm/internal/vet/nolatest"
)

const flaggedSrc = `package consumer

var image = "thatnealpatel/forge:latest" // want "contains \":latest\""
`

const cleanSrc = `package clean

var image = "thatnealpatel/forge:v0.1.1"
`

const rawLatestSrc = `package rawlatest

var tag = ` + "`" + `image:latest` + "`" + ` // want "contains \":latest\""
`

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"example.com/m/consumer/consumer.go":   flaggedSrc,
		"example.com/m/clean/clean.go":         cleanSrc,
		"example.com/m/rawlatest/rawlatest.go": rawLatestSrc,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()

	analysistest.Run(t, dir, nolatest.Analyzer,
		"example.com/m/consumer",
		"example.com/m/clean",
		"example.com/m/rawlatest",
	)
}
