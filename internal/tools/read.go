package tools

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

var (
	errFileNotExist       = errors.New("file does not exist")
	errReadLineOutOfRange = errors.New("read line out of range")
	errReadLineInvalid    = errors.New("invalid read line")
	errReadPathEmpty      = errors.New("read path cannot be empty")
	errReadDInvalid       = errors.New("invalid read d")
	errReadLineRequiresD  = errors.New("read line requires d")
	errReadDRequiresLine  = errors.New("read d requires line")
	errSymlinkCycle       = errors.New("symlink cycle")
	ErrReadOutputTooLarge = errors.New("tool_read output is too large; retry by breaking the read into smaller portions using line and d")
)

const (
	ReadName        = "tool_read"
	readDescription = `Read file contents by path.`
)

var readSchema = Parameters{Properties: map[string]Property{
	"path": {Type: "string", Description: "Path to the file to read; relative paths resolve against the working directory"},
	"line": {
		Type: "integer", Nullable: true,
		Description: "Positive 1-based first line. Use with d; otherwise null",
	},
	"d": {
		Type: "integer", Nullable: true,
		Description: "Non-negative number of lines to return from line; clamps at EOF. Use with line; otherwise null",
	},
}, Required: []string{"path"}}

func ReadTool() *Read {
	return &Read{
		definition: &Definition{
			Name:           ReadName,
			Description:    readDescription,
			Schema:         readSchema,
			Verb:           "read",
			Formatter:      readFormatter{},
			SpillThreshold: 0.07,
		},
	}
}

type Read struct {
	definition *Definition
}

func (r *Read) Definition() *Definition {
	return r.definition
}

func (r *Read) Run(ctx context.Context, input jsontext.Value) Result {
	scope, err := scopeFromContext(ctx)
	if err != nil {
		return Result{Error: err}
	}
	return runReadAt(ctx, scope.root, input, nil)
}

// RunWithOutputLimit rejects oversized output.
func (r *Read) RunWithOutputLimit(ctx context.Context, input jsontext.Value, maxBytes, maxTokens int, estimateTokens func(string) int) Result {
	scope, err := scopeFromContext(ctx)
	if err != nil {
		return Result{Error: err}
	}
	limit := &readOutputLimit{
		bytes:          maxBytes,
		tokens:         maxTokens,
		estimateTokens: estimateTokens,
	}
	return runReadAt(ctx, scope.root, input, limit)
}

type readInput struct {
	Path string `json:"path"`
	Line *int   `json:"line,omitzero"`
	D    *int   `json:"d,omitzero"`
}

type readOutputLimit struct {
	bytes          int
	tokens         int
	estimateTokens func(string) int
}

func runReadAt(ctx context.Context, cwd string, input jsontext.Value, limit *readOutputLimit) Result {
	in, err := Unmarshal[readInput](readSchema, input)
	if err != nil {
		return Result{Error: fmt.Errorf("invalid read input: %w", err)}
	}
	if in.Path == "" {
		return Result{Error: errReadPathEmpty}
	}
	if in.D != nil && in.Line == nil {
		return Result{Error: errReadDRequiresLine}
	}
	if in.Line != nil && in.D == nil {
		return Result{Error: errReadLineRequiresD}
	}
	path, err := resolvePathFrom(cwd, in.Path)
	if err != nil {
		return Result{Error: fmt.Errorf("failed to resolve path: %w", err)}
	}
	path = canonicalPath(path)
	unlock, err := harnessPathLocks.lock(ctx, path)
	if err != nil {
		return Result{Error: fmt.Errorf("lock read path: %w", err)}
	}
	defer unlock()
	data, err := readFile(path)
	if errors.Is(err, errFileNotExist) {
		return Result{Error: fmt.Errorf("%w: %q", errFileNotExist, path)}
	}
	if err != nil {
		return Result{Error: fmt.Errorf("failed to read file %q: %w", path, err)}
	}
	data, err = readSelection(data, in)
	if err != nil {
		return Result{Error: err}
	}
	output := string(data)
	if limit != nil && (len(output) > limit.bytes ||
		limit.estimateTokens(output) > limit.tokens) {
		return Result{Error: ErrReadOutputTooLarge}
	}
	return Result{Output: output}
}

func readSelection(data []byte, in readInput) ([]byte, error) {
	if in.Line == nil {
		return data, nil
	}
	line, d := *in.Line, *in.D
	if line < 1 {
		return nil, fmt.Errorf("%w: must be positive, got %d", errReadLineInvalid, line)
	}
	if d < 0 {
		return nil, fmt.Errorf("%w: must be non-negative, got %d", errReadDInvalid, d)
	}
	for range line - 1 {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			return nil, errReadLineOutOfRange
		}
		data = data[i+1:]
	}
	if len(data) == 0 {
		return nil, errReadLineOutOfRange
	}
	end := 0
	for range d {
		i := bytes.IndexByte(data[end:], '\n')
		if i < 0 {
			return data, nil
		}
		end += i + 1
	}
	return data[:end], nil
}

func readFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, syscall.ELOOP) {
		return nil, fmt.Errorf("%w: %w", errSymlinkCycle, err)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %w", errFileNotExist, err)
	}
	return data, err
}

type pathLockSet struct {
	mu    sync.Mutex
	locks map[string]*pathLock
}

type pathLock struct {
	token chan struct{}
	refs  int
}

type pathLockLease struct {
	set   *pathLockSet
	path  string
	entry *pathLock
}

var harnessPathLocks = &pathLockSet{locks: make(map[string]*pathLock)}

func (p *pathLockSet) lock(ctx context.Context, path string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	entry := p.locks[path]
	if entry == nil {
		entry = &pathLock{token: make(chan struct{}, 1)}
		entry.token <- struct{}{}
		p.locks[path] = entry
	}
	entry.refs++
	p.mu.Unlock()

	select {
	case <-ctx.Done():
		p.release(path, entry)
		return nil, ctx.Err()
	case <-entry.token:
	}
	if err := ctx.Err(); err != nil {
		entry.token <- struct{}{}
		p.release(path, entry)
		return nil, err
	}
	lease := &pathLockLease{
		set:   p,
		path:  path,
		entry: entry,
	}
	return lease.unlock, nil
}

func (l *pathLockLease) unlock() {
	l.entry.token <- struct{}{}
	l.set.release(l.path, l.entry)
}

func (p *pathLockSet) release(path string, entry *pathLock) {
	p.mu.Lock()
	defer p.mu.Unlock()
	entry.refs--
	if entry.refs == 0 && p.locks[path] == entry {
		delete(p.locks, path)
	}
}

func FileTools() []Tool {
	return []Tool{ReadTool(), EditTool(), WriteTool()}
}

func canonicalPath(path string) string {
	return resolvePathLinks(filepath.Clean(path), make(map[string]struct{}))
}

func resolvePathLinks(path string, seen map[string]struct{}) string {
	volume := filepath.VolumeName(path)
	root := volume + string(filepath.Separator)
	parts := strings.FieldsFunc(path[len(volume):], func(r rune) bool { return r == filepath.Separator })
	current := root
	for i, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		if _, ok := seen[current]; ok {
			return path
		}
		seen[current] = struct{}{}
		target, err := os.Readlink(current)
		if err != nil {
			return path
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(current), target)
		}
		return resolvePathLinks(filepath.Join(target, filepath.Join(parts[i+1:]...)), seen)
	}
	return current
}
