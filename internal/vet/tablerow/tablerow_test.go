package tablerow

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"fixture/rows_test.go":    rows,
		"fixture/escapes_test.go": escapes,
		"fixture/values_test.go":  values,
		"fixture/bytes_test.go":   byteSlices,
		"fixture/other.go":        other,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "fixture")
}

const rows = `package fixture

import "testing"

func TestSlice(t *testing.T) {
	const two = 2
	table := []struct {
		name string
		count int
		extra string // want "table field extra is never read"
		ptr *int
	}{
		{name: "One", count: two},
		{ptr: nil, extra: "", count: 1 + 1, name: "Two"}, // want "duplicate table row.*first at line 13"
		{"Three", 3, "different", nil},
	}
	for _, tc := range (table) {
		t.Run((tc).name, func(t *testing.T) {
			_ = tc.count
			_ = tc.ptr
			tc := struct{ extra string }{"shadowed"}
			_ = tc.extra
		})
	}
}

func TestArray(t *testing.T) {
	type row struct {
		name string
		input bool
		unused int // want "table field unused is never read"
	}
	var table = [...]row{
		{"One", true, 123},
		{"Two", true, 123}, // want "duplicate table row"
	}
	for _, tc := range table {
		t.Run(tc.name, func(t *testing.T) { _ = tc.input })
	}
}

func TestMap(t *testing.T) {
	for _, tc := range map[int]struct {
		name string
		unused int // want "table field unused is never read"
	}{
		1: {name: "One"},
		2: {name: "Two"},
	} {
		t.Run(tc.name, func(t *testing.T) {})
	}
}
`

const escapes = `package fixture

import "testing"

func consume(any) {}

func TestWholeRow(t *testing.T) {
	for _, tc := range []struct{ name string; input int }{
		{"One", 42},
		{"Two", 42},
	} {
		t.Run(tc.name, func(t *testing.T) { consume(tc) })
	}
}

func TestRowComparison(t *testing.T) {
	for _, tc := range []struct{ name string; input int }{
		{"One", 42},
		{"Two", 42},
	} {
		t.Run(tc.name, func(t *testing.T) {
			consume(tc == struct{ name string; input int }{"One", 42})
		})
	}
}

func TestRowAddress(t *testing.T) {
	for _, tc := range []struct{ name string; input int }{
		{"One", 42},
		{"Two", 42},
	} {
		t.Run(tc.name, func(t *testing.T) { consume(&tc) })
	}
}

func TestTableAlias(t *testing.T) {
	table := []struct{ name string; input int }{
		{"One", 42},
		{"Two", 42},
	}
	alias := table
	consume(alias[0].input)
	alias[1].input = 17
	for _, tc := range table {
		t.Run(tc.name, func(t *testing.T) {})
	}
}

type sharedRow struct{ name string; input int }

func (r *sharedRow) observe() { consume(r) }

func TestImplicitReceiver(t *testing.T) {
	for _, tc := range []sharedRow{
		{"One", 42},
		{"Two", 42},
	} {
		t.Run(tc.name, func(t *testing.T) { consume(tc.observe) })
	}
}

type sharedTable []struct{ name string; input int }

func TestSharedType(t *testing.T) {
	var table sharedTable = []struct{ name string; input int }{{"One", 42}}
	for _, tc := range table {
		t.Run(tc.name, func(t *testing.T) {})
	}
}

func TestTagged(t *testing.T) {
	for _, tc := range []struct {
		name string
		input int ` + "`json:\"input\"`" + `
	}{{"One", 42}} {
		t.Run(tc.name, func(t *testing.T) {})
	}
}

type runner struct{}

func (runner) Run(string, func(*testing.T)) {}

func TestUnrelatedRun(t *testing.T) {
	r := runner{}
	for _, tc := range []struct{ name string; input int }{
		{"One", 42},
		{"Two", 42},
	} {
		r.Run(tc.name, func(t *testing.T) {})
	}
}
`

const values = `package fixture

import "testing"

func TestRuntimeValues(t *testing.T) {
	current := 0
	next := func() int { current++; return current }
	for _, tc := range []struct{ name string; input int }{
		{"One", next()},
		{"Two", next()},
		{"Three", current},
		{"Four", current},
	} {
		t.Run(tc.name, func(t *testing.T) { consume(tc.input) })
	}
}

func TestRuntimeNames(t *testing.T) {
	calls := 0
	name := func() string { calls++; return "case" }
	for _, tc := range []struct{ name string; input int }{
		{name(), 42},
		{name(), 42},
	} {
		t.Run(tc.name, func(t *testing.T) { consume(tc.input) })
	}
}

func TestNameIsData(t *testing.T) {
	for _, tc := range []struct{ name string; input int }{
		{"One", 42},
		{"Two", 42},
	} {
		t.Run(tc.name, func(t *testing.T) { consume(tc.input); consume(tc.name) })
	}
}

func TestIndexIsData(t *testing.T) {
	for i, tc := range []struct{ name string; input int }{
		{"One", 42},
		{"Two", 42},
	} {
		t.Run(tc.name, func(t *testing.T) { consume(tc.input == i) })
	}
}

func TestInterfaceTypes(t *testing.T) {
	for _, tc := range []struct{ name string; input any }{
		{"One", int(1)},
		{"Two", uint(1)},
	} {
		t.Run(tc.name, func(t *testing.T) { consume(tc.input) })
	}
}
`

const byteSlices = `package fixture

import (
	"encoding/json/jsontext"
	"testing"
)

// The CompletedInherit row was removed in CL 1528.
func TestSubagentFormatter(t *testing.T) {
	tests := []struct {
		name      string
		input     jsontext.Value
		output    string
		want      string
		recursive *bool
	}{
		{name: "Completed", input: jsontext.Value(` + "`{\"slug\":\"reviewer\",\"message\":\"secret prompt\"}`" + `), output: "first\nsecond\n", want: "reviewer · intent: 0 tokens · prompt: 2 tokens"},
		{name: "CompletedInherit", input: jsontext.Value(` + "`{\"slug\":\"reviewer\",\"message\":\"secret prompt\"}`" + `), output: "first\nsecond\n", want: "reviewer · intent: 0 tokens · prompt: 2 tokens"}, // want "duplicate table row"
		{name: "CompletedResumed", input: jsontext.Value(` + "`{\"slug\":\"reviewer\",\"message\":\"secret prompt\",\"resume\":true}`" + `), output: "first\nsecond\n", want: "reviewer · resumed · prompt: 2 tokens"},
		{name: "ClaudeDefault", input: jsontext.Value(` + "`{\"slug\":\"reviewer\",\"message\":\"secret prompt\"}`" + `), want: "reviewer · intent: 0 tokens · prompt: 2 tokens"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			consume(tt.input)
			consume(tt.output)
			consume(tt.want)
			consume(tt.recursive)
		})
	}
}

func TestNilAndEmptyBytes(t *testing.T) {
	const empty = ""
	for _, tc := range []struct{ name string; input []byte }{
		{name: "Omitted"},
		{name: "Nil", input: nil}, // want "duplicate table row"
		{name: "Empty", input: []byte("")},
		{name: "NamedEmpty", input: jsontext.Value(empty)}, // want "duplicate table row"
	} {
		t.Run(tc.name, func(t *testing.T) { consume(tc.input) })
	}
}

func TestUnknownBytes(t *testing.T) {
	input := "value"
	convert := func(s string) []byte { return []byte(s) }
	for _, tc := range []struct{ name string; input []byte }{
		{"One", []byte(input)},
		{"Two", []byte(input)},
		{"Three", convert("value")},
		{"Four", convert("value")},
	} {
		t.Run(tc.name, func(t *testing.T) { consume(tc.input) })
	}
}

func TestBoxedBytes(t *testing.T) {
	for _, tc := range []struct{ name string; input any }{
		{"One", []byte("value")},
		{"Two", []byte("value")},
	} {
		t.Run(tc.name, func(t *testing.T) { consume(tc.input) })
	}
}
`

const other = `package fixture

import "testing"

func helper(t *testing.T) {
	for _, tc := range []struct{ name string; input int }{
		{"One", 42},
		{"Two", 42},
	} {
		t.Run(tc.name, func(t *testing.T) {})
	}
}
`
