// Package store provides strict
// append-only session journals.
//
// Parsed journal data is immutable: every
// read re-parses from disk, so returned
// records, replays, and snapshots are
// freshly decoded and never shared with
// the store. Callers may retain them
// but must not mutate them or the data
// reachable through them. Raw bytes
// passed to Append* methods are cloned
// on entry; all other inputs are encoded
// before the call returns.
package store

import (
	"bufio"
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
	"uuid"

	"golang.org/x/sys/unix"

	"patel.codes/llm/internal/claude"
	"patel.codes/llm/internal/dispatch"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/security"
)

const (
	mainFile  = "main.jsonl"
	agentsDir = "agents"
)

var (
	ErrInvalid           = errors.New("store: invalid journal")
	ErrExists            = errors.New("store: journal already exists")
	ErrNotFound          = errors.New("store: journal not found")
	ErrBoundary          = errors.New("store: invalid journal boundary")
	ErrUnit              = errors.New("store: invalid transcript unit")
	ErrMissingBaseline   = errors.New("store: missing baseline")
	ErrPublished         = errors.New("store: publication failed")
	ErrPoisoned          = errors.New("store: journal poisoned by prior I/O error")
	ErrStaleHead         = errors.New("store: stale journal head")
	ErrDispatchCreation  = errors.New("store: dispatch creation failed")
	ErrDispatchAmbiguous = errors.New("store: ambiguous dispatch candidate")
	ErrLeaseBusy         = errors.New("store: journal lease busy")
)

// DispatchCreationError hides candidate
// identity until dispatch creation
// commits.
type DispatchCreationError struct {
	cause error
}

func (e *DispatchCreationError) Error() string { return ErrDispatchCreation.Error() }
func (e *DispatchCreationError) Unwrap() error { return e.cause }
func (e *DispatchCreationError) Is(target error) bool {
	return target == ErrDispatchCreation || errors.Is(e.cause, target)
}

func dispatchCreationError(err error) error {
	if err == nil {
		return nil
	}
	return &DispatchCreationError{cause: err}
}

type JournalScope uint8

const (
	ScopeMain JournalScope = iota + 1
	ScopeDispatch
)

type DispatchOutcome string

const (
	DispatchOK          DispatchOutcome = "ok"
	DispatchError       DispatchOutcome = "error"
	DispatchTimeout     DispatchOutcome = "timeout"
	DispatchCancelled   DispatchOutcome = "cancelled"
	DispatchInterrupted DispatchOutcome = "interrupted"
)

func (o DispatchOutcome) Valid() bool {
	return o == DispatchOK || o == DispatchError || o == DispatchTimeout || o == DispatchCancelled || o == DispatchInterrupted
}

type UTCTime struct{ time.Time }

func NewUTCTime(t time.Time) (UTCTime, error) {
	u := UTCTime{Time: t.UTC()}
	if err := u.Validate(); err != nil {
		return UTCTime{}, err
	}
	return u, nil
}

func (t UTCTime) Validate() error {
	if t.IsZero() || t.Location() != time.UTC {
		return invalidf("time is not canonical UTC")
	}
	return nil
}

func (t UTCTime) MarshalJSON() ([]byte, error) {
	if err := t.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(t.UTC().Format(time.RFC3339Nano))
}

func (t *UTCTime) UnmarshalJSON(data []byte) error {
	if jsontext.Value(data).Kind() == jsontext.KindNull {
		return invalidf("time is null")
	}
	var s string
	if err := strictDecode(data, &s); err != nil {
		return invalidf("time: %v", err)
	}
	if s == "" || !strings.HasSuffix(s, "Z") {
		return invalidf("time is not canonical UTC")
	}
	parsed, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || parsed.IsZero() || parsed.UTC().Format(time.RFC3339Nano) != s {
		return invalidf("time %q is not canonical UTC", s)
	}
	*t = UTCTime{Time: parsed.UTC()}
	return nil
}

// Sampling is the persisted, strictly
// validated form of [llm.Sampling].
type Sampling llm.Sampling

func (s *Sampling) UnmarshalJSON(data []byte) error {
	fields, err := objectFields(data)
	if err != nil {
		return err
	}
	for name, raw := range fields {
		if raw.Kind() == jsontext.KindNull {
			return invalidf("sampling %s is null", name)
		}
	}
	type plain Sampling
	var value plain
	if err := strictDecode(data, &value); err != nil {
		return err
	}
	*s = Sampling(value)
	return validateSampling(*s)
}

const (
	NudgeOriginModel = "model"
	NudgeOriginSpill = "spill"
	NudgeOriginLoop  = "loop"
)

type NudgeFacts struct {
	ContextOccupancy    float64 `json:"context_occupancy"`
	DispatcherAvailable bool    `json:"dispatcher_available"`
	Detail              string  `json:"detail,omitempty"`
}

type NudgeEmission struct {
	Name       string          `json:"name"`
	Origin     string          `json:"origin"`
	Facts      NudgeFacts      `json:"facts"`
	From       uint64          `json:"from,omitzero"`
	Through    uint64          `json:"through,omitzero"`
	Model      *llm.Model      `json:"model,omitzero"`
	Provenance *llm.Provenance `json:"provenance,omitzero"`
}

type RuntimeBaseline struct {
	SystemProfile      string             `json:"-"`
	PromptPolicy       PromptPolicy       `json:"prompt_policy,omitempty"`
	ForkSpeed          llm.SpeedMode      `json:"-"`
	ForkSpeedRecursive bool               `json:"-"`
	Inference          InferenceSettings  `json:"inference"`
	Curator            *InferenceSettings `json:"curator"`
}

// ClaudeDispatch records a worker's
// instructions and launch identity.
// ArchiveDirectory is the intended
// destination, not a guarantee of
// archival.
type ClaudeDispatch struct {
	Model            string `json:"model,omitempty"`
	Message          string `json:"message"`
	SystemPrompt     string `json:"system_prompt"`
	SessionID        string `json:"session_id,omitempty"`
	ArchiveDirectory string `json:"archive_directory,omitempty"`
}

// ClaudeRun retains the native final CLI
// envelope, optional invocation metadata,
// and an optional transcript reference.
type ClaudeRun struct {
	Envelope       jsontext.Value   `json:"envelope"`
	Metadata       *claude.Metadata `json:"metadata,omitzero"`
	TranscriptPath string           `json:"transcript_path,omitempty"`
}

type DispatchBaseline struct {
	Intent            string                  `json:"intent"`
	SelectionRequest  *dispatch.Request       `json:"selection_request,omitzero"`
	SelectionResponse *dispatch.Response      `json:"selection_response,omitzero"`
	Recursive         bool                    `json:"recursive,omitzero"`
	Claude            *ClaudeDispatch         `json:"claude,omitempty"`
	Session           string                  `json:"session"`
	ParentDispatch    string                  `json:"parent_dispatch,omitempty"`
	Slug              string                  `json:"slug"`
	Depth             int                     `json:"depth"`
	CreatedAt         UTCTime                 `json:"created_at"`
	TimeoutSeconds    int                     `json:"timeout_seconds"`
	Inference         InferenceSettings       `json:"inference,omitzero"`
	Curator           *InferenceSettings      `json:"curator"`
	EffortSelector    dispatch.EffortSelector `json:"effort_selector"`
	RequestedEffort   llm.Effort              `json:"requested_effort"`
	EffectiveEffort   llm.Effort              `json:"effective_effort"`
	Tools             []string                `json:"tools"`
	Directory         string                  `json:"directory"`
}

type DispatchTerminal struct {
	Outcome    DispatchOutcome `json:"outcome"`
	Error      string          `json:"error,omitempty"`
	NotStarted bool            `json:"not_started,omitzero"`
}

type Origin struct {
	Session string `json:"session"`
	Through uint64 `json:"through"`
	Cause   Cause  `json:"cause"`
}
type Cause string

const (
	CauseRewind Cause = "rewind"
	CauseFork   Cause = "fork"
)

type Header struct {
	Build    string  `json:"build"`
	Session  string  `json:"session,omitempty"`
	Hostname string  `json:"hostname"`
	Dispatch string  `json:"dispatch,omitempty"`
	Origin   *Origin `json:"origin,omitempty"`
}

type RecordType string

const (
	RecordForkRuntime       RecordType = "fork_runtime"
	RecordForkSpeed         RecordType = "fork_speed"
	RecordRuntimeBaseline   RecordType = "runtime_baseline"
	RecordDispatchBaseline  RecordType = "dispatch_baseline"
	RecordDispatchResume    RecordType = "dispatch_resume"
	RecordMessage           RecordType = "message"
	RecordModelResolved     RecordType = "model_resolved"
	RecordEffort            RecordType = "effort"
	RecordThinkingBudget    RecordType = "thinking_budget"
	RecordSystemPrompt      RecordType = "system_prompt"
	RecordDiagnostic        RecordType = "diagnostic"
	RecordDispatchTerminal  RecordType = "dispatch_terminal"
	RecordClaudeRun         RecordType = "claude_run"
	RecordCompactionSetting RecordType = "compaction_setting"
	RecordCompactionStart   RecordType = "context_compaction_start"
	RecordCompactionEnd     RecordType = "context_compaction_end"
)

type ForkRuntime struct {
	Announcement       string            `json:"announcement,omitempty"`
	SystemProfile      string            `json:"system_profile,omitempty"`
	PromptPolicy       PromptPolicy      `json:"prompt_policy,omitempty"`
	Inference          InferenceSettings `json:"inference"`
	CompactionOverride *int              `json:"compaction,omitempty"`
	Speed              llm.SpeedMode     `json:"speed"`
	SpeedRecursive     bool              `json:"speed_recursive,omitzero"`
}

type Record struct {
	SystemProfile      string
	ForkRuntime        *ForkRuntime
	ForkSpeedRecursive bool
	ForkSpeed          llm.SpeedMode
	Seq                uint64
	Type               RecordType
	Role               llm.Role
	Msg                jsontext.Value
	Nanos              int64
	Reasoning          string
	Provenance         *llm.Provenance
	Timestamp          time.Time
	Model              *llm.Model
	SystemPrompt       string
	Announcement       string
	PromptPolicy       PromptPolicy
	Effort             llm.Effort
	ThinkingBudget     int
	NudgeEmission      *NudgeEmission
	Name               string
	Data               jsontext.Value
	Baseline           *RuntimeBaseline
	DispatchBaseline   *DispatchBaseline
	ClaudeRun          *ClaudeRun
	Terminal           *DispatchTerminal
	Curator            *InferenceSettings
	CompactionMessages int
	Compaction         int
	CompactThroughSeq  uint64
	Raw                []byte
}

type MessageRecord struct {
	Seq           uint64
	Role          llm.Role
	Msg           jsontext.Value
	Nanos         int64
	Reasoning     string
	Message       llm.Message
	NudgeEmission *NudgeEmission
}

type UserRow struct {
	Seq, Boundary uint64
}

type Replay struct {
	Origin     *Origin
	Baseline   *RuntimeBaseline
	Terminal   *DispatchTerminal
	Records    []Record
	Messages   []MessageRecord
	RewindCuts []uint64
	UserRows   []UserRow
}

type DispatchReplay struct {
	Records           []Record
	Messages          []MessageRecord
	EffectiveBaseline *DispatchBaseline
	Terminal          *DispatchTerminal
}

type MessageInput struct {
	Role          llm.Role
	Msg           jsontext.Value
	Nanos         int64
	Reasoning     string
	Provenance    *llm.Provenance
	NudgeEmission *NudgeEmission
}

type Store struct {
	root string
}

func NewStore(root string) (*Store, error) {
	absolute, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("store: resolve root: %w", err)
	}
	return &Store{root: filepath.Clean(absolute)}, nil
}
func (s *Store) Root() string { return s.root }

func (s *Store) CreateMain(session string, baseline RuntimeBaseline) (*Journal, error) {
	if err := ValidateSessionID(session); err != nil {
		return nil, err
	}
	if err := validateRuntimeBaseline(&baseline); err != nil {
		return nil, err
	}
	hostname, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	data, err := encodeHeader(Header{
		Hostname: hostname,
		Build:    security.BuildVersion(),
		Session:  session,
	})
	if err != nil {
		return nil, err
	}
	line, err := encodeRecord(Record{
		Seq:      1,
		Type:     RecordRuntimeBaseline,
		Baseline: &baseline,
	})
	if err != nil {
		return nil, err
	}
	data = append(data, line...)
	path := mainPath(s.root, session)
	if err := createJournalFile(path, data); err != nil {
		return nil, err
	}
	if err := syncDir(filepath.Dir(path)); err != nil {
		return nil, fmt.Errorf("store: sync main directory: %w", err)
	}
	return &Journal{
		store: s,
		scope: ScopeMain,
		id:    session,
		path:  path,
	}, nil
}
func (s *Store) OpenMain(session string) (*Journal, error) {
	if err := ValidateSessionID(session); err != nil {
		return nil, err
	}
	path := mainPath(s.root, session)
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, session)
		}
		return nil, err
	}
	if _, err := parseJournal(path, ScopeMain, session, session); err != nil {
		return nil, err
	}
	return &Journal{
		store: s,
		scope: ScopeMain,
		id:    session,
		path:  path,
	}, nil
}

func (s *Store) CreateDispatch(session, id string, baseline DispatchBaseline, prompt string) (*Journal, *Lease, error) {
	if err := ValidateSessionID(session); err != nil {
		return nil, nil, dispatchCreationError(err)
	}
	if !validIdentifier(id) {
		return nil, nil, dispatchCreationError(invalidf("dispatch ID is invalid"))
	}
	if err := validateDispatchBaseline(&baseline, session); err != nil {
		return nil, nil, dispatchCreationError(err)
	}
	if strings.TrimSpace(prompt) == "" || !utf8.ValidString(prompt) {
		return nil, nil, dispatchCreationError(invalidf("dispatch prompt is blank or invalid UTF-8"))
	}
	hostname, err := os.Hostname()
	if err != nil {
		return nil, nil, dispatchCreationError(err)
	}
	header, err := encodeHeader(Header{
		Build:    security.BuildVersion(),
		Dispatch: id,
		Hostname: hostname,
	})
	if err != nil {
		return nil, nil, dispatchCreationError(err)
	}
	base, err := encodeRecord(Record{
		Seq:              1,
		Type:             RecordDispatchBaseline,
		DispatchBaseline: &baseline,
	})
	if err != nil {
		return nil, nil, dispatchCreationError(err)
	}
	message, err := json.Marshal(llm.UserMessage(prompt))
	if err != nil {
		return nil, nil, dispatchCreationError(err)
	}
	promptLine, err := encodeRecord(Record{
		Seq:  2,
		Type: RecordMessage,
		Role: llm.RoleUser,
		Msg:  message,
	})
	if err != nil {
		return nil, nil, dispatchCreationError(err)
	}
	path := dispatchPath(s.root, session, id)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, dispatchCreationError(fmt.Errorf("store: create agents directory: %w", err))
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, nil, dispatchCreationError(fmt.Errorf("store: chmod agents directory: %w", err))
	}
	lockPath := dispatchLockPath(s.root, session, id)
	if err := createLockFile(lockPath); err != nil {
		return nil, nil, dispatchCreationError(err)
	}
	lease, err := acquireLease(lockPath)
	if err != nil {
		return nil, nil, dispatchCreationError(err)
	}
	fail := func(err error) (*Journal, *Lease, error) {
		return nil, nil, dispatchCreationError(errors.Join(err, lease.Close()))
	}
	data := append(header, base...)
	data = append(data, promptLine...)
	if err := createJournalFile(path, data); err != nil {
		return fail(err)
	}
	if err := syncDir(dir); err != nil {
		return fail(fmt.Errorf("store: sync agents directory: %w", err))
	}
	journal := &Journal{
		store:   s,
		scope:   ScopeDispatch,
		id:      id,
		session: session,
		path:    path,
		lease:   lease,
	}
	return journal, lease, nil
}

type Lease struct {
	mu   sync.Mutex
	file *os.File
}

func (l *Lease) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := errors.Join(unix.Flock(int(l.file.Fd()), unix.LOCK_UN), l.file.Close())
	l.file = nil
	return err
}

func (l *Lease) held() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.file != nil
}

type childCandidate struct {
	journal    *Journal
	lease      *Lease
	completed  time.Time
	unfinished bool
}

func (s *Store) LeaseChild(parent *Journal, slug string) (*Journal, *Lease, error) {
	if parent == nil || parent.store != s || !validIdentifier(slug) {
		return nil, nil, invalidf("child lease authority is invalid")
	}
	if !parent.leaseHeld() {
		return nil, nil, ErrLeaseBusy
	}
	session := parent.id
	parentID := ""
	if parent.scope == ScopeDispatch {
		session = parent.session
		parentID = parent.id
	} else if parent.scope != ScopeMain {
		return nil, nil, invalidf("child lease authority is invalid")
	}
	dir := filepath.Join(s.root, session, agentsDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, err
	}
	var candidates []childCandidate
	closeCandidates := func() error {
		var closeErr error
		for _, candidate := range candidates {
			closeErr = errors.Join(closeErr, candidate.lease.Close())
		}
		return closeErr
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		id, ok := dispatchIDFromBasename(entry.Name())
		if !ok {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		baseline, err := readDispatchInitialBaseline(path, id, session)
		if err != nil {
			return nil, nil, errors.Join(fmt.Errorf("%w: candidate %s", ErrInvalid, id), closeCandidates())
		}
		if baseline.Slug != slug || baseline.ParentDispatch != parentID {
			continue
		}
		lease, err := acquireLease(dispatchLockPath(s.root, session, id))
		if err != nil {
			return nil, nil, errors.Join(err, closeCandidates())
		}
		journal := &Journal{
			store:   s,
			scope:   ScopeDispatch,
			id:      id,
			session: session,
			path:    path,
			lease:   lease,
		}
		replay, err := journal.ReplayDispatch()
		if err != nil {
			return nil, nil, errors.Join(err, lease.Close(), closeCandidates())
		}
		var completed time.Time
		for i := len(replay.Records) - 1; i >= 0; i-- {
			if replay.Records[i].Type == RecordDispatchTerminal {
				completed = replay.Records[i].Timestamp
				break
			}
		}
		candidates = append(candidates, childCandidate{
			journal:    journal,
			lease:      lease,
			completed:  completed,
			unfinished: completed.IsZero(),
		})
	}
	if len(candidates) == 0 {
		return nil, nil, ErrNotFound
	}
	selected := -1
	ambiguous := false
	for i, candidate := range candidates {
		if candidate.unfinished {
			continue
		}
		if selected < 0 || candidates[selected].completed.Before(candidate.completed) {
			selected = i
			ambiguous = false
		} else if candidates[selected].completed.Equal(candidate.completed) {
			ambiguous = true
		}
	}
	if selected < 0 {
		for i, candidate := range candidates {
			if !candidate.unfinished {
				continue
			}
			if selected >= 0 {
				ambiguous = true
				break
			}
			selected = i
		}
	}
	if ambiguous {
		return nil, nil, errors.Join(ErrDispatchAmbiguous, closeCandidates())
	}
	selectedCandidate := candidates[selected]
	candidates = slices.Delete(candidates, selected, selected+1)
	if err := closeCandidates(); err != nil {
		return nil, nil, errors.Join(err, selectedCandidate.lease.Close())
	}
	return selectedCandidate.journal, selectedCandidate.lease, nil
}

type RecordedChild struct {
	ID          string
	Slug        string
	JournalPath string
	Claude      bool
	ReadError   error
	Terminal    *DispatchTerminal
}

// RecordedChildren reads direct child journals without
// acquiring their leases. Child body failures are retained
// in ReadError. The result describes persisted state, not
// liveness or result delivery.
func (j *Journal) RecordedChildren() ([]*RecordedChild, error) {
	if j.scope != ScopeMain && j.scope != ScopeDispatch {
		return nil, invalidf("child lookup requires a main or dispatch journal")
	}
	if !j.leaseHeld() {
		return nil, ErrLeaseBusy
	}
	session, parentID := j.Session(), j.Dispatch()
	dir := filepath.Join(j.store.root, session, agentsDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var children []*RecordedChild
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		id, ok := dispatchIDFromBasename(entry.Name())
		if !ok {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		baseline, err := readDispatchInitialBaseline(path, id, session)
		if err != nil {
			return nil, fmt.Errorf("%w: child candidate %s: %w", ErrInvalid, id, err)
		}
		if baseline.ParentDispatch != parentID {
			continue
		}
		child := &RecordedChild{
			ID:          id,
			Slug:        baseline.Slug,
			JournalPath: path,
			Claude:      baseline.Claude != nil,
		}
		parsed, err := parseJournal(path, ScopeDispatch, id, session)
		if err != nil {
			child.ReadError = err
		} else {
			child.Terminal = parsed.terminal
		}
		children = append(children, child)
	}
	return children, nil
}

func readDispatchInitialBaseline(path, id, session string) (*DispatchBaseline, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	reader := bufio.NewReader(file)
	header, err := reader.ReadBytes('\n')
	if err != nil {
		return nil, ErrMissingBaseline
	}
	if _, err := decodeHeader(header, ScopeDispatch, id); err != nil {
		return nil, err
	}
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return nil, ErrMissingBaseline
	}
	record, err := decodeRecord(line)
	if err != nil || record.Type != RecordDispatchBaseline || record.DispatchBaseline == nil {
		return nil, ErrMissingBaseline
	}
	if err := validateDispatchBaseline(record.DispatchBaseline, session); err != nil {
		return nil, err
	}
	return record.DispatchBaseline, nil
}

// WithIdleSession runs fn under the session writer lock.
// It skips missing directories and contended locks without
// calling fn. The rendezvous file must not be replaced while
// another process can hold it.
func WithIdleSession(dir string, fn func() error) (err error) {
	file, err := os.OpenFile(filepath.Join(dir, "yah.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: open session lock: %w", err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	busy, err := tryExclusiveLock(file)
	if busy {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: acquire session lock: %w", err)
	}
	return fn()
}

func acquireLease(path string) (*Lease, error) {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("store: open journal lease: %w", err)
	}
	if busy, err := tryExclusiveLock(file); err != nil {
		closeErr := file.Close()
		if busy {
			return nil, errors.Join(ErrLeaseBusy, err, closeErr)
		}
		return nil, errors.Join(fmt.Errorf("store: acquire journal lease: %w", err), closeErr)
	}
	return &Lease{file: file}, nil
}

func tryExclusiveLock(file *os.File) (busy bool, err error) {
	err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	return errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN), err
}

func dispatchIDFromBasename(name string) (string, bool) {
	const suffix = ".jsonl"
	if !strings.HasSuffix(name, suffix) || strings.ContainsAny(name, `/\\`) {
		return "", false
	}
	id := strings.TrimSuffix(name, suffix)
	return id, validIdentifier(id)
}

// Persister appends session state and
// transcript units to a journal.
type Persister interface {
	CommitMessage(m MessageInput) (*ContextSnapshot, error)
	CommitAssistantToolUnit(assistant MessageInput, tools ...MessageInput) (*ContextSnapshot, error)
	AppendModelResolved(model llm.Model, systemPrompt string) error
	AppendEffort(effort llm.Effort) error
	AppendThinkingBudget(budget int) error
	CommitSystemPrompt(prompt, systemProfile, announcement string) (*ContextSnapshot, error)
	AppendDiagnostic(name string, data jsontext.Value) error
}

var _ Persister = (*Journal)(nil)

// Journal is an append handle returned
// by canonical creation or main opening.
// Missing or invalid baselines and
// uncertain appends seal writes; reads
// always inspect the current backing
// state.
type Journal struct {
	store    *Store
	scope    JournalScope
	id       string
	session  string
	path     string
	lease    *Lease
	mu       sync.Mutex
	poisoned error
}

func (j *Journal) Session() string {
	if j.scope == ScopeDispatch {
		return j.session
	}
	return j.id
}
func (j *Journal) Dispatch() string {
	if j.scope != ScopeDispatch {
		return ""
	}
	return j.id
}
func (j *Journal) Path() string { return j.path }
func (j *Journal) leaseHeld() bool {
	if j.scope != ScopeDispatch {
		return true
	}
	return j.scope == ScopeDispatch && j.lease != nil && j.lease.held()
}
func (j *Journal) Replay() (*Replay, error) {
	if j.scope == ScopeDispatch {
		return nil, invalidf("dispatch journal requires ReplayDispatch")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	p, _, err := j.readParsedLocked()
	if err != nil {
		return nil, err
	}
	return p.replay(), nil
}
func (j *Journal) ReplayDispatch() (*DispatchReplay, error) {
	if j.scope != ScopeDispatch {
		return nil, invalidf("main journal is not dispatch")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	p, _, err := j.readParsedLocked()
	if err != nil {
		return nil, err
	}
	if p.dispatch == nil || p.dispatch.Session != j.session {
		return nil, invalidf("dispatch baseline session mismatch")
	}
	return p.dispatchReplay(), nil
}

func (j *Journal) SnapshotContext() (*ContextSnapshot, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	p, _, err := j.readParsedLocked()
	if err != nil {
		return nil, err
	}
	return &ContextSnapshot{
		Projection:         p.projection,
		CompactionOverride: p.compactionOverride,
	}, nil
}

func (j *Journal) BeginContextCompaction(compactThroughSeq uint64) (*ContextSnapshot, error) {
	if compactThroughSeq == 0 {
		return nil, invalidf("compact_through_seq must be > 0")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.poisoned != nil {
		return nil, j.poisoned
	}
	p, err := j.readWriteBaselineLocked()
	if err != nil {
		return nil, err
	}
	source := p.projection
	head, _, err := j.appendParsedLocked(p, Record{Type: RecordCompactionStart, CompactThroughSeq: compactThroughSeq})
	if err != nil {
		return nil, err
	}
	return &ContextSnapshot{
		StartSeq:           head.NextSeq - 1,
		Projection:         source,
		CompactionOverride: p.compactionOverride,
	}, nil
}

// EndContextCompaction commits messages and the record that makes them replace
// the context through the start's compact_through_seq.
func (j *Journal) EndContextCompaction(startSeq uint64, curator InferenceSettings, messages ...MessageInput) (*ContextSnapshot, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.poisoned != nil {
		return nil, j.poisoned
	}
	p, err := j.readWriteBaselineLocked()
	if err != nil {
		return nil, err
	}
	if p.pendingStart != startSeq || startSeq == 0 {
		return nil, fmt.Errorf("%w: compaction start", ErrStaleHead)
	}
	_, snapshot, err := j.appendParsedLocked(p, append(messageRecords(time.Now(), messages...), Record{
		Type:               RecordCompactionEnd,
		Curator:            &curator,
		CompactionMessages: len(messages),
	})...)
	return snapshot, err
}

func (j *Journal) Records() ([]Record, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	p, _, err := j.readParsedLocked()
	if err != nil {
		return nil, err
	}
	return slices.Clone(p.records), nil
}

func (j *Journal) Append(records ...Record) error {
	_, err := j.commit(records...)
	return err
}

// commit seals the writer only for a missing or invalid baseline and
// for an append whose durable result is uncertain.
func (j *Journal) commit(records ...Record) (*ContextSnapshot, error) {
	if len(records) == 0 {
		return nil, invalidf("empty append")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.poisoned != nil {
		return nil, j.poisoned
	}
	p, err := j.readWriteBaselineLocked()
	if err != nil {
		return nil, err
	}
	_, snapshot, err := j.appendParsedLocked(p, records...)
	return snapshot, err
}

func (j *Journal) Resume(baseline DispatchBaseline, prompt string) error {
	if j.scope != ScopeDispatch {
		return invalidf("resume requires a dispatch journal")
	}
	if !j.leaseHeld() {
		return ErrLeaseBusy
	}
	if err := validateDispatchBaseline(&baseline, j.session); err != nil {
		return err
	}
	if strings.TrimSpace(prompt) == "" || !utf8.ValidString(prompt) {
		return invalidf("dispatch continuation is blank or invalid UTF-8")
	}
	message, err := json.Marshal(llm.UserMessage(prompt))
	if err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.poisoned != nil {
		return j.poisoned
	}
	parsed, err := j.readWriteBaselineLocked()
	if err != nil {
		return err
	}
	initial := parsed.dispatch
	if parsed.effective != nil && !sameDispatchSelection(parsed.effective, &baseline) {
		return invalidf("dispatch resume selection changed")
	}
	if initial == nil || baseline.Session != initial.Session || baseline.Slug != initial.Slug || baseline.ParentDispatch != initial.ParentDispatch || baseline.Depth != initial.Depth {
		return invalidf("dispatch resume ownership changed")
	}
	records := make([]Record, 0, 3)
	if parsed.terminal == nil {
		terminal := DispatchTerminal{Outcome: DispatchInterrupted}
		records = append(records, Record{
			Type:      RecordDispatchTerminal,
			Terminal:  &terminal,
			Timestamp: time.Now().UTC(),
		})
	}
	records = append(records,
		Record{Type: RecordDispatchResume, DispatchBaseline: &baseline},
		Record{
			Type: RecordMessage,
			Role: llm.RoleUser,
			Msg:  message,
		},
	)
	_, _, err = j.appendRecordsLocked(parsed, true, records...)
	return err
}

// readWriteBaselineLocked seals only when the baseline is missing
// or structurally invalid; pre-write transient read failures
// remain retryable.
func (j *Journal) readWriteBaselineLocked() (parsedJournal, error) {
	parsed, _, err := j.readParsedLocked()
	if err == nil || !errors.Is(err, ErrInvalid) && !errors.Is(err, os.ErrNotExist) {
		return parsed, err
	}
	return parsedJournal{}, j.sealLocked(err)
}

func (j *Journal) sealLocked(err error) error {
	j.poisoned = fmt.Errorf("%w: %w", ErrPoisoned, err)
	return j.poisoned
}

func (j *Journal) readParsedLocked() (parsedJournal, []byte, error) {
	if !j.leaseHeld() {
		return parsedJournal{}, nil, ErrLeaseBusy
	}
	data, err := os.ReadFile(j.path)
	if err != nil {
		return parsedJournal{}, nil, fmt.Errorf("store: read journal: %w", err)
	}
	p, err := parseJournalBytes(data, j.scope, j.id, j.session)
	if err != nil {
		return parsedJournal{}, nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	p.projection.JournalPath = j.Path()
	return p, data, nil
}

func (j *Journal) appendParsedLocked(p parsedJournal, records ...Record) (JournalHead, *ContextSnapshot, error) {
	return j.appendRecordsLocked(p, false, records...)
}

func (j *Journal) appendRecordsLocked(p parsedJournal, resume bool, records ...Record) (JournalHead, *ContextSnapshot, error) {
	candidate := slices.Clip(p.records)
	for _, record := range records {
		record.Seq = uint64(len(candidate) + 1)
		if record.Type == RecordDispatchResume && resume {
			if record.DispatchBaseline == nil {
				return JournalHead{}, nil, ErrMissingBaseline
			}
		} else if err := validateRecord(record, j.scope); err != nil {
			return JournalHead{}, nil, err
		}
		candidate = append(candidate, record)
	}
	projected, err := project(p.header, candidate, j.scope, j.id, j.session)
	if err != nil {
		return JournalHead{}, nil, err
	}
	var data []byte
	for i := len(p.records); i < len(candidate); i++ {
		line, err := encodeRecord(candidate[i])
		if err != nil {
			return JournalHead{}, nil, err
		}
		data = append(data, line...)
	}
	if err := appendExisting(j.path, data); err != nil {
		j.poisoned = fmt.Errorf("%w: %w", ErrPoisoned, err)
		return JournalHead{}, nil, j.poisoned
	}
	projected.projection.JournalPath = j.Path()
	return JournalHead{NextSeq: uint64(len(candidate) + 1)}, &ContextSnapshot{
		Projection:         projected.projection,
		CompactionOverride: projected.compactionOverride,
	}, nil
}
func validateRecord(r Record, scope JournalScope) error {
	if r.Announcement != "" && r.Type != RecordSystemPrompt {
		return invalidf("announcement requires system prompt transition")
	}
	if r.PromptPolicy != "" && r.Type != RecordSystemPrompt {
		return invalidf("prompt policy requires system prompt transition")
	}
	if r.SystemProfile != "" && r.Type != RecordSystemPrompt {
		return invalidf("system profile requires system prompt transition")
	}
	switch r.Type {
	case RecordForkRuntime:
		if scope != ScopeMain || r.ForkRuntime == nil {
			return invalidf("invalid fork runtime")
		}
		if !utf8.ValidString(r.ForkRuntime.Announcement) {
			return invalidf("announcement is invalid")
		}
		if !utf8.ValidString(r.ForkRuntime.SystemProfile) {
			return invalidf("system profile is invalid")
		}
		if err := r.ForkRuntime.PromptPolicy.validate(); err != nil {
			return err
		}
		if err := r.ForkRuntime.Inference.Validate(); err != nil {
			return err
		}
		_, err := r.ForkRuntime.Speed.ServiceTier()
		return err
	case RecordForkSpeed:
		if scope != ScopeMain {
			return invalidf("invalid fork speed scope")
		}
		_, err := r.ForkSpeed.ServiceTier()
		return err
	}

	if scope == ScopeDispatch {
		switch r.Type {
		case RecordClaudeRun:
			if r.ClaudeRun == nil || len(r.ClaudeRun.Envelope) == 0 || r.ClaudeRun.Envelope[0] != '{' || !r.ClaudeRun.Envelope.IsValid() {
				return invalidf("claude envelope is invalid")
			}
			return nil
		case RecordDispatchResume:
			return invalidf("dispatch resume records are created only by Resume")
		case RecordMessage:
			if r.Role != llm.RoleAssistant && r.Reasoning != "" {
				return invalidf("outer reasoning requires assistant role")
			}
			if r.Role != llm.RoleAssistant && r.Provenance != nil {
				return invalidf("outer provenance requires assistant role")
			}
			return validateMessageRecord(r)
		case RecordDispatchTerminal:
			if r.Terminal == nil {
				return invalidf("terminal is missing")
			}
			if err := validateTerminal(*r.Terminal); err != nil {
				return err
			}
			return UTCTime{Time: r.Timestamp}.Validate()
		case RecordCompactionStart:
			return nil
		case RecordCompactionEnd:
			return validateCompactionEnd(r)
		case RecordDiagnostic:
			if r.Name == "" || !r.Data.IsValid() {
				return invalidf("diagnostic is invalid")
			}
			return nil
		default:
			return invalidf("record type %q is not dispatch-valid", r.Type)
		}
	}
	switch r.Type {
	case RecordMessage:
		if r.Role != llm.RoleAssistant && r.Reasoning != "" {
			return invalidf("outer reasoning requires assistant role")
		}
		if r.Role != llm.RoleAssistant && r.Provenance != nil {
			return invalidf("outer provenance requires assistant role")
		}
		return validateMessageRecord(r)
	case RecordModelResolved:
		if r.Model == nil {
			return invalidf("model is missing")
		}
		if err := r.Model.Validate(); err != nil {
			return invalidf("model: %v", err)
		}
		if !utf8.ValidString(r.SystemPrompt) || strings.IndexByte(r.SystemPrompt, 0) >= 0 {
			return invalidf("system prompt is invalid")
		}
	case RecordEffort:
		if !r.Effort.Valid() {
			return invalidf("effort is invalid")
		}
	case RecordThinkingBudget:
		if !llm.ValidThinkingBudget(r.ThinkingBudget) {
			return invalidf("thinking budget is invalid")
		}
	case RecordSystemPrompt:
		if !utf8.ValidString(r.Announcement) {
			return invalidf("announcement is invalid")
		}
		if !utf8.ValidString(r.SystemProfile) {
			return invalidf("system profile is invalid")
		}
		if err := r.PromptPolicy.validate(); err != nil {
			return err
		}
		if !utf8.ValidString(r.SystemPrompt) || strings.IndexByte(r.SystemPrompt, 0) >= 0 {
			return invalidf("system prompt is invalid")
		}
	case RecordDiagnostic:
		if r.Name == "" || !r.Data.IsValid() {
			return invalidf("diagnostic is invalid")
		}
	case RecordCompactionSetting:
		return nil
	case RecordCompactionStart:
		return nil
	case RecordCompactionEnd:
		return validateCompactionEnd(r)
	default:
		return invalidf("record type %q is not main-valid", r.Type)
	}
	return nil
}

// CommitMessage durably appends one message and returns the projection
// computed from the committed candidate.
func (j *Journal) CommitMessage(m MessageInput) (*ContextSnapshot, error) {
	return j.commit(messageRecords(time.Now(), m)...)
}

// CommitAssistantToolUnit durably appends one complete assistant/tool unit and
// returns the projection computed from the committed candidate.
func (j *Journal) CommitAssistantToolUnit(assistant MessageInput, tools ...MessageInput) (*ContextSnapshot, error) {
	if assistant.Role != llm.RoleAssistant {
		return nil, fmt.Errorf("%w: first unit message is not assistant", ErrUnit)
	}
	ids, err := toolCalls(assistant.Msg)
	if err != nil {
		return nil, err
	}
	if len(ids) == 0 || len(ids) != len(tools) {
		return nil, fmt.Errorf("%w: tool-call/result count mismatch", ErrUnit)
	}
	for i, tool := range tools {
		if tool.Role != llm.RoleTool {
			return nil, fmt.Errorf("%w: result %d is not a tool message", ErrUnit, i)
		}
		id, err := toolID(tool.Msg)
		if err != nil || id != ids[i] {
			return nil, fmt.Errorf("%w: tool result %d does not match call", ErrUnit, i)
		}
	}
	messages := append([]MessageInput{assistant}, tools...)
	return j.commit(messageRecords(time.Now(), messages...)...)
}

func messageRecords(now time.Time, messages ...MessageInput) []Record {
	records := make([]Record, len(messages))
	for i, message := range messages {
		records[i] = Record{
			Type:          RecordMessage,
			Role:          message.Role,
			Msg:           bytes.Clone(message.Msg),
			Reasoning:     message.Reasoning,
			Nanos:         message.Nanos,
			Provenance:    message.Provenance,
			NudgeEmission: message.NudgeEmission,
			Timestamp:     now,
		}
	}
	return records
}

func (j *Journal) AppendCompactionSetting(setting int) error {
	if j.scope == ScopeDispatch {
		return invalidf("compaction setting is main-only")
	}
	return j.Append(Record{Type: RecordCompactionSetting, Compaction: setting})
}
func (j *Journal) AppendDispatchTerminal(terminal DispatchTerminal) error {
	if j.scope != ScopeDispatch {
		return invalidf("terminal is dispatch-only")
	}
	return j.Append(Record{
		Type:      RecordDispatchTerminal,
		Terminal:  &terminal,
		Timestamp: time.Now().UTC(),
	})
}
func (j *Journal) AppendModelResolved(model llm.Model, systemPrompt string) error {
	return j.Append(Record{
		Type:         RecordModelResolved,
		Model:        &model,
		SystemPrompt: systemPrompt,
	})
}
func (j *Journal) AppendEffort(e llm.Effort) error {
	return j.Append(Record{Type: RecordEffort, Effort: e})
}
func (j *Journal) AppendThinkingBudget(n int) error {
	return j.Append(Record{Type: RecordThinkingBudget, ThinkingBudget: n})
}
func (j *Journal) CommitSystemPrompt(prompt, systemProfile, announcement string) (*ContextSnapshot, error) {
	return j.commit(Record{
		Type:          RecordSystemPrompt,
		SystemPrompt:  prompt,
		SystemProfile: systemProfile,
		Announcement:  announcement,
	})
}

func (j *Journal) AppendSystemPromptPolicy(prompt string, policy PromptPolicy) error {
	return j.Append(Record{
		Type:         RecordSystemPrompt,
		SystemPrompt: prompt,
		PromptPolicy: policy,
	})
}
func (j *Journal) AppendDiagnostic(name string, data jsontext.Value) error {
	return j.Append(Record{
		Type: RecordDiagnostic,
		Name: name,
		Data: bytes.Clone(data),
	})
}

func Open(root, session string) (*Journal, error) {
	s, err := NewStore(root)
	if err != nil {
		return nil, err
	}
	return s.OpenMain(session)
}

func parseJournal(path string, scope JournalScope, owner string, expectedSession ...string) (parsedJournal, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return parsedJournal{}, fmt.Errorf("store: read journal: %w", err)
	}
	p, err := parseJournalBytes(data, scope, owner, expectedSession...)
	if err != nil {
		return parsedJournal{}, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return p, nil
}

type parsedJournal struct {
	header             Header
	records            []Record
	boundaries         []uint64
	pendingStart       uint64
	compactionOverride *int
	projection         ContextProjection
	runtime            *RuntimeBaseline
	dispatch           *DispatchBaseline
	effective          *DispatchBaseline
	terminal           *DispatchTerminal
	err                error
}

func parseJournalBytes(data []byte, scope JournalScope, owner string, expectedSession ...string) (parsedJournal, error) {
	if len(data) == 0 || data[len(data)-1] != '\n' {
		return parsedJournal{}, errors.New("journal has no final newline")
	}
	body := data[:len(data)-1]
	if len(body) == 0 {
		return parsedJournal{}, errors.New("journal has no header")
	}
	lines := bytes.Split(body, []byte{'\n'})
	if len(lines) == 0 || len(bytes.TrimSpace(lines[0])) == 0 {
		return parsedJournal{}, errors.New("journal has no header")
	}
	h, err := decodeHeader(lines[0], scope, owner)
	if err != nil {
		return parsedJournal{}, err
	}
	records := make([]Record, 0, len(lines)-1)
	for _, line := range lines[1:] {
		if len(bytes.TrimSpace(line)) == 0 {
			return parsedJournal{}, errors.New("journal contains a blank line")
		}
		r, err := decodeRecord(line)
		if err != nil {
			return parsedJournal{}, err
		}
		if r.Type != RecordRuntimeBaseline && r.Type != RecordDispatchBaseline && r.Type != RecordDispatchResume {
			if err := validateRecord(r, scope); err != nil {
				return parsedJournal{}, err
			}
		}
		r.Raw = append(append([]byte(nil), line...), '\n')
		records = append(records, r)
	}
	return project(h, records, scope, owner, expectedSession...)
}
func project(h Header, records []Record, scope JournalScope, owner string, expectedSession ...string) (parsedJournal, error) {
	if err := validateHeader(h, scope, owner); err != nil {
		return parsedJournal{}, err
	}
	if len(records) == 0 {
		return parsedJournal{}, ErrMissingBaseline
	}
	if scope != ScopeDispatch && (records[0].Type != RecordRuntimeBaseline || records[0].Baseline == nil) {
		return parsedJournal{}, ErrMissingBaseline
	}
	if scope == ScopeDispatch && (records[0].Type != RecordDispatchBaseline || records[0].DispatchBaseline == nil) {
		return parsedJournal{}, ErrMissingBaseline
	}
	for i, r := range records {
		if r.Seq != uint64(i+1) {
			return parsedJournal{}, fmt.Errorf("sequence got %d, want %d", r.Seq, i+1)
		}
	}
	p := parsedJournal{
		header:     h,
		records:    records,
		boundaries: []uint64{1},
	}
	if scope != ScopeDispatch {
		p.runtime = records[0].Baseline
		if err := validateRuntimeBaseline(p.runtime); err != nil {
			return parsedJournal{}, err
		}
		q := projectMessages(p, 1, scope)
		if q.err != nil {
			return parsedJournal{}, q.err
		}
		if q.header.Origin != nil && (q.header.Origin.Through < 1 || !slices.Contains(q.boundaries, q.header.Origin.Through)) {
			return parsedJournal{}, fmt.Errorf("%w: origin boundary", ErrBoundary)
		}
		return q, nil
	}
	p.dispatch = records[0].DispatchBaseline
	expected := ""
	if len(expectedSession) > 0 {
		expected = expectedSession[0]
	}
	if err := validateDispatchBaseline(p.dispatch, expected); err != nil {
		return parsedJournal{}, err
	}
	if len(records) < 2 || records[1].Type != RecordMessage || records[1].Role != llm.RoleUser {
		return parsedJournal{}, fmt.Errorf("%w: missing initial prompt", ErrInvalid)
	}
	fields, err := objectFields(bytes.TrimSuffix(records[1].Raw, []byte{'\n'}))
	if err != nil {
		return parsedJournal{}, err
	}
	if err := exactFields(fields, "seq", "type", "role", "msg"); err != nil {
		return parsedJournal{}, fmt.Errorf("%w: initial prompt: %v", ErrInvalid, err)
	}
	initial, err := decodeMessage(records[1].Msg, llm.RoleUser)
	if err != nil {
		return parsedJournal{}, err
	}
	if strings.TrimSpace(initial.Text) == "" || !utf8.ValidString(initial.Text) {
		return parsedJournal{}, invalidf("initial prompt is blank or invalid UTF-8")
	}
	p.effective = p.dispatch
	p.boundaries = append(p.boundaries, 2)
	q := projectMessages(p, 2, scope)
	if q.err != nil {
		return parsedJournal{}, q.err
	}
	return q, nil
}
func projectMessages(p parsedJournal, start int, scope JournalScope) parsedJournal {
	pending := []string(nil)
	terminalSeen := false
	continuationRequired := false
	compactThroughSeq := uint64(0)
	if scope == ScopeDispatch {
		p.projection.Suffix = []MessageRecord{messageRecord(p.records[1])}
	}
	for i := start; i < len(p.records); i++ {
		r := p.records[i]
		if continuationRequired {
			if r.Type != RecordMessage || r.Role != llm.RoleUser {
				return invalidProject(p, invalidf("dispatch resume requires immediate user continuation"))
			}
			if len(r.Raw) != 0 {
				fields, err := objectFields(bytes.TrimSuffix(r.Raw, []byte{'\n'}))
				if err != nil {
					return invalidProject(p, err)
				}
				if err := exactFields(fields, "seq", "type", "role", "msg"); err != nil {
					return invalidProject(p, invalidf("dispatch continuation: %v", err))
				}
			}
			message, err := decodeMessage(r.Msg, llm.RoleUser)
			if err != nil || strings.TrimSpace(message.Text) == "" || !utf8.ValidString(message.Text) {
				return invalidProject(p, invalidf("dispatch continuation is blank or invalid UTF-8"))
			}
			continuationRequired = false
		}
		if pending != nil {
			if r.Type != RecordMessage || r.Role != llm.RoleTool {
				return invalidProject(p, fmt.Errorf("%w: unrelated record at sequence %d", ErrUnit, r.Seq))
			}
			id, err := toolID(r.Msg)
			if err != nil {
				return invalidProject(p, err)
			}
			if len(pending) == 0 || id != pending[0] {
				return invalidProject(p, fmt.Errorf("%w: unexpected tool result", ErrUnit))
			}
			p.projection.Suffix = append(p.projection.Suffix, messageRecord(r))
			pending = pending[1:]
			if len(pending) == 0 {
				pending = nil
				p.boundaries = append(p.boundaries, r.Seq)
			}
			continue
		}
		if terminalSeen && r.Type != RecordDispatchResume {
			return invalidProject(p, fmt.Errorf("%w: record after terminal", ErrInvalid))
		}
		switch r.Type {
		case RecordForkRuntime:
			p.compactionOverride = r.ForkRuntime.CompactionOverride
			if message, ok := transcriptMessage(r); ok {
				p.projection.Suffix = append(p.projection.Suffix, message)
			}
			p.boundaries = append(p.boundaries, r.Seq)
		case RecordMessage:
			if _, err := decodeMessage(r.Msg, r.Role); err != nil {
				return invalidProject(p, err)
			}
			if r.Role == llm.RoleTool {
				return invalidProject(p, fmt.Errorf("%w: tool result without assistant", ErrUnit))
			}
			p.projection.Suffix = append(p.projection.Suffix, messageRecord(r))
			if r.Role == llm.RoleAssistant {
				ids, err := toolCalls(r.Msg)
				if err != nil {
					return invalidProject(p, err)
				}
				if len(ids) > 0 {
					pending = ids
				} else {
					p.boundaries = append(p.boundaries, r.Seq)
				}
			} else {
				p.boundaries = append(p.boundaries, r.Seq)
			}
		case RecordClaudeRun:
			if scope != ScopeDispatch || p.effective.Claude == nil {
				return invalidProject(p, invalidf("claude envelope requires a Claude dispatch"))
			}
			if err := validateRecord(r, scope); err != nil {
				return invalidProject(p, err)
			}
			p.boundaries = append(p.boundaries, r.Seq)
		case RecordDispatchResume:
			if scope != ScopeDispatch || r.DispatchBaseline == nil || !terminalSeen {
				return invalidProject(p, invalidf("dispatch resume has no terminated prior epoch"))
			}
			if err := validateDispatchBaseline(r.DispatchBaseline, p.dispatch.Session); err != nil {
				return invalidProject(p, err)
			}
			if !sameDispatchSelection(p.effective, r.DispatchBaseline) {
				return invalidProject(p, invalidf("dispatch resume selection changed"))
			}
			if !sameDispatchBackend(p.effective, r.DispatchBaseline) {
				return invalidProject(p, invalidf("dispatch resume backend changed"))
			}
			if r.DispatchBaseline.Session != p.dispatch.Session || r.DispatchBaseline.Slug != p.dispatch.Slug || r.DispatchBaseline.ParentDispatch != p.dispatch.ParentDispatch || r.DispatchBaseline.Depth != p.dispatch.Depth {
				return invalidProject(p, invalidf("dispatch resume ownership changed"))
			}
			p.effective = r.DispatchBaseline
			p.terminal = nil
			p.pendingStart = 0
			compactThroughSeq = 0
			terminalSeen = false
			continuationRequired = true
		case RecordSystemPrompt:
			if scope == ScopeDispatch {
				return invalidProject(p, invalidf("system prompt transition is main-only"))
			}
			if message, ok := transcriptMessage(r); ok {
				p.projection.Suffix = append(p.projection.Suffix, message)
			}
			p.boundaries = append(p.boundaries, r.Seq)
		case RecordModelResolved:
			if scope == ScopeDispatch {
				return invalidProject(p, invalidf("model selection is main-only"))
			}
			p.compactionOverride = nil
			p.boundaries = append(p.boundaries, r.Seq)
		case RecordCompactionSetting:
			if scope == ScopeDispatch {
				return invalidProject(p, invalidf("compaction setting is main-only"))
			}
			p.compactionOverride = new(r.Compaction)
			p.boundaries = append(p.boundaries, r.Seq)
		case RecordCompactionStart:
			if scope == ScopeDispatch && p.effective.Claude != nil {
				return invalidProject(p, invalidf("Claude dispatch does not support harness compaction"))
			}
			p.pendingStart = r.Seq
			compactThroughSeq = r.CompactThroughSeq
			p.boundaries = append(p.boundaries, r.Seq)
		case RecordCompactionEnd:
			if p.pendingStart == 0 {
				return invalidProject(p, invalidf("compaction end has no current start"))
			}
			if i < r.CompactionMessages || slices.ContainsFunc(p.records[i-r.CompactionMessages:i], func(m Record) bool { return m.Type != RecordMessage }) {
				return invalidProject(p, invalidf("compaction end does not follow its messages"))
			}
			seed := len(p.projection.Suffix) - r.CompactionMessages
			retained, ok := retainedSuffix(p.projection.Suffix[:seed], compactThroughSeq)
			if !ok {
				return invalidProject(p, invalidf("compact_through_seq is not in context"))
			}
			if err := validateSpliceBoundary(retained); err != nil {
				return invalidProject(p, err)
			}
			p.projection.StartSeq = p.pendingStart
			p.projection.EndSeq = r.Seq
			p.projection.Suffix = slices.Concat(p.projection.Suffix[seed:], retained)
			p.pendingStart = 0
			compactThroughSeq = 0
			p.boundaries = append(p.boundaries, r.Seq)
		case RecordDispatchTerminal:
			if scope != ScopeDispatch || r.Terminal == nil {
				return invalidProject(p, invalidf("invalid terminal"))
			}
			if terminalSeen {
				return invalidProject(p, invalidf("duplicate terminal"))
			}
			if err := validateTerminal(*r.Terminal); err != nil {
				return invalidProject(p, err)
			}
			if r.Terminal.Outcome == DispatchOK {
				finalIndex := i - 1
				for finalIndex >= 0 && (p.records[finalIndex].Type == RecordCompactionStart || p.records[finalIndex].Type == RecordCompactionEnd) {
					finalIndex -= 1 + p.records[finalIndex].CompactionMessages
				}
				if finalIndex < 0 || p.records[finalIndex].Type != RecordMessage || p.records[finalIndex].Role != llm.RoleAssistant {
					return invalidProject(p, invalidf("ok terminal requires final assistant"))
				}
				final := p.records[finalIndex]
				message, err := decodeMessage(final.Msg, llm.RoleAssistant)
				if err != nil || message.Text == "" || len(message.ToolCalls) != 0 {
					return invalidProject(p, invalidf("ok terminal requires final assistant text without tool calls"))
				}
				suffix := p.projection.Suffix
				if len(suffix) == 0 || suffix[len(suffix)-1].Seq != final.Seq {
					return invalidProject(p, invalidf("ok terminal requires final assistant"))
				}
			}
			p.terminal = r.Terminal
			terminalSeen = true
			p.boundaries = append(p.boundaries, r.Seq)
		default:
			if scope == ScopeDispatch && r.Type != RecordDiagnostic {
				return invalidProject(p, invalidf("record type %q is not dispatch-valid", r.Type))
			}
			p.boundaries = append(p.boundaries, r.Seq)
		}
	}
	if continuationRequired {
		return invalidProject(p, invalidf("dispatch resume is missing continuation"))
	}
	if pending != nil {
		return invalidProject(p, fmt.Errorf("%w: incomplete assistant tool unit", ErrUnit))
	}
	return p
}
func invalidProject(p parsedJournal, err error) parsedJournal {
	p.err = err
	return p
}
func (p parsedJournal) replay() *Replay {
	r := &Replay{
		Origin:     p.header.Origin,
		Baseline:   p.runtime,
		Terminal:   p.terminal,
		Records:    p.records,
		RewindCuts: p.boundaries,
	}
	for _, x := range p.records {
		if message, ok := transcriptMessage(x); ok {
			r.Messages = append(r.Messages, message)
			if x.Role == llm.RoleUser {
				b := r.RewindCuts[0]
				for _, v := range r.RewindCuts {
					if v < x.Seq {
						b = v
					}
				}
				r.UserRows = append(r.UserRows, UserRow{Seq: x.Seq, Boundary: b})
			}
		}
	}
	return r
}
func (p parsedJournal) dispatchReplay() *DispatchReplay {
	r := &DispatchReplay{
		Records:           p.records,
		EffectiveBaseline: p.effective,
		Terminal:          p.terminal,
	}
	for _, x := range p.records {
		if message, ok := transcriptMessage(x); ok {
			r.Messages = append(r.Messages, message)
		}
	}
	return r
}

func decodeHeader(line []byte, scope JournalScope, owner string) (Header, error) {
	fields, err := objectFields(line)
	if err != nil {
		return Header{}, invalidf("header: %v", err)
	}
	var h Header
	if scope != ScopeDispatch {
		var w struct {
			Build    *string `json:"build"`
			Hostname string  `json:"hostname"`
			Session  *string `json:"session"`
			Origin   *Origin `json:"origin"`
		}
		if err := strictDecode(line, &w); err != nil {
			return Header{}, err
		}
		if w.Build == nil || *w.Build == "" || w.Session == nil {
			return Header{}, invalidf("header required field is null or empty")
		}
		h.Build = *w.Build
		h.Hostname = w.Hostname
		h.Session = *w.Session
		if err := rejectNullFields(fields, "origin"); err != nil {
			return Header{}, err
		}
		h.Origin = w.Origin
	} else {
		var w struct {
			Build    *string `json:"build"`
			Hostname string  `json:"hostname"`
			Dispatch *string `json:"dispatch"`
		}
		if err := strictDecode(line, &w); err != nil {
			return Header{}, err
		}
		if w.Build == nil || *w.Build == "" || w.Dispatch == nil {
			return Header{}, invalidf("header required field is null or empty")
		}
		h.Build = *w.Build
		h.Hostname = w.Hostname
		h.Dispatch = *w.Dispatch
	}
	if err := validateHeader(h, scope, owner); err != nil {
		return Header{}, err
	}
	return h, nil
}

type recordPrefix struct {
	Seq  uint64     `json:"seq"`
	Type RecordType `json:"type"`
}

func decodeRecord(line []byte) (Record, error) {
	fields, err := objectFields(line)
	if err != nil {
		return Record{}, invalidf("record: %v", err)
	}
	if err := requireFields(fields, "seq", "type"); err != nil {
		return Record{}, err
	}
	seqRaw := fields["seq"]
	typeRaw := fields["type"]
	var (
		seq uint64
		typ RecordType
	)
	if err := strictDecode(seqRaw, &seq); err != nil {
		return Record{}, err
	}
	if err := strictDecode(typeRaw, &typ); err != nil {
		return Record{}, err
	}
	r := Record{Seq: seq, Type: typ}
	switch r.Type {
	case RecordForkRuntime, RecordForkSpeed:
		field := "runtime"
		if r.Type == RecordForkSpeed {
			field = "speed"
		}
		if err := exactFields(fields, "seq", "type", field, "recursive"); err != nil {
			return Record{}, err
		}
		if err := requireFields(fields, field); err != nil {
			return Record{}, err
		}
		if r.Type == RecordForkRuntime {
			runtimeFields, err := objectFields(fields["runtime"])
			if err != nil {
				return Record{}, invalidf("fork runtime: %v", err)
			}
			if err := rejectNullFields(runtimeFields, "announcement", "system_profile", "compaction"); err != nil {
				return Record{}, err
			}
		}
		var w struct {
			recordPrefix
			Runtime   *ForkRuntime  `json:"runtime"`
			Speed     llm.SpeedMode `json:"speed"`
			Recursive bool          `json:"recursive,omitempty"`
		}
		if err := strictDecode(line, &w); err != nil {
			return Record{}, invalidf("fork configuration: %v", err)
		}
		r.ForkRuntime, r.ForkSpeed, r.ForkSpeedRecursive = w.Runtime, w.Speed, w.Recursive
	case RecordRuntimeBaseline:
		if _, ok := fields["curator"]; !ok {
			return Record{}, invalidf("field %q is missing", "curator")
		}
		if err := requireFields(fields, "inference"); err != nil {
			return Record{}, err
		}
		var w struct {
			recordPrefix
			RuntimeBaseline
		}
		if err := strictDecode(line, &w); err != nil {
			return Record{}, err
		}
		r.Baseline = &w.RuntimeBaseline
	case RecordDispatchBaseline, RecordDispatchResume:
		if err := decodeFlatDispatchBaseline(line, fields, &r); err != nil {
			return Record{}, err
		}
	case RecordClaudeRun:
		var w struct {
			recordPrefix
			ClaudeRun
		}
		if err := strictDecode(line, &w); err != nil {
			return Record{}, err
		}
		r.ClaudeRun = &w.ClaudeRun
	case RecordMessage:
		if err := decodeMessageRecord(line, fields, &r); err != nil {
			return Record{}, err
		}
	case RecordDispatchTerminal:
		if err := requireFields(fields, "outcome", "timestamp"); err != nil {
			return Record{}, err
		}
		var w struct {
			recordPrefix
			Outcome    DispatchOutcome `json:"outcome"`
			Error      string          `json:"error,omitempty"`
			NotStarted bool            `json:"not_started,omitzero"`
			Timestamp  UTCTime         `json:"timestamp"`
		}
		if err := strictDecode(line, &w); err != nil {
			return Record{}, err
		}
		if raw, ok := fields["error"]; ok {
			if raw.Kind() == jsontext.KindNull || w.Outcome != DispatchError {
				return Record{}, invalidf("terminal error field is invalid")
			}
		}
		r.Terminal = &DispatchTerminal{
			Outcome:    w.Outcome,
			Error:      w.Error,
			NotStarted: w.NotStarted,
		}
		r.Timestamp = w.Timestamp.Time
	case RecordModelResolved, RecordEffort, RecordThinkingBudget, RecordSystemPrompt, RecordDiagnostic, RecordCompactionSetting:
		return decodeMainTransition(fields, line, r)
	case RecordCompactionStart:
		if err := requireFields(fields, "compact_through_seq"); err != nil {
			return Record{}, err
		}
		var w struct {
			recordPrefix
			CompactThroughSeq uint64 `json:"compact_through_seq"`
		}
		if err := strictDecode(line, &w); err != nil {
			return Record{}, err
		}
		if w.CompactThroughSeq == 0 {
			return Record{}, invalidf("compact_through_seq must be > 0")
		}
		r.CompactThroughSeq = w.CompactThroughSeq
		return r, nil
	case RecordCompactionEnd:
		if err := requireFields(fields, "curator", "messages"); err != nil {
			return Record{}, err
		}
		var w struct {
			recordPrefix
			Curator  InferenceSettings `json:"curator"`
			Messages int               `json:"messages"`
		}
		if err := strictDecode(line, &w); err != nil {
			return Record{}, err
		}
		r.Curator = &w.Curator
		r.CompactionMessages = w.Messages
		return r, validateCompactionEnd(r)
	default:
		return Record{}, invalidf("unknown record type %q", r.Type)
	}
	return r, nil
}
func decodeMainTransition(fields map[string]jsontext.Value, line []byte, r Record) (Record, error) {
	switch r.Type {
	case RecordModelResolved:
		if err := requireFields(fields, "model", "system_prompt"); err != nil {
			return Record{}, err
		}
		var w struct {
			recordPrefix
			Model        llm.Model `json:"model"`
			SystemPrompt string    `json:"system_prompt"`
		}
		if err := strictDecode(line, &w); err != nil {
			return Record{}, invalidf("model resolved: %v", err)
		}
		r.Model = &w.Model
		r.SystemPrompt = w.SystemPrompt
	case RecordEffort:
		if err := requireFields(fields, "effort"); err != nil {
			return Record{}, err
		}
		var w struct {
			recordPrefix
			Effort llm.Effort `json:"effort"`
		}
		if err := strictDecode(line, &w); err != nil {
			return Record{}, err
		}
		r.Effort = w.Effort
	case RecordThinkingBudget:
		if err := requireFields(fields, "thinking_budget"); err != nil {
			return Record{}, err
		}
		var w struct {
			recordPrefix
			ThinkingBudget int `json:"thinking_budget"`
		}
		if err := strictDecode(line, &w); err != nil {
			return Record{}, err
		}
		r.ThinkingBudget = w.ThinkingBudget
	case RecordSystemPrompt:
		if err := requireFields(fields, "system_prompt"); err != nil {
			return Record{}, err
		}
		if err := rejectNullFields(fields, "announcement", "system_profile"); err != nil {
			return Record{}, err
		}
		var w struct {
			recordPrefix
			SystemPrompt  string       `json:"system_prompt"`
			SystemProfile string       `json:"system_profile,omitempty"`
			PromptPolicy  PromptPolicy `json:"prompt_policy,omitempty"`
			Announcement  string       `json:"announcement,omitempty"`
		}
		if err := strictDecode(line, &w); err != nil {
			return Record{}, invalidf("system prompt: %v", err)
		}
		r.SystemPrompt = w.SystemPrompt
		r.PromptPolicy = w.PromptPolicy
		r.SystemProfile = w.SystemProfile
		r.Announcement = w.Announcement
	case RecordDiagnostic:
		if err := requireFields(fields, "name", "data"); err != nil {
			return Record{}, err
		}
		var diagnostic struct {
			recordPrefix
			Name string         `json:"name"`
			Data jsontext.Value `json:"data"`
		}
		if err := strictDecode(line, &diagnostic); err != nil {
			return Record{}, err
		}
		r.Name = diagnostic.Name
		r.Data = bytes.Clone(diagnostic.Data)
	case RecordCompactionSetting:
		if err := requireFields(fields, "setting"); err != nil {
			return Record{}, err
		}
		var setting struct {
			recordPrefix
			Value int `json:"setting"`
		}
		if err := strictDecode(line, &setting); err != nil {
			return Record{}, err
		}
		r.Compaction = setting.Value
	}
	return r, nil
}

func decodeMessageRecord(line []byte, fields map[string]jsontext.Value, r *Record) error {
	if err := requireFields(fields, "role", "msg"); err != nil {
		return err
	}
	if err := rejectNullFields(fields, "reasoning", "provenance", "nudge", "timestamp"); err != nil {
		return err
	}
	var w struct {
		recordPrefix
		Nanos         *int64          `json:"nanos,omitempty"`
		Role          llm.Role        `json:"role"`
		Msg           jsontext.Value  `json:"msg"`
		Reasoning     string          `json:"reasoning,omitempty"`
		Provenance    *llm.Provenance `json:"provenance,omitzero"`
		NudgeEmission *NudgeEmission  `json:"nudge,omitzero"`
		Timestamp     string          `json:"timestamp,omitempty"`
	}
	if err := strictDecode(line, &w); err != nil {
		return err
	}
	if w.Role == llm.RoleTool {
		if w.Nanos == nil {
			return invalidf("tool nanos is required")
		}
		r.Nanos = *w.Nanos
	} else if _, ok := fields["nanos"]; ok {
		return invalidf("nanos requires tool role")
	}
	r.Role = w.Role
	r.Msg = bytes.Clone(w.Msg)
	r.Reasoning = w.Reasoning
	r.Provenance = w.Provenance
	r.NudgeEmission = w.NudgeEmission
	if _, ok := fields["reasoning"]; r.Role != llm.RoleAssistant && ok {
		return invalidf("outer reasoning requires assistant role")
	}
	if _, ok := fields["provenance"]; r.Role != llm.RoleAssistant && ok {
		return invalidf("outer provenance requires assistant role")
	}
	if w.Timestamp != "" {
		t, err := time.Parse(time.RFC3339Nano, w.Timestamp)
		if err != nil {
			return err
		}
		r.Timestamp = t
	}
	return validateMessageRecord(*r)
}
func decodeFlatDispatchBaseline(line []byte, fields map[string]jsontext.Value, r *Record) error {
	if err := rejectNullFields(fields, "parent_dispatch", "claude"); err != nil {
		return err
	}
	if _, ok := fields["curator"]; !ok {
		return invalidf("field %q is missing", "curator")
	}
	if err := requireFields(fields, "intent", "session", "slug", "depth", "created_at", "timeout_seconds", "effort_selector", "requested_effort", "effective_effort", "tools", "directory"); err != nil {
		return err
	}
	if _, claude := fields["claude"]; !claude {
		if err := requireFields(fields, "inference"); err != nil {
			return err
		}
	}
	var w struct {
		recordPrefix
		DispatchBaseline
	}
	if err := strictDecode(line, &w); err != nil {
		return err
	}
	if w.Depth == 1 {
		if _, ok := fields["parent_dispatch"]; ok {
			return invalidf("depth one parent dispatch must be omitted")
		}
	} else if w.Depth > 1 {
		if err := requireFields(fields, "parent_dispatch"); err != nil {
			return err
		}
	}
	r.DispatchBaseline = &w.DispatchBaseline
	return nil
}

func encodeRecord(r Record) ([]byte, error) {
	// Raw provider items are replayed; do not normalize their
	// string escapes.
	options := []json.Options{jsontext.PreserveRawStrings(true)}
	var value any
	switch r.Type {
	case RecordForkSpeed:
		value = struct {
			Seq       uint64        `json:"seq"`
			Type      RecordType    `json:"type"`
			Speed     llm.SpeedMode `json:"speed"`
			Recursive bool          `json:"recursive,omitzero"`
		}{r.Seq, r.Type, r.ForkSpeed, r.ForkSpeedRecursive}
	case RecordForkRuntime:
		value = struct {
			Seq     uint64       `json:"seq"`
			Type    RecordType   `json:"type"`
			Runtime *ForkRuntime `json:"runtime,omitempty"`
		}{r.Seq, r.Type, r.ForkRuntime}
	case RecordRuntimeBaseline:
		if r.Baseline == nil {
			return nil, ErrMissingBaseline
		}
		value = struct {
			Seq  uint64     `json:"seq"`
			Type RecordType `json:"type"`
			RuntimeBaseline
		}{r.Seq, r.Type, *r.Baseline}
	case RecordDispatchBaseline, RecordDispatchResume:
		if r.DispatchBaseline == nil {
			return nil, ErrMissingBaseline
		}
		value = struct {
			Seq  uint64     `json:"seq"`
			Type RecordType `json:"type"`
			DispatchBaseline
		}{r.Seq, r.Type, *r.DispatchBaseline}
		// Resume compares selection metadata, including nil
		// versus empty slices.
		options = append(options, json.FormatNilSliceAsNull(true))
	case RecordMessage:
		var nanos *int64
		if r.Role == llm.RoleTool {
			nanos = &r.Nanos
		}
		value = struct {
			Seq           uint64          `json:"seq"`
			Type          RecordType      `json:"type"`
			Role          llm.Role        `json:"role"`
			Msg           jsontext.Value  `json:"msg"`
			Nanos         *int64          `json:"nanos,omitempty"`
			Reasoning     string          `json:"reasoning,omitempty"`
			Provenance    *llm.Provenance `json:"provenance,omitzero"`
			NudgeEmission *NudgeEmission  `json:"nudge,omitzero"`
			Timestamp     string          `json:"timestamp,omitempty"`
		}{r.Seq, r.Type, r.Role, r.Msg, nanos, r.Reasoning, r.Provenance, r.NudgeEmission, timestampString(r.Timestamp)}
	case RecordDispatchTerminal:
		if r.Terminal == nil {
			return nil, invalidf("terminal is missing")
		}
		value = struct {
			Seq  uint64     `json:"seq"`
			Type RecordType `json:"type"`
			DispatchTerminal
			Timestamp UTCTime `json:"timestamp"`
		}{r.Seq, r.Type, *r.Terminal, UTCTime{Time: r.Timestamp}}
	case RecordCompactionSetting:
		value = struct {
			Seq     uint64     `json:"seq"`
			Type    RecordType `json:"type"`
			Setting int        `json:"setting"`
		}{r.Seq, r.Type, r.Compaction}
	case RecordCompactionStart:
		value = struct {
			Seq               uint64     `json:"seq"`
			Type              RecordType `json:"type"`
			CompactThroughSeq uint64     `json:"compact_through_seq"`
		}{r.Seq, r.Type, r.CompactThroughSeq}
	case RecordCompactionEnd:
		if r.Curator == nil {
			return nil, invalidf("compaction curator is missing")
		}
		value = struct {
			Seq      uint64            `json:"seq"`
			Type     RecordType        `json:"type"`
			Curator  InferenceSettings `json:"curator"`
			Messages int               `json:"messages"`
		}{r.Seq, r.Type, *r.Curator, r.CompactionMessages}
	case RecordModelResolved:
		if r.Model == nil {
			return nil, invalidf("model is missing")
		}
		value = struct {
			Seq          uint64     `json:"seq"`
			Type         RecordType `json:"type"`
			Model        llm.Model  `json:"model"`
			SystemPrompt string     `json:"system_prompt"`
		}{r.Seq, r.Type, *r.Model, r.SystemPrompt}
	case RecordEffort:
		value = struct {
			Seq    uint64     `json:"seq"`
			Type   RecordType `json:"type"`
			Effort llm.Effort `json:"effort"`
		}{r.Seq, r.Type, r.Effort}
	case RecordThinkingBudget:
		value = struct {
			Seq            uint64     `json:"seq"`
			Type           RecordType `json:"type"`
			ThinkingBudget int        `json:"thinking_budget"`
		}{r.Seq, r.Type, r.ThinkingBudget}
	case RecordSystemPrompt:
		value = struct {
			Seq           uint64       `json:"seq"`
			Type          RecordType   `json:"type"`
			SystemPrompt  string       `json:"system_prompt"`
			SystemProfile string       `json:"system_profile,omitempty"`
			PromptPolicy  PromptPolicy `json:"prompt_policy,omitempty"`
			Announcement  string       `json:"announcement,omitempty"`
		}{r.Seq, r.Type, r.SystemPrompt, r.SystemProfile, r.PromptPolicy, r.Announcement}
	case RecordClaudeRun:
		if r.ClaudeRun == nil {
			return nil, invalidf("claude envelope is missing")
		}
		value = struct {
			Seq  uint64     `json:"seq"`
			Type RecordType `json:"type"`
			ClaudeRun
		}{r.Seq, r.Type, *r.ClaudeRun}
		options = append(options, json.FormatNilSliceAsNull(true))
	case RecordDiagnostic:
		value = struct {
			Seq  uint64         `json:"seq"`
			Type RecordType     `json:"type"`
			Name string         `json:"name"`
			Data jsontext.Value `json:"data"`
		}{r.Seq, r.Type, r.Name, r.Data}
	default:
		return nil, invalidf("unknown record type %q", r.Type)
	}
	line, err := json.Marshal(value, options...)
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}
func encodeHeader(h Header) ([]byte, error) {
	line, err := json.Marshal(h)
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

func validateHeader(h Header, scope JournalScope, owner string) error {
	if h.Hostname == "" {
		return invalidf("header hostname is empty")
	}
	if scope != ScopeDispatch {
		if !validUUID(h.Session) || h.Session != owner || h.Dispatch != "" {
			return invalidf("invalid main header ownership")
		}
		if h.Origin != nil {
			if !validUUID(h.Origin.Session) || h.Origin.Session == h.Session || (h.Origin.Cause != CauseRewind && h.Origin.Cause != CauseFork) {
				return invalidf("invalid origin")
			}
		}
		return nil
	}
	if h.Session != "" || h.Origin != nil || h.Dispatch != owner || !validIdentifier(h.Dispatch) {
		return invalidf("invalid dispatch header ownership")
	}
	return nil
}
func validateRuntimeBaseline(b *RuntimeBaseline) error {
	if b == nil {
		return ErrMissingBaseline
	}
	if err := b.PromptPolicy.validate(); err != nil {
		return err
	}
	if err := b.Inference.Validate(); err != nil {
		return invalidf("baseline primary: %v", err)
	}
	if b.Curator != nil {
		if b.Curator.SystemPrompt == "" {
			return invalidf("baseline curator system prompt is empty")
		}
		if err := b.Curator.Validate(); err != nil {
			return invalidf("baseline curator: %v", err)
		}
	}
	return nil
}
func validateDispatchBaseline(b *DispatchBaseline, session string) error {
	if b == nil {
		return ErrMissingBaseline
	}
	if !validUUID(b.Session) || session != "" && b.Session != session {
		return invalidf("baseline session is invalid")
	}
	if b.Depth < 1 {
		return invalidf("baseline depth is invalid")
	}
	if b.Depth == 1 && b.ParentDispatch != "" || b.Depth > 1 && !validIdentifier(b.ParentDispatch) {
		return invalidf("baseline parent dispatch is invalid")
	}
	if !validIdentifier(b.Slug) {
		return invalidf("baseline slug is invalid")
	}
	if strings.TrimSpace(b.Intent) == "" {
		return invalidf("baseline intent is empty")
	}
	if err := validateDispatchSelection(b); err != nil {
		return err
	}
	if !utf8.ValidString(b.Intent) {
		return invalidf("baseline intent is invalid")
	}
	if b.Claude != nil && (b.Curator != nil || b.Inference.Model.Compaction != 0) {
		return invalidf("Claude dispatch does not support harness compaction")
	}
	if err := b.CreatedAt.Validate(); err != nil {
		return err
	}
	if b.TimeoutSeconds < 1 {
		return invalidf("baseline bounds are invalid")
	}
	if b.Claude == nil && b.TimeoutSeconds > 7200 {
		return invalidf("baseline bounds are invalid")
	}
	if b.Claude != nil {
		if strings.TrimSpace(b.Claude.SystemPrompt) == "" || !utf8.ValidString(b.Claude.SystemPrompt) {
			return invalidf("claude system prompt is invalid")
		}
	} else {
		if b.Inference.SystemPrompt == "" {
			return invalidf("dispatch system prompt is empty")
		}
		if err := b.Inference.Validate(); err != nil {
			return invalidf("baseline primary: %v", err)
		}
	}
	if b.Curator != nil {
		if b.Curator.SystemPrompt == "" {
			return invalidf("baseline curator system prompt is empty")
		}
		if err := b.Curator.Validate(); err != nil {
			return invalidf("baseline curator: %v", err)
		}
	}
	if !b.EffortSelector.Valid() || !b.RequestedEffort.Valid() || !b.EffectiveEffort.Valid() {
		return invalidf("baseline effort is invalid")
	}
	if b.EffortSelector != dispatch.EffortInherit && string(b.EffortSelector) != string(b.RequestedEffort) {
		return invalidf("requested effort does not match selector")
	}
	if b.Claude == nil && !sortedTools(b.Tools) {
		return invalidf("baseline tools are invalid")
	}
	if !filepath.IsAbs(b.Directory) {
		return invalidf("dispatch directory must be absolute")
	}
	return nil
}
func validateSampling(s Sampling) error {
	if s.Temperature != nil && (!finite(*s.Temperature) || *s.Temperature < 0) {
		return invalidf("invalid temperature")
	}
	for _, v := range []*float64{s.TopP, s.MinP} {
		if v != nil && (!finite(*v) || *v < 0 || *v > 1) {
			return invalidf("invalid probability")
		}
	}
	if s.TopK != nil && *s.TopK < 0 {
		return invalidf("invalid top_k")
	}
	return nil
}
func finite(n float64) bool { return !math.IsNaN(n) && !math.IsInf(n, 0) }
func validateMessageRecord(r Record) error {
	if r.Nanos < 0 || r.Role != llm.RoleTool && r.Nanos != 0 {
		return invalidf("invalid tool nanos")
	}
	message, err := decodeMessage(r.Msg, r.Role)
	if err != nil {
		return err
	}
	if r.NudgeEmission == nil {
		return nil
	}
	if r.Role != llm.RoleSystem {
		return invalidf("nudge metadata requires system role")
	}
	return validNudge(*r.NudgeEmission, message.Text, r.Seq)
}

func validNudge(e NudgeEmission, text string, seq uint64) error {
	if !security.ValidNudgeName(e.Name) || e.Origin == "" {
		return invalidf("invalid nudge emission identity")
	}
	if strings.TrimSpace(text) == "" || !utf8.ValidString(text) || len(text) > 512 {
		return invalidf("invalid nudge emission text")
	}
	if e.Origin == NudgeOriginModel {
		if e.From == 0 || e.From > e.Through || e.Through >= seq {
			return invalidf("invalid model nudge window")
		}
		return nil
	}
	if e.From != 0 || e.Through != 0 || e.Model != nil || e.Provenance != nil {
		return invalidf("non-model nudge has model fields")
	}
	return nil
}

func sortedTools(tools []string) bool {
	last := ""
	for _, tool := range tools {
		if !validToolName(tool) || tool <= last {
			return false
		}
		last = tool
	}
	return len(tools) > 0 && slices.Contains(tools, "tool_yield")
}
func validToolName(s string) bool {
	if s == "" || len(s) > 64 || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for _, c := range s[1:] {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

func validIdentifier(s string) bool {
	if len(s) < 1 || len(s) > 64 || s[0] > 127 || !(s[0] >= 'A' && s[0] <= 'Z' || s[0] >= 'a' && s[0] <= 'z' || s[0] >= '0' && s[0] <= '9') {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if c > 127 || !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}
func validateTerminal(t DispatchTerminal) error {
	if !t.Outcome.Valid() {
		return invalidf("invalid terminal outcome")
	}
	if t.Outcome == DispatchError && (t.Error == "" || !utf8.ValidString(t.Error)) {
		return invalidf("error terminal requires error")
	}
	if t.Outcome != DispatchError && t.Error != "" {
		return invalidf("non-error terminal has error")
	}
	return nil
}
func ValidateSessionID(id string) error {
	if !validUUID(id) {
		return invalidf("session %q is not canonical UUID", id)
	}
	return nil
}

func validUUID(id string) bool {
	parsed, err := uuid.Parse(id)
	return err == nil && parsed != uuid.Nil() && id == parsed.String()
}
func newSessionID() string            { return uuid.NewV7().String() }
func mainPath(root, id string) string { return filepath.Join(root, id, mainFile) }
func dispatchPath(root, session, id string) string {
	return filepath.Join(root, session, agentsDir, id+".jsonl")
}

// dispatchLockPath names the lease rendezvous beside the
// journal. Only a held kernel lock means leased; the file
// itself carries no state.
func dispatchLockPath(root, session, id string) string {
	return filepath.Join(root, session, agentsDir, id+".lock")
}
func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}
func transcriptMessage(r Record) (MessageRecord, bool) {
	if r.Type == RecordMessage {
		return messageRecord(r), true
	}
	var announcement string
	switch r.Type {
	case RecordSystemPrompt:
		announcement = r.Announcement
	case RecordForkRuntime:
		announcement = r.ForkRuntime.Announcement
	}
	if announcement == "" {
		return MessageRecord{}, false
	}
	message := llm.Message{Role: llm.RoleSystem, Text: announcement}
	raw, _ := json.Marshal(message)
	return MessageRecord{
		Seq:     r.Seq,
		Role:    llm.RoleSystem,
		Msg:     raw,
		Message: message,
	}, true
}

func messageRecord(r Record) MessageRecord {
	m, _ := decodeMessage(r.Msg, r.Role)
	return MessageRecord{
		Seq:           r.Seq,
		Role:          r.Role,
		Msg:           r.Msg,
		Reasoning:     r.Reasoning,
		Nanos:         r.Nanos,
		Message:       m,
		NudgeEmission: r.NudgeEmission,
	}
}
func timestampString(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}
func createLockFile(path string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("store: create journal lock: %w", err)
	}
	return file.Close()
}

func createJournalFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%w: %s", ErrExists, path)
		}
		return err
	}
	_, writeErr := f.Write(data)
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	return nil
}
func appendExisting(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := f.Write(data)
	syncErr := f.Sync()
	closeErr := f.Close()
	dirErr := syncDir(filepath.Dir(path))
	return errors.Join(writeErr, syncErr, closeErr, dirErr)
}
func strictDecode(data []byte, dst any) error {
	if err := json.Unmarshal(data, dst, json.RejectUnknownMembers(true)); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	return nil
}

func objectFields(data []byte) (map[string]jsontext.Value, error) {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		if err == nil {
			err = errors.New("JSON value is not an object")
		}
		return nil, err
	}
	return fields, nil
}
func rejectNullFields(fields map[string]jsontext.Value, names ...string) error {
	for _, name := range names {
		if raw, ok := fields[name]; ok && raw.Kind() == jsontext.KindNull {
			return invalidf("field %q is null", name)
		}
	}
	return nil
}

func requireFields(fields map[string]jsontext.Value, names ...string) error {
	for _, name := range names {
		raw, ok := fields[name]
		if !ok || raw.Kind() == jsontext.KindNull {
			return invalidf("field %q is missing or null", name)
		}
	}
	return nil
}

func exactFields(fields map[string]jsontext.Value, allowed ...string) error {
	for name := range fields {
		if !slices.Contains(allowed, name) {
			return invalidf("unknown field %q", name)
		}
	}
	return nil
}
func validateAssistantMembers(fields map[string]jsontext.Value, m llm.Message) error {
	if raw, ok := fields["tool_calls"]; ok {
		var calls []jsontext.Value
		if err := json.Unmarshal(raw, &calls); err != nil {
			return err
		}
		if len(calls) == 0 {
			return invalidf("assistant tool calls are empty")
		}
		for _, call := range calls {
			members, err := objectFields(call)
			if err != nil {
				return err
			}
			if err := requireFields(members, "ID", "ItemID", "Name", "Input"); err != nil {
				return err
			}
		}
	}
	if raw, ok := fields["reasoning"]; ok {
		var blocks []jsontext.Value
		if err := json.Unmarshal(raw, &blocks); err != nil {
			return err
		}
		if len(blocks) == 0 {
			return invalidf("assistant reasoning is empty")
		}
		for i, block := range blocks {
			members, err := objectFields(block)
			if err != nil {
				return err
			}
			if err := requireFields(members, "model"); err != nil {
				return err
			}
			if err := rejectNullFields(members, "id", "summary", "encrypted", "text", "detail"); err != nil {
				return err
			}
			if _, ok := members["encrypted"]; ok {
				if err := requireFields(members, "id"); err != nil {
					return err
				}
			}
			if _, ok := members["text"]; ok && m.Reasoning[i].Text == "" {
				return invalidf("assistant reasoning text is invalid")
			}
			if detail, ok := members["detail"]; ok && detail.Kind() != jsontext.KindBeginObject {
				return invalidf("assistant reasoning detail is invalid")
			}
			if _, ok := members["summary"]; ok && len(m.Reasoning[i].Summary) == 0 {
				return invalidf("assistant reasoning summary is empty")
			}
		}
	}
	return nil
}

func ValidateAssistantMessage(message llm.Message) error {
	raw, err := json.Marshal(message, jsontext.PreserveRawStrings(true))
	if err != nil {
		return fmt.Errorf("%w: message: %v", ErrUnit, err)
	}
	_, err = decodeMessage(raw, llm.RoleAssistant)
	return err
}

func decodeMessage(raw jsontext.Value, want llm.Role) (llm.Message, error) {
	if want != llm.RoleUser && want != llm.RoleSystem && want != llm.RoleAssistant && want != llm.RoleTool {
		return llm.Message{}, fmt.Errorf("%w: unknown message role %q", ErrUnit, want)
	}
	fields, err := objectFields(raw)
	if err != nil {
		return llm.Message{}, fmt.Errorf("%w: message: %v", ErrUnit, err)
	}
	if err := requireFields(fields, "role"); err != nil {
		return llm.Message{}, fmt.Errorf("%w: %v", ErrUnit, err)
	}
	allowed := []string{"role", "text"}
	switch want {
	case llm.RoleAssistant:
		allowed = []string{"role", "text", "tool_calls", "reasoning", "codex_output", "ant_output"}
	case llm.RoleTool:
		allowed = []string{"role", "text", "tool_id", "is_error"}
	}
	if err := exactFields(fields, allowed...); err != nil {
		return llm.Message{}, fmt.Errorf("%w: %v", ErrUnit, err)
	}
	if want == llm.RoleUser || want == llm.RoleSystem {
		if err := requireFields(fields, "text"); err != nil {
			return llm.Message{}, fmt.Errorf("%w: %v", ErrUnit, err)
		}
	}
	if want == llm.RoleTool {
		if err := requireFields(fields, "tool_id"); err != nil {
			return llm.Message{}, fmt.Errorf("%w: %v", ErrUnit, err)
		}
	}
	for name, value := range fields {
		if name != "role" && value.Kind() == jsontext.KindNull {
			return llm.Message{}, fmt.Errorf("%w: message field %q is null", ErrUnit, name)
		}
	}
	var m llm.Message
	if err := strictDecode(raw, &m); err != nil {
		return llm.Message{}, fmt.Errorf("%w: message: %v", ErrUnit, err)
	}
	if m.Role != want {
		return llm.Message{}, fmt.Errorf("%w: message role mismatch", ErrUnit)
	}
	if want == llm.RoleAssistant {
		if err := validateAssistantMembers(fields, m); err != nil {
			return llm.Message{}, fmt.Errorf("%w: %v", ErrUnit, err)
		}
		seen := map[string]bool{}
		for _, call := range m.ToolCalls {
			if call.ID == "" || call.Name == "" || seen[call.ID] {
				return llm.Message{}, fmt.Errorf("%w: invalid assistant call", ErrUnit)
			}
			seen[call.ID] = true
		}
		for _, block := range m.Reasoning {
			if block.Model == "" {
				return llm.Message{}, fmt.Errorf("%w: invalid assistant reasoning", ErrUnit)
			}
			if block.Encrypted != "" && block.ID == "" {
				return llm.Message{}, fmt.Errorf("%w: invalid assistant reasoning", ErrUnit)
			}
			if block.ID == "" && len(block.Summary) == 0 && block.Encrypted == "" && block.Text == "" && len(block.Detail) == 0 {
				return llm.Message{}, fmt.Errorf("%w: invalid assistant reasoning", ErrUnit)
			}
			for _, summary := range block.Summary {
				if summary == "" {
					return llm.Message{}, fmt.Errorf("%w: invalid assistant reasoning summary", ErrUnit)
				}
			}
		}
	}
	if want == llm.RoleTool && m.ToolID == "" {
		return llm.Message{}, fmt.Errorf("%w: tool id is empty", ErrUnit)
	}
	return m, nil
}
func toolCalls(msg jsontext.Value) ([]string, error) {
	m, err := decodeMessage(msg, llm.RoleAssistant)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(m.ToolCalls))
	for i, c := range m.ToolCalls {
		ids[i] = c.ID
	}
	return ids, nil
}
func toolID(msg jsontext.Value) (string, error) {
	m, err := decodeMessage(msg, llm.RoleTool)
	if err != nil {
		return "", err
	}
	return m.ToolID, nil
}

func (j *Journal) PublishRewind(through uint64, id string) (*Journal, error) {
	if j.scope != ScopeMain {
		return nil, invalidf("dispatch journals cannot publish")
	}
	p, err := parseJournal(j.path, j.scope, j.id, j.session)
	if err != nil {
		return nil, err
	}
	if through < 1 || !slices.Contains(p.boundaries, through) {
		return nil, fmt.Errorf("%w: %d", ErrBoundary, through)
	}
	hostname, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	h := Header{
		Hostname: hostname,
		Build:    security.BuildVersion(),
		Session:  id,
		Origin: &Origin{
			Session: j.id,
			Through: through,
			Cause:   CauseRewind,
		},
	}
	data, err := encodeHeader(h)
	if err != nil {
		return nil, err
	}
	for _, r := range p.records[:through] {
		data = append(data, r.Raw...)
	}
	s := j.store
	path := mainPath(s.root, id)
	if err := createJournalFile(path, data); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrPublished, err)
	}
	if err := syncDir(filepath.Dir(path)); err != nil {
		return nil, fmt.Errorf("%w: sync published directory: %w", ErrPublished, err)
	}
	if err := syncDir(s.root); err != nil {
		return nil, fmt.Errorf("%w: sync store root: %w", ErrPublished, err)
	}
	return &Journal{
		store: s,
		scope: ScopeMain,
		id:    id,
		path:  path,
	}, nil
}

func sameDispatchSelection(a, b *DispatchBaseline) bool {
	return a.Intent == b.Intent && reflect.DeepEqual(a.SelectionRequest, b.SelectionRequest) && reflect.DeepEqual(a.SelectionResponse, b.SelectionResponse)
}

func sameDispatchBackend(a, b *DispatchBaseline) bool {
	if a.Claude == nil || b.Claude == nil {
		return a.Claude == b.Claude
	}
	return a.Claude.Model == b.Claude.Model
}

func validateDispatchSelection(b *DispatchBaseline) error {
	if b.SelectionRequest == nil && b.SelectionResponse == nil {
		return nil
	}
	if b.SelectionRequest == nil || b.SelectionResponse == nil {
		return invalidf("dispatch selection evidence is missing")
	}
	if err := b.SelectionRequest.Validate(); err != nil {
		return invalidf("dispatch selection request: %v", err)
	}
	if err := b.SelectionResponse.Spec.ValidateStructure(); err != nil {
		return invalidf("dispatch selection response: %v", err)
	}
	return nil
}
