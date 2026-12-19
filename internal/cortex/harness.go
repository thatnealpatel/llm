package cortex

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/template"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/yfs"
)

var (
	//go:embed templates/initial_context.md
	initialContextRaw  string
	initialContextTmpl = template.Must(template.New("initial_context").Option("missingkey=error").Parse(initialContextRaw))
)

type harnessContextData struct {
	SessionDir     string
	ToolDir        string
	YFSEnrolled    bool
	GerritProject  string
	ProjectDir     string
	InWorkspace    bool
	AgentSubmit    bool
	ShowLeanBuilds bool
}

// HarnessContext renders the agent's initial directories and project guidance.
func HarnessContext(sessionDir, toolDir string, location yfs.ProjectLocation, main bool) (string, error) {
	data := harnessContextData{
		SessionDir:    sessionDir,
		ToolDir:       toolDir,
		YFSEnrolled:   location.Enrolled,
		GerritProject: location.GerritProject,
		ProjectDir:    location.Directory,
		InWorkspace:   location.Workspace,
		AgentSubmit:   main && location.AgentSubmit,
	}
	if main && toolDir != "" {
		info, err := os.Stat(filepath.Join(toolDir, "lean-toolchain"))
		data.ShowLeanBuilds = err == nil && info.Mode().IsRegular()
	}
	var out strings.Builder
	if err := initialContextTmpl.Execute(&out, data); err != nil {
		return "", fmt.Errorf("render harness context: %w", err)
	}
	return llm.YahHarness(out.String()), nil
}
