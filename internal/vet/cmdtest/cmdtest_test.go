package cmdtest

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"patel.codes/yah/cmd/tool/tool.go": `package tool`,
		"patel.codes/yah/cmd/tool/tool_test.go": `package tool // want "put business logic and its tests in internal packages"
`,
		"patel.codes/yah/cmd/tool/external_test.go": `package tool_test // want "put business logic and its tests in internal packages"
`,
		"patel.codes/yah/cmd/root_test.go": `package cmd // want "put business logic and its tests in internal packages"
`,
		"patel.codes/yah/cmd/rootexternal_test.go": `package cmd_test // want "put business logic and its tests in internal packages"
`,
		"patel.codes/yah/cmd_test/ordinary_test.go": `package cmd_test`,
		"patel.codes/yah/cmd/tool/nested/nested_test.go": `package nested // want "put business logic and its tests in internal packages"
`,
		"patel.codes/yah/cmdlike/tool_test.go":                  `package cmdlike`,
		"patel.codes/yah/internal/cmd/tool_test.go":             `package cmd`,
		"example.org/thirdparty/cmd/tool/tool_test.go":          `package tool`,
		"patel.codes/yah/internal/vet/fixture/cmd/tool_test.go": `package cmd`,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "patel.codes/yah/cmd/tool", "patel.codes/yah/cmd", "patel.codes/yah/cmd_test", "patel.codes/yah/cmd/tool/nested", "patel.codes/yah/cmdlike", "patel.codes/yah/internal/cmd", "example.org/thirdparty/cmd/tool", "patel.codes/yah/internal/vet/fixture/cmd")
}
