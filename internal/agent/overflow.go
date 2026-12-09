package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/tools"
)

func writeOverflow(sessionID, tool, output string) (path string, err error) {
	safe := sanitizeTool(tool)

	dir := filepath.Join(security.SpillRoot, sessionID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("spill: mkdir %q: %w", dir, err)
	}
	name := fmt.Sprintf("%s-%s.txt", safe, security.NewLowEntropyID())
	path = filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(output), 0o600); err != nil {
		return "", fmt.Errorf("spill: write %q: %w", path, err)
	}
	return path, nil
}

// sanitizeTool strips an untrusted tool
// name into a safe filename.
func sanitizeTool(name string) string {
	name = filepath.Base(name)
	name = strings.TrimPrefix(name, tools.NamePrefix)
	clean := make([]byte, 0, len(name))
	for i := range len(name) {
		c := name[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' {
			clean = append(clean, c)
		}
	}
	if len(clean) == 0 {
		return "unknown"
	}
	return string(clean)
}
