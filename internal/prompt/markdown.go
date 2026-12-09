package prompt

import "strings"

// NestMarkdownHeadings shifts a Markdown fragment's ATX
// headings so its shallowest heading is at least minimum,
// preserving their relative depths. Heading-like lines
// inside fenced code blocks are left unchanged.
func NestMarkdownHeadings(body string, minimum int) string {
	lines := strings.SplitAfter(body, "\n")
	var headings []markdownHeading
	minLevel := 0
	var (
		fence      byte
		fenceWidth int
	)
	for i, line := range lines {
		marker, width, closing := markdownFence(line, fence, fenceWidth)
		if fence != 0 {
			if closing {
				fence = 0
				fenceWidth = 0
			}
			continue
		}
		if marker != 0 {
			fence = marker
			fenceWidth = width
			continue
		}
		level := markdownHeadingLevel(line)
		if level == 0 {
			continue
		}
		headings = append(headings, markdownHeading{line: i, level: level})
		if minLevel == 0 || level < minLevel {
			minLevel = level
		}
	}
	if minLevel >= minimum || minLevel == 0 {
		return body
	}
	shift := minimum - minLevel
	mapped := make(map[int]string)
	for _, heading := range headings {
		prefix, ok := mapped[heading.level]
		if !ok {
			prefix = strings.Repeat("#", heading.level+shift)
			mapped[heading.level] = prefix
		}
		lines[heading.line] = prefix + lines[heading.line][heading.level:]
	}
	return strings.Join(lines, "")
}

type markdownHeading struct {
	line  int
	level int
}

func markdownHeadingLevel(line string) int {
	level := 0
	for level < len(line) && line[level] == '#' {
		level++
	}
	if level == 0 || level < len(line) && line[level] != ' ' && line[level] != '\t' && line[level] != '\r' && line[level] != '\n' {
		return 0
	}
	return level
}

func markdownFence(line string, active byte, activeWidth int) (marker byte, width int, closing bool) {
	trimmed := strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	indent := 0
	for indent < len(trimmed) && indent < 4 && trimmed[indent] == ' ' {
		indent++
	}
	if indent == 4 || indent == len(trimmed) {
		return 0, 0, false
	}
	marker = trimmed[indent]
	if marker != '`' && marker != '~' {
		return 0, 0, false
	}
	for indent+width < len(trimmed) && trimmed[indent+width] == marker {
		width++
	}
	if width < 3 {
		return 0, 0, false
	}
	if active == 0 {
		return marker, width, false
	}
	if marker != active || width < activeWidth || strings.TrimSpace(trimmed[indent+width:]) != "" {
		return 0, 0, false
	}
	return marker, width, true
}
