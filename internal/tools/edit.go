package tools

import (
	"bytes"
	"encoding/json/jsontext"
	"fmt"
	"strings"
)

const (
	EditName      = "tool_edit"
	maxEditOutput = 4096
)

type span struct {
	lo, hi int
}

func changedOutputSpans(edits []literalEdit) []span {
	spans := make([]span, len(edits))
	old, current := 0, 0
	for i, change := range edits {
		current += change.start - old
		spans[i] = span{current, current + len(change.New)}
		current += len(change.New)
		old = change.end
	}
	return spans
}

type editDiffRegion struct {
	old span
	new span
}

type editStats struct{ added, deleted, changed int }

func (s *editStats) count(ops []diffOp) {
	for len(ops) > 0 {
		if ops[0].kind == ' ' {
			ops = ops[1:]
			continue
		}
		var added, deleted int
		for len(ops) > 0 && ops[0].kind != ' ' {
			if ops[0].kind == '+' {
				added++
			} else {
				deleted++
			}
			ops = ops[1:]
		}
		paired := min(added, deleted)
		s.added += added - paired
		s.deleted += deleted - paired
		s.changed += paired
	}
}

func editOutput(path string, old, out []byte, edits []literalEdit) string {
	const maxRegions = 16
	outputSpans := changedOutputSpans(edits)
	var regions []editDiffRegion
	for i, change := range edits {
		next := editDiffRegion{
			old: contextAround(old, span{change.start, change.end}, 3),
			new: contextAround(out, outputSpans[i], 3),
		}
		if len(regions) > 0 {
			last := &regions[len(regions)-1]
			if next.old.lo <= last.old.hi || next.new.lo <= last.new.hi {
				last.old.hi = max(last.old.hi, next.old.hi)
				last.new.hi = max(last.new.hi, next.new.hi)
				continue
			}
		}
		regions = append(regions, next)
	}
	var (
		candidates []string
		stats      editStats
	)
	for i, region := range regions {
		before, after := old[region.old.lo:region.old.hi], out[region.new.lo:region.new.hi]
		if bytes.Equal(before, after) {
			continue
		}
		ops := diffOps(splitLines(string(before)), splitLines(string(after)))
		stats.count(ops)
		if i >= maxRegions {
			continue
		}
		oldLine := lineNumber(old, region.old.lo) - 1
		newLine := lineNumber(out, region.new.lo) - 1
		if len(before) > maxEditOutput/2 || len(after) > maxEditOutput/2 {
			candidates = append(candidates, fmt.Sprintf("... changed region near old line %d, new line %d omitted (oversized region)\n", oldLine+1, newLine+1))
			continue
		}
		var text strings.Builder
		for _, hunk := range diffHunks(ops, oldLine, newLine) {
			text.WriteString(hunk.text)
		}
		candidates = append(candidates, text.String())
	}
	summary := fmt.Sprintf("applied %d edits", len(edits))
	if stats != (editStats{}) {
		summary += fmt.Sprintf(" · +%d -%d ~%d", stats.added, stats.deleted, stats.changed)
	}
	header := fmt.Sprintf("--- %s\n+++ %s\n", path, path)
	reserved := len(fmt.Sprintf("... %d changed regions omitted from bounded output\n", len(regions)))
	if len(summary)+2+len(header)+reserved > maxEditOutput {
		header = "--- [path omitted]\n+++ [path omitted]\n"
	}
	var report strings.Builder
	report.WriteString(summary + "\n\n" + header)
	omitted := len(regions) - len(candidates)
	for _, candidate := range candidates {
		if report.Len()+len(candidate)+reserved > maxEditOutput {
			omitted++
			continue
		}
		report.WriteString(candidate)
	}
	if omitted > 0 {
		report.WriteString(fmt.Sprintf("... %d changed regions omitted from bounded output\n", omitted))
	}
	return report.String()
}

func contextAround(data []byte, changed span, lines int) span {
	if len(data) == 0 {
		return span{}
	}
	// Include the same unchanged suffix
	// on both sides, even when only one
	// replacement boundary falls immediately
	// after a newline.
	lo := containingLine(data, changed.lo).lo
	hi := containingLine(data, changed.hi).hi
	for i := 0; i < lines && lo > 0; i++ {
		lo = containingLine(data, lo-1).lo
	}
	for i := 0; i < lines && hi < len(data); i++ {
		hi = containingLine(data, hi).hi
	}
	return span{lo, hi}
}

func containingLine(data []byte, at int) span {
	if len(data) == 0 {
		return span{0, 0}
	}
	lo := at
	for lo > 0 && data[lo-1] != '\n' {
		lo--
	}
	hi := at
	for hi < len(data) && data[hi] != '\n' {
		hi++
	}
	if hi < len(data) {
		hi++
	}
	return span{lo, hi}
}

func lineNumber(data []byte, at int) int {
	return bytes.Count(data[:at], []byte{'\n'}) + 1
}

type editFormatter struct{}

func (editFormatter) Summary(input jsontext.Value, output string) string {
	path := pathArg(input)
	first, _, _ := strings.Cut(output, "\n")
	if _, counts, ok := strings.Cut(first, " · "); ok && strings.HasPrefix(first, "applied ") {
		return path + " · " + counts
	}
	return path
}
