package tui

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/tools"
)

func TestToolBlockTaskSummary(t *testing.T) {
	display := displayFor(t, tools.TaskTool())
	card := completedToolBlock(agent.ToolEvent{
		Name:     tools.TaskName,
		Input:    jsontext.Value(`{"op":"start","slug":"build","tool":"tool_go"}`),
		Terminal: agent.Terminal{Outcome: agent.OutcomeOK},
	}, display)
	if got, want := ansi.Strip(card.render(120)), "  & start build tool_go"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestAgentBlockFitsUnjoinedGraphemes(t *testing.T) {
	const (
		width  = 40
		family = "👨‍👩‍👧‍👦"
	)
	text := strings.Repeat(family, 8)
	reply := ansi.Strip((agentBlock{"**" + text + "**"}).render(width))
	for line := range strings.SplitSeq(reply, "\n") {
		if cells := ansi.StringWidth(strings.ReplaceAll(line, "\u200d", "")); cells > width {
			t.Fatalf("row spans %d cells without grapheme joining, want <= %d: %q", cells, width, line)
		}
	}
	if got := strings.Join(strings.Fields(reply), ""); got != text {
		t.Errorf("rendered text = %q, want %q", got, text)
	}
}

func TestAgentBlockClipsJoinedPadding(t *testing.T) {
	const (
		width  = 118
		family = "👨‍👩‍👧‍👦"
		text   = "Compare " + family + " and " + family + " with plain text."
		cells  = 2 + len("Compare  and  with plain text.") + 2*8
	)
	fitting := "Compare " + family + " with plain text."
	if got, want := (agentBlock{fitting}).render(width), renderMarkdown(fitting, width); got != want {
		t.Errorf("fitting reply = %q, want unchanged Glamour output %q", got, want)
	}

	if got, want := ansi.Strip((agentBlock{text}).render(width)), "  "+text+strings.Repeat(" ", width-cells); got != want {
		t.Errorf("reply = %q, want one row %q", got, want)
	}
}

func TestWrapJoinedLineClipsStyledPadding(t *testing.T) {
	const (
		family     = "👨‍👩‍👧‍👦"
		background = "\x1b[44m"
	)
	link := ansi.SetHyperlink("https://example.test")
	close := ansi.ResetHyperlink()
	line := "  " + link + family + background + "   " + ansi.ResetStyle + close + " "
	want := "  " + link + family + background + " " + ansi.ResetStyle + close
	if got := wrapJoinedLine(line, 11); got != want {
		t.Errorf("clipped row = %q, want %q", got, want)
	}
}

func TestWrapJoinedLineKeycapsAndFamilies(t *testing.T) {
	const (
		width  = 24
		family = "👨‍👩‍👧‍👦"
	)
	families := strings.Repeat(family, 3)
	text := "press 1️⃣ or #️⃣ then " + families + " and more text here"
	want := "press 1️⃣ or #️⃣ then \n" + families + "\n and more text here"
	if got := wrapJoinedLine(text, width); got != want {
		t.Errorf("wrapped rows = %q, want %q", got, want)
	}
}

func TestWrapJoinedLineKeepsStylesAndLinks(t *testing.T) {
	const (
		family       = "👨‍👩‍👧‍👦"
		styledFamily = "👨‍\x1b[32m👩‍👧‍👦"
		indent       = "  "
	)
	link := ansi.SetHyperlink("https://example.test/path;a=b", "id=family")
	close := ansi.ResetHyperlink()
	line := indent + link + "\x1b[1m" + styledFamily + " " + family + ansi.ResetStyle + close + " tail    "
	want := indent + link + "\x1b[1m" + styledFamily + " " + ansi.ResetStyle + close + "\n" +
		indent + link + "\x1b[1;32m" + family + ansi.ResetStyle + close + " tail"
	if got := wrapJoinedLine(line, 15); got != want {
		t.Errorf("wrapped styled rows = %q, want %q", got, want)
	}
}

func TestWrapJoinedLinePrefersWordBoundary(t *testing.T) {
	const family = "👨‍👩‍👧‍👦"
	text := "  " + family + " whole words"
	want := "  " + family + " \n  whole words"
	if got := wrapJoinedLine(text, 14); got != want {
		t.Errorf("wrapped rows = %q, want %q", got, want)
	}
}

func TestConversationBlockAlignment(t *testing.T) {
	const width = 24

	t.Run("User", func(t *testing.T) {
		lines := strings.Split(ansi.Strip(userBlock{"first\nsecond"}.render(width)), "\n")
		for i := range lines {
			lines[i] = strings.TrimRight(lines[i], " ")
		}
		if got, want := lines, []string{"", "  │ first", "  │ second", ""}; !slices.Equal(got, want) {
			t.Errorf("user block lines = %q, want %q", got, want)
		}
	})

	t.Run("LongUser", func(t *testing.T) {
		for i, line := range strings.Split(ansi.Strip(userBlock{strings.Repeat("x", width)}.render(width)), "\n") {
			if got, want := ansi.StringWidth(line), width; got > want {
				t.Errorf("user block line %d width = %d, want <= %d", i, got, want)
			}
		}
	})

	t.Run("Hint", func(t *testing.T) {
		lines := strings.Split(ansi.Strip(hintBlock{"cancelling\nnotification received"}.render(width)), "\n")
		for i := range lines {
			lines[i] = strings.TrimRight(lines[i], " ")
		}
		if got, want := lines, []string{"  cancelling", "  notification received"}; !slices.Equal(got, want) {
			t.Errorf("hint block lines = %q, want %q", got, want)
		}
	})
}

func TestErrorQuoteStyle(t *testing.T) {
	profile := lipgloss.ColorProfile()
	darkBackground := lipgloss.HasDarkBackground()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() {
		lipgloss.SetColorProfile(profile)
		lipgloss.SetHasDarkBackground(darkBackground)
	})

	for _, dark := range []bool{false, true} {
		lipgloss.SetHasDarkBackground(dark)
		rendered := errorBlock{"codex: invalid_function_parameters\n**profile** remains optional"}.render(80)
		lines := strings.Split(ansi.Strip(rendered), "\n")
		for i, want := range []string{"  ┃ codex: invalid_function_parameters", "  ┃ **profile** remains optional"} {
			if i >= len(lines) {
				t.Fatalf("error lines = %q, want line %d", lines, i)
			}
			if got := strings.TrimRight(lines[i], " "); got != want {
				t.Errorf("dark=%t line %d = %q, want %q", dark, i, got, want)
			}
		}
		if got := styleBeforeToken(t, rendered, "┃"); !strings.Contains(got, "38;2;183;20;30") {
			t.Errorf("dark=%t error bar style = %q, want red", dark, got)
		}
		for _, token := range []string{"codex", "**profile**"} {
			style := styleBeforeToken(t, rendered, token)
			for _, want := range []string{"1;", "38;2;0;0;0", "48;2;246;213;215"} {
				if !strings.Contains(style, want) {
					t.Errorf("dark=%t style before %q = %q, want %q", dark, token, style, want)
				}
			}
		}
	}
}

func TestErrorQuoteWrap(t *testing.T) {
	message := "codex: invalid_function_parameters: Invalid schema for function 'tool_think': Missing 'profile'."
	for _, width := range []int{12, 40, 120} {
		for i, line := range strings.Split(ansi.Strip(errorBlock{message}.render(width)), "\n") {
			if got := ansi.StringWidth(line); got > width {
				t.Errorf("width=%d line %d width = %d, want <= %d", width, i, got, width)
			}
			if !strings.HasPrefix(line, "  ┃ ") {
				t.Errorf("width=%d line %d = %q, want quote bar", width, i, line)
			}
		}
	}
}

func TestGeneratedQuoteStyle(t *testing.T) {
	profile := lipgloss.ColorProfile()
	darkBackground := lipgloss.HasDarkBackground()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() {
		lipgloss.SetColorProfile(profile)
		lipgloss.SetHasDarkBackground(darkBackground)
	})

	for _, tt := range []struct {
		name string
		dark bool
		bg   string
	}{
		{name: "Light", bg: "48;2;238;237;232"},
		{
			name: "Dark",
			dark: true,
			bg:   "48;2;48;48;48",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			lipgloss.SetHasDarkBackground(tt.dark)
			generated := agentBlock{text: "plain text\n\n> quoted words\n\nfollowing text"}.render(80)
			user := userBlock{text: "quoted words"}.render(80)
			if got, want := strings.Contains(ansi.Strip(generated), "┃ quoted words"), true; got != want {
				t.Errorf("generated thick quote border = %t, want %t", got, want)
			}
			if got, want := strings.Contains(styleBeforeToken(t, generated, "quoted"), tt.bg), true; got != want {
				t.Errorf("generated quote background = %t, want %t", got, want)
			}
			for _, token := range []string{"plain", "following"} {
				if got, want := strings.Contains(styleBeforeToken(t, generated, token), "48;2;"), false; got != want {
					t.Errorf("background on %q = %t, want %t", token, got, want)
				}
			}
			if got, want := strings.Contains(ansi.Strip(user), "│ quoted words"), true; got != want {
				t.Errorf("user thin quote border = %t, want %t", got, want)
			}
			if got, want := strings.Contains(user, "48;2;"), false; got != want {
				t.Errorf("user quote background = %t, want %t", got, want)
			}
		})
	}
}

func displayFor(t *testing.T, tool tools.Tool) tools.Display {
	t.Helper()
	def := tool.Definition()
	return tools.Display{
		Verb:      def.Verb,
		Formatter: def.Formatter,
	}
}

func TestToolBlockReadSummary(t *testing.T) {
	card := completedToolBlock(agent.ToolEvent{Name: "tool_read", Input: jsontext.Value(`{"path":"STYLE.md"}`), Output: `alpha
beta
gamma
`, Terminal: agent.Terminal{Outcome: agent.OutcomeOK}}, displayFor(t, tools.ReadTool()))
	rendered := card.render(80)
	if want := "read(STYLE.md · 17 B · 3 lines)"; !strings.Contains(rendered, want) {
		t.Errorf("summary render = %q, want %q", rendered, want)
	}
}

func TestToolBlockSubagentSummary(t *testing.T) {
	prompt := strings.Repeat("secret prompt ", 100)
	input, err := json.Marshal(struct {
		Slug    string `json:"slug"`
		Message string `json:"message"`
	}{Slug: "c2-writer", Message: prompt})
	if err != nil {
		t.Fatalf("json.Marshal() error: %v", err)
	}
	card := completedToolBlock(agent.ToolEvent{
		Name:     "tool_subagent",
		Input:    input,
		Output:   "child output",
		Terminal: agent.Terminal{Outcome: agent.OutcomeOK},
	}, tools.Display{
		Verb:      "subagent",
		Formatter: tools.SubagentFormatter{},
	})
	if got, want := ansi.Strip(card.render(120)), "  subagent(c2-writer · intent: 0 tokens · prompt: 201 tokens)"; got != want {
		t.Errorf("summary render = %q, want %q", got, want)
	}
}

func TestToolBlockEditSummary(t *testing.T) {
	profile := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(profile) })
	tests := []struct {
		name   string
		output string
		want   string
	}{
		{
			name:   "AdditionAndChange",
			output: "--- a/x\n+++ b/x\n@@ -1 +1,2 @@\n-old\n+new\n+added\n",
			want: styleToolHead.Render("edit") +
				styleToolHead.Render("(") +
				styleToolDetail.Render("/tmp/x · ") +
				styleDiffAdd.Render("+1") + " " +
				styleToolDetail.Render("-0") + " " +
				lipgloss.NewStyle().Foreground(working).Render("~1") +
				styleToolHead.Render(")"),
		},
		{
			name:   "Deletion",
			output: "--- a/x\n+++ b/x\n@@ -1 +0,0 @@\n-old\n",
			want: styleToolHead.Render("edit") +
				styleToolHead.Render("(") +
				styleToolDetail.Render("/tmp/x · ") +
				styleToolDetail.Render("+0") + " " +
				styleDiffDel.Render("-1") + " " +
				styleToolDetail.Render("~0") +
				styleToolHead.Render(")"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			card := completedToolBlock(agent.ToolEvent{
				Name:     "tool_edit",
				Input:    jsontext.Value(`{"path":"/tmp/x"}`),
				Output:   tt.output,
				Terminal: agent.Terminal{Outcome: agent.OutcomeOK},
			}, displayFor(t, tools.EditTool()))
			if got := card.render(120); !strings.Contains(got, tt.want) {
				t.Errorf("summary render = %q, want header %q", got, tt.want)
			}
		})
	}
}

func TestToolBlockBashSummaryMultiline(t *testing.T) {
	card := completedToolBlock(agent.ToolEvent{
		Name:     "tool_bash",
		Input:    jsontext.Value(`{"command":"python3 - <<'PY'\nprint(1)\nPY"}`),
		Terminal: agent.Terminal{Outcome: agent.OutcomeOK},
	}, displayFor(t, tools.BashTool()))
	if got, want := ansi.Strip(card.render(120)), "  % python3 - <<'PY' print(1) PY"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestBannerBreakdown(t *testing.T) {
	t.Run("Order", func(t *testing.T) {
		bd := cortex.TokenBreakdown{
			Base:        55,
			User:        12,
			Tools:       18,
			Personality: 4,
			UserFragments: []cortex.NamedTokenEstimate{
				{Name: "host", Tokens: 5},
				{Name: "project", Tokens: 7},
			},
			ToolFragments: []cortex.NamedTokenEstimate{{Name: "read", Tokens: 18}},
		}
		if got, want := bd.Base+bd.User+bd.Tools+bd.Personality, 89; got != want {
			t.Fatalf("breakdown does not sum to total: got %d, want %d", got, want)
		}
		out := ansi.Strip((bannerBlock{
			session:      "s",
			promptTokens: 89,
			breakdown:    bd,
		}).render(80))
		want := `  loaded:
    + system prompt (89 tokens)
      + base (55 tokens)
      + user (12 tokens)
        + host (5 tokens)
        + project (7 tokens)
      + tools (18 tokens)
        + read (18 tokens)
      + personality (4 tokens)`
		if !strings.HasSuffix(out, want) {
			t.Errorf("banner = %q, want suffix %q", out, want)
		}
	})
	t.Run("HideZeroTools", func(t *testing.T) {
		bd := cortex.TokenBreakdown{
			Base:  90,
			Tools: 0,
			User:  10,
		}
		out := bannerBlock{
			session:      "s",
			promptTokens: 100,
			breakdown:    bd,
		}.render(80)
		if strings.Contains(out, "tools (") {
			t.Errorf("zero tools sub-line must be hidden:\n%s", out)
		}
		if !strings.Contains(out, "+ base (90 tokens)") || !strings.Contains(out, "+ user (10 tokens)") {
			t.Errorf("non-zero sub-lines missing:\n%s", out)
		}
	})
}

func TestBannerBlockRender(t *testing.T) {
	const (
		systemLine = "+ system prompt (645 tokens)"
		baseLine   = "+ base (600 tokens)"
		userLine   = "+ user (40 tokens)"
		persLine   = "+ personality (5 tokens)"
	)

	t.Run("FullBreakdown", func(t *testing.T) {
		bb := bannerBlock{
			session:      "sess",
			promptTokens: 645,
			breakdown: cortex.TokenBreakdown{
				Base:        600,
				User:        40,
				Personality: 5,
			},
		}
		out := ansi.Strip(bb.render(80))
		for _, want := range []string{systemLine, baseLine, userLine, persLine} {
			if !strings.Contains(out, want) {
				t.Errorf("render missing %q in:\n%s", want, out)
			}
		}
	})

	t.Run("HidesZeroComponents", func(t *testing.T) {
		bb := bannerBlock{
			session:      "sess",
			promptTokens: 600,
			breakdown:    cortex.TokenBreakdown{Base: 600},
		}
		out := ansi.Strip(bb.render(80))
		if !strings.Contains(out, baseLine) {
			t.Errorf("render missing %q in:\n%s", baseLine, out)
		}
		if strings.Contains(out, "+ personality") {
			t.Errorf("zero personality: got render:\n%s\nwant render without %q", out, "+ personality")
		}
	})

	t.Run("NoTokensNoBreakdown", func(t *testing.T) {
		bb := bannerBlock{session: "sess"}
		out := ansi.Strip(bb.render(80))
		if strings.Contains(out, "loaded:") {
			t.Errorf("zero promptTokens: got render:\n%s\nwant render without %q", out, "loaded:")
		}
		if strings.Contains(out, "+ base") {
			t.Errorf("zero promptTokens: got render:\n%s\nwant render without %q", out, "+ base")
		}
	})
}

func TestBannerBreakdownNamedFragments(t *testing.T) {
	bd := cortex.TokenBreakdown{
		Tools: 31,
		ToolFragments: []cortex.NamedTokenEstimate{
			{Name: "edit", Tokens: 7},
			{Name: "read", Tokens: 13},
			{Name: "subagent", Tokens: 11},
			{Name: "", Tokens: 8},
			{Name: "zero", Tokens: 0},
			{Name: "negative", Tokens: -1},
		},
	}
	out := ansi.Strip((bannerBlock{promptTokens: 31, breakdown: bd}).render(80))
	lines := []string{
		"      + tools (31 tokens)",
		"        + edit (7 tokens)",
		"        + read (13 tokens)",
		"        + subagent (11 tokens)",
	}
	prev := -1
	for _, want := range lines {
		at := strings.Index(out, want)
		if got, wantPresent := at >= 0, true; got != wantPresent {
			t.Errorf("render contains %q = %t, want %t", want, got, wantPresent)
			continue
		}
		if got, expected := at > prev, true; got != expected {
			t.Errorf("render order for %q = %t, want %t", want, got, expected)
		}
		prev = at
	}
	for _, omitted := range []string{"+  (8 tokens)", "+ zero (0 tokens)", "+ negative (-1 tokens)"} {
		if got, want := strings.Contains(out, omitted), false; got != want {
			t.Errorf("render contains %q = %t, want %t", omitted, got, want)
		}
	}
}

func TestTerminalBackgroundStyles(t *testing.T) {
	profile := lipgloss.ColorProfile()
	darkBackground := lipgloss.HasDarkBackground()
	cachedRenderer, cachedWidth, cachedDark := mdRenderer, mdWidth, mdDark
	lipgloss.SetColorProfile(termenv.TrueColor)
	mdRenderer, mdWidth = nil, 0
	t.Cleanup(func() {
		lipgloss.SetColorProfile(profile)
		lipgloss.SetHasDarkBackground(darkBackground)
		mdRenderer, mdWidth, mdDark = cachedRenderer, cachedWidth, cachedDark
	})

	markdown := "prose with `inline`\n\n```text\nfenced\n```"
	tests := []struct {
		name       string
		dark       bool
		primary    string
		detail     string
		prose      string
		inlineCode string
		fencedCode string
	}{
		{
			name:       "Light",
			primary:    "\x1b[38;2;44;44;44m",
			detail:     "\x1b[38;2;73;73;73m",
			prose:      "\x1b[38;5;234m",
			inlineCode: "\x1b[38;2;14;113;135;48;2;208;207;200m",
			fencedCode: "\x1b[38;5;236m",
		},
		{
			name:       "Dark",
			dark:       true,
			primary:    "\x1b[38;2;230;230;230m",
			detail:     "\x1b[38;2;189;189;189m",
			prose:      "\x1b[38;5;252m",
			inlineCode: "\x1b[38;2;95;215;255;48;2;58;58;58m",
			fencedCode: "\x1b[38;2;230;230;230m",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lipgloss.SetHasDarkBackground(tt.dark)
			for _, check := range []struct {
				name  string
				got   string
				token string
				want  string
			}{
				{
					name:  "Primary",
					got:   stylePrimary.Render("primary"),
					token: "primary",
					want:  tt.primary,
				},

				{
					name:  "ToolDetail",
					got:   styleToolDetail.Render("detail"),
					token: "detail",
					want:  tt.detail,
				},
			} {
				t.Run(check.name, func(t *testing.T) {
					if got := styleBeforeToken(t, check.got, check.token); got != check.want {
						t.Errorf("style before %q = %q, want %q", check.token, got, check.want)
					}
				})
			}

			rendered := renderMarkdown(markdown, 80)
			for _, check := range []struct {
				token string
				want  string
			}{
				{token: "prose", want: tt.prose},
				{token: "inline", want: tt.inlineCode},
				{token: "fenced", want: tt.fencedCode},
			} {
				if got := styleBeforeToken(t, rendered, check.token); got != check.want {
					t.Errorf("style before %q = %q, want %q", check.token, got, check.want)
				}
			}
		})
	}
}

func TestRenderMarkdownCodeBlockOnlyColorsComments(t *testing.T) {
	darkBackground := lipgloss.HasDarkBackground()
	lipgloss.SetHasDarkBackground(false)
	t.Cleanup(func() { lipgloss.SetHasDarkBackground(darkBackground) })

	markdown := "```c\n#define ANSWER 42\nconst char *text = \"// not a comment\";\nint count = 73;\n// actual comment\n```\n\n```totally-unknown\nunknown plain text\n```"
	rendered := renderMarkdown(markdown, 80)

	const (
		normal = "\x1b[38;5;236m"
		muted  = "\x1b[38;5;245m"
	)
	for _, token := range []string{"#define ANSWER 42", "const", "\"// not a comment\"", "73", "unknown plain text"} {
		if got, want := styleBeforeToken(t, rendered, token), normal; got != want {
			t.Errorf("style before %q = %q, want %q", token, got, want)
		}
	}
	if got, want := styleBeforeToken(t, rendered, "// actual comment"), muted; got != want {
		t.Errorf("comment style = %q, want %q", got, want)
	}
	if got, want := strings.Contains(ansi.Strip(rendered), "unknown plain text"), true; got != want {
		t.Errorf("unknown-language content preserved = %t, want %t", got, want)
	}
}

func styleBeforeToken(t *testing.T, rendered, token string) string {
	t.Helper()
	at := strings.Index(rendered, token)
	if at < 0 {
		t.Fatalf("rendered output missing token %q: %q", token, rendered)
	}
	start := strings.LastIndex(rendered[:at], "\x1b[")
	if start < 0 {
		t.Fatalf("rendered token %q has no preceding style: %q", token, rendered)
	}
	return rendered[start:at]
}

func TestExpandTabsToTabStops(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "NoTab",
			in:   "plain",
			want: "plain",
		},
		{
			name: "ColumnZero",
			in:   "\tx",
			want: "    x",
		},
		{
			name: "ColumnOne",
			in:   "a\tx",
			want: "a   x",
		},
		{
			name: "ColumnThree",
			in:   "abc\tx",
			want: "abc x",
		},
		{
			name: "ColumnFour",
			in:   "abcd\tx",
			want: "abcd    x",
		},
		{
			name: "Consecutive",
			in:   "\t\tx",
			want: "        x",
		},
		{
			name: "ResetsPerLine",
			in:   "abcdefgh\n\tx",
			want: "abcdefgh\n    x",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := expandTabs(tt.in); got != tt.want {
				t.Errorf("expandTabs(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestAgentBlockWrapsHyphenatedProse(t *testing.T) {
	const text = "No recurring squash, filter, or force push. Mirror **the branch**, not every ref: `git push --mirror` is not what you want when Gerrit has private review or backup refs."
	out := ansi.Strip(agentBlock{text}.render(118))
	_, rest, _ := strings.Cut(out, "\n")
	if got, want := strings.TrimSpace(rest), "you want when Gerrit has private review or backup refs."; got != want {
		t.Errorf("wrapped continuation = %q, want %q", got, want)
	}
}

func TestAgentBlockExpandsTabsBeforeRendering(t *testing.T) {
	const width = 60
	markdown := "```go\nfunc main() {\n\tif ready {\n\t\tlog.Printf(\"serving %d\", port)\n\t}\n}\n```\n\nprose after the block"

	rendered := agentBlock{markdown}.render(width)
	if got, want := strings.Contains(rendered, "\t"), false; got != want {
		t.Errorf("rendered block contains a literal tab = %t, want %t: %q", got, want, rendered)
	}
	if got, want := strings.Contains(ansi.Strip(rendered), "        log.Printf(\"serving %d\", port)"), true; got != want {
		t.Errorf("rendered block contains tab-expanded code = %t, want %t: %q", got, want, ansi.Strip(rendered))
	}
	for i, line := range strings.Split(rendered, "\n") {
		if got, want := ansi.StringWidth(line), width; got > want {
			t.Errorf("rendered line %d width = %d, want <= %d: %q", i, got, want, line)
		}
	}

	t.Run("NarrowWidthFallback", func(t *testing.T) {
		if got, want := strings.Contains(agentBlock{"\tcode"}.render(10), "\t"), false; got != want {
			t.Errorf("narrow render contains a literal tab = %t, want %t", got, want)
		}
	})
}

func TestBannerBreakdownZeroAggregateHidesChildren(t *testing.T) {
	bd := cortex.TokenBreakdown{
		ToolFragments: []cortex.NamedTokenEstimate{{Name: "read", Tokens: 12}},
	}
	out := ansi.Strip((bannerBlock{promptTokens: 1, breakdown: bd}).render(80))
	for _, name := range []string{"read"} {
		if got, want := strings.Contains(out, name), false; got != want {
			t.Errorf("render contains %q = %t, want %t", name, got, want)
		}
	}
}
