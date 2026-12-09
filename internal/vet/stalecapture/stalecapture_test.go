package stalecapture

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

const flagValueRecvClosureAssign = `package flag

type Model struct {
	Count int
}

func (m Model) Update() {
	fn := func() {
		m.Count = 1 // want "assignment to value-receiver field inside closure captures a stale copy"
	}
	_ = fn
}
`

const flagDeepSelector = `package deep

type Inner struct {
	X int
}

type Model struct {
	A Inner
}

func (m Model) Update() {
	fn := func() {
		m.A.X = 42 // want "assignment to value-receiver field inside closure captures a stale copy"
	}
	_ = fn
}
`

const cleanPointerRecv = `package ptr

type Model struct {
	Count int
}

func (m *Model) Update() {
	fn := func() {
		m.Count = 1
	}
	_ = fn
}
`

const cleanOutsideClosure = `package outside

type Model struct {
	Count int
}

func (m Model) Update() {
	m.Count = 1
}
`

const cleanReadOnly = `package readonly

type Model struct {
	Count int
}

func (m Model) Render() string {
	fn := func() int {
		return m.Count
	}
	_ = fn
	return ""
}
`

const cleanShadowed = `package shadow

type Model struct {
	Count int
}

func (m Model) Update() {
	fn := func() {
		m := struct{ Count int }{}
		m.Count = 1
	}
	_ = fn
}
`

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"example.com/m/flag/flag.go":         flagValueRecvClosureAssign,
		"example.com/m/deep/deep.go":         flagDeepSelector,
		"example.com/m/ptr/ptr.go":           cleanPointerRecv,
		"example.com/m/outside/outside.go":   cleanOutsideClosure,
		"example.com/m/readonly/readonly.go": cleanReadOnly,
		"example.com/m/shadow/shadow.go":     cleanShadowed,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()

	analysistest.Run(t, dir, Analyzer,
		"example.com/m/flag",
		"example.com/m/deep",
		"example.com/m/ptr",
		"example.com/m/outside",
		"example.com/m/readonly",
		"example.com/m/shadow",
	)
}
