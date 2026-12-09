package cmdtest

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func TestAnalyzer(t *testing.T) {
	dir, cleanup, err := analysistest.WriteFiles(map[string]string{
		"patel.codes/llm/cmd/tool/tool.go": `package tool`,
		"patel.codes/llm/cmd/tool/tool_test.go": `package tool // want "put business logic and its tests in internal packages"
`,
		"patel.codes/llm/cmd/tool/external_test.go": `package tool_test // want "put business logic and its tests in internal packages"
`,
		"patel.codes/llm/cmd/root_test.go": `package cmd // want "put business logic and its tests in internal packages"
`,
		"patel.codes/llm/cmd/rootexternal_test.go": `package cmd_test // want "put business logic and its tests in internal packages"
`,
		"patel.codes/llm/cmd_test/ordinary_test.go": `package cmd_test`,
		"patel.codes/llm/cmd/tool/nested/nested_test.go": `package nested // want "put business logic and its tests in internal packages"
`,
		"patel.codes/llm/cmdlike/tool_test.go":                  `package cmdlike`,
		"patel.codes/llm/internal/cmd/tool_test.go":             `package cmd`,
		"example.org/thirdparty/cmd/tool/tool_test.go":          `package tool`,
		"patel.codes/llm/internal/vet/fixture/cmd/tool_test.go": `package cmd`,
	})
	if err != nil {
		t.Fatalf("WriteFiles: %v", err)
	}
	defer cleanup()
	analysistest.Run(t, dir, Analyzer, "patel.codes/llm/cmd/tool", "patel.codes/llm/cmd", "patel.codes/llm/cmd_test", "patel.codes/llm/cmd/tool/nested", "patel.codes/llm/cmdlike", "patel.codes/llm/internal/cmd", "example.org/thirdparty/cmd/tool", "patel.codes/llm/internal/vet/fixture/cmd")
}
