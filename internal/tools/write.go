package tools

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

const (
	WriteName        = "tool_write"
	writeDescription = `Write a new file or replace a complete file.`
)

var writeSchema = Parameters{Properties: map[string]Property{
	"path":    {Type: "string", Description: "Path to the file to write"},
	"content": {Type: "string", Description: "Complete file contents"},
}, Required: []string{"path", "content"}}

func WriteTool() *Write {
	return &Write{
		definition: &Definition{
			Name:           WriteName,
			Description:    writeDescription,
			Schema:         writeSchema,
			Verb:           "write",
			Formatter:      writeFormatter{},
			SpillThreshold: 0.02,
		},
	}
}

type Write struct {
	definition *Definition
}

func (w *Write) Definition() *Definition {
	return w.definition
}

func (w *Write) Run(ctx context.Context, input jsontext.Value) Result {
	scope, err := scopeFromContext(ctx)
	if err != nil {
		return Result{Error: err}
	}
	return runWriteAt(ctx, scope.root, input)
}

type writeInput struct {
	Path    string `json:"path"`
	Content string `json:"content"`
}

func runWriteAt(ctx context.Context, cwd string, m jsontext.Value) Result {
	input, err := Unmarshal[writeInput](writeSchema, m)
	if err != nil {
		return Result{Error: fmt.Errorf("invalid write input: %w", err)}
	}
	if input.Path == "" {
		return Result{Error: errors.New("path is required")}
	}
	path, err := resolvePathFrom(cwd, input.Path)
	if err != nil {
		return Result{Error: fmt.Errorf("failed to resolve path: %w", err)}
	}
	if err := checkPathGuard(path); err != nil {
		return Result{Error: err}
	}
	path = canonicalPath(path)
	if err := checkPathGuard(path); err != nil {
		return Result{Error: err}
	}
	unlock, err := harnessPathLocks.lock(ctx, path)
	if err != nil {
		return Result{Error: fmt.Errorf("lock write path: %w", err)}
	}
	defer unlock()
	verb := "wrote"
	if _, err := readFile(path); errors.Is(err, errFileNotExist) {
		verb = "created"
	} else if err != nil {
		return Result{Error: fmt.Errorf("failed to read existing file %q for write guard: %w", path, err)}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return Result{Error: fmt.Errorf("failed to create directory %q: %w", filepath.Dir(path), err)}
	}
	if err := os.WriteFile(path, []byte(input.Content), 0o600); err != nil {
		return Result{Error: fmt.Errorf("failed to write file %q: %w", path, err)}
	}
	return Result{Output: fmt.Sprintf("%s %d bytes to %s", verb, len(input.Content), path)}
}
