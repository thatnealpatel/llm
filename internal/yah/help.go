package yah

import (
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"patel.codes/llm/internal/supermarket"
)

func helpFlag(arg string) bool {
	return arg == "-h" || arg == "-help" || arg == "--help"
}

type helpTopic struct {
	name, args, text string
}

func helpTopics() []helpTopic {
	checkout := "Bring a Gerrit change into the current checkout (trusted host)."
	sandbox := os.Getenv("CLAUDECODE") == "1" || os.Getenv("YAH_SESSION") != ""
	if sandbox {
		checkout = `From the matching mapped project, open a default-branch change
in a private jj workspace and print its path. Edit there and
run yah fs propose to amend the patch set without rebasing.`
	}
	topics := []helpTopic{
		{"auth", "codex", "Authorize Codex through the proxy."},
		{"clean", "", "Forget and remove workspaces marked for cleanup."},
		{"edit", "", "Edit the current project's standing policy with $EDITOR."},
		{"enroll", "<hostname>", "Enroll a sandbox using its short hostname, without .exe.xyz."},
		{"fs", "<command> [arguments]", "Manage replicated files, projects, and workspaces."},
		{"fs init", "", `Enroll this sandbox home for replication after yahd's next
start. Each lowercase one-letter home directory except s must
be absent or empty. Creates ~/s for local scratch.`},
		{"fs log", "[jj log args...]", "Run jj log in the current directory's history store. See 'jj help log' for options."},
		{"fs workspace", "", `From a Gerrit-managed published root or subdirectory, create a
private jj workspace at its fresh default-branch tip and print
only the workspace directory.`},
		{"fs propose", "", `Fetch the supermarket Gerrit default branch and propose changes
for Human review. Git uses committed HEAD. jj includes saved
edits in @ if described, otherwise it proposes @-. Each
proposed commit needs a Change-Id.
Stamps Yah-Session when YAH_SESSION is nonempty. Otherwise, when
CLAUDECODE=1, stamps Claude-Session using CLAUDE_CODE_SESSION_ID.
No marker is posted if the selected session ID is unset.`},
		{"fs checkout", "<num>", checkout},
		{"fs track", "<name>", "Enroll the current directory and print its Gerrit project link."},
		{"logs", "<command> [arguments]", "Search or stream yetwork logs."},
		{"logs query", "<regexp> [query flags]", "Search stored yetwork logs. Query predicates are ANDed. The regexp and -hostmatch use Go regular expressions."},
		{"logs follow", "", "Stream live yetwork logs."},
		{"restart", "yahd", "Restart yahd."},
		{"upgrade", "<canonical-stable-version>", "Upgrade the fleet to a stable version."},
		{"version", "", "Print the installed yah version."},
	}
	if !sandbox {
		topics = append(topics, helpTopic{"fs untrack", "<path>", `Remove an exact YFS mapping (trusted port only). Sandboxes delete
its projection, store, and workspaces unless the new map is empty.`})
	}
	return topics
}

func (t helpTopic) usage() string {
	return strings.TrimSpace("yah " + t.name + " " + t.args)
}

func commandHelp(w io.Writer, name string, brief bool) error {
	topics := helpTopics()
	for _, t := range topics {
		if t.name != name {
			continue
		}
		if brief {
			_, err := fmt.Fprintf(w, "usage: %s\nRun 'yah help %s' for details.\n", t.usage(), name)
			if err != nil {
				return err
			}
			return flag.ErrHelp
		}
		var b strings.Builder
		fmt.Fprintf(&b, "Usage: %s\n\n%s\n", t.usage(), t.text)
		for _, sub := range topics {
			if strings.HasPrefix(sub.name, name+" ") {
				fmt.Fprintf(&b, "\n  %s\n    %s\n", sub.usage(), strings.ReplaceAll(sub.text, "\n", "\n    "))
			}
		}
		if name == "logs" || name == "logs query" {
			b.WriteString("\nQuery flags:\n")
			flags := logQueryFlags(new(supermarket.LogQuery))
			flags.SetOutput(&b)
			flags.PrintDefaults()
		}
		_, err := io.WriteString(w, b.String())
		return err
	}
	return fmt.Errorf("unknown help topic %q; run 'yah help' for available commands", name)
}

func writeHelp(out io.Writer) error {
	var help strings.Builder
	help.WriteString(`Usage:
  yah [flags]
  yah <command> [arguments]
  yah help [command]

Run 'yah help <command>' for details about a command.

Commands:
`)
	for _, t := range helpTopics() {
		if !strings.Contains(t.name, " ") {
			fmt.Fprintf(&help, "  %-10s %s\n", t.name, t.text)
		}
	}
	help.WriteString("\nNonterminal stdin selects headless execution; stdin is one prompt read through EOF.\n\nFlags:\n")
	flags := optionFlags(new(Options))
	flags.SetOutput(&help)
	flags.PrintDefaults()
	help.WriteString(systemPromptHelp)
	_, err := io.WriteString(out, help.String())
	return err
}
