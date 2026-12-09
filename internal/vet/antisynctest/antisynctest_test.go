package antisynctest

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

const fieldSrc = `package field

import "time"

type server struct {
	now func() time.Time // want "time.Time field injects a clock"
	at  time.Time
}
`

const namedSrc = `package named

import "time"

type clockFn func() time.Time

type server struct {
	now clockFn // want "time.Time field injects a clock"
}
`

const ifaceSrc = `package iface

import "time"

type Clock interface {
	Now() time.Time // want "interface method Now"
}

type Stamper interface {
	Stamp() time.Time
	Now(precision int) time.Time
}
`

const testOnlySrc = `package testonly

import "time"

type server struct {
	now func() time.Time
}

var _ = time.Time{}
`

const cleanSrc = `package clean

import "time"

type server struct {
	f     func() int
	g     func(time.Time)
	h     func() (time.Time, error)
	Clock byte
}
`

const aliasedSrc = `package aliased

import tm "time"

type server struct {
	now func() tm.Time // want "time.Time field injects a clock"
}
`

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"example.com/m/field/field.go":        fieldSrc,
		"example.com/m/named/named.go":        namedSrc,
		"example.com/m/iface/iface.go":        ifaceSrc,
		"example.com/m/testonly/only_test.go": testOnlySrc,
		"example.com/m/clean/clean.go":        cleanSrc,
		"example.com/m/aliased/aliased.go":    aliasedSrc,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()

	analysistest.Run(t, dir, Analyzer,
		"example.com/m/field",
		"example.com/m/named",
		"example.com/m/iface",
		"example.com/m/testonly",
		"example.com/m/clean",
		"example.com/m/aliased",
	)
}
