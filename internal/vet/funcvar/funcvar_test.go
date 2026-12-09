package funcvar

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

const flagBareFunc = `package a

var f func() // want "package-level var f has func type"
`

const flagInferredFunc = `package b

func someFunc() {}

var g = someFunc // want "package-level var g has func type"
`

const flagOnceValue = `package c

import "sync"

func expensive() int { return 42 }

var h = sync.OnceValue(expensive) // want "package-level var h has func type"
`

const flagNamedFuncType = `package d

type Handler func(int) error

var handler Handler // want "package-level var handler has func type"
`

const cleanInvokedLiteral = `package e

var x = func() int { return 1 }()
`

const cleanNonFunc = `package f

import "time"

var pollInterval = 5 * time.Second
`

const cleanTestFile = `package g

var f func() // test file — no diagnostic
`

const cleanConst = `package h

const name = "hello"
`

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"example.com/m/a/a.go":      flagBareFunc,
		"example.com/m/b/b.go":      flagInferredFunc,
		"example.com/m/c/c.go":      flagOnceValue,
		"example.com/m/d/d.go":      flagNamedFuncType,
		"example.com/m/e/e.go":      cleanInvokedLiteral,
		"example.com/m/f/f.go":      cleanNonFunc,
		"example.com/m/g/g_test.go": cleanTestFile,
		"example.com/m/h/h.go":      cleanConst,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()

	analysistest.Run(t, dir, Analyzer,
		"example.com/m/a",
		"example.com/m/b",
		"example.com/m/c",
		"example.com/m/d",
		"example.com/m/e",
		"example.com/m/f",
		"example.com/m/g",
		"example.com/m/h",
	)
}
