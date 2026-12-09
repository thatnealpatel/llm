package agent

import "regexp"

const (
	goDevIssue = `https://go.dev/issue/$1`
	goDevCL    = `https://go.dev/cl/$1`
)

var (
	rules = [...]struct {
		re   *regexp.Regexp
		repl string
	}{
		// (1) Go issues: full GitHub URL -> go.dev
		{regexp.MustCompile(
			`https?://github\.com/golang/go/issues/(\d+)`),
			goDevIssue},

		// (3) Go CLs (x/ repos): Gerrit -> go.dev
		{regexp.MustCompile(
			`https?://go-review\.googlesource\.com/c/[^/]+/\+/(\d+)`),
			goDevCL},

		// (6) arXiv: full URL -> compact
		// citation; version suffix consumed.
		{regexp.MustCompile(
			`https?://arxiv\.org/abs/(\d{4}\.\d{4,5})(?:v\d+)?`),
			`arXiv:$1`},
		{regexp.MustCompile(
			`https?://arxiv\.org/abs/([a-z-]+/\d{7})`),
			`arXiv:$1`},

		// (7) Trailing LLM filler
		{regexp.MustCompile(
			`\n\n(?:Let me know|Happy to|Hope this|Feel free)[^\n]*$`),
			``},
	}

	// githubIssueRe: rule 5. Skips markdown
	// link targets (leading '(').
	githubIssueRe = regexp.MustCompile(
		`(\(?)https?://github\.com/([^/]+/[^/]+)/issues/(\d+)(?:#[^\s)]*)?`)
)

func rewriteAssistant(s string) string {
	for _, r := range rules {
		s = r.re.ReplaceAllString(s, r.repl)
	}

	// Rule 5: GitHub issues (non-Go). Ordered after rules 1-3 so
	// golang/go issues are already rewritten and won't match here.
	s = githubIssueRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := githubIssueRe.FindStringSubmatch(m)

		if sub[1] == "(" {
			return m
		}
		return sub[2] + "#" + sub[3]
	})
	return s
}
