package yah

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"uuid"

	"github.com/muesli/cancelreader"
	"golang.org/x/term"

	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/chat"
	"patel.codes/llm/internal/claude"
	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/debug"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/ratelimit"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/supermarket"
	"patel.codes/llm/internal/tools"
	"patel.codes/llm/internal/tui"
	"patel.codes/llm/internal/yetwork"
	"patel.codes/llm/internal/yfs"
	"tailscale.com/client/local"
)

var errManagedLaunchDirectory = errors.New("cannot launch a main session from the managed jj workspace tree")

// Main runs the command with process-owned streams. emergencyExit, when set,
// must exit the process without returning. Only an interactive Ctrl-C invokes
// it, after terminal teardown and after agent cancellation is requested.
func Main(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, emergencyExit func()) error {
	if len(args) == 1 && args[0] == "help" {
		return writeHelp(stdout)
	}
	if len(args) == 2 && args[0] == "help" && args[1] == "fs" ||
		len(args) >= 2 && args[0] == "fs" && args[len(args)-1] == "--help" {
		_, err := io.WriteString(stdout, filesHelp())
		return err
	}
	if len(args) == 1 && args[0] == "version" {
		_, err := fmt.Fprintf(stdout, "yah %s\n", security.BuildVersion())
		return err
	}
	if len(args) == 1 && args[0] == claude.HookCommand {
		return claude.Hook(stdin, stdout)
	}
	if len(args) > 0 && args[0] == "restart" {
		return restart(ctx, args[1:], stderr)
	}
	if len(args) > 0 && args[0] == "enroll" {
		return enroll(ctx, args[1:], stdout, stderr)
	}
	if len(args) > 0 {
		var command func(context.Context, []string) error
		switch args[0] {
		case "edit":
			command = Edit
		case "clean":
			command = func(ctx context.Context, args []string) error {
				return runClean(ctx, args, managedJJRoot(), stderr)
			}
		case "fs":
			command = FS
		case "auth":
			command = Auth
		case "upgrade":
			command = Upgrade
		}
		if command != nil {
			if err := security.InitializePaths(); err != nil {
				return fmt.Errorf("initialize paths: %w", err)
			}
			return command(ctx, args[1:])
		}
	}
	options, err := parseOptions(args)
	if err == flag.ErrHelp {
		return writeHelp(stdout)
	}
	if err != nil {
		return err
	}
	if err := security.InitializePaths(); err != nil {
		return fmt.Errorf("initialize paths: %w", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("resolve working directory: %w", err)
	}
	root := managedJJRoot()
	if cwd == root || strings.HasPrefix(cwd, root+string(filepath.Separator)) {
		return fmt.Errorf("%w: working directory %q; launch yah from outside %q", errManagedLaunchDirectory, cwd, root)
	}
	return run(ctx, options, stdin, stdout, stderr, emergencyExit)
}

func managedJJRoot() string {
	return filepath.Join(security.Root, "jj")
}

var errCleanArguments = errors.New("clean accepts no flags or operands")

func runClean(ctx context.Context, args []string, root string, output io.Writer) error {
	if len(args) != 0 {
		return errCleanArguments
	}
	var outputErr error
	width := 0
	progress := func(removed int64) {
		line := "cleaned " + humanFileBytes(removed)
		width = max(width, len(line))
		if outputErr == nil {
			_, outputErr = fmt.Fprintf(output, "\r%-*s", width, line)
		}
	}
	progress(0)
	cleanErr := cleanMarkedWorkspaces(ctx, root, progress)
	_, newlineErr := fmt.Fprintln(output)
	return errors.Join(cleanErr, outputErr, newlineErr)
}

func humanFileBytes(removed int64) string {
	value := removed / 1024
	unit := "KiB"
	for _, next := range []string{"MiB", "GiB"} {
		if value < 1024 {
			break
		}
		value /= 1024
		unit = next
	}
	return fmt.Sprintf("%d %s", value, unit)
}

var errOperands = errors.New("yah accepts no operands; pass the prompt on stdin")

func parseOptions(args []string) (Options, error) {
	var options Options
	flags := optionFlags(&options)
	if err := flags.Parse(args); err != nil {
		return options, err
	}
	if flags.NArg() != 0 {
		return options, errOperands
	}
	if options.Append != nil && options.Replace != nil {
		return options, errPromptAppend
	}
	return options, nil
}

func optionFlags(options *Options) *flag.FlagSet {
	flags := flag.NewFlagSet("yah", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&options.Resume, "r", "", "resume a prior session by its session id")
	flags.StringVar(&options.Fork, "fork", "", "fork from source-uuid@through-seq")
	flags.StringVar(&options.UUID, "uuid", "", "create a fresh session with the given canonical UUID (cannot be used with -r or -fork)")
	flags.Func("jsonschema", "give this schema to the model; the headless answer must be one JSON value", func(text string) error {
		options.JSONSchema = new(text)
		return nil
	})
	flags.Func("append", "append literal text to the main system prompt", func(text string) error {
		options.Append = new(text)
		return nil
	})
	flags.Func("replace", "replace the complete main system prompt with literal text", func(text string) error {
		options.Replace = new(text)
		return nil
	})
	flags.StringVar(&options.Model, "model", "", "model slug for fresh sessions (default "+llm.DefaultModelID+")")
	flags.StringVar(&options.Effort, "effort", "", "default reasoning effort for fresh sessions (none, minimal, low, medium, high, xhigh, max; unset uses model default)")
	flags.Usage = func() {}
	return flags
}

func writeHelp(out io.Writer) error {
	var help bytes.Buffer
	help.WriteString("Usage:\n  yah [flags]\n  yah help\n  yah help fs\n\nNonterminal stdin selects headless execution; stdin is one prompt read through EOF.\n\nFlags:\n")
	flags := optionFlags(new(Options))
	flags.SetOutput(&help)
	flags.PrintDefaults()
	help.WriteString(`
Interactive exit:
  Ctrl-C requests cancellation and exits after Bubble Tea's terminal teardown,
  without waiting for operations, agents, shell cleanup, or deregistration.
  Unfinished commands may need manual cleanup.
  /exit stops admission, requests cancellation, and waits for session
  operations and tracked agent work. It reports an error if agent draining
  exceeds 50s; registration and log teardown are separate. Draining does not
  report individual shell cleanup errors or verify every descendant has exited.

Editing:
  yah edit  Edit the current project's standing policy with $EDITOR.
  Edit ~/.config/yah/system.md directly for global policy. YFS shares it,
  custom profiles in ~/.config/yah/sys/*.md, and three files in ~/.claude:
  CLAUDE.md, settings.json, and statusline-command.sh. Use regular files;
  YFS removes symlinks at these paths.

`)
	help.WriteString(filesHelp())
	help.WriteString(systemPromptHelp)
	_, err := help.WriteTo(out)
	return err
}

func filesHelp() string {
	var help strings.Builder
	help.WriteString(`Files:
  yah fs init  Enroll this sandbox home for replication after yahd's next
               start. Each lowercase one-letter home directory except s must
               be absent or empty. Creates ~/s for local scratch.
  yah fs workspace
               From a Gerrit-managed published root or subdirectory, create a
               private jj workspace at its fresh default-branch tip and print
               only the workspace directory.
  yah fs propose
               Fetch the supermarket Gerrit default branch and propose changes
               for Human review. Git uses committed HEAD. jj includes saved
               edits in @ if described, otherwise it proposes @-. Each
               proposed commit needs a Change-Id.
               Stamps Claude-Session when CLAUDECODE=1, otherwise Yah-Session.
               No marker is posted if the selected session ID is unset.
`)
	if os.Getenv("CLAUDECODE") == "1" || os.Getenv("YAH_SESSION") != "" {
		help.WriteString(`  yah fs checkout <num>
               From the matching mapped project, open a default-branch change
               in a private jj workspace and print its path. Edit there and
               run yah fs propose to amend the patch set without rebasing.
`)
	} else {
		help.WriteString(`  yah fs checkout <num>
               Bring a Gerrit change into the current checkout (trusted host).
  yah fs untrack <path>
               Remove an exact YFS mapping (trusted port only). Sandboxes delete
               its projection, store, and workspaces unless the new map is empty.
`)
	}
	help.WriteString(`  yah fs track <name>
               Enroll the current directory and print its Gerrit project link.
  yah clean    Forget and remove workspaces marked for cleanup.
`)
	return help.String()
}

const systemPromptHelp = `
System prompt files:
  Put <!-- yah:template --> alone on the first line of a file to render the
  rest as a Go text/template. Each file opts in independently: the global
  ~/.config/yah/system.md, the project system.md opened by yah edit, and
  custom /system profiles in ~/.config/yah/sys/*.md. Unmarked files and the
  -append and -replace inputs are literal. Standing files are evaluated at
  startup. The global host policy also applies to workers, rendered with
  .Headless=true. Project policy and -append apply only to the main agent.
  Custom profiles render as behavior sections when the main prompt is
  built. Resuming a snapshot created with /fork uses its recorded prompt.
  The -fork flag instead forks at a point in session history and rebuilds
  non-literal prompts from current files.

  Template variables:
    .Headless  True for noninteractive main agents and all workers.
`

func stdinIsTerminal(stdin io.Reader) bool {
	file, ok := stdin.(*os.File)
	return ok && term.IsTerminal(int(file.Fd()))
}

var errEmptyInput = errors.New("headless stdin must contain a non-whitespace prompt")

func readPrompt(ctx context.Context, stdin io.Reader) (text string, err error) {
	if ctx.Err() != nil {
		return "", context.Cause(ctx)
	}
	if file, ok := stdin.(*os.File); ok {
		info, statErr := file.Stat()
		if statErr != nil {
			return "", fmt.Errorf("stat stdin: %w", statErr)
		}
		if info.Mode()&(os.ModeNamedPipe|os.ModeSocket) != 0 || stdinIsTerminal(file) {
			reader, readerErr := cancelreader.NewReader(file)
			if readerErr != nil {
				return "", fmt.Errorf("prepare stdin: %w", readerErr)
			}
			defer func() { err = errors.Join(err, reader.Close()) }()
			canceled := make(chan struct{})
			stop := context.AfterFunc(ctx, func() {
				reader.Cancel()
				close(canceled)
			})
			defer func() {
				if !stop() {
					<-canceled
				}
			}()
			stdin = reader
		}
	}
	data, err := io.ReadAll(stdin)
	if ctx.Err() != nil {
		return "", context.Cause(ctx)
	}
	if err != nil {
		return "", fmt.Errorf("read stdin: %w", err)
	}
	if strings.TrimSpace(string(data)) == "" {
		return "", errEmptyInput
	}
	return string(data), nil
}

const (
	capabilityLoadTimeout = 10 * time.Second
	agentShutdownTimeout  = 15 * time.Second
	// Allow the Bash runner two scope-stop attempts
	// during cancellation, 15s of output draining,
	// and a final scope stop (up to 10s each).
	interactiveAgentShutdownTimeout = 50 * time.Second
)

type forkSpec struct {
	Source  string
	Through uint64
}

func parseForkSpec(spec string) (forkSpec, error) {
	at := strings.LastIndex(spec, "@")
	if at < 0 {
		return forkSpec{}, fmt.Errorf("-fork: missing @: %q", spec)
	}
	source := spec[:at]
	if store.ValidateSessionID(source) != nil {
		return forkSpec{}, fmt.Errorf("-fork: %q is not a canonical session id", source)
	}
	through, err := strconv.ParseUint(spec[at+1:], 10, 64)
	if err != nil || through == 0 {
		return forkSpec{}, fmt.Errorf("-fork: invalid through-seq in %q", spec)
	}
	return forkSpec{Source: source, Through: through}, nil
}

// Options configures a yah session.
type Options struct {
	JSONSchema *string
	Resume     string
	Fork       string
	UUID       string
	Append     *string
	Replace    *string
	Model      string
	Effort     string
}

var (
	errPromptAppend  = errors.New("-append cannot be used with -replace or a persisted literal main prompt")
	errResumeFork    = errors.New("-r and -fork are mutually exclusive")
	errInvalidEffort = errors.New("-effort: invalid reasoning effort")
	errUUIDConflict  = errors.New("-uuid cannot be used with -r or -fork")
)

func run(ctx context.Context, options Options, stdin io.Reader, stdout, stderr io.Writer, emergencyExit func()) error {
	effort := llm.Effort(options.Effort)
	if effort != "" && !effort.Valid() {
		return fmt.Errorf("%w: %q", errInvalidEffort, options.Effort)
	}
	if options.Resume != "" && options.Fork != "" {
		return errResumeFork
	}
	if options.UUID != "" {
		if options.Resume != "" || options.Fork != "" {
			return errUUIDConflict
		}
		if err := store.ValidateSessionID(options.UUID); err != nil {
			return fmt.Errorf("-uuid: %w", err)
		}
	}

	headless := !stdinIsTerminal(stdin)
	if options.JSONSchema != nil && !headless {
		return errors.New("-jsonschema requires headless execution")
	}
	input := ""
	if headless {
		var err error
		input, err = readPrompt(ctx, stdin)
		if err != nil {
			return err
		}
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}

	services, err := resolveRuntimeServices(ctx, new(local.Client))
	if err != nil {
		return err
	}
	models, err := llm.NewRegistry(services.proxyURL)
	if err != nil {
		return err
	}
	root := security.SessionsDir

	var (
		sessionID string
		lock      *os.File
	)
	switch {
	case options.Fork != "":
		spec, err := parseForkSpec(options.Fork)
		if err != nil {
			return err
		}
		sessionID, lock, err = publishFork(root, spec)
		if err != nil {
			return err
		}
		options.Resume = sessionID
	case options.Resume != "":
		sessionID = options.Resume
		if _, err := store.Open(root, sessionID); err != nil {
			return fmt.Errorf("resume: %w", err)
		}
		lock, err = lockSession(filepath.Join(root, sessionID), sessionID)
	default:
		sessionID = options.UUID
		if sessionID == "" {
			sessionID = uuid.NewV7().String()
		}
		lock, err = claimSession(root, sessionID)
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	security.SetSession(sessionID)

	var answer bytes.Buffer
	output := stdout
	if options.JSONSchema != nil {
		input += "\n\nReturn the final answer as one JSON value matching this schema, without Markdown or other text:\n" + *options.JSONSchema
		output = &answer
	}
	argv, err := runSession(ctx, options, &Params{
		Input:       input,
		Output:      output,
		Diagnostics: stderr,
		Models:      models,
		SessionID:   sessionID,
		Headless:    headless,
		Resume:      options.Resume != "",
		Append:      options.Append,
		Replace:     options.Replace,
		Services:    services,

		emergencyExit: emergencyExit,
	})
	if err != nil {
		return err
	}
	if argv != nil {
		// Successful exec does not run defers.
		// Session cleanup has already finished;
		// exec closes the close-on-exec lock
		// descriptor.
		if err := ctx.Err(); err != nil {
			return err
		}
		return syscall.Exec(argv[0], argv, os.Environ())
	}
	if options.JSONSchema != nil {
		return writeJSONAnswer(stdout, answer.Bytes())
	}
	return nil
}

func writeJSONAnswer(out io.Writer, answer jsontext.Value) error {
	if !answer.IsValid() {
		return errors.New("expected exactly one JSON value in the final answer")
	}
	_, err := out.Write(answer)
	return err
}

func claimSession(root, id string) (*os.File, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("create sessions root: %w", err)
	}
	// The directory, not the journal or lock
	// file, decides whether the ID is new.
	dir := filepath.Join(root, id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, fmt.Errorf("claim session %s: %w", id, err)
	}
	return lockSession(dir, id)
}

func runSession(ctx context.Context, options Options, params *Params) (_ []string, err error) {
	var flushLogs func() error
	defer func() {
		if reapErr := markSessionWorkspacesForReap(managedJJRoot(), params.SessionID); reapErr != nil {
			err = errors.Join(err, fmt.Errorf("mark session workspaces for cleanup: %w", reapErr))
		}
		err = finishSession(err, flushLogs)
	}()

	// Fresh-versus-existing is decided under the session lock.
	_, openErr := store.Open(security.SessionsDir, params.SessionID)
	fresh := errors.Is(openErr, store.ErrNotFound)
	if openErr != nil && !fresh {
		return nil, fmt.Errorf("open session store: %w", openErr)
	}
	if fresh {
		params.Model, err = resolveModel(params.Models, options.Model, llm.Effort(options.Effort))
		if err != nil {
			return nil, err
		}
	}
	if options.Fork != "" {
		spec, _ := parseForkSpec(options.Fork)
		params.Prefill = extractPrefill(security.SessionsDir, spec)
	}

	flushLogs, err = initLog(ctx, security.SessionLocalLog, params.Services.logsURL)
	if err != nil {
		return nil, err
	}
	slog.Info("yah: starting")

	forkReq, err := start(ctx, params)
	if err != nil {
		return nil, err
	}
	if forkReq != nil {
		spec := fmt.Sprintf("%s@%d", forkReq.SourceSession, forkReq.ThroughSeq)
		exe, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("yah: os.Executable: %w", err)
		}
		argv := []string{exe}
		if options.Append != nil {
			argv = append(argv, "-append", *options.Append)
		}
		argv = append(argv, "-fork", spec)
		slog.Info("yah: exec fork", "argv", argv)
		return argv, nil
	}
	hintOutput := params.Output
	if params.Headless {
		hintOutput = params.Diagnostics
	}
	if _, err := io.WriteString(hintOutput, "yah -r "+params.SessionID+"\n"); err != nil {
		return nil, fmt.Errorf("write resume hint: %w", err)
	}
	return nil, nil
}

func publishFork(root string, spec forkSpec) (string, *os.File, error) {
	sourceDir := filepath.Join(root, spec.Source)
	sourceLock, err := lockSession(sourceDir, spec.Source)
	if err != nil {
		return "", nil, fmt.Errorf("-fork: acquire source lock: %w", err)
	}
	defer sourceLock.Close()
	source, err := store.Open(root, spec.Source)
	if err != nil {
		return "", nil, fmt.Errorf("-fork: open source: %w", err)
	}
	childID := uuid.NewV7().String()
	childLock, err := lockSession(filepath.Join(root, childID), childID)
	if err != nil {
		return "", nil, fmt.Errorf("-fork: acquire child lock: %w", err)
	}
	child, err := source.PublishRewind(spec.Through, childID)
	if err != nil {
		childLock.Close()
		return "", nil, fmt.Errorf("-fork: publish child: %w", err)
	}
	return child.Session(), childLock, nil
}

func extractPrefill(root string, spec forkSpec) string {
	source, err := store.Open(root, spec.Source)
	if err != nil {
		return ""
	}
	replay, err := source.Replay()
	if err != nil {
		return ""
	}
	for _, rec := range replay.Records {
		if rec.Seq > spec.Through && rec.Type == store.RecordMessage && rec.Role == llm.RoleUser {
			var msg llm.Message
			if json.Unmarshal(rec.Msg, &msg) == nil {
				return msg.Text
			}
		}
	}
	return ""
}

func lockSession(sessionDir, sessionID string) (*os.File, error) {
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		return nil, fmt.Errorf("create session dir: %w", err)
	}
	lockPath := filepath.Join(sessionDir, "yah.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open session lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("session %s already owned by another yah process: %w", sessionID, err)
		}
		return nil, fmt.Errorf("flock session lock: %w", err)
	}
	return f, nil
}

// Params configures the main-agent session runtime.
type Params struct {
	Input       string
	Output      io.Writer
	Diagnostics io.Writer
	Model       *llm.Model
	Models      *llm.Registry
	SessionID   string
	Headless    bool
	Resume      bool
	Append      *string
	Replace     *string
	Prefill     string
	Services    runtimeServices

	emergencyExit func()
}

func start(ctx context.Context, params *Params) (result *tui.ForkRequest, err error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("resolve working directory: %w", err)
	}
	slog.Debug("start: cwd resolved", "cwd", cwd)
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("resolve home: %w", err)
	}
	appendText := ""
	if params.Append != nil {
		appendText = *params.Append
	}
	policy, err := loadStandingPolicy(home, cwd, appendText, params.Headless)
	if err != nil {
		return nil, fmt.Errorf("load standing policy: %w", err)
	}
	standingPolicy := policy.String()

	sessionStore, err := store.NewStore(security.SessionsDir)
	if err != nil {
		return nil, fmt.Errorf("create session store: %w", err)
	}
	conv, err := sessionStore.OpenMain(params.SessionID)
	fresh := errors.Is(err, store.ErrNotFound)
	if err != nil && !fresh {
		return nil, fmt.Errorf("open session store: %w", err)
	}
	if fresh && params.Resume {
		return nil, fmt.Errorf("resume: session %q disappeared: %w", params.SessionID, store.ErrNotFound)
	}

	capabilityCtx, cancelCapabilities := context.WithTimeout(ctx, capabilityLoadTimeout)
	llmCat, err := llm.LoadCatalog(capabilityCtx, params.Models, http.DefaultClient)
	cancelCapabilities()
	if err != nil {
		return nil, fmt.Errorf("load model catalog from %s/v1/models (timeout %s): %w", params.Services.proxyURL, capabilityLoadTimeout, err)
	}
	curator, err := agent.ActiveCuratorSettings(params.Models)
	if err != nil {
		return nil, fmt.Errorf("configure curator: %w", err)
	}
	reportClient := debug.NewReportingHTTPClient()
	deposit := corpusDeposit(sessionStore.Root(), reportClient, params.Services.retrievalURL+"/debug", params.SessionID)
	ignoredProviders := llm.ParseIgnoredProviders(os.Getenv("YAH_IGNORED_PROVIDERS"))
	turnTimeout, err := agent.ParseMainAgentTimeout(os.Getenv("YAH_MAIN_AGENT_TIMEOUT"))
	if err != nil {
		return nil, err
	}
	toolSet := buildTools(params.SessionID, &buildToolsDeps{
		llmCatalog:       llmCat,
		models:           params.Models,
		sessionStore:     sessionStore,
		standingPolicy:   policy,
		curator:          curator,
		services:         params.Services,
		ignoredProviders: ignoredProviders,
	})
	slog.Debug("start: base tools built", "count", len(toolSet))
	toolNames, err := agent.RegisteredToolNames(toolSet)
	if err != nil {
		return nil, err
	}
	var (
		replay      *store.Replay
		baseline    store.RuntimeBaseline
		promptParts *cortex.Parts
	)
	if fresh {
		promptParts = &cortex.Parts{}
		if params.Replace == nil {
			promptParts, err = agent.MainPromptParts(params.Model.Personality, toolNames, standingPolicy, params.Headless, "")
			if err != nil {
				return nil, err
			}
		}
		baseline = store.RuntimeBaseline{Inference: inferenceSettings(params.Model, promptParts.String()), Curator: curator}
	} else {
		replay, err = conv.Replay()
		if err != nil {
			return nil, fmt.Errorf("replay session: %w", err)
		}
		baseline, promptParts, err = agent.Resume(agent.ResumeParams{
			Curator:          curator,
			Replay:           replay,
			PromptNames:      toolNames,
			StandingPolicy:   standingPolicy,
			Models:           params.Models,
			Headless:         params.Headless,
			SkipPromptRender: params.Replace != nil,
		})
		if err != nil {
			return nil, err
		}
	}
	promptParts, err = applyPromptOptions(conv, &baseline, promptParts, params.Append, params.Replace)
	if err != nil {
		return nil, err
	}
	if fresh {
		conv, err = sessionStore.CreateMain(params.SessionID, baseline)
		if err != nil {
			return nil, fmt.Errorf("create session baseline: %w", err)
		}
	}
	var (
		initialRecords []store.Record
		initialHistory []llm.Message
	)
	if replay != nil {
		initialRecords = replay.Records
		initialHistory, err = decodeHistory(replay)
		if err != nil {
			return nil, err
		}
	}
	claudeQuotaURL := params.Services.retrievalURL + "/claude/quota"
	agentCtx, cancelAgent := context.WithCancelCause(ctx)
	defer cancelAgent(nil)
	events := tui.NewEventSink()
	a, err := agent.New(agentCtx, &agent.Params{
		FeedbackURL:      params.Services.retrievalURL + "/feedback",
		ClaudeQuotaURL:   claudeQuotaURL,
		Inference:        &baseline.Inference,
		PromptPolicy:     baseline.PromptPolicy,
		SystemProfile:    baseline.SystemProfile,
		ForkSession:      replay != nil && replay.Origin != nil && replay.Origin.Cause == store.CauseFork,
		SpeedMode:        baseline.ForkSpeed,
		SpeedRecursive:   baseline.ForkSpeedRecursive,
		Curator:          baseline.Curator,
		HTTPClient:       &http.Client{},
		Tools:            toolSet,
		InitialRecords:   initialRecords,
		InitialHistory:   initialHistory,
		IgnoredProviders: ignoredProviders,
		Models:           params.Models,
		Catalog:          llmCat,
		Persister:        conv,
		Sink:             events.Publish,
		SessionID:        params.SessionID,
		Root:             cwd,
		ProjectLocation:  policy.location,
		Runtime:          security.SessionDir,
		TurnTimeout:      turnTimeout,
		BugReportDeposit: deposit,
		BugReportURL:     params.Services.proxyURL + "/gh/repos/thatnealpatel/yah/issues",
		StandingPolicy:   standingPolicy,
		Headless:         params.Headless,
	})
	if err != nil {
		return nil, err
	}
	initialStatus := a.InitialRuntimeStatus()

	var p tui.Params
	p.Headless = params.Headless
	p.Prefill = params.Prefill
	p.QuotaURL = params.Services.quotaURL
	p.ClaudeQuotaURL = claudeQuotaURL
	p.UsageURL = params.Services.usageURL
	p.Events = events
	p.InitialStatus = initialStatus
	p.Feedback = feedbackFunc(reportClient, params.Services.retrievalURL+"/feedback", params.SessionID, deposit)
	displays := displayRegistry(toolSet)
	p.Tools = displays
	estimateTokens := cortex.EstimateTokens
	p.PromptBreakdown = policy.tokenBreakdown(*promptParts, estimateTokens)
	shutdownTimeout := agentShutdownTimeout
	p.OnInteractiveExit = func(exit tui.InteractiveExit) {
		// Context cancellation reaches workers
		// even if the owner is blocked.
		cancelAgent(agent.ErrClosed)
		if exit == tui.ExitEmergency && params.emergencyExit != nil {
			params.emergencyExit()
		}
		shutdownTimeout = interactiveAgentShutdownTimeout
	}
	uiSession := tui.NewSession(a, params.SessionID, cwd, p)
	browser := chat.NewHandler(uiSession, conv, displays)
	agentDone := make(chan error, 1)
	go func() { agentDone <- a.Run(agentCtx) }()
	defer func() {
		if shutdownErr := shutdownSessionAgent(agentCtx, a, agentDone, shutdownTimeout); shutdownErr != nil {
			err = errors.Join(err, fmt.Errorf("shut down session agent: %w", shutdownErr))
		}
	}()

	stop, webURL, err := setupSessionRegistration(ctx, &sessionRegistrationParams{
		Session:   params.SessionID,
		ProxyAddr: params.Services.proxyAddr,
		Worker:    uiSession,
		Chat:      browser,
	})
	if err != nil {
		return nil, err
	}
	uiSession.SetWebURL(webURL)
	defer func() {
		if stopErr := stop(); stopErr != nil {
			err = errors.Join(err, fmt.Errorf("stop session registration: %w", stopErr))
		}
	}()
	if params.Headless {
		err = uiSession.RunHeadless(ctx, params.Input, params.Output)
	} else {
		result, err = uiSession.Run(ctx)
	}
	return result, err
}

func shutdownSessionAgent(agentCtx context.Context, a *agent.Agent, agentDone <-chan error, timeout time.Duration) error {
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(agentCtx), timeout)
	defer cancel()
	request := &agent.ShutdownRequest{
		Cancel:   true,
		Cause:    agent.ErrClosed,
		Response: make(chan error, 1),
	}
	shutdownErr := a.Ask(shutdownCtx, request)
	if errors.Is(shutdownErr, agent.ErrClosed) && context.Cause(agentCtx) == agent.ErrClosed {
		// Interactive cancellation can finish
		// the agent before request delivery.
		shutdownErr = nil
	} else if shutdownErr == nil {
		select {
		case shutdownErr = <-request.Response:
		case <-shutdownCtx.Done():
			shutdownErr = context.Cause(shutdownCtx)
		}
	}
	select {
	case runErr := <-agentDone:
		return errors.Join(shutdownErr, runErr)
	case <-shutdownCtx.Done():
		return errors.Join(shutdownErr, context.Cause(shutdownCtx))
	}
}

func applyPromptOptions(journal *store.Journal, baseline *store.RuntimeBaseline, parts *cortex.Parts, appendText, replacement *string) (*cortex.Parts, error) {
	if appendText != nil && (replacement != nil || baseline.PromptPolicy == store.PromptLiteral) {
		return nil, errPromptAppend
	}
	if replacement == nil {
		return parts, nil
	}
	if journal != nil {
		if err := journal.AppendSystemPromptPolicy(*replacement, store.PromptLiteral); err != nil {
			return nil, fmt.Errorf("persist replacement prompt: %w", err)
		}
	}
	baseline.Inference.SystemPrompt = *replacement
	baseline.PromptPolicy = store.PromptLiteral
	baseline.SystemProfile = ""
	return &cortex.Parts{Base: *replacement}, nil
}

func inferenceSettings(model *llm.Model, systemPrompt string) store.InferenceSettings {
	return store.InferenceSettings{
		Model: *model,
		Sampling: store.Sampling{
			Temperature: new(model.Temperature),
			TopP:        model.TopP,
			TopK:        model.TopK,
			MinP:        model.MinP,
		},
		Effort:         model.Effort,
		ThinkingBudget: model.ThinkingBudget,
		SystemPrompt:   systemPrompt,
	}
}

type runtimeServices struct {
	proxyAddr    string
	proxyURL     string
	retrievalURL string
	logsURL      string
	quotaURL     string
	usageURL     string
}

func resolveRuntimeServices(ctx context.Context, client yetwork.StatusClient) (runtimeServices, error) {
	status, err := client.Status(ctx)
	if err != nil {
		return runtimeServices{}, fmt.Errorf("read visible Tailscale peers: %w", err)
	}
	proxyAddr, err := yetwork.ServiceAddress(status, security.TagProxy, security.UntrustedPort)
	if err != nil {
		return runtimeServices{}, err
	}
	supermarketAddr, err := yetwork.ServiceAddress(status, security.TagSupermarket, security.UntrustedPort)
	if err != nil {
		return runtimeServices{}, err
	}
	proxyURL := (&url.URL{Scheme: "http", Host: proxyAddr}).String()
	retrievalURL := (&url.URL{Scheme: "http", Host: supermarketAddr}).String()
	return runtimeServices{
		proxyAddr:    proxyAddr,
		proxyURL:     proxyURL,
		retrievalURL: retrievalURL,
		logsURL: (&url.URL{
			Scheme: "http",
			Host:   supermarketAddr,
			Path:   security.PathLogs,
		}).String(),
		quotaURL: (&url.URL{
			Scheme: "http",
			Host:   proxyAddr,
			Path:   "/codex/quotas",
		}).String(),
		usageURL: (&url.URL{
			Scheme: "http",
			Host:   supermarketAddr,
			Path:   "/usage",
		}).String(),
	}, nil
}

func resolveModel(models *llm.Registry, modelID string, effort llm.Effort) (*llm.Model, error) {
	if models == nil {
		return nil, agent.ErrModelsUnavailable
	}
	if modelID == "" {
		modelID = llm.DefaultModelID
	}
	model, err := models.Lookup(modelID)
	if err != nil {
		return nil, fmt.Errorf("-model %q: %w", modelID, err)
	}
	if effort != "" {
		model.Effort = effort
	}
	return model, nil
}

func initLog(ctx context.Context, logPath string, remoteURL string) (func() error, error) {
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return nil, fmt.Errorf("create logs dir: %w", err)
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open log file: %w", err)
	}
	logger, stop := supermarket.NewLogger(ctx, f, "yah", supermarket.LoggerOptions{
		Debug:     true,
		RemoteURL: remoteURL,
		Client:    &http.Client{Timeout: 5 * time.Second},
	})
	previous := slog.Default()
	logOutput, logFlags := log.Writer(), log.Flags()
	slog.SetDefault(logger.With("rev", security.BuildVersion()))
	return func() error {
		slog.SetDefault(previous)
		log.SetOutput(logOutput)
		log.SetFlags(logFlags)
		stop()
		return errors.Join(f.Sync(), f.Close())
	}, nil
}

type buildToolsDeps struct {
	llmCatalog       *llm.Catalog
	models           *llm.Registry
	sessionStore     *store.Store
	standingPolicy   standingPolicy
	curator          *store.InferenceSettings
	services         runtimeServices
	ignoredProviders []string
}

// feedbackFunc requires a successful corpus deposit before recording feedback.
// Known limitation: Changes only to ancillary files, such as logs, can cause
// a non-advancing deposit conflict and prevent feedback from being recorded.
// This edge case is accepted.
func feedbackFunc(client *http.Client, feedbackURL, sessionID string, deposit tools.DepositFunc) func(context.Context, string) (string, error) {
	return func(ctx context.Context, text string) (string, error) {
		feedback := debug.Feedback{
			SessionID: sessionID,
			Feedback:  text,
		}
		archiveURL, err := deposit(ctx)
		if err != nil {
			return "", fmt.Errorf("feedback not recorded; corpus upload failed: %w", err)
		}
		if err := debug.PostFeedback(ctx, client, feedbackURL, feedback); err != nil {
			return archiveURL, fmt.Errorf("corpus uploaded; feedback report failed: %w", err)
		}
		return archiveURL, nil
	}
}

func finishSession(err error, flushLogs func() error) error {
	if flushLogs == nil {
		return err
	}
	if err != nil {
		slog.Error("yah: terminating", "err", err)
	} else {
		slog.Info("yah: terminating")
	}
	if flushErr := flushLogs(); flushErr != nil {
		err = errors.Join(err, fmt.Errorf("close session log: %w", flushErr))
	}
	return err
}

func corpusDeposit(root string, client *http.Client, debugDepositURL, sessionID string) tools.DepositFunc {
	return func(ctx context.Context) (string, error) {
		return debug.PostCorpus(ctx, client, debugDepositURL, sessionID, debug.CorpusPaths{
			Sessions:  root,
			Downloads: security.DownloadsDir,
		})
	}
}

func buildTools(sessionID string, d *buildToolsDeps) []tools.Tool {
	lim := ratelimit.New(time.Second)

	proxyClient := &http.Client{}
	proxyURL, err := url.Parse(d.services.proxyURL)
	if err != nil {
		panic(err)
	}

	bash := tools.BashTool()
	bash.PrepareLakeBuild = func(ctx context.Context, dir string) error {
		return yfs.PrepareWorkspaceLake(ctx, security.HomeDir, dir)
	}
	base := append(
		tools.FileTools(),
		bash,
		tools.FetchTool(sessionID, lim, tools.NewFetchHTTPClient()),
		tools.ArxivTool(sessionID, ratelimit.New(time.Second), tools.NewArxivHTTPClient(), 100<<20),
		tools.YtopTool(),
	)
	base = append(base, tools.SearchTool(proxyClient, proxyURL.JoinPath("search").String()), tools.OpenAlexTool(proxyClient, proxyURL.JoinPath("openalex").String()))
	think := agent.ThinkTool(sessionID, d.services.proxyURL, d.models, d.llmCatalog, proxyClient, d.ignoredProviders)
	base = append(base, think)
	allowed := tools.ParseToolNames(os.Getenv("YAH_TOOLS"))
	base = tools.FilterTools(base, allowed)
	sub := agent.SubagentTool(&agent.SubagentConfig{
		Curator:    d.curator,
		HostPolicy: d.standingPolicy.workerHost,
		ChildTools: base,
		Store:      d.sessionStore,
	})
	slog.Debug("buildTools: appending subagent tool", "name", sub.Definition().Name)
	out := append(base, tools.FilterTools([]tools.Tool{sub, tools.MessageTool(), tools.TaskTool()}, allowed)...)
	slog.Debug("buildTools: returning tool set", "count", len(out))
	return out
}

func displayRegistry(ts []tools.Tool) map[string]tools.Display {
	m := make(map[string]tools.Display, len(ts))
	for _, t := range ts {
		def := t.Definition()
		m[def.Name] = tools.Display{
			Verb:      def.Verb,
			Formatter: def.Formatter,
		}
	}
	return m
}

func decodeHistory(replay *store.Replay) ([]llm.Message, error) {
	msgs := make([]llm.Message, 0, len(replay.Messages))
	for _, record := range replay.Messages {
		var message llm.Message
		if err := json.Unmarshal(record.Msg, &message, json.RejectUnknownMembers(true)); err != nil {
			return nil, fmt.Errorf("decode session message %d: %w", record.Seq, err)
		}
		msgs = append(msgs, message)
	}
	return msgs, nil
}
