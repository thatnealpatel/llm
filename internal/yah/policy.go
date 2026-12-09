package yah

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/yfs"
)

func policyPath(home, project string) (string, yfs.ProjectLocation, error) {
	absolute, err := filepath.Abs(project)
	if err != nil {
		return "", yfs.ProjectLocation{}, err
	}
	cwd, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", yfs.ProjectLocation{}, fmt.Errorf("resolve policy project: %w", err)
	}
	root, err := policyProjectRoot(cwd)
	if err != nil {
		return "", yfs.ProjectLocation{}, err
	}
	return yfs.PolicyPath(home, cwd, root)
}

type standingPolicy struct {
	fragments  []cortex.NamedFragment
	workerHost string
	location   yfs.ProjectLocation
}

func loadStandingPolicy(home, project, appendText string, headless bool) (standingPolicy, error) {
	path, location, err := policyPath(home, project)
	if err != nil {
		return standingPolicy{}, err
	}
	config := filepath.Join(home, ".config", "yah")
	parts := standingPolicy{location: location}
	for _, source := range []struct {
		name string
		path string
	}{
		{"host", filepath.Join(config, "system.md")},
		{"project", path},
	} {
		body, err := os.ReadFile(source.path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return standingPolicy{}, fmt.Errorf("read standing policy %s: %w", source.path, err)
		}
		text, err := cortex.RenderUserSystemFile(source.path, string(body), headless)
		if err != nil {
			return standingPolicy{}, err
		}
		if source.name == "host" {
			parts.workerHost = text
			if !headless {
				parts.workerHost, err = cortex.RenderUserSystemFile(source.path, string(body), true)
				if err != nil {
					return standingPolicy{}, err
				}
			}
		}
		if text != "" {
			parts.fragments = append(parts.fragments, cortex.NamedFragment{Name: source.name, Text: text})
		}
	}
	if appendText != "" {
		parts.fragments = append(parts.fragments, cortex.NamedFragment{Name: "append", Text: appendText})
	}
	return parts, nil
}

func (p standingPolicy) String() string {
	texts := make([]string, 0, len(p.fragments))
	for _, fragment := range p.fragments {
		texts = append(texts, fragment.Text)
	}
	return strings.Join(texts, "\n\n")
}

func (p standingPolicy) tokenBreakdown(parts cortex.Parts, estimate func(string) int) cortex.TokenBreakdown {
	b := parts.TokenEstimates(estimate)
	if parts.SystemRider != "" {
		for _, fragment := range p.fragments {
			b.UserFragments = append(b.UserFragments, cortex.NamedTokenEstimate{
				Name:   fragment.Name,
				Tokens: estimate(fragment.Text),
			})
		}
	}
	return b
}

var errEditUsage = errors.New("usage: yah edit")

// Edit opens the current project's standing policy
// with $EDITOR.
func Edit(ctx context.Context, args []string) error {
	if len(args) != 0 {
		return errEditUsage
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	path, _, err := policyPath(home, cwd)
	if err != nil {
		return err
	}
	return editPolicy(ctx, path, os.Getenv("EDITOR"), (*exec.Cmd).Run)
}

func policyProjectRoot(root string) (string, error) {
	for dir := root; ; dir = filepath.Dir(dir) {
		for _, marker := range []string{".jj", ".git"} {
			if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
				return dir, nil
			} else if !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
		}
		if filepath.Dir(dir) == dir {
			return root, nil
		}
	}
}

func editPolicy(ctx context.Context, path, editor string, run func(*exec.Cmd) error) error {
	body, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read standing policy %s: %w", path, err)
	}
	f, err := os.CreateTemp("", "yah-policy-*.md")
	if err != nil {
		return fmt.Errorf("create policy buffer: %w", err)
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(body); err != nil {
		f.Close()
		return fmt.Errorf("write policy buffer: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close policy buffer: %w", err)
	}
	parts := strings.Fields(editor)
	if len(parts) == 0 {
		parts = []string{"vi"}
	}
	cmd := exec.CommandContext(ctx, parts[0], append(parts[1:], f.Name())...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := run(cmd); err != nil {
		return fmt.Errorf("edit standing policy %s: %w", path, err)
	}
	body, err = os.ReadFile(f.Name())
	if err != nil {
		return fmt.Errorf("read policy buffer: %w", err)
	}
	if err := store.WriteFile(path, body); err != nil {
		return fmt.Errorf("write standing policy %s: %w", path, err)
	}
	return nil
}
