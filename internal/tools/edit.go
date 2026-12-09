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

func boundEditOutput(output string) string {
	if len(output) <= maxEditOutput {
		return output
	}
	return boundedMarker(maxEditOutput, output)
}

func boundedMarker(maxBytes int, marker string) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(marker) <= maxBytes {
		return marker
	}
	return marker[:maxBytes]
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

func boundedEditDiff(path string, old, out []byte, edits []literalEdit, maxBytes int) string {
	const maxRegions = 16
	if maxBytes <= 0 {
		return ""
	}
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
	header := fmt.Sprintf("--- %s\n+++ %s\n", path, path)
	if len(header) > maxBytes {
		header = "--- [path omitted]\n+++ [path omitted]\n"
	}
	if len(header) > maxBytes {
		return boundedMarker(maxBytes, "... diff omitted\n")
	}
	var candidates []string
	for _, region := range regions[:min(len(regions), maxRegions)] {
		oldLine := bytes.Count(old[:region.old.lo], []byte{10})
		newLine := bytes.Count(out[:region.new.lo], []byte{10})
		regionLimit := min(maxBytes/2, 2048)
		if region.old.hi-region.old.lo > regionLimit || region.new.hi-region.new.lo > regionLimit {
			candidates = append(candidates, fmt.Sprintf("... changed region near old line %d, new line %d omitted (oversized source line)\n", oldLine+1, newLine+1))
			continue
		}
		_, text := unifiedDiffRegion(path, string(old[region.old.lo:region.old.hi]), string(out[region.new.lo:region.new.hi]), oldLine, newLine)
		if text != "" {
			candidates = append(candidates, text)
		}
	}
	var report strings.Builder
	report.WriteString(header)
	omitted := len(regions) - len(candidates)
	reserved := len(fmt.Sprintf("... %d changed regions omitted from bounded output\n", len(regions)))
	for _, candidate := range candidates {
		if report.Len()+len(candidate)+reserved > maxBytes {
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
	lo := containingLine(data, min(changed.lo, len(data))).lo
	hiAt := changed.hi
	if hiAt > 0 && data[hiAt-1] == '\n' {
		hiAt--
	}
	hi := containingLine(data, min(hiAt, len(data))).hi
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
	if at == len(data) {
		at--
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
	if output == "" {
		return pathArg(input)
	}
	var added, deleted int
	for line := range strings.SplitSeq(output, "\n") {
		switch {
		case strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++"):
			added++
		case strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---"):
			deleted++
		}
	}
	if added == 0 && deleted == 0 {
		return pathArg(input)
	}
	changed := min(added, deleted)
	return fmt.Sprintf("%s · +%d -%d ~%d", pathArg(input), added-changed, deleted-changed, changed)
}
