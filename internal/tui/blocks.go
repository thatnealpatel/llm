package tui

import (
	"fmt"
	"runtime/debug"
	"strconv"
	"strings"
	"unicode/utf8"

	"charm.land/glamour/v2"
	"charm.land/glamour/v2/ansi"
	"charm.land/glamour/v2/styles"
	"github.com/charmbracelet/lipgloss"
	uv "github.com/charmbracelet/ultraviolet"
	xansi "github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/parser"

	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/security"
)

type block interface {
	render(width int) string
}

type userBlock struct{ text string }

func (b userBlock) render(w int) string {
	return styleUser.Width(w - styleUser.GetHorizontalBorderSize() - styleUser.GetMarginLeft()).Render(b.text)
}

type agentBlock struct{ text string }

func (b agentBlock) render(w int) string {
	s := renderMarkdown(strings.TrimRight(b.text, "\n"), w)
	if w <= 0 || !strings.ContainsRune(s, '\u200d') {
		return s
	}
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if strings.ContainsRune(line, '\u200d') {
			lines[i] = wrapJoinedLine(line, w)
		}
	}
	return strings.Join(lines, "\n")
}

func wrapJoinedLine(line string, limit int) string {
	text, offsets := joinedLineText(line)
	end := len(strings.TrimRight(text, " "))
	indent := 0
	for indent < end && text[indent] == ' ' {
		cluster, _ := xansi.FirstGraphemeCluster(text[indent:], xansi.GraphemeWidth)
		if cluster != " " {
			break
		}
		indent++
	}

	var (
		breaks               []int
		spaceEnd, spaceCells int
	)
	pos, rowStart, cells := indent, indent, indent
	for pos < end {
		cluster, width := xansi.FirstGraphemeCluster(text[pos:], xansi.GraphemeWidth)
		if strings.ContainsRune(cluster, '\u200d') {
			width = max(width, xansi.StringWidth(strings.ReplaceAll(cluster, "\u200d", "")))
		}
		if width > 0 && pos > rowStart && cells+width > limit {
			rowStart = pos
			if spaceEnd > 0 && indent+cells-spaceCells+width <= limit {
				rowStart = spaceEnd
				cells = indent + cells - spaceCells
			} else {
				cells = indent
			}
			breaks = append(breaks, offsets[rowStart-1]+1)
			spaceEnd = 0
		}
		pos += len(cluster)
		cells += width
		if cluster == " " {
			spaceEnd, spaceCells = pos, cells
		}
	}

	// Padding may have a separate style per
	// space. Clip only the space bytes, leaving
	// all control sequences (including resets
	// and link closes) in place.
	keep := min(len(text), pos+max(0, limit-cells))
	if len(breaks) == 0 && keep == len(text) {
		return line
	}
	var b strings.Builder
	start := 0
	if len(breaks) > 0 {
		start = writeJoinedRows(&b, line, text[:indent], breaks)
	}
	for _, pad := range offsets[keep:] {
		b.WriteString(line[start:pad])
		start = pad + 1
	}
	b.WriteString(line[start:])
	return b.String()
}

func joinedLineText(line string) (string, []int) {
	var (
		text    strings.Builder
		offsets []int
	)
	// Segment graphemes on the visible text,
	// but cut only at original byte offsets:
	// a style change is allowed even inside
	// a single grapheme.
	for i := 0; i < len(line); {
		if c := line[i]; c == xansi.ESC || (c >= 0x80 && c <= 0x9f) {
			_, _, n, _ := xansi.DecodeSequence(line[i:], xansi.NormalState, nil)
			i += n
			continue
		}
		_, n := utf8.DecodeRuneInString(line[i:])
		text.WriteString(line[i : i+n])
		for j := range n {
			offsets = append(offsets, i+j)
		}
		i += n
	}
	return text.String(), offsets
}

func writeJoinedRows(b *strings.Builder, line, indent string, breaks []int) int {
	var (
		style uv.Style
		link  string
		p     xansi.Parser
	)
	p.SetParamsSize(parser.MaxParamsSize)
	p.SetDataSize(0)
	p.SetHandler(xansi.Handler{
		HandleCsi: func(cmd xansi.Cmd, params xansi.Params) {
			if cmd == 'm' {
				uv.ReadStyle(params, &style)
			}
		},
		HandleOsc: func(cmd int, data []byte) {
			if cmd != 8 {
				return
			}
			// Split only twice: the URL can contain semicolons.
			_, rest, _ := strings.Cut(string(data), ";")
			params, url, ok := strings.Cut(rest, ";")
			if !ok {
				return
			}
			if url == "" {
				link = ""
			} else {
				link = xansi.SetHyperlink(url, params)
			}
		},
	})
	start := 0
	for _, end := range breaks {
		for i := start; i < end; i++ {
			p.Advance(line[i])
		}
		b.WriteString(line[start:end])
		if !style.IsZero() {
			b.WriteString(xansi.ResetStyle)
		}
		if link != "" {
			b.WriteString(xansi.ResetHyperlink())
		}
		b.WriteByte('\n')
		b.WriteString(indent)
		b.WriteString(link)
		if !style.IsZero() {
			b.WriteString(style.String())
		}
		start = end
	}
	return start
}

type hintBlock struct{ text string }

func (b hintBlock) render(w int) string {
	return styleHint.Width(w).PaddingLeft(2).Render(b.text)
}

type bannerBlock struct {
	session      string
	promptTokens int
	breakdown    cortex.TokenBreakdown
}

func (bb bannerBlock) render(w int) string {
	var b strings.Builder
	for i, ln := range strings.Split(bannerArt, "\n") {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(styleBrand.Render(ln))
	}
	b.WriteString("\n\n")
	b.WriteString(styleHint.Render("  " + buildTag()))
	b.WriteByte('\n')
	b.WriteString(styleHint.Render("  " + bb.session))
	if bb.promptTokens > 0 {
		b.WriteByte('\n')
		b.WriteByte('\n')
		b.WriteString(styleHint.Render("  loaded:"))
		b.WriteByte('\n')
		b.WriteString(styleHint.Render(fmt.Sprintf("    + system prompt (%d tokens)", bb.promptTokens)))
		sub := func(label string, n int, children []cortex.NamedTokenEstimate) {
			if n <= 0 {
				return
			}
			b.WriteByte('\n')
			b.WriteString(styleHint.Render(fmt.Sprintf("      + %s (%d tokens)", label, n)))
			for _, child := range children {
				if child.Name == "" || child.Tokens <= 0 {
					continue
				}
				b.WriteByte('\n')
				b.WriteString(styleHint.Render(fmt.Sprintf("        + %s (%d tokens)", child.Name, child.Tokens)))
			}
		}
		sub("base", bb.breakdown.Base, nil)
		sub("user", bb.breakdown.User, bb.breakdown.UserFragments)
		sub("tools", bb.breakdown.Tools, bb.breakdown.ToolFragments)
		sub("personality", bb.breakdown.Personality, nil)
	}
	return b.String()
}

const bannerArt = `                              __
                     /\    .-" /
                    /  ; .'  .'
                   :   :/  .'
                    \  ;-.'
       .--""""--..__/     '.
     .'           .'    'o  \
    /                    '   ;
   :                  \      :
 .-;        -.         '.__.-'
:  ;          \     ,   ;
'._:           ;   :   (
    \/  .__    ;    \   '-.
 bug ;     "-,/_..--"'-..__)
     '""--.._:`

func buildTag() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "yah (unknown build)"
	}
	tag := "yah " + security.BuildVersion()
	goVer := bi.GoVersion
	if i := strings.Index(goVer, "-devel"); i >= 0 {
		goVer = goVer[:i+len("-devel")]
	}
	tag += " · " + goVer
	return tag
}

type errorBlock struct{ msg string }

func (b errorBlock) render(w int) string {
	return styleErr.Width(w - styleErr.GetHorizontalBorderSize() - styleErr.GetMarginLeft()).Render(b.msg)
}

type toolBlock struct {
	verb    string
	detail  string
	isError bool
}

func (b toolBlock) render(w int) string {
	head := toolHeader(b.verb, b.detail)
	if b.isError {
		head = errorToolHeader(b.verb, b.detail)
	}
	return xansi.Truncate("  "+head, w, "…")
}

func toolHeader(verb, detail string) string {
	return renderToolHeader(verb, detail, styleToolHead.Render)
}

func errorToolHeader(verb, detail string) string {
	return renderToolHeader(verb, detail, styleToolHeadErr.Render)
}

func renderToolHeader(verb, detail string, renderHead func(...string) string) string {
	head := renderHead(verb)
	if detail != "" {
		if verb == "%" || verb == "&" {
			head += " " + styleToolDetail.Render(detail)
		} else {
			if verb == "edit" {
				detail = editToolDetail(detail)
			} else {
				detail = styleToolDetail.Render(detail)
			}
			head += renderHead("(") + detail + renderHead(")")
		}
	}
	return head
}

func editToolDetail(detail string) string {
	const separator = " · "
	i := strings.LastIndex(detail, separator)
	if i < 0 {
		return styleToolDetail.Render(detail)
	}
	stats := strings.Fields(detail[i+len(separator):])
	if len(stats) != 3 || stats[0][0] != '+' || stats[1][0] != '-' || stats[2][0] != '~' {
		return styleToolDetail.Render(detail)
	}
	var b strings.Builder
	b.WriteString(styleToolDetail.Render(detail[:i+len(separator)]))
	for i, stat := range stats {
		n, err := strconv.Atoi(stat[1:])
		if err != nil {
			return styleToolDetail.Render(detail)
		}
		if i > 0 {
			b.WriteByte(' ')
		}
		style := styleToolDetail
		if n != 0 {
			switch stat[0] {
			case '+':
				style = styleDiffAdd
			case '-':
				style = styleDiffDel
			case '~':
				style = styleDiffChange
			}
		}
		b.WriteString(style.Render(stat))
	}
	return b.String()
}

func prosePalette(dark bool) ansi.StyleConfig {
	cfg := styles.LightStyleConfig
	codeBg := "#d0cfc8"
	codeFg := "#0e7187"
	codeBlockFg := fgPrimary.Light
	quoteBg := "#eeede8"
	quoteBorder := "┃ "
	if dark {
		cfg = styles.DarkStyleConfig
		codeBg = "#3a3a3a"
		quoteBg = "#303030"
		codeFg = "#5fd7ff"
		codeBlockFg = fgPrimary.Dark
		cfg.CodeBlock.Chroma = nil
		cfg.CodeBlock.Theme = ""
		cfg.CodeBlock.Color = &codeBlockFg
	} else {
		commentFg := fgMuted.Light
		cfg.CodeBlock.Chroma = &ansi.Chroma{
			Text:           ansi.StylePrimitive{Color: &codeBlockFg},
			Comment:        ansi.StylePrimitive{Color: &commentFg},
			CommentPreproc: ansi.StylePrimitive{Color: &codeBlockFg},
		}
	}
	cfg.BlockQuote.BackgroundColor = &quoteBg
	cfg.BlockQuote.IndentToken = &quoteBorder
	cfg.Code = ansi.StyleBlock{
		Color:           &codeFg,
		BackgroundColor: &codeBg,
	}
	return cfg
}

// Single-goroutine invariant: only
// touched from the Bubble Tea main
// goroutine (Update and View), so no
// mutex is needed.
var (
	mdRenderer *glamour.TermRenderer
	mdWidth    int
	mdDark     bool
)

func expandTabs(s string) string {
	if !strings.ContainsRune(s, '\t') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	col := 0
	for _, r := range s {
		switch r {
		case '\t':
			n := 4 - col%4
			b.WriteString(strings.Repeat(" ", n))
			col += n
		case '\n':
			b.WriteRune(r)
			col = 0
		default:
			b.WriteRune(r)
			col += xansi.StringWidth(string(r))
		}
	}
	return b.String()
}

// renderMarkdown renders agent prose. On any
// error it falls back to raw text, so a reply
// is never lost.
func renderMarkdown(s string, w int) string {
	// The renderer measures a tab as one
	// cell while the terminal expands it to
	// the next tab stop, desynchronizing the
	// width model it wraps against.
	s = expandTabs(s)
	if w < 24 {
		return s
	}
	dark := lipgloss.HasDarkBackground()
	if mdRenderer == nil || mdWidth != w || mdDark != dark {
		r, err := glamour.NewTermRenderer(
			glamour.WithStyles(prosePalette(dark)),
			glamour.WithWordWrap(w-4),
		)
		if err != nil {
			return s
		}
		mdRenderer, mdWidth, mdDark = r, w, dark
	}
	out, err := mdRenderer.Render(s)
	if err != nil {
		return s
	}
	return strings.Trim(out, "\n")
}
