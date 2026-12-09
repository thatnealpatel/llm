package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
)

const editDescription = `Apply exact literal replacements atomically against a file's current contents.`

var editSchema = Parameters{Properties: map[string]Property{
	"path": {Type: "string", Description: "Path to an existing file"},
	"edits": {
		Type:        "array",
		Description: "Literal replacements resolved atomically against the current file contents",
		MinItems:    new(1),
		Items: &Property{
			Type: "object",
			Properties: map[string]Property{
				"old": {Type: "string", Description: "Exact text to find; must occur exactly once in the file"},
				"new": {Type: "string", Description: "Replacement text; empty string deletes the matched content"},
			},
			Required:             []string{"old", "new"},
			AdditionalProperties: new(false),
		},
	},
}, Required: []string{"path", "edits"}}

func EditTool() *Edit {
	return &Edit{
		definition: &Definition{
			Name:           EditName,
			Description:    editDescription,
			Schema:         editSchema,
			Verb:           "edit",
			Formatter:      editFormatter{},
			SpillThreshold: 0.02,
		},
	}
}

type Edit struct {
	definition *Definition
}

func (e *Edit) Definition() *Definition { return e.definition }

func (e *Edit) Run(ctx context.Context, input jsontext.Value) Result {
	scope, err := scopeFromContext(ctx)
	if err != nil {
		return Result{Error: err}
	}
	return runLiteralEditAt(ctx, scope.root, input)
}

type literalEdit struct {
	Old string `json:"old"`
	New string `json:"new"`

	start, end int
	ordinal    int
}

type literalEditInput struct {
	Path  string        `json:"path"`
	Edits []literalEdit `json:"edits"`
}

func validateLiteralEdits(raw jsontext.Value) (*literalEditInput, error) {
	input, err := Unmarshal[literalEditInput](editSchema, raw)
	if err != nil {
		return nil, &EditError{Code: CodeInvalidArgument, Detail: err.Error()}
	}
	return &input, nil
}

func countOccurrences(data []byte, needle []byte) int {
	count := 0
	start := 0
	for {
		idx := bytes.Index(data[start:], needle)
		if idx < 0 {
			break
		}
		count++
		start += idx + 1
	}
	return count
}

const (
	maxEditCandidates    = 5
	maxCandidateWork     = 1 << 20
	maxCandidatePreview  = 120
	candidatePreviewLead = 40
)

type EditCandidate struct {
	Kind                 string
	Line                 int
	ByteColumn           int
	Matched              int
	Diverged             bool
	DivergenceLine       int
	DivergenceByteColumn int
	Preview              string
}

func literalCandidates(data, needle []byte) []*EditCandidate {
	var candidates []*EditCandidate
	for start := 0; len(candidates) < maxEditCandidates; {
		at := bytes.Index(data[start:], needle)
		if at < 0 {
			break
		}
		at += start
		candidates = append(candidates, editCandidate(data, at, "exact", len(needle)))
		start = at + 1
	}
	return candidates
}

func noMatchCandidates(data, needle []byte) []*EditCandidate {
	var candidates []*EditCandidate
	if whitespaceOnly(needle) {
		for at, b := range data {
			if asciiSpace(b) {
				candidates = append(candidates, editCandidate(data, at, "whitespace", 0))
				break
			}
		}
	} else {
		first := firstNonspace(needle)
		work := maxCandidateWork
		for start := 0; start < len(data) && len(candidates) < maxEditCandidates && work > 0; {
			at := bytes.IndexByte(data[start:], first)
			if at < 0 {
				break
			}
			at += start
			if whitespaceEquivalentAt(data, needle, at, &work) {
				candidates = append(candidates, editCandidate(data, at, "whitespace", 0))
			}
			start = at + 1
		}
	}
	if len(candidates) == maxEditCandidates {
		candidates = candidates[:maxEditCandidates-1]
	}

	bestAt, bestLen, bestDiverged := -1, 0, false
	work := maxCandidateWork
	for start := 0; start < len(data) && work > 0; {
		at := bytes.IndexByte(data[start:], needle[0])
		if at < 0 {
			break
		}
		at += start
		matched, diverged := commonPrefixBounded(data[at:], needle, &work)
		if matched > bestLen {
			bestAt, bestLen, bestDiverged = at, matched, diverged
		}
		start = at + 1
	}
	if bestAt < 0 {
		return candidates
	}
	candidate := editCandidate(data, bestAt, "prefix", bestLen)
	candidate.Diverged = bestDiverged
	return append(candidates, candidate)
}

func whitespaceEquivalentAt(data, needle []byte, at int, work *int) bool {
	i, j := at, 0
	for j < len(needle) && asciiSpace(needle[j]) {
		if !chargeWork(work) {
			return false
		}
		j++
	}
	for j < len(needle) {
		if asciiSpace(needle[j]) {
			for j < len(needle) && asciiSpace(needle[j]) {
				if !chargeWork(work) {
					return false
				}
				j++
			}
			if j == len(needle) {
				return true
			}
			if i == len(data) || !asciiSpace(data[i]) {
				return false
			}
			for i < len(data) && asciiSpace(data[i]) {
				if !chargeWork(work) {
					return false
				}
				i++
			}
			continue
		}
		if !chargeWork(work) {
			return false
		}
		if i == len(data) || data[i] != needle[j] {
			return false
		}
		i++
		j++
	}
	return true
}

func chargeWork(work *int) bool {
	if *work == 0 {
		return false
	}
	*work--
	return true
}

func whitespaceOnly(data []byte) bool {
	if len(data) == 0 {
		return false
	}
	for _, b := range data {
		if !asciiSpace(b) {
			return false
		}
	}
	return true
}

func firstNonspace(data []byte) byte {
	for _, b := range data {
		if !asciiSpace(b) {
			return b
		}
	}
	return 0
}

func asciiSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}

func commonPrefixBounded(a, b []byte, work *int) (int, bool) {
	n := min(len(a), len(b))
	for i := range n {
		if !chargeWork(work) {
			return i, false
		}
		if a[i] != b[i] {
			return i, true
		}
	}
	return n, len(a) < len(b)
}

func editCandidate(data []byte, at int, kind string, matched int) *EditCandidate {
	lineStart := bytes.LastIndexByte(data[:at], '\n') + 1
	lineEnd := bytes.IndexByte(data[at:], '\n')
	if lineEnd < 0 {
		lineEnd = len(data)
	} else {
		lineEnd += at
	}
	previewStart := max(lineStart, at-candidatePreviewLead)
	previewEnd := min(lineEnd, previewStart+maxCandidatePreview)
	divergence := min(at+matched, len(data))
	divergenceLineStart := bytes.LastIndexByte(data[:divergence], '\n') + 1
	return &EditCandidate{
		Kind:                 kind,
		Line:                 lineNumber(data, at),
		ByteColumn:           at - lineStart + 1,
		Matched:              matched,
		DivergenceLine:       lineNumber(data, divergence),
		DivergenceByteColumn: divergence - divergenceLineStart + 1,
		Preview:              strconv.Quote(string(data[previewStart:previewEnd])),
	}
}

func candidateDetail(candidates []*EditCandidate) string {
	var b strings.Builder
	for i, candidate := range candidates {
		if i > 0 {
			b.WriteString("; ")
		}
		fmt.Fprintf(&b, "line %d, byte column %d: %s", candidate.Line, candidate.ByteColumn, candidate.Preview)
	}
	return b.String()
}

func literalReport(path string, input *literalEditInput, success bool, failReason string) *MutationReport {
	r := &MutationReport{
		Format:        "literal",
		EditCount:     len(input.Edits),
		Success:       success,
		FailReason:    failReason,
		CanonicalPath: path,
	}
	for _, le := range input.Edits {
		r.SourceBytes += len(le.Old)
		r.ReplBytes += len(le.New)
	}
	return r
}

func runLiteralEditAt(ctx context.Context, cwd string, m jsontext.Value) Result {
	input, err := validateLiteralEdits(m)
	if err != nil {
		return Result{Error: err}
	}
	if input.Path == "" {
		return Result{Error: &EditError{Code: CodeInvalidArgument, Detail: "path is required"}}
	}
	path, err := resolvePathFrom(cwd, input.Path)
	if err != nil {
		return Result{Error: &EditError{Code: CodeInvalidArgument, Detail: fmt.Sprintf("failed to resolve path: %v", err)}}
	}
	if err := checkPathGuard(path); err != nil {
		return Result{Error: &EditError{Code: CodePathBlocked, Detail: err.Error()}, Mutation: literalReport(path, input, false, string(CodePathBlocked))}
	}
	path = canonicalPath(path)
	if err := checkPathGuard(path); err != nil {
		return Result{Error: &EditError{Code: CodePathBlocked, Detail: err.Error()}, Mutation: literalReport(path, input, false, string(CodePathBlocked))}
	}

	unlock, err := harnessPathLocks.lock(ctx, path)
	if err != nil {
		return Result{Error: fmt.Errorf("lock edit path: %w", err)}
	}
	defer unlock()

	fail := func(code EditErrorCode) *MutationReport {
		return literalReport(path, input, false, string(code))
	}
	current, err := readFile(path)
	if errors.Is(err, errFileNotExist) {
		return Result{Error: &EditError{Code: CodeFileNotFound, Detail: fmt.Sprintf("file %q does not exist", path)}, Mutation: fail(CodeFileNotFound)}
	}
	if err != nil {
		return Result{Error: &EditError{Code: CodeReadFailed, Detail: fmt.Sprintf("failed to read file %q: %v", path, err)}, Mutation: fail(CodeReadFailed)}
	}

	edits := input.Edits
	for i := range edits {
		le := &edits[i]
		if le.Old == "" {
			return Result{Error: &EditError{Code: CodeInvalidArgument, Detail: fmt.Sprintf("edits[%d]: old must not be empty", i)}, Mutation: fail(CodeInvalidArgument)}
		}
		if le.Old == le.New {
			return Result{Error: &EditError{Code: CodeNoChange, Detail: fmt.Sprintf("edits[%d]: old and new are identical", i)}, Mutation: fail(CodeNoChange)}
		}
		needle := []byte(le.Old)
		count := countOccurrences(current, needle)
		if count == 0 {
			candidates := noMatchCandidates(current, needle)
			var detail strings.Builder
			detail.WriteString(fmt.Sprintf("edits[%d]: old text not found in file", i))
			var whitespaceCandidates []*EditCandidate
			for _, candidate := range candidates {
				switch candidate.Kind {
				case "whitespace":
					whitespaceCandidates = append(whitespaceCandidates, candidate)
				case "prefix":
					if candidate.Diverged {
						detail.WriteString(fmt.Sprintf("; nearest candidate matches the first %d bytes at %s and diverges at line %d, byte column %d", candidate.Matched, candidateDetail([]*EditCandidate{candidate}), candidate.DivergenceLine, candidate.DivergenceByteColumn))
					} else {
						detail.WriteString(fmt.Sprintf("; candidate at %s matches at least %d bytes before the diagnostic work limit", candidateDetail([]*EditCandidate{candidate}), candidate.Matched))
					}
				}
			}
			if len(whitespaceCandidates) > 0 {
				detail.WriteString("; matches with whitespace differences at " + candidateDetail(whitespaceCandidates))
			}
			return Result{Error: &EditError{Code: CodeNoMatch, Detail: detail.String()}, Mutation: fail(CodeNoMatch)}
		}
		if count > 1 {
			candidates := literalCandidates(current, needle)
			detail := fmt.Sprintf("edits[%d]: old text matches %d locations; include more context to disambiguate: %s", i, count, candidateDetail(candidates))
			return Result{Error: &EditError{Code: CodeAmbiguous, Detail: detail}, Mutation: fail(CodeAmbiguous)}
		}
		le.start = bytes.Index(current, needle)
		le.end = le.start + len(needle)
		le.ordinal = i
	}

	slices.SortStableFunc(edits, func(a, b literalEdit) int {
		return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(a.end, b.end))
	})
	for i := 1; i < len(edits); i++ {
		prev, next := edits[i-1], edits[i]
		if next.start < prev.end {
			return Result{Error: &EditError{Code: CodeOverlap, Detail: fmt.Sprintf("edits[%d] and edits[%d] select overlapping spans", prev.ordinal, next.ordinal)}, Mutation: fail(CodeOverlap)}
		}
	}

	out := make([]byte, 0, len(current))
	offset := 0
	for _, change := range edits {
		out = append(out, current[offset:change.start]...)
		out = append(out, change.New...)
		offset = change.end
	}
	out = append(out, current[offset:]...)
	if err := os.WriteFile(path, out, 0o600); err != nil {
		return Result{Error: &EditError{Code: CodeWriteFailed, Detail: fmt.Sprintf("failed to write file %q: %v", path, err)}, Mutation: fail(CodeWriteFailed)}
	}

	summary := fmt.Sprintf("applied %d edits\nchanged %d regions", len(edits), len(edits))
	diff := boundedEditDiff(path, current, out, edits, max(0, maxEditOutput-len(summary)-2))
	if diff != "" {
		summary += "\n\n" + diff
	}
	return Result{Output: boundEditOutput(summary), Mutation: literalReport(path, input, true, "")}
}

type EditError struct {
	Code   EditErrorCode
	Detail string
}

func (e *EditError) Error() string {
	var b strings.Builder
	b.WriteString(string(e.Code))
	if e.Detail != "" {
		b.WriteString(": ")
		b.WriteString(e.Detail)
	}
	return b.String()
}

func (e *EditError) Is(target error) bool {
	switch target := target.(type) {
	case EditErrorCode:
		return target == e.Code
	default:
		return false
	}
}

func (c EditErrorCode) Error() string {
	return string(c)
}

type EditErrorCode string

const (
	CodeInvalidArgument EditErrorCode = "INVALID_ARGUMENT"
	CodePathBlocked     EditErrorCode = "PATH_BLOCKED"
	CodeFileNotFound    EditErrorCode = "FILE_NOT_FOUND"
	CodeNoChange        EditErrorCode = "NO_CHANGE"
	CodeNoMatch         EditErrorCode = "NO_MATCH"
	CodeAmbiguous       EditErrorCode = "AMBIGUOUS"
	CodeOverlap         EditErrorCode = "OVERLAP"
	CodeReadFailed      EditErrorCode = "READ_FAILED"
	CodeWriteFailed     EditErrorCode = "WRITE_FAILED"
)
