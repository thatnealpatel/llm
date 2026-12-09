package bindall

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

const netListenFlagged = `package a

import "net"

func f() {
	ln, err := net.Listen("tcp", ":8080") // want "host-less bind address"
	_, _ = ln, err
}
`

const netListenClean = `package b

import "net"

func f() {
	ln, err := net.Listen("tcp", "127.0.0.1:8080")
	_, _ = ln, err
}
`

const listenAndServeFlagged = `package c

import "net/http"

func f() {
	err := http.ListenAndServe(":9999", nil) // want "host-less bind address"
	_ = err
}
`

const listenAndServeClean = `package d

import "net/http"

func f() {
	err := http.ListenAndServe("127.0.0.1:9999", nil)
	_ = err
}
`

const serverCompositeFlagged = `package e

import "net/http"

func f() {
	srv := &http.Server{Addr: ":8080"} // want "host-less bind address"
	_ = srv
}
`

const serverCompositeClean = `package f

import "net/http"

func f() {
	srv := &http.Server{Addr: "127.0.0.1:8080"}
	_ = srv
}
`

const serverAssignFlagged = `package g

import "net/http"

func f() {
	var srv http.Server
	srv.Addr = ":8080" // want "host-less bind address"
	_ = srv
}
`

const serverAssignClean = `package h

import "net/http"

func f() {
	var srv http.Server
	srv.Addr = "127.0.0.1:8080"
	_ = srv
}
`

const addrFromConst = `package i

import "net/http"

const addr = ":8080"

func f() {
	err := http.ListenAndServe(addr, nil)
	_ = err
}
`

const literalNotSink = `package j

func f() {
	addr := ":8080"
	_ = addr
}
`

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"example.com/m/a/a.go": netListenFlagged,
		"example.com/m/b/b.go": netListenClean,
		"example.com/m/c/c.go": listenAndServeFlagged,
		"example.com/m/d/d.go": listenAndServeClean,
		"example.com/m/e/e.go": serverCompositeFlagged,
		"example.com/m/f/f.go": serverCompositeClean,
		"example.com/m/g/g.go": serverAssignFlagged,
		"example.com/m/h/h.go": serverAssignClean,
		"example.com/m/i/i.go": addrFromConst,
		"example.com/m/j/j.go": literalNotSink,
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
		"example.com/m/i",
		"example.com/m/j",
	)
}
