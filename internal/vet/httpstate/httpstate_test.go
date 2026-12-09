package httpstate_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
	"patel.codes/llm/internal/vet/httpstate"
)

const flagClientPtr = `package a

import "net/http"

var client = &http.Client{} // want "package-level var of HTTP client type"
`

const flagClientValue = `package b

import "net/http"

var client http.Client // want "package-level var of HTTP client type"
`

const flagRoundTripper = `package c

import "net/http"

var rt http.RoundTripper // want "package-level var of HTTP client type"
`

const flagURLString = `package d

var baseURL = "http://example.com/api" // want "package-level string var with http\\(s\\)://"
`

const flagHTTPSString = `package e

var endpoint string = "https://api.example.com" // want "package-level string var with http\\(s\\)://"
`

const flagConcatURL = `package f

var proxyBase = "http://" + "localhost:8080" // want "package-level string var with http\\(s\\)://"
`

const cleanConst = `package g

const endpoint = "https://api.example.com"
`

const cleanField = `package h

import "net/http"

type loader struct {
	client *http.Client
}
`

const cleanNonHTTPVar = `package i

import "time"

var pollInterval = 5 * time.Second
`

const flagClientNew = `package j

import "net/http"

var c = new(http.Client) // want "package-level var of HTTP client type"
`

const flagTypedClientPtr = `package k

import "net/http"

var c *http.Client // want "package-level var of HTTP client type"
`

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"example.com/m/a/a.go": flagClientPtr,
		"example.com/m/b/b.go": flagClientValue,
		"example.com/m/c/c.go": flagRoundTripper,
		"example.com/m/d/d.go": flagURLString,
		"example.com/m/e/e.go": flagHTTPSString,
		"example.com/m/f/f.go": flagConcatURL,
		"example.com/m/g/g.go": cleanConst,
		"example.com/m/h/h.go": cleanField,
		"example.com/m/i/i.go": cleanNonHTTPVar,
		"example.com/m/j/j.go": flagClientNew,
		"example.com/m/k/k.go": flagTypedClientPtr,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()

	analysistest.Run(t, dir, httpstate.Analyzer,
		"example.com/m/a",
		"example.com/m/b",
		"example.com/m/c",
		"example.com/m/d",
		"example.com/m/e",
		"example.com/m/f",
		"example.com/m/g",
		"example.com/m/h",
		"example.com/m/i",
		"example.com/m/j",
		"example.com/m/k",
	)
}
