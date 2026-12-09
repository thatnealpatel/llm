package cortex

import (
	_ "embed"
	"fmt"
	"strings"
	"text/template"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/yfs"
)

var (
	//go:embed templates/initial_context.md
	initialContextRaw  string
	initialContextTmpl = template.Must(template.New("initial_context").Option("missingkey=error").Funcs(template.FuncMap{
		"shellQuote": func(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" },
	}).Parse(initialContextRaw))
)

type harnessContextData struct {
	Directory string
	ToolRoot  string
	Location  yfs.ProjectLocation
}

// HarnessContext renders the session and tool directories and local YFS
// guidance.
func HarnessContext(directory, toolRoot string, location yfs.ProjectLocation) (string, error) {
	data := harnessContextData{
		Directory: directory,
		ToolRoot:  toolRoot,
		Location:  location,
	}
	var out strings.Builder
	if err := initialContextTmpl.Execute(&out, data); err != nil {
		return "", fmt.Errorf("render harness context: %w", err)
	}
	return llm.YahHarness(out.String()), nil
}
