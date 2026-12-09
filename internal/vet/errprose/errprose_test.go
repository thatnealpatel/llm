package errprose_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
	"patel.codes/llm/internal/vet/errprose"
)

const containsSrc = `package consumer

import (
	"errors"
	"strings"
	"testing"
)

func TestContains(t *testing.T) {
	err := errors.New("file not found")
	strings.Contains(err.Error(), "not found") // want "assertion on error prose"
}

func TestHasPrefix(t *testing.T) {
	err := errors.New("parse: bad input")
	strings.HasPrefix(err.Error(), "parse") // want "assertion on error prose"
}

func TestHasSuffix(t *testing.T) {
	err := errors.New("missing go.mod")
	strings.HasSuffix(err.Error(), "go.mod") // want "assertion on error prose"
}
`

const equalitySrc = `package equality

import (
	"errors"
	"testing"
)

func TestEqualDirect(t *testing.T) {
	err := errors.New("bad request")
	if err.Error() == "bad request" { // want "assertion on error prose"
		t.Log("match")
	}
}

func TestNotEqualDirect(t *testing.T) {
	err := errors.New("timeout")
	if err.Error() != "" { // want "assertion on error prose"
		t.Log("non-empty")
	}
}

func TestEqualReversed(t *testing.T) {
	err := errors.New("conflict")
	want := "conflict"
	if want == err.Error() { // want "assertion on error prose"
		t.Log("match")
	}
}
`

const oneHopSrc = `package onehop

import (
	"errors"
	"strings"
	"testing"
)

func TestOneHopContains(t *testing.T) {
	err := errors.New("invalid config")
	got := err.Error()
	strings.Contains(got, "invalid") // want "assertion on error prose"
}

func TestOneHopEquality(t *testing.T) {
	err := errors.New("EOF")
	msg := err.Error()
	if msg == "EOF" { // want "assertion on error prose"
		t.Log("match")
	}
}
`

const twoHopSrc = `package twohop

import (
	"errors"
	"strings"
	"testing"
)

func TestTwoHopNotFlagged(t *testing.T) {
	err := errors.New("deep chain")
	got := err.Error()
	alias := got
	strings.Contains(alias, "deep")
}
`

const cleanSrc = `package clean

import (
	"strings"
	"testing"
)

func TestNonErrorString(t *testing.T) {
	s := "hello world"
	strings.Contains(s, "world")
}

func TestStringEquality(t *testing.T) {
	got := "foo"
	want := "foo"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
`

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"example.com/m/consumer/consumer_test.go": containsSrc,
		"example.com/m/equality/equality_test.go": equalitySrc,
		"example.com/m/onehop/onehop_test.go":     oneHopSrc,
		"example.com/m/twohop/twohop_test.go":     twoHopSrc,
		"example.com/m/clean/clean_test.go":       cleanSrc,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()

	analysistest.Run(t, dir, errprose.Analyzer,
		"example.com/m/consumer",
		"example.com/m/equality",
		"example.com/m/onehop",
		"example.com/m/twohop",
		"example.com/m/clean",
	)
}
