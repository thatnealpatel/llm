package koa

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
)

var errUsage = errors.New("invalid command arguments")

type topic struct {
	name, args, description string
}

var topics = []topic{
	{"notify", "MARKDOWN", "Send one nonblank UTF-8 Markdown argument via tag:yah-proxy. Include a session link if YAH_SESSION is set."},
	{"gerrit", "<verb> [args]", "Inspect and review changes on the Gerrit selected by KOA_GERRIT."},
	{"gerrit abandon", "<change> [<message>]", "Abandon a change, optionally providing a reason."},
	{"gerrit submit", "<change>", "Submit a change."},
	{"gerrit view", "<change>", "Show change details and review comments."},
	{"gerrit patch", "<change> [<patchset>]", "Print a patch. The default is the current patch set."},
	{"gerrit comment", `<change> [<loc>] [-resolved] <message>
       koa gerrit comment <change> -reply <comment-id> [-resolved] <message>
       koa gerrit comment <change> -F <file.jsonl|->`, `Post a review comment. Omit the location for a patch set comment.
Replies inherit the parent comment's location. Use -resolved to mark a thread resolved.
<loc> is path, path:12, path:12-20, or /COMMIT_MSG:5 on the new side of the current patch set.
-F posts one review from JSON Lines, one {"at":"<loc>","message":"..."} per line. Use - for stdin.`},
	{"issue", "<verb> [args]", "Read and update GitHub issues via tag:yah-proxy."},
	{"issue view", "<owner/repo> <num>", "Show a GitHub issue as JSON."},
	{"issue create", "<owner/repo> -title <t> [-body <b>|-file <f>] [-label <l>]", "Create an issue. Supply the body inline or from a file and separate labels with commas."},
	{"issue edit", "<owner/repo> <num> [-title <t>] [-body <b>]", "Replace the title, body, or both."},
	{"issue comment", "<owner/repo> <num> (-body <b>|-file <f>)", "Post a comment from inline text or a file."},
	{"issue close", `<owner/repo> <num> [-r completed|"not planned"|-dupeof <n>]`, "Close an issue as completed (the default), not planned, or a duplicate of issue <n>."},
	{"issue reopen", "<owner/repo> <num> [-c <comment>]", "Reopen an issue and optionally post a comment."},
	{"label", "<verb> [args]", "Inspect GitHub labels via tag:yah-proxy."},
	{"label list", "<owner/repo>", "List repository labels."},
	{"gomote", "<verb> [args]", "Work with upstream Go builders via tag:yah-proxy."},
	{"gomote list", "", "List available Go builders."},
	{"gomote create", "BUILDER", "Create a builder and print its tailscaled:// URL."},
	{"search", "<verb> [args]", "Search Gerrit changes or GitHub issues."},
	{"search cls", "[-n <limit>] <query>", "Run a raw Gerrit query. The default limit is 25."},
	{"search issues", "<query>", "Run a raw GitHub issue search query."},
	{"oeis", "<verb> [args]", "Look up integer sequences via tag:yah-supermarket."},
	{"oeis show", "<AXXXXXX>", "Show an OEIS entry by sequence ID."},
	{"oeis search", "<query>", "Search OEIS by text."},
	{"oeis match", "<1,2,3,...>", "Find sequences matching comma-separated terms."},
	{"erdos", "<verb> [args]", "Look up Erdős problems via tag:yah-supermarket."},
	{"erdos list", "", "List Erdős problems."},
	{"erdos search", "<query>", "Search Erdős problems."},
	{"wiki", "<verb> [args]", "Read Wikipedia via tag:yah-supermarket."},
	{"wiki article", "<title>", "Read an article by title."},
	{"wiki links", "<title>", "List links from an article."},
	{"wiki search", "<query>", "Search Wikipedia."},
}

const (
	gomoteHelp = `
Use a mote client that supports tailscaled:// to connect using this
machine's Tailscale identity. No mote login is needed.

From a package directory, run its tests on Linux ARM64:
  koa gomote list
  GOOS=linux GOARCH=arm64 go test -c -o ./pkg.test .
  runner=$(koa gomote create gotip-linux-arm64)
  mote "@$runner" ./pkg.test -test.v

Reuse "$runner" while the builder is active. To include test fixtures:
  mote -u ./testdata "@$runner" ./pkg.test -test.v
`

	gerritHelp = `
<change> is a Change-Id, change number, or project~branch~Change-Id.
KOA_GERRIT unset or supermarket uses tag:yah-supermarket.
KOA_GERRIT=go reads all projects on https://go-review.googlesource.com
anonymously; commands that modify changes are unavailable.

All agents share one supermarket Gerrit identity: owner:self matches every agent's
CLs. Use yah fs propose to upload changes and comment:<session-id> to find
changes stamped with a session marker.
`
)

func helpFlag(arg string) bool {
	return arg == "-h" || arg == "-help" || arg == "--help"
}

func lookupTopic(name string) (topic, bool) {
	for _, t := range topics {
		if t.name == name {
			return t, true
		}
	}
	return topic{}, false
}

func (t topic) usage() string {
	return strings.TrimSpace("koa " + t.name + " " + t.args)
}

func help(env *Env, name string, brief bool) error {
	var b strings.Builder
	if name == "" {
		b.WriteString(`Usage:
  koa <noun> <verb> [args]
  koa notify MARKDOWN
  koa help [noun [verb]]

Run 'koa help <noun>' or 'koa help <noun> <verb>' for details.

Commands:
`)
		for _, t := range topics {
			if !strings.Contains(t.name, " ") {
				fmt.Fprintf(&b, "  %-10s %s\n", t.name, t.description)
			}
		}
	} else {
		t, ok := lookupTopic(name)
		if !ok {
			return fmt.Errorf("unknown help topic %q; run 'koa help' for available commands", name)
		}
		if brief {
			fmt.Fprintf(&b, "usage: %s\nRun 'koa help %s' for details.\n", t.usage(), name)
		} else {
			fmt.Fprintf(&b, "Usage: %s\n\n%s\n", t.usage(), t.description)
			for _, sub := range topics {
				if strings.HasPrefix(sub.name, name+" ") {
					fmt.Fprintf(&b, "\n  %s\n    %s\n", sub.usage(), strings.ReplaceAll(sub.description, "\n", "\n    "))
				}
			}
			if name == "gomote" || strings.HasPrefix(name, "gomote ") {
				b.WriteString(gomoteHelp)
			}
			if name == "gerrit" || strings.HasPrefix(name, "gerrit ") || name == "search cls" {
				b.WriteString(gerritHelp)
			}
		}
	}
	if brief {
		if _, err := io.WriteString(env.Stderr, b.String()); err != nil {
			return err
		}
		return flag.ErrHelp
	}
	_, err := io.WriteString(env.Stdout, b.String())
	return err
}
