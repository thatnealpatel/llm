package errprose_test

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
	"patel.codes/llm/internal/vet/errprose"
)

const testSrc = `package consumer

import (
	"errors"
	"strings"
	"testing"
)

var errTimeout = errors.New("timeout")

type diagnostic struct{}

func (*diagnostic) Error() string { return "timeout" }

func TestIdentityThroughText(t *testing.T) {
	var err error = &diagnostic{}
	if err.Error() == errTimeout.Error() { // want "use errors.Is"
		t.Log("match")
	}
	if (err.Error()) != (&diagnostic{}).Error() { // want "use errors.Is"
		t.Log("mismatch")
	}
}

func TestLiteral(t *testing.T) {
	err := errors.New("timeout")
	if err.Error() == "timeout" { // want "use errors.Is"
		t.Log("match")
	}
	if strings.Contains(err.Error(), errTimeout.Error()) { // want "use errors.Is"
		t.Log("match")
	}
	if d, ok := errors.AsType[*diagnostic](err); ok && d.Error() != "timeout" {
		t.Error("bad rendering")
	}
}

func TestIdentity(t *testing.T) {
	var err error = &diagnostic{}
	if errors.Is(err, errTimeout) {
		t.Log("match")
	}
}

func TestDiagnosticContents(t *testing.T) {
	err := errors.New("request: timeout")
	if !strings.Contains(err.Error(), "timeout") {
		t.Error("missing detail")
	}
	if err.Error() == "" { // want "use errors.Is"
		t.Error("empty diagnostic")
	}
	if got, want := err.Error(), "request: timeout"; got != want { // want "use errors.Is"
		t.Errorf("diagnostic = %q, want %q", got, want)
	}
}

func TestNotAnErrorMethod(t *testing.T) {
	x := struct{ Error func() string }{Error: func() string { return "timeout" }}
	if x.Error() == "timeout" {
		t.Log("match")
	}
}

func TestIndirectComparison(t *testing.T) {
	err := errors.New("timeout")
	var text = err.Error()
	if "timeout" == text { // want "use errors.Is"
		t.Log("match")
	}
	text = "unrelated"
	if text == "timeout" { t.Log("non-error string") }
	msg := err.Error()
	if msg == errTimeout.Error() { // want "use errors.Is"
		t.Log("match")
	}
}
`

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"example.com/m/consumer/consumer_test.go": testSrc,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()

	analysistest.Run(t, dir, errprose.Analyzer, "example.com/m/consumer")
}
