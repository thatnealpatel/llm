package security

import (
	"html/template"
	"regexp"
	"strconv"
	"strings"

	"github.com/microcosm-cc/bluemonday"
)

var (
	assistantMarkdownPolicy = newAssistantMarkdownPolicy()
	footnoteIDPattern       = regexp.MustCompile(`id="(fn(ref)?-[0-9]+(-[0-9]+)?)"`)
	footnoteTargetPattern   = regexp.MustCompile(`href="#(fn(ref)?-[0-9]+(-[0-9]+)?)"`)
)

func newAssistantMarkdownPolicy() *bluemonday.Policy {
	policy := bluemonday.NewPolicy()
	policy.AllowElements(
		"a", "blockquote", "br", "code", "del", "div", "em", "h1", "h2",
		"h3", "h4", "h5", "h6", "hr", "input", "li", "ol", "p",
		"pre", "strong", "sup", "table", "tbody", "td", "th", "thead", "tr",
		"ul",
	)
	policy.AllowStandardURLs()
	policy.AllowAttrs("href", "title").OnElements("a")
	policy.AllowAttrs("align").
		Matching(regexp.MustCompile(`^(left|center|right)$`)).
		OnElements("th", "td")
	policy.AllowAttrs("start").
		Matching(regexp.MustCompile(`^[0-9]+$`)).
		OnElements("ol")
	policy.AllowAttrs("checked", "disabled").OnElements("input")
	policy.AllowAttrs("type").
		Matching(regexp.MustCompile(`^checkbox$`)).
		OnElements("input")
	policy.AllowAttrs("class").
		Matching(regexp.MustCompile(`^(fn|fnref|footnotes|language-[A-Za-z0-9_+-]+)$`)).
		OnElements("a", "code", "div", "sup")
	policy.AllowAttrs("id").
		Matching(regexp.MustCompile(`^(fn|fnref)-[0-9]+(-[0-9]+)?$`)).
		OnElements("a", "li")

	mathElements := []string{
		"math", "menclose", "merror", "mfrac", "mi", "mn", "mo", "mover",
		"mroot", "mrow", "mspace", "msqrt", "msub", "msubsup", "msup", "mtable",
		"mtd", "mtext", "mtr", "munder",
	}
	policy.AllowElements(mathElements...)
	policy.AllowNoAttrs().OnElements(mathElements...)
	policy.AllowAttrs("display").
		Matching(regexp.MustCompile(`^block$`)).
		OnElements("math")
	policy.AllowAttrs("notation").
		Matching(regexp.MustCompile(`^box$`)).
		OnElements("menclose")
	policy.AllowAttrs("linethickness").
		Matching(regexp.MustCompile(`^0$`)).
		OnElements("mfrac")
	policy.AllowAttrs("mathvariant").
		Matching(regexp.MustCompile(`^(italic|bold)$`)).
		OnElements("mtext")
	policy.AllowAttrs("fence").
		Matching(regexp.MustCompile(`^true$`)).
		OnElements("mo")
	policy.AllowAttrs("form").
		Matching(regexp.MustCompile(`^(prefix|postfix)$`)).
		OnElements("mo")
	policy.AllowAttrs("stretchy").
		Matching(regexp.MustCompile(`^(true|false)$`)).
		OnElements("mo")
	policy.AllowAttrs("minsize", "maxsize").
		Matching(regexp.MustCompile(`^1\.2em$`)).
		OnElements("mo")
	policy.AllowAttrs("width").
		Matching(regexp.MustCompile(`^0\.25em$`)).
		OnElements("mspace")
	policy.AllowAttrs("columnalign").
		Matching(regexp.MustCompile(`^(left left|center)$`)).
		OnElements("mtable")
	policy.AllowAttrs("rowspacing").
		Matching(regexp.MustCompile(`^0\.1em$`)).
		OnElements("mtable")
	return policy
}

// SanitizeAssistantMarkdown restricts rendered assistant Markdown to
// safe HTML and scopes footnote links to their record before marking the
// result trusted.
func SanitizeAssistantMarkdown(rendered string, seq uint64) template.HTML {
	escaped := strings.NewReplacer("<yah", "&lt;yah", "</yah", "&lt;/yah").Replace(rendered)
	sanitized := assistantMarkdownPolicy.Sanitize(escaped)
	prefix := "record-" + strconv.FormatUint(seq, 10) + "-"
	sanitized = footnoteIDPattern.ReplaceAllString(sanitized, `id="`+prefix+`$1"`)
	sanitized = footnoteTargetPattern.ReplaceAllString(sanitized, `href="#`+prefix+`$1"`)
	return template.HTML(sanitized)
}
