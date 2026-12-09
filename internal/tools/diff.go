package tools

import (
	"fmt"
	"strings"
)

type diffHunk struct {
	text               string
	oldStart, oldCount int
	newStart, newCount int
}

type diffLine struct {
	text       string
	terminated bool
}

type diffOp struct {
	kind byte
	line diffLine
}

func unifiedDiffHunks(original, patched string) []diffHunk {
	if original == patched {
		return nil
	}
	return diffHunks(splitLines(original), splitLines(patched))
}

func unifiedDiffRegion(_ string, original, patched string, oldOffset, newOffset int) ([]diffHunk, string) {
	hunks := unifiedDiffHunks(original, patched)
	if len(hunks) == 0 {
		return nil, ""
	}
	var out strings.Builder
	for i := range hunks {
		hunks[i].oldStart += oldOffset
		hunks[i].newStart += newOffset
		hunks[i].text = hunkText(hunks[i])
		out.WriteString(hunks[i].text)
	}
	return hunks, out.String()
}

func splitLines(s string) []diffLine {
	if s == "" {
		return nil
	}
	parts := strings.SplitAfter(s, "\n")
	lines := make([]diffLine, 0, len(parts))
	for _, part := range parts {
		if part == "" {
			continue
		}
		terminated := strings.HasSuffix(part, "\n")
		lines = append(lines, diffLine{text: strings.TrimSuffix(part, "\n"), terminated: terminated})
	}
	return lines
}

func diffHunks(a, b []diffLine) []diffHunk {
	const context = 3
	n, m := len(a), len(b)
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else if lcs[i+1][j] >= lcs[i][j+1] {
				lcs[i][j] = lcs[i+1][j]
			} else {
				lcs[i][j] = lcs[i][j+1]
			}
		}
	}

	ops := make([]diffOp, 0, n+m)
	i, j := 0, 0
	for i < n && j < m {
		if a[i] == b[j] {
			ops = append(ops, diffOp{' ', a[i]})
			i++
			j++
		} else if lcs[i+1][j] >= lcs[i][j+1] {
			ops = append(ops, diffOp{'-', a[i]})
			i++
		} else {
			ops = append(ops, diffOp{'+', b[j]})
			j++
		}
	}
	for ; i < n; i++ {
		ops = append(ops, diffOp{'-', a[i]})
	}
	for ; j < m; j++ {
		ops = append(ops, diffOp{'+', b[j]})
	}

	near := make([]bool, len(ops))
	for k, op := range ops {
		if op.kind == ' ' {
			continue
		}
		for x := max(k-context, 0); x <= min(k+context, len(ops)-1); x++ {
			near[x] = true
		}
	}

	var (
		hunks                                          []diffHunk
		group                                          []diffOp
		oldLine, newLine, oldStart, newStart, trailing int
	)
	inHunk := false
	flush := func() {
		if !inHunk {
			return
		}
		for trailing > context && len(group) > 0 && group[len(group)-1].kind == ' ' {
			group = group[:len(group)-1]
			trailing--
		}
		oldCount, newCount := 0, 0
		for _, op := range group {
			if op.kind != '+' {
				oldCount++
			}
			if op.kind != '-' {
				newCount++
			}
		}
		hunk := diffHunk{
			oldStart: oldStart,
			oldCount: oldCount,
			newStart: newStart,
			newCount: newCount,
		}
		hunk.text = hunkTextWithOps(hunk, group)
		hunks = append(hunks, hunk)
		group = nil
		inHunk, trailing = false, 0
	}
	for k, op := range ops {
		if near[k] {
			if !inHunk {
				oldStart, newStart, inHunk = oldLine, newLine, true
				trailing = 0
			}
			group = append(group, op)
			if op.kind == ' ' {
				trailing++
			} else {
				trailing = 0
			}
		} else {
			flush()
		}
		switch op.kind {
		case ' ':
			oldLine++
			newLine++
		case '-':
			oldLine++
		case '+':
			newLine++
		}
	}
	flush()
	return hunks
}

func hunkText(hunk diffHunk) string {
	_, body, _ := strings.Cut(hunk.text, "\n")
	return hunkHeader(hunk.oldStart, hunk.oldCount, hunk.newStart, hunk.newCount) + body
}

func hunkTextWithOps(hunk diffHunk, ops []diffOp) string {
	var body strings.Builder
	body.WriteString(hunkHeader(hunk.oldStart, hunk.oldCount, hunk.newStart, hunk.newCount))
	for _, op := range ops {
		body.WriteByte(op.kind)
		body.WriteString(op.line.text)
		body.WriteByte('\n')
		if !op.line.terminated {
			body.WriteString("\\ No newline at end of file\n")
		}
	}
	return body.String()
}

func hunkHeader(oldStart, oldCount, newStart, newCount int) string {
	return fmt.Sprintf("@@ -%d,%d +%d,%d @@\n", hunkRangeStart(oldStart, oldCount), oldCount, hunkRangeStart(newStart, newCount), newCount)
}

func hunkRangeStart(start, count int) int {
	if count == 0 {
		return start
	}
	return start + 1
}
