package argfunc

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

const threeFuncParams = `package three

func Register(a func(), b func(int), c func() error) {} // want "Register has 3 function-typed parameters"
`

const twoFuncParams = `package two

func Setup(a func(), b func(int)) {}
`

const mixedNamedAndLiteral = `package mixed

type Handler func(string)

func Wire(a Handler, b func(), c func(int) error) {} // want "Wire has 3 function-typed parameters"
`

const variadicFuncParam = `package variadic

func Hooks(a func(), b func(), opts ...func()) {} // want "Hooks has 3 function-typed parameters"
`

const methodThreeFuncParams = `package method

type Server struct{}

func (s *Server) On(a func(), b func(int), c func() error) {} // want "On has 3 function-typed parameters"
`

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"example.com/m/three/three.go":       threeFuncParams,
		"example.com/m/two/two.go":           twoFuncParams,
		"example.com/m/mixed/mixed.go":       mixedNamedAndLiteral,
		"example.com/m/variadic/variadic.go": variadicFuncParam,
		"example.com/m/method/method.go":     methodThreeFuncParams,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()

	analysistest.Run(t, dir, Analyzer,
		"example.com/m/three",
		"example.com/m/two",
		"example.com/m/mixed",
		"example.com/m/variadic",
		"example.com/m/method",
	)
}
