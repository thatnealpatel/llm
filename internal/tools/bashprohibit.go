package tools

import (
	"path"
	"strings"

	"mvdan.cc/sh/v3/shell"
	"mvdan.cc/sh/v3/syntax"
)

// isProhibited reports whether cmd
// invokes a command that agents may
// never run.
func isProhibited(cmd string) bool {
	const prohibitedScriptLimit = 64
	scripts := []string{cmd}
	for parsed := 0; len(scripts) > 0; parsed++ {
		if parsed == prohibitedScriptLimit {
			return true
		}
		script := scripts[0]
		scripts = scripts[1:]

		file, err := syntax.NewParser().Parse(strings.NewReader(script), "")
		if err != nil {
			continue
		}

		found := false
		syntax.Walk(file, func(node syntax.Node) bool {
			if found {
				return false
			}
			call, ok := node.(*syntax.CallExpr)
			if !ok {
				return true
			}
			blocked, nested := prohibitedCall(call)
			found = blocked
			scripts = append(scripts, nested...)
			return !found
		})
		if found {
			return true
		}
	}
	return false
}

func prohibitedCall(call *syntax.CallExpr) (bool, []string) {
	args := call.Args
	for len(args) > 0 {
		name, ok := literalWord(args[0])
		if !ok {
			return false, nil
		}
		if prohibitedExecutable(name) {
			return true, nil
		}

		switch base := path.Base(path.Clean(name)); base {
		case "bash", "dash", "ksh", "mksh", "sh", "zsh":
			if script, ok := shellCommandString(args[1:]); ok {
				return false, []string{script}
			}
			return false, nil
		case "eval":
			if script, ok := joinedLiteralWords(args[1:]); ok {
				return false, []string{script}
			}
			return false, nil
		case "env":
			if script, ok := envSplitCommand(args[1:]); ok {
				return false, []string{script}
			}
			args = envCommandArgs(args[1:])
		case "find":
			return prohibitedFindCommands(args[1:])
		case "command":
			args = commandCommandArgs(args[1:])
		case "exec", "nice", "nohup", "setsid", "stdbuf", "sudo", "time":
			args = runnerCommandArgs(base, args[1:])
		case "timeout":
			args = runnerCommandArgs(base, args[1:])
			if len(args) < 2 {
				return false, nil
			}
			args = args[1:]
		case "xargs":
			args = runnerCommandArgs(base, args[1:])
		default:
			return false, nil
		}
	}
	return false, nil
}

func literalWord(word *syntax.Word) (string, bool) {
	for _, part := range word.Parts {
		switch part := part.(type) {
		case *syntax.Lit, *syntax.SglQuoted:
		case *syntax.DblQuoted:
			for _, inner := range part.Parts {
				if _, ok := inner.(*syntax.Lit); !ok {
					return "", false
				}
			}
		default:
			return "", false
		}
	}

	var source strings.Builder
	if err := syntax.NewPrinter().Print(&source, word); err != nil {
		return "", false
	}
	fields, err := shell.Fields(source.String(), emptyEnvironment)
	if err != nil || len(fields) != 1 {
		return "", false
	}
	return fields[0], true
}

func emptyEnvironment(string) string { return "" }

func prohibitedExecutable(name string) bool {
	clean := path.Clean(name)
	return clean == "/proc/self/exe" || path.Base(clean) == "ssh"
}

func shellCommandString(args []*syntax.Word) (string, bool) {
	for i := 0; i < len(args); i++ {
		word, ok := literalWord(args[i])
		if !ok || word == "--" || word == "-" || !strings.HasPrefix(word, "-") {
			return "", false
		}
		if word == "-O" || word == "-o" {
			i++
			continue
		}
		if !strings.HasPrefix(word, "--") && strings.Contains(word[1:], "c") {
			if i+1 >= len(args) {
				return "", false
			}
			return literalWord(args[i+1])
		}
	}
	return "", false
}

func joinedLiteralWords(words []*syntax.Word) (string, bool) {
	parts := make([]string, len(words))
	for i, word := range words {
		part, ok := literalWord(word)
		if !ok {
			return "", false
		}
		parts[i] = part
	}
	return strings.Join(parts, " "), len(parts) > 0
}

func envSplitCommand(args []*syntax.Word) (string, bool) {
	for i := 0; i < len(args); i++ {
		word, ok := literalWord(args[i])
		if !ok || word == "--" || word == "-" || !strings.HasPrefix(word, "-") {
			return "", false
		}

		option := parseEnvOption(word)
		if !option.valid || option.noCommand {
			return "", false
		}
		if option.name == "-S" || option.name == "--split-string" {
			split := option.value
			if !option.attached {
				i++
				if i >= len(args) {
					return "", false
				}
				split, ok = literalWord(args[i])
				if !ok {
					return "", false
				}
			}

			fields, err := shell.Fields(split, emptyEnvironment)
			if err != nil || len(fields) == 0 {
				return "", false
			}
			fields = append([]string{"env"}, fields...)
			for _, arg := range args[i+1:] {
				field, ok := literalWord(arg)
				if !ok {
					break
				}
				fields = append(fields, field)
			}
			return quoteCommand(fields)
		}
		if option.takesValue && !option.attached {
			i++
		}
	}
	return "", false
}

type envOption struct {
	name       string
	value      string
	attached   bool
	valid      bool
	noCommand  bool
	takesValue bool
}

func parseEnvOption(word string) envOption {
	if strings.HasPrefix(word, "--") {
		name, value, attached := strings.Cut(word, "=")
		option := envOption{
			name:     name,
			value:    value,
			attached: attached,
			valid:    true,
		}
		switch name {
		case "--chdir", "--split-string", "--unset":
			option.takesValue = true
		case "--block-signal", "--debug", "--default-signal", "--ignore-environment",
			"--ignore-signal", "--list-signal-handling":
			if attached && (name == "--debug" || name == "--ignore-environment" || name == "--list-signal-handling") {
				return envOption{}
			}
		case "--help", "--null", "--version":
			if attached {
				return envOption{}
			}
			option.noCommand = true
		default:
			return envOption{}
		}
		return option
	}

	option := envOption{valid: true}
	for i := 1; i < len(word); i++ {
		option.name = word[i : i+1]
		switch option.name {
		case "i", "v":
		case "0":
			option.noCommand = true
		case "C", "S", "u":
			option.name = "-" + option.name
			option.takesValue = true
			option.value = word[i+1:]
			option.attached = option.value != ""
			return option
		default:
			return envOption{}
		}
	}
	return option
}

func quoteCommand(fields []string) (string, bool) {
	words := make([]string, len(fields))
	for i, field := range fields {
		word, err := syntax.Quote(field, syntax.LangBash)
		if err != nil {
			return "", false
		}
		words[i] = word
	}
	return strings.Join(words, " "), true
}

func envCommandArgs(args []*syntax.Word) []*syntax.Word {
	for len(args) > 0 {
		word, ok := literalWord(args[0])
		if !ok {
			return nil
		}
		if word == "--" {
			args = args[1:]
			break
		}
		if word == "-" {
			args = args[1:]
			continue
		}
		if !strings.HasPrefix(word, "-") {
			break
		}

		option := parseEnvOption(word)
		if !option.valid || option.noCommand {
			return nil
		}
		args = args[1:]
		if option.takesValue && !option.attached {
			if len(args) == 0 {
				return nil
			}
			args = args[1:]
		}
	}
	for len(args) > 0 {
		word, ok := literalWord(args[0])
		if !ok {
			return nil
		}
		if !strings.Contains(word, "=") {
			break
		}
		args = args[1:]
	}
	return args
}

func prohibitedFindCommands(args []*syntax.Word) (bool, []string) {
	var scripts []string
	for i := 0; i < len(args); i++ {
		word, ok := literalWord(args[i])
		if !ok {
			continue
		}
		switch word {
		case "-exec", "-execdir", "-ok", "-okdir":
		default:
			continue
		}

		end := i + 1
		for ; end < len(args); end++ {
			word, ok := literalWord(args[end])
			if ok && (word == ";" || word == "+") {
				break
			}
		}
		if end == len(args) || end == i+1 {
			continue
		}
		blocked, nested := prohibitedCall(&syntax.CallExpr{Args: args[i+1 : end]})
		if blocked {
			return true, nil
		}
		scripts = append(scripts, nested...)
		i = end
	}
	return false, scripts
}

func commandCommandArgs(args []*syntax.Word) []*syntax.Word {
	for _, arg := range args {
		word, ok := literalWord(arg)
		if !ok || word == "--" || !strings.HasPrefix(word, "-") {
			break
		}
		if strings.ContainsAny(strings.TrimPrefix(word, "-"), "vV") {
			return nil
		}
	}
	return runnerCommandArgs("command", args)
}

func runnerCommandArgs(runner string, args []*syntax.Word) []*syntax.Word {
	for len(args) > 0 {
		word, ok := literalWord(args[0])
		if !ok {
			return nil
		}
		if word == "--" {
			return args[1:]
		}
		if word == "-" || !strings.HasPrefix(word, "-") {
			return args
		}

		option, attached := runnerOption(runner, word)
		args = args[1:]
		if runnerOptionTakesValue(runner, option) && !attached {
			if len(args) == 0 {
				return nil
			}
			args = args[1:]
		}
	}
	return nil
}

func runnerOption(runner, word string) (string, bool) {
	if strings.HasPrefix(word, "--") {
		if option, _, ok := strings.Cut(word, "="); ok {
			return option, true
		}
		return word, false
	}
	for i := 1; i < len(word); i++ {
		option := "-" + word[i:i+1]
		if runnerOptionTakesValue(runner, option) {
			return option, i+1 < len(word)
		}
	}
	return word, false
}

func runnerOptionTakesValue(runner, option string) bool {
	switch runner {
	case "exec":
		return option == "-a"
	case "nice":
		return option == "-n" || option == "--adjustment"
	case "stdbuf":
		switch option {
		case "-e", "-i", "-o", "--error", "--input", "--output":
			return true
		}
	case "sudo":
		switch option {
		case "-a", "-C", "-D", "-g", "-h", "-p", "-R", "-r", "-T", "-t", "-u",
			"--auth-type", "--chdir", "--chroot", "--close-from", "--command-timeout",
			"--group", "--host", "--other-user", "--prompt", "--role", "--type", "--user":
			return true
		}
	case "time":
		return option == "-f" || option == "-o" || option == "--format" || option == "--output"
	case "timeout":
		return option == "-k" || option == "-s" || option == "--kill-after" || option == "--signal"
	case "xargs":
		switch option {
		case "-a", "-d", "-E", "-I", "-L", "-n", "-P", "-s",
			"--arg-file", "--delimiter", "--eof", "--max-args", "--max-chars",
			"--max-lines", "--max-procs", "--replace":
			return true
		}
	}
	return false
}
