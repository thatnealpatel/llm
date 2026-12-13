package store

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/claude"
	"patel.codes/llm/internal/dispatch"
	"patel.codes/llm/internal/llm"
)

const (
	testSession  = "11111111-1111-4111-8111-111111111111"
	childSession = "22222222-2222-4222-8222-222222222222"
	testDispatch = "1234567"
)

func testInferenceSettings(system string) InferenceSettings {
	return InferenceSettings{
		Model: llm.Model{
			URI:             "http://model",
			Backend:         llm.OpenRouter,
			ModelID:         "model",
			MaxOutputTokens: 100,
			ContextWindow:   1000,
			Effort:          llm.EffortHigh,
			Temperature:     0.5,
		},
		Sampling: Sampling{
			Temperature: new(0.5),
			TopP:        new(float64(0)),
			TopK:        new(0),
			MinP:        new(float64(0)),
		},
		Effort:       llm.EffortHigh,
		SystemPrompt: system,
	}
}

func testRuntimeBaseline() RuntimeBaseline {
	inference := testInferenceSettings("system")
	inference.Model.MaxOutputTokens = 1
	inference.Model.ContextWindow = 2
	inference.Effort = llm.EffortNone
	curator := testInferenceSettings("curator")
	return RuntimeBaseline{
		Inference: inference,
		Curator:   &curator,
	}
}

func testDispatchBaseline(t *testing.T, session string) DispatchBaseline {
	t.Helper()
	created, err := NewUTCTime(time.Date(2026, time.August, 1, 22, 45, 18, 123456789, time.UTC))
	if err != nil {
		t.Fatalf("NewUTCTime: %v", err)
	}
	curator := testInferenceSettings("curator")
	return DispatchBaseline{
		Session: session, Slug: "review-733", Intent: "Review issue 733", Depth: 1, CreatedAt: created,
		TimeoutSeconds: 60,
		Directory:      filepath.Join(string(filepath.Separator), "caller-directory"),
		Inference:      testInferenceSettings("child system"),
		Curator:        &curator,
		EffortSelector: dispatch.EffortSelector(llm.EffortHigh), RequestedEffort: llm.EffortHigh, EffectiveEffort: llm.EffortHigh,
		Tools: []string{"tool_read", "tool_yield"},
	}
}

func replayDispatchInitialBaseline(t *testing.T, replay *DispatchReplay) *DispatchBaseline {
	t.Helper()
	if replay == nil {
		t.Fatalf("replay = nil, want non-nil")
	}
	if len(replay.Records) == 0 {
		t.Fatalf("record count = 0, want at least 1")
	}
	record := &replay.Records[0]
	if record.Seq != 1 {
		t.Fatalf("record 1 sequence = %d, want 1", record.Seq)
	}
	if record.Type != RecordDispatchBaseline {
		t.Fatalf("record 1 type = %q, want %q", record.Type, RecordDispatchBaseline)
	}
	if record.DispatchBaseline == nil {
		t.Fatalf("record 1 dispatch baseline = nil, want non-nil")
	}
	return record.DispatchBaseline
}

func replayDispatchTerminal(t *testing.T, replay *DispatchReplay) *DispatchTerminal {
	t.Helper()
	if replay == nil {
		t.Fatalf("replay = nil, want non-nil")
	}
	return replay.Terminal
}

func findMessageRecord(t *testing.T, records []Record, role llm.Role) *Record {
	t.Helper()
	for i := range records {
		if records[i].Type == RecordMessage && records[i].Role == role {
			return &records[i]
		}
	}
	t.Fatalf("%s message record = missing, want present", role)
	return nil
}

func createDispatch(t *testing.T) (*Store, *Journal) {
	t.Helper()
	store, journal, _ := createOwnedDispatchAt(t, t.TempDir())
	return store, journal
}

func createMain(root, session string, baseline RuntimeBaseline) (*Journal, error) {
	s, err := NewStore(root)
	if err != nil {
		return nil, err
	}
	return s.CreateMain(session, baseline)
}

func mustCreateMain(t *testing.T, root, session string, baseline RuntimeBaseline) *Journal {
	t.Helper()
	journal, err := createMain(root, session, baseline)
	if err != nil {
		t.Fatalf("CreateMain: %v", err)
	}
	return journal
}

func createDispatchAt(t *testing.T, root string) (*Store, *Journal) {
	t.Helper()
	store, journal, _ := createOwnedDispatchAt(t, root)
	return store, journal
}

func createOwnedDispatchAt(t *testing.T, root string) (*Store, *Journal, *ownedLease) {
	t.Helper()
	store, err := NewStore(root)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	journal, lease, err := store.CreateDispatch(testSession, testDispatch, testDispatchBaseline(t, testSession), "Review upstream #733 adversarially.")
	if err != nil {
		t.Fatalf("CreateDispatch: %v", err)
	}
	return store, journal, ownLease(t, lease)
}

func createStoreWithMain(t *testing.T, root, session string) (*Store, *Journal) {
	t.Helper()
	store, err := NewStore(root)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	main, err := store.CreateMain(session, testRuntimeBaseline())
	if err != nil {
		t.Fatalf("CreateMain: %v", err)
	}
	return store, main
}

func createChild(t *testing.T, store *Store, session, id, parent, slug string, created time.Time) (*Journal, *ownedLease) {
	t.Helper()
	baseline := testDispatchBaseline(t, session)
	baseline.Slug = slug
	baseline.ParentDispatch = parent
	baseline.Depth = 1
	if parent != "" {
		baseline.Depth = 2
	}
	var err error
	baseline.CreatedAt, err = NewUTCTime(created)
	if err != nil {
		t.Fatalf("NewUTCTime: %v", err)
	}
	journal, lease, err := store.CreateDispatch(session, id, baseline, "prompt")
	if err != nil {
		t.Fatalf("CreateDispatch: %v", err)
	}
	return journal, ownLease(t, lease)
}

type ownedLease struct {
	lease  *Lease
	closed bool
}

func ownLease(t *testing.T, lease *Lease) *ownedLease {
	t.Helper()
	owned := &ownedLease{lease: lease}
	t.Cleanup(func() {
		if !owned.closed {
			if err := owned.Close(); err != nil {
				t.Errorf("Close child lease: %v", err)
			}
		}
	})
	return owned
}

func (l *ownedLease) Close() error {
	err := l.lease.Close()
	if err == nil {
		l.closed = true
	}
	return err
}

func releaseChild(t *testing.T, lease *ownedLease) {
	t.Helper()
	if err := lease.Close(); err != nil {
		t.Fatalf("Close child lease: %v", err)
	}
}

func appendTerminalRecord(t *testing.T, journal *Journal, completed time.Time) {
	t.Helper()
	line := []byte(`{"seq":3,"type":"dispatch_terminal","outcome":"cancelled","timestamp":"` + completed.Format(time.RFC3339Nano) + `"}` + "\n")
	if err := AppendFile(journal.Path(), line); err != nil {
		t.Fatalf("AppendFile terminal: %v", err)
	}
}

func TestDispatchOperationsRequireLease(t *testing.T) {
	_, journal, lease := createOwnedDispatchAt(t, t.TempDir())
	if _, err := journal.ReplayDispatch(); err != nil {
		t.Fatalf("ReplayDispatch with creation lease: %v", err)
	}
	if err := lease.Close(); err != nil {
		t.Fatalf("Close dispatch lease: %v", err)
	}
	if _, err := journal.ReplayDispatch(); !errors.Is(err, ErrLeaseBusy) {
		t.Errorf("ReplayDispatch error = %v, want %v", err, ErrLeaseBusy)
	}
	if err := journal.AppendDiagnostic("completion_anomaly", jsontext.Value(`{"reason":"empty"}`)); !errors.Is(err, ErrLeaseBusy) || errors.Is(err, ErrPoisoned) {
		t.Errorf("AppendDiagnostic error = %v, want only ErrLeaseBusy", err)
	}
	if _, err := journal.BeginContextCompaction(1); !errors.Is(err, ErrLeaseBusy) || errors.Is(err, ErrPoisoned) {
		t.Errorf("BeginContextCompaction error = %v, want only ErrLeaseBusy", err)
	}
	if _, err := journal.EndContextCompaction(1, testInferenceSettings("curator"), testSeed("seed")); !errors.Is(err, ErrLeaseBusy) || errors.Is(err, ErrPoisoned) {
		t.Errorf("EndContextCompaction error = %v, want only ErrLeaseBusy", err)
	}
	if err := journal.Resume(testDispatchBaseline(t, testSession), "continue"); !errors.Is(err, ErrLeaseBusy) || errors.Is(err, ErrPoisoned) {
		t.Errorf("Resume error = %v, want only ErrLeaseBusy", err)
	}

	main := mustCreateMain(t, t.TempDir(), childSession, testRuntimeBaseline())
	if _, err := main.Replay(); err != nil {
		t.Errorf("main Replay without lease: %v", err)
	}
}

func TestChildLeaseExclusiveAndReusable(t *testing.T) {
	root := t.TempDir()
	store, main := createStoreWithMain(t, root, testSession)
	created := time.Date(2026, time.August, 2, 0, 0, 0, 0, time.UTC)
	child, childLease := createChild(t, store, testSession, testDispatch, "", "review-733", created)
	if err := child.AppendDispatchTerminal(DispatchTerminal{Outcome: DispatchCancelled}); err != nil {
		t.Fatalf("AppendDispatchTerminal: %v", err)
	}
	releaseChild(t, childLease)
	leased, lease, err := store.LeaseChild(main, "review-733")
	if err != nil {
		t.Fatalf("LeaseChild first: %v", err)
	}
	if got, want := leased.Dispatch(), testDispatch; got != want {
		t.Errorf("leased dispatch = %q, want %q", got, want)
	}
	if journal, competing, err := store.LeaseChild(main, "review-733"); !errors.Is(err, ErrLeaseBusy) {
		t.Errorf("competing lease error = %v, want %v", err, ErrLeaseBusy)
	} else if journal != nil || competing != nil {
		t.Errorf("competing lease = (%v, %v), want (nil, nil)", journal, competing)
	}
	if err := lease.Close(); err != nil {
		t.Fatalf("Close first lease: %v", err)
	}
	if _, err := os.Stat(dispatchLockPath(child.store.root, child.session, child.id)); err != nil {
		t.Errorf("Stat retained lock: %v", err)
	}
	reopened, next, err := store.LeaseChild(main, "review-733")
	if err != nil {
		t.Fatalf("LeaseChild after close: %v", err)
	}
	if got, want := reopened.Path(), child.Path(); got != want {
		t.Errorf("reopened path = %q, want %q", got, want)
	}
	if err := next.Close(); err != nil {
		t.Errorf("Close second lease: %v", err)
	}
}

func TestRecordedChildren(t *testing.T) {
	t.Parallel()
	store, main := createStoreWithMain(t, t.TempDir(), testSession)
	if children, err := main.RecordedChildren(); err != nil || len(children) != 0 {
		t.Fatalf("empty children = %v, %v, want empty, nil", children, err)
	}
	created := time.Date(2026, time.August, 2, 0, 0, 0, 0, time.UTC)
	parent, parentLease := createChild(t, store, testSession, "Parent1", "", "parent", created)
	_, _ = createChild(t, store, testSession, "Other01", "", "unrelated", created)
	unfinished, _ := createChild(t, store, testSession, "Child01", parent.Dispatch(), "unfinished", created)
	interrupted, _ := createChild(t, store, testSession, "Child02", parent.Dispatch(), "interrupted", created)
	completed, completedLease := createChild(t, store, testSession, "Child03", parent.Dispatch(), "completed", created)
	_, _ = createChild(t, store, testSession, "Deeper1", unfinished.Dispatch(), "deeper", created)
	if err := interrupted.AppendDispatchTerminal(DispatchTerminal{Outcome: DispatchInterrupted}); err != nil {
		t.Fatalf("append interrupted terminal: %v", err)
	}
	if _, err := completed.CommitMessage(MessageInput{Role: llm.RoleAssistant, Msg: jsontext.Value(`{"role":"assistant","text":"retained answer"}`)}); err != nil {
		t.Fatalf("append completed answer: %v", err)
	}
	terminal := DispatchTerminal{
		Outcome: DispatchOK,
	}
	if err := completed.AppendDispatchTerminal(terminal); err != nil {
		t.Fatalf("append successful terminal: %v", err)
	}
	releaseChild(t, completedLease)

	children, err := parent.RecordedChildren()
	if err != nil {
		t.Fatalf("recorded children: %v", err)
	}
	want := []*RecordedChild{
		{ID: unfinished.Dispatch(), Slug: "unfinished", JournalPath: unfinished.Path()},
		{ID: interrupted.Dispatch(), Slug: "interrupted", JournalPath: interrupted.Path(), Terminal: &DispatchTerminal{Outcome: DispatchInterrupted}},
		{ID: completed.Dispatch(), Slug: "completed", JournalPath: completed.Path(), Terminal: &terminal},
	}
	if !reflect.DeepEqual(children, want) {
		t.Errorf("recorded children = %+v, want %+v", children, want)
	}
	if err := unfinished.AppendDispatchTerminal(DispatchTerminal{Outcome: DispatchTimeout}); err != nil {
		t.Fatalf("append timeout terminal: %v", err)
	}
	fresh, err := parent.RecordedChildren()
	if err != nil || len(fresh) != 3 {
		t.Fatalf("fresh children = %v, %v, want three, nil", fresh, err)
	}
	if fresh[0].Terminal == nil {
		t.Fatalf("fresh terminal = nil, want non-nil")
	}
	if got, want := fresh[0].Terminal.Outcome, DispatchTimeout; got != want {
		t.Errorf("fresh outcome = %q, want %q", got, want)
	}
	if got, want := children[0].Terminal, (*DispatchTerminal)(nil); got != want {
		t.Errorf("prior snapshot terminal = %v, want %v", got, want)
	}
	replay, err := unfinished.ReplayDispatch()
	if err != nil {
		t.Fatalf("replay child before resume: %v", err)
	}
	if err := unfinished.Resume(*replay.EffectiveBaseline, "continue child"); err != nil {
		t.Fatalf("resume child: %v", err)
	}
	resumed, err := parent.RecordedChildren()
	if err != nil || len(resumed) != 3 {
		t.Fatalf("children after child resume = %v, %v, want three, nil", resumed, err)
	}
	if got, want := resumed[0], (&RecordedChild{
		ID:          unfinished.Dispatch(),
		Slug:        "unfinished",
		JournalPath: unfinished.Path(),
	}); !reflect.DeepEqual(got, want) {
		t.Errorf("resumed child snapshot = %+v, want %+v", got, want)
	}
	releaseChild(t, parentLease)
	if _, err := parent.RecordedChildren(); !errors.Is(err, ErrLeaseBusy) {
		t.Errorf("released owner lookup error = %v, want %v", err, ErrLeaseBusy)
	}
}

func TestRecordedChildrenUnreadable(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"Subagent", "Claude"} {
		t.Run(name, func(t *testing.T) {
			store, main := createStoreWithMain(t, t.TempDir(), testSession)
			baseline := testDispatchBaseline(t, testSession)
			isClaude := name == "Claude"
			if isClaude {
				baseline.Claude = &ClaudeDispatch{SystemPrompt: "Review"}
				baseline.Inference = InferenceSettings{}
				baseline.Curator = nil
			}
			child, lease, err := store.CreateDispatch(testSession, testDispatch, baseline, "prior task")
			if err != nil {
				t.Fatalf("create child: %v", err)
			}
			t.Cleanup(func() {
				if err := lease.Close(); err != nil {
					t.Errorf("close child lease: %v", err)
				}
			})
			children, err := main.RecordedChildren()
			if err != nil || len(children) != 1 {
				t.Fatalf("children = %v, %v, want one, nil", children, err)
			}
			want := &RecordedChild{
				ID:          child.Dispatch(),
				Slug:        baseline.Slug,
				JournalPath: child.Path(),
				Claude:      isClaude,
			}
			if got := children[0]; !reflect.DeepEqual(got, want) {
				t.Errorf("readable child = %+v, want %+v", got, want)
			}
			if err := child.AppendDispatchTerminal(DispatchTerminal{Outcome: DispatchInterrupted}); err != nil {
				t.Fatalf("append interrupted terminal: %v", err)
			}
			raw, err := os.ReadFile(child.Path())
			if err != nil {
				t.Fatalf("read child: %v", err)
			}
			if err := os.WriteFile(child.Path(), append(raw, []byte(`{"seq":`)...), 0o600); err != nil {
				t.Fatalf("truncate child tail: %v", err)
			}
			children, err = main.RecordedChildren()
			if err != nil || len(children) != 1 {
				t.Fatalf("children with unreadable journal = %v, %v, want one, nil", children, err)
			}
			if got := children[0].ReadError; !errors.Is(got, ErrInvalid) {
				t.Errorf("child read error = %v, want %v", got, ErrInvalid)
			}
			want.ReadError = children[0].ReadError
			if got := children[0]; !reflect.DeepEqual(got, want) {
				t.Errorf("unreadable child = %+v, want %+v", got, want)
			}
		})
	}
}

func TestRecordedChildrenEnumerationFailure(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	_, main := createStoreWithMain(t, root, testSession)
	if err := os.WriteFile(filepath.Join(root, testSession, agentsDir), []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("replace agents directory: %v", err)
	}
	if _, err := main.RecordedChildren(); !errors.Is(err, syscall.ENOTDIR) {
		t.Errorf("child enumeration error = %v, want %v", err, syscall.ENOTDIR)
	}
}

func TestChildLeaseExactParentAndSlugAuthority(t *testing.T) {
	root := t.TempDir()
	store, main := createStoreWithMain(t, root, testSession)
	base := time.Date(2026, time.August, 2, 0, 0, 0, 0, time.UTC)
	planner, plannerLease := createChild(t, store, testSession, "Plan001", "", "planner", base)
	rootChildCandidate, rootChildCandidateLease := createChild(t, store, testSession, "Root001", "", "target", base.Add(time.Second))
	if err := rootChildCandidate.AppendDispatchTerminal(DispatchTerminal{Outcome: DispatchCancelled}); err != nil {
		t.Fatalf("AppendDispatchTerminal root child: %v", err)
	}
	releaseChild(t, rootChildCandidateLease)
	direct, directLease := createChild(t, store, testSession, "Direct1", planner.Dispatch(), "target", base.Add(2*time.Second))
	if err := direct.AppendDispatchTerminal(DispatchTerminal{Outcome: DispatchCancelled}); err != nil {
		t.Fatalf("AppendDispatchTerminal direct child: %v", err)
	}
	releaseChild(t, directLease)
	other, otherLease := createChild(t, store, testSession, "Other01", "", "other", base.Add(3*time.Second))
	_, unrelatedLease := createChild(t, store, testSession, "Unrel01", other.Dispatch(), "target", base.Add(4*time.Second))
	releaseChild(t, unrelatedLease)
	releaseChild(t, otherLease)
	lonely, _ := createChild(t, store, testSession, "Lonely1", "", "lonely", base.Add(5*time.Second))
	otherStore, _ := createStoreWithMain(t, root, childSession)
	_, otherSessionLease := createChild(t, otherStore, childSession, "OtherSs", "", "target", base.Add(6*time.Second))
	releaseChild(t, otherSessionLease)

	rootChild, rootLease, err := store.LeaseChild(main, "target")
	if err != nil {
		t.Fatalf("LeaseChild root: %v", err)
	}
	if got, want := rootChild.Dispatch(), "Root001"; got != want {
		t.Errorf("root child = %q, want %q", got, want)
	}
	if err := rootLease.Close(); err != nil {
		t.Fatalf("Close root lease: %v", err)
	}
	plannerChild, selectedLease, err := store.LeaseChild(planner, "target")
	if err != nil {
		t.Fatalf("LeaseChild planner: %v", err)
	}
	if got, want := plannerChild.Dispatch(), "Direct1"; got != want {
		t.Errorf("planner child = %q, want %q", got, want)
	}
	if err := selectedLease.Close(); err != nil {
		t.Fatalf("Close planner lease: %v", err)
	}
	releaseChild(t, plannerLease)
	if child, lease, err := store.LeaseChild(planner, "target"); !errors.Is(err, ErrLeaseBusy) {
		t.Errorf("released parent lease error = %v, want %v", err, ErrLeaseBusy)
	} else if child != nil || lease != nil {
		t.Errorf("released parent lease = (%v, %v), want (nil, nil)", child, lease)
	}
	if child, lease, err := store.LeaseChild(lonely, "target"); !errors.Is(err, ErrNotFound) {
		t.Errorf("out-of-scope lease error = %v, want %v", err, ErrNotFound)
	} else if child != nil || lease != nil {
		t.Errorf("out-of-scope lease = (%v, %v), want (nil, nil)", child, lease)
	}
}

func TestChildLeaseSelection(t *testing.T) {
	base := time.Date(2026, time.August, 2, 0, 0, 0, 0, time.UTC)
	completed := func(offset time.Duration) *time.Time {
		value := base.Add(offset)
		return &value
	}
	type childCase struct {
		id        string
		created   time.Time
		completed *time.Time
	}
	tests := []struct {
		name     string
		children []childCase
		wantID   string
	}{
		{
			name: "LatestCompletion",
			children: []childCase{
				{
					id:        "ZuluA01",
					created:   base,
					completed: completed(3 * time.Minute),
				},
				{
					id:        "AlphaB1",
					created:   base.Add(time.Second),
					completed: completed(2 * time.Minute),
				},
			},
			wantID: "ZuluA01",
		},
		{
			name: "CompletedEpoch",
			children: []childCase{
				{
					id:        "Ended01",
					created:   base,
					completed: completed(time.Minute),
				},
				{id: "Running1", created: base.Add(time.Hour)},
			},
			wantID: "Ended01",
		},
		{
			name: "UnterminatedFallback",
			children: []childCase{
				{id: "Running1", created: base},
			},
			wantID: "Running1",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			store, main := createStoreWithMain(t, t.TempDir(), testSession)
			for _, child := range test.children {
				journal, lease := createChild(t, store, testSession, child.id, "", "target", child.created)
				if child.completed != nil {
					appendTerminalRecord(t, journal, *child.completed)
				}
				releaseChild(t, lease)
			}
			selected, lease, err := store.LeaseChild(main, "target")
			if err != nil {
				t.Fatalf("LeaseChild: %v", err)
			}
			if got, want := selected.Dispatch(), test.wantID; got != want {
				t.Errorf("selected dispatch = %q, want %q", got, want)
			}
			if err := lease.Close(); err != nil {
				t.Errorf("Close lease: %v", err)
			}
		})
	}
}

func TestChildLeaseRejectsCompletionTie(t *testing.T) {
	base := time.Date(2026, time.August, 2, 0, 0, 0, 0, time.UTC)
	completed := base.Add(time.Minute)
	store, main := createStoreWithMain(t, t.TempDir(), testSession)
	for i, id := range []string{"First01", "Second1"} {
		journal, journalLease := createChild(t, store, testSession, id, "", "target", base.Add(time.Duration(i)*time.Second))
		appendTerminalRecord(t, journal, completed)
		releaseChild(t, journalLease)
	}
	if journal, lease, err := store.LeaseChild(main, "target"); !errors.Is(err, ErrDispatchAmbiguous) {
		t.Errorf("LeaseChild error = %v, want %v", err, ErrDispatchAmbiguous)
	} else if journal != nil || lease != nil {
		t.Errorf("ambiguous lease = (%v, %v), want (nil, nil)", journal, lease)
	}
}

func TestChildLeaseStrictReplayLeavesInvalidJournal(t *testing.T) {
	tests := []struct {
		name   string
		suffix []byte
	}{
		{name: "Malformed", suffix: []byte("not-json\n")},
		{name: "Torn", suffix: []byte(`{"seq":3`)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store, main := createStoreWithMain(t, t.TempDir(), testSession)
			journal, journalLease := createChild(t, store, testSession, testDispatch, "", "target", time.Date(2026, time.August, 2, 0, 0, 0, 0, time.UTC))
			releaseChild(t, journalLease)
			file, err := os.OpenFile(journal.Path(), os.O_WRONLY|os.O_APPEND, 0)
			if err != nil {
				t.Fatalf("OpenFile: %v", err)
			}
			if _, err := file.Write(tt.suffix); err != nil {
				t.Fatalf("Write corruption: %v", err)
			}
			if err := file.Close(); err != nil {
				t.Fatalf("Close corruption file: %v", err)
			}
			before, err := os.ReadFile(journal.Path())
			if err != nil {
				t.Fatalf("ReadFile before lease: %v", err)
			}
			if leased, lease, err := store.LeaseChild(main, "target"); !errors.Is(err, ErrInvalid) {
				t.Errorf("LeaseChild error = %v, want %v", err, ErrInvalid)
			} else if leased != nil || lease != nil {
				t.Errorf("invalid lease = (%v, %v), want (nil, nil)", leased, lease)
			}
			after, err := os.ReadFile(journal.Path())
			if err != nil {
				t.Fatalf("ReadFile after lease: %v", err)
			}
			if !bytes.Equal(after, before) {
				t.Errorf("journal changed after failed replay")
			}
		})
	}
}

func TestDispatchResumeEpochs(t *testing.T) {
	root := t.TempDir()
	store, main := createStoreWithMain(t, root, testSession)
	created := time.Date(2026, time.August, 2, 0, 0, 0, 0, time.UTC)
	original, originalLease := createChild(t, store, testSession, testDispatch, "", "target", created)
	if err := original.AppendDispatchTerminal(DispatchTerminal{Outcome: DispatchCancelled}); err != nil {
		t.Fatalf("AppendDispatchTerminal initial epoch: %v", err)
	}
	running := testDispatchBaseline(t, testSession)
	running.Slug = "target"
	var err error
	running.CreatedAt, err = NewUTCTime(created.Add(time.Minute))
	if err != nil {
		t.Fatalf("NewUTCTime running epoch: %v", err)
	}
	if err := original.Resume(running, "keep working"); err != nil {
		t.Fatalf("Resume running epoch: %v", err)
	}
	releaseChild(t, originalLease)
	leased, lease, err := store.LeaseChild(main, "target")
	if err != nil {
		t.Fatalf("LeaseChild: %v", err)
	}
	defer lease.Close()
	resume := testDispatchBaseline(t, testSession)
	resume.Slug = "target"
	resume.CreatedAt, err = NewUTCTime(created.Add(2 * time.Minute))
	if err != nil {
		t.Fatalf("NewUTCTime resumed epoch: %v", err)
	}
	before, err := leased.Records()
	if err != nil {
		t.Fatalf("Records before resume: %v", err)
	}
	if err := leased.Append(Record{Type: RecordDispatchResume, DispatchBaseline: &resume}); !errors.Is(err, ErrInvalid) {
		t.Errorf("direct resume append error = %v, want %v", err, ErrInvalid)
	}
	if err := leased.Resume(resume, "continue"); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if got, want := leased.Dispatch(), original.Dispatch(); got != want {
		t.Errorf("resumed dispatch = %q, want %q", got, want)
	}
	if got, want := leased.Path(), original.Path(); got != want {
		t.Errorf("resumed path = %q, want %q", got, want)
	}
	snapshot, err := leased.SnapshotContext()
	if err != nil {
		t.Fatalf("SnapshotContext: %v", err)
	}
	if got, want := snapshot.Projection.JournalPath, original.Path(); got != want {
		t.Errorf("resumed recovery path = %q, want %q", got, want)
	}
	replay, err := leased.ReplayDispatch()
	if err != nil {
		t.Fatalf("ReplayDispatch: %v", err)
	}
	if replay.Terminal != nil {
		t.Errorf("effective terminal = %v, want nil", replay.Terminal)
	}
	if got, want := len(replay.Records), len(before)+3; got != want {
		t.Fatalf("record count = %d, want %d", got, want)
	}
	terminal := replay.Records[len(before)]
	boundary := replay.Records[len(before)+1]
	prompt := replay.Records[len(before)+2]
	if terminal.Type != RecordDispatchTerminal || terminal.Terminal == nil || terminal.Terminal.Outcome != DispatchInterrupted {
		t.Errorf("interrupted terminal = %+v, want outcome %q", terminal, DispatchInterrupted)
	}
	if terminal.Timestamp.IsZero() || terminal.Timestamp.Location() != time.UTC {
		t.Errorf("interrupted completion timestamp = %v, want nonzero UTC", terminal.Timestamp)
	}
	if boundary.Type != RecordDispatchResume || prompt.Type != RecordMessage || prompt.Role != llm.RoleUser {
		t.Errorf("resume boundary records = (%q, %q/%q), want (%q, %q/%q)", boundary.Type, prompt.Type, prompt.Role, RecordDispatchResume, RecordMessage, llm.RoleUser)
	}
	if got, want := replay.Messages[len(replay.Messages)-1].Message.Text, "continue"; got != want {
		t.Errorf("continuation prompt = %q, want %q", got, want)
	}
	terminals := 0
	for _, record := range replay.Records {
		if record.Type == RecordDispatchTerminal {
			terminals++
		}
	}
	if got, want := terminals, 2; got != want {
		t.Errorf("historical terminal count = %d, want %d", got, want)
	}
	if err := leased.AppendDispatchTerminal(DispatchTerminal{Outcome: DispatchCancelled}); err != nil {
		t.Fatalf("AppendDispatchTerminal resumed epoch: %v", err)
	}
	replay, err = leased.ReplayDispatch()
	if err != nil {
		t.Fatalf("ReplayDispatch after terminal: %v", err)
	}
	if replay.Terminal == nil || replay.Terminal.Outcome != DispatchCancelled {
		t.Errorf("effective terminal = %+v, want outcome %q", replay.Terminal, DispatchCancelled)
	}
	entries, err := os.ReadDir(filepath.Dir(original.Path()))
	if err != nil {
		t.Fatalf("ReadDir agents: %v", err)
	}
	journals := 0
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".jsonl") {
			journals++
		}
	}
	if got, want := journals, 1; got != want {
		t.Errorf("journal count = %d, want %d", got, want)
	}
}

func TestRuntimeBaselineRoundTrip(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*RuntimeBaseline)
	}{
		{name: "CuratorOptional", mutate: func(b *RuntimeBaseline) { b.Curator = nil }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			baseline := testRuntimeBaseline()
			test.mutate(&baseline)
			want := baseline
			baseline.SystemProfile = "code-review.md"
			journal := mustCreateMain(t, t.TempDir(), testSession, baseline)
			replay, err := journal.Replay()
			if err != nil {
				t.Fatalf("Replay: %v", err)
			}
			if got := *replay.Baseline; !reflect.DeepEqual(got, want) {
				t.Errorf("baseline = %+v, want %+v", got, want)
			}
		})
	}
}

func TestMainCanonicalLayout(t *testing.T) {
	root := t.TempDir()
	journal := mustCreateMain(t, root, testSession, testRuntimeBaseline())
	if got, want := journal.Path(), filepath.Join(root, testSession, "main.jsonl"); got != want {
		t.Errorf("path = %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(root, testSession, "gen")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("gen directory error = %v, want not exist", err)
	}
	if _, err := os.Stat(filepath.Join(root, testSession, "main.jsonl")); err != nil {
		t.Fatalf("main journal: %v", err)
	}
	old := filepath.Join(root, childSession, "gen", "session.jsonl")
	if err := os.MkdirAll(filepath.Dir(old), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(old, []byte("garbage\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	s, err := NewStore(root)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if _, err := s.OpenMain(testSession); err != nil {
		t.Errorf("OpenMain(%q) = %v, want nil", testSession, err)
	}
	if _, err := s.OpenMain(childSession); !errors.Is(err, ErrNotFound) {
		t.Errorf("OpenMain(%q) error = %v, want ErrNotFound", childSession, err)
	}
	if _, err := Open(root, childSession); !errors.Is(err, ErrNotFound) {
		t.Errorf("old-layout Open error = %v, want ErrNotFound", err)
	}
}

func TestDispatchCreateReplayAndPermissions(t *testing.T) {
	store, journal := createDispatch(t)
	if got, want := journal.Path(), filepath.Join(store.Root(), testSession, "agents", testDispatch+".jsonl"); got != want {
		t.Errorf("dispatch path = %q, want %q", got, want)
	}
	if got, want := journal.scope, ScopeDispatch; got != want {
		t.Errorf("scope = %v, want %v", got, want)
	}
	info, err := os.Stat(filepath.Dir(journal.Path()))
	if err != nil {
		t.Fatalf("Stat agents: %v", err)
	}
	if got, want := info.Mode().Perm(), os.FileMode(0o700); got != want {
		t.Errorf("agents mode = %o, want %o", got, want)
	}
	info, err = os.Stat(journal.Path())
	if err != nil {
		t.Fatalf("Stat dispatch: %v", err)
	}
	if got, want := info.Mode().Perm(), os.FileMode(0o600); got != want {
		t.Errorf("dispatch mode = %o, want %o", got, want)
	}
	r, err := journal.ReplayDispatch()
	if err != nil {
		t.Fatalf("ReplayDispatch: %v", err)
	}
	if got, want := len(r.Records), 2; got != want {
		t.Errorf("records = %d, want %d", got, want)
	}
	if got, want := len(r.Messages), 1; got != want {
		t.Fatalf("messages = %d, want %d", got, want)
	}
	prompt := &r.Messages[0]
	if got, want := prompt.Seq, uint64(2); got != want {
		t.Errorf("prompt sequence = %d, want %d", got, want)
	}
	if got, want := prompt.Role, llm.RoleUser; got != want {
		t.Errorf("prompt role = %q, want %q", got, want)
	}
	if got, want := prompt.Message.Text, "Review upstream #733 adversarially."; got != want {
		t.Errorf("prompt = %q, want %q", got, want)
	}
	if terminal := replayDispatchTerminal(t, r); terminal != nil {
		t.Errorf("terminal = %+v, want nil", terminal)
	}
}

func TestDispatchCollisionAndDeletedAppend(t *testing.T) {
	store, journal := createDispatch(t)
	baseline := testDispatchBaseline(t, testSession)
	if _, _, err := store.CreateDispatch(testSession, testDispatch, baseline, "other"); !errors.Is(err, ErrLeaseBusy) {
		t.Errorf("collision error = %v, want %v", err, ErrLeaseBusy)
	}
	data, err := os.ReadFile(journal.Path())
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if err := os.Remove(journal.Path()); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	_, err = journal.CommitMessage(MessageInput{Role: llm.RoleUser, Msg: jsontext.Value(`{"role":"user","text":"late"}`)})
	if !errors.Is(err, ErrPoisoned) {
		t.Errorf("deleted append error = %v, want ErrPoisoned", err)
	}
	if err := os.WriteFile(journal.Path(), data, 0o600); err != nil {
		t.Fatalf("restore journal: %v", err)
	}
	if _, err := journal.Records(); err != nil {
		t.Errorf("Records after restore: %v", err)
	}
	if _, err := journal.CommitMessage(MessageInput{Role: llm.RoleUser, Msg: jsontext.Value(`{"role":"user","text":"later"}`)}); !errors.Is(err, ErrPoisoned) {
		t.Errorf("append after restore = %v, want ErrPoisoned", err)
	}
}

func TestCorruptJournalSealsWritesButNotReads(t *testing.T) {
	_, journal := createDispatch(t)
	original, err := os.ReadFile(journal.Path())
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if err := os.WriteFile(journal.Path(), []byte("corrupt\n"), 0o600); err != nil {
		t.Fatalf("corrupt journal: %v", err)
	}
	message := MessageInput{Role: llm.RoleUser, Msg: jsontext.Value(`{"role":"user","text":"late"}`)}
	if _, err := journal.CommitMessage(message); !errors.Is(err, ErrPoisoned) || !errors.Is(err, ErrInvalid) {
		t.Errorf("append corrupt journal error = %v, want ErrPoisoned and ErrInvalid", err)
	}
	if _, err := journal.Records(); !errors.Is(err, ErrInvalid) {
		t.Errorf("Records corrupt journal error = %v, want ErrInvalid", err)
	}
	if err := os.WriteFile(journal.Path(), original, 0o600); err != nil {
		t.Fatalf("restore journal: %v", err)
	}
	if _, err := journal.Records(); err != nil {
		t.Errorf("Records restored journal: %v", err)
	}
	if _, err := journal.CommitMessage(message); !errors.Is(err, ErrPoisoned) {
		t.Errorf("append restored journal error = %v, want ErrPoisoned", err)
	}
}

func TestTransientBaselineReadFailureLeavesJournalWritable(t *testing.T) {
	journal := mustCreateMain(t, t.TempDir(), testSession, testRuntimeBaseline())
	original, err := os.ReadFile(journal.Path())
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if err := os.Remove(journal.Path()); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := os.Mkdir(journal.Path(), 0o700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	message := MessageInput{Role: llm.RoleUser, Msg: jsontext.Value(`{"role":"user","text":"retry"}`)}
	if _, err := journal.CommitMessage(message); err == nil || errors.Is(err, ErrPoisoned) {
		t.Errorf("transient commit error = %v, want non-poison error", err)
	}
	if err := os.Remove(journal.Path()); err != nil {
		t.Fatalf("remove directory: %v", err)
	}
	if err := os.WriteFile(journal.Path(), original, 0o600); err != nil {
		t.Fatalf("restore journal: %v", err)
	}
	if _, err := journal.CommitMessage(message); err != nil {
		t.Errorf("CommitMessage after restore: %v", err)
	}
}

func TestDispatchCreationErrorRedactsCandidateID(t *testing.T) {
	store, journal, creationLease := createOwnedDispatchAt(t, t.TempDir())
	if err := creationLease.Close(); err != nil {
		t.Fatalf("Close creation lease: %v", err)
	}
	_, _, err := store.CreateDispatch(testSession, testDispatch, testDispatchBaseline(t, testSession), "other")
	if !errors.Is(err, ErrExists) {
		t.Fatalf("collision error = %v, want ErrExists", err)
	}
	if !errors.Is(err, ErrDispatchCreation) {
		t.Errorf("collision error = %v, want ErrDispatchCreation", err)
	}
	if _, ok := errors.AsType[*DispatchCreationError](err); !ok {
		t.Errorf("collision error type = %T, want *DispatchCreationError", err)
	}
	lease, err := acquireLease(dispatchLockPath(journal.store.root, journal.session, journal.id))
	if err != nil {
		t.Fatalf("acquire lease after failed creation: %v", err)
	}
	if err := lease.Close(); err != nil {
		t.Errorf("Close reacquired lease: %v", err)
	}
}

func TestDispatchTypedStateAndTerminal(t *testing.T) {
	_, journal := createDispatch(t)
	if err := journal.AppendDispatchTerminal(DispatchTerminal{Outcome: DispatchError, Error: "failed"}); err != nil {
		t.Fatalf("AppendDispatchTerminal: %v", err)
	}
	r, err := journal.ReplayDispatch()
	if err != nil {
		t.Fatalf("ReplayDispatch: %v", err)
	}
	terminal := replayDispatchTerminal(t, r)
	if terminal == nil {
		t.Fatalf("terminal = nil, want error %q", "failed")
	}
	if got, want := terminal.Error, "failed"; got != want {
		t.Errorf("terminal error = %q, want %q", got, want)
	}
	if _, err := journal.CommitMessage(MessageInput{Role: llm.RoleUser, Msg: jsontext.Value(`{"role":"user","text":"after"}`)}); err == nil {
		t.Errorf("append after terminal = nil, want error")
	}
}

func TestDispatchAssistantToolUnitIsOrdered(t *testing.T) {
	_, journal := createDispatch(t)
	assistant := MessageInput{Role: llm.RoleAssistant, Msg: jsontext.Value(`{"role":"assistant","text":"work","tool_calls":[{"ID":"a","ItemID":"","Name":"one","Input":{}},{"ID":"b","ItemID":"","Name":"two","Input":{}}]}`)}
	first := MessageInput{Role: llm.RoleTool, Msg: jsontext.Value(`{"role":"tool","tool_id":"a","text":"one"}`)}
	second := MessageInput{Role: llm.RoleTool, Msg: jsontext.Value(`{"role":"tool","tool_id":"b","text":"two"}`)}
	if _, err := journal.CommitAssistantToolUnit(assistant, first, second); err != nil {
		t.Fatalf("AppendAssistantToolUnit: %v", err)
	}
	if _, err := journal.CommitMessage(MessageInput{Role: llm.RoleUser, Msg: jsontext.Value(`{"role":"user","text":"next"}`)}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	bad := filepath.Join(filepath.Dir(journal.Path()), "bad.jsonl")
	raw, err := os.ReadFile(journal.Path())
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	lines := bytes.Split(raw, []byte{'\n'})
	if len(lines) < 6 {
		t.Fatalf("records = %d, want at least 4", len(lines)-2)
	}
	lines[4], lines[5] = lines[5], lines[4]
	if err := os.WriteFile(bad, bytes.Join(lines, []byte{'\n'}), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := parseJournal(bad, ScopeDispatch, string(testDispatch)); !errors.Is(err, ErrInvalid) {
		t.Errorf("reordered replay error = %v, want ErrInvalid", err)
	}
}

func TestDispatchScopeRejectsMainRecords(t *testing.T) {
	_, journal := createDispatch(t)
	if _, err := journal.CommitSystemPrompt("bad", "", ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("dispatch system prompt append error = %v, want %v", err, ErrInvalid)
	}
	main := mustCreateMain(t, t.TempDir(), testSession, testRuntimeBaseline())
	if err := main.AppendDispatchTerminal(DispatchTerminal{Outcome: DispatchOK}); !errors.Is(err, ErrInvalid) {
		t.Errorf("main terminal append error = %v, want %v", err, ErrInvalid)
	}
}

func TestDiagnosticAssistantArtifactsStayOutsideOperationalReplay(t *testing.T) {
	journal := mustCreateMain(t, t.TempDir(), testSession, testRuntimeBaseline())
	data := jsontext.Value(`{
		"excluded_from_history": true,
		"partial": true,
		"message": {"role":"assistant","text":"partial answer"},
		"reasoning": "partial reasoning",
		"tool_results": [{"id":"call-1","output":"partial result","is_error":false}]
	}`)
	if err := journal.AppendDiagnostic("completion_anomaly", data); err != nil {
		t.Fatalf("AppendDiagnostic: %v", err)
	}

	replay, err := journal.Replay()
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	snapshot, err := journal.SnapshotContext()
	if err != nil {
		t.Fatalf("SnapshotContext: %v", err)
	}
	diagnosticCount := 0
	for _, record := range replay.Records {
		if record.Type == RecordDiagnostic {
			diagnosticCount++
		}
	}
	if got, want := diagnosticCount, 1; got != want {
		t.Errorf("diagnostic records = %d, want %d", got, want)
	}
	if got := len(replay.Messages); got != 0 {
		t.Errorf("messages = %d, want 0", got)
	}
	if got := len(snapshot.Projection.Suffix); got != 0 {
		t.Errorf("context suffix = %d, want 0", got)
	}
}

func TestDispatchDiagnosticRoundTrip(t *testing.T) {
	_, journal := createDispatch(t)
	if err := journal.AppendDiagnostic("completion_anomaly", jsontext.Value(`{"reason":"empty"}`)); err != nil {
		t.Fatalf("AppendDiagnostic: %v", err)
	}
	if _, err := journal.CommitMessage(MessageInput{Role: llm.RoleAssistant, Msg: jsontext.Value(`{"role":"assistant","text":"done"}`)}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	if err := journal.AppendDispatchTerminal(DispatchTerminal{Outcome: DispatchOK}); err != nil {
		t.Fatalf("AppendDispatchTerminal: %v", err)
	}
	replay, err := journal.ReplayDispatch()
	if err != nil {
		t.Fatalf("ReplayDispatch: %v", err)
	}
	var names []string
	for _, r := range replay.Records {
		if r.Type == RecordDiagnostic {
			names = append(names, r.Name)
		}
	}
	if got, want := names, []string{"completion_anomaly"}; !slices.Equal(got, want) {
		t.Errorf("diagnostic names = %v, want %v", got, want)
	}
	terminal := replayDispatchTerminal(t, replay)
	if terminal == nil {
		t.Fatalf("terminal = nil, want outcome %q", DispatchOK)
	}
	if got, want := terminal.Outcome, DispatchOK; got != want {
		t.Errorf("terminal outcome = %q, want %q", got, want)
	}
}

func TestJournalBaselinesRequireCompleteInferenceSettings(t *testing.T) {
	containers := []struct {
		name string
		key  string
	}{
		{"Inference", "inference"},
		{"Curator", "curator"},
	}
	fields := []struct {
		name string
		key  string
	}{
		{"Model", "model"},
		{"Sampling", "sampling"},
		{"Effort", "effort"},
		{"ThinkingBudget", "thinking_budget"},
		{"SystemPrompt", "system_prompt"},
	}
	for _, scope := range []string{"Runtime", "Dispatch"} {
		for _, container := range containers {
			for _, field := range fields {
				t.Run(scope+container.name+field.name, func(t *testing.T) {
					root := t.TempDir()
					store, err := NewStore(root)
					if err != nil {
						t.Fatalf("NewStore: %v", err)
					}
					var (
						journal *Journal
						lease   *Lease
					)
					if scope == "Runtime" {
						journal, err = store.CreateMain(testSession, testRuntimeBaseline())
					} else {
						journal, lease, err = store.CreateDispatch(testSession, testDispatch, testDispatchBaseline(t, testSession), "prompt")
					}
					if err != nil {
						t.Fatalf("Create journal: %v", err)
					}
					if lease != nil {
						t.Cleanup(func() {
							if err := lease.Close(); err != nil {
								t.Errorf("Close dispatch lease: %v", err)
							}
						})
					}
					malformBaselineInference(t, journal.Path(), container.key, field.key)
					if scope == "Runtime" {
						_, err = store.OpenMain(testSession)
					} else {
						_, err = journal.ReplayDispatch()
					}
					if !errors.Is(err, ErrInvalid) {
						t.Errorf("replay error = %v, want %v", err, ErrInvalid)
					}
				})
			}
		}
	}
}

func malformBaselineInference(t *testing.T, path, container, field string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	lines := bytes.Split(raw, []byte{'\n'})
	if len(lines) < 2 {
		t.Fatalf("journal lines = %d, want baseline", len(lines))
	}
	var record map[string]jsontext.Value
	if err := json.Unmarshal(lines[1], &record); err != nil {
		t.Fatalf("Unmarshal baseline: %v", err)
	}
	var settings map[string]jsontext.Value
	if err := json.Unmarshal(record[container], &settings); err != nil {
		t.Fatalf("Unmarshal %s: %v", container, err)
	}
	delete(settings, field)
	record[container], err = json.Marshal(settings)
	if err != nil {
		t.Fatalf("Marshal settings: %v", err)
	}
	lines[1], err = json.Marshal(record)
	if err != nil {
		t.Fatalf("Marshal baseline: %v", err)
	}
	if err := os.WriteFile(path, bytes.Join(lines, []byte{'\n'}), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func TestSamplingStrictPointers(t *testing.T) {
	omitted, err := json.Marshal(Sampling{})
	if err != nil {
		t.Fatalf("Marshal omitted: %v", err)
	}
	if got, want := string(omitted), "{}"; got != want {
		t.Errorf("omitted sampling = %q, want %q", got, want)
	}
	zero := Sampling{
		Temperature: new(float64(0)),
		TopP:        new(float64(0)),
		TopK:        new(0),
		MinP:        new(float64(0)),
	}
	encoded, err := json.Marshal(zero)
	if err != nil {
		t.Fatalf("Marshal zero: %v", err)
	}
	var decoded Sampling
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("Unmarshal zero: %v", err)
	}
	if decoded.Temperature == nil || *decoded.Temperature != 0 || decoded.TopP == nil || decoded.TopK == nil || decoded.MinP == nil {
		t.Errorf("decoded zero = %+v, want nonnil pointers", decoded)
	}
	tests := []struct {
		raw     string
		wantErr error
	}{
		{raw: `{"temperature":null}`, wantErr: ErrInvalid},
		{raw: `{"top_p":null}`, wantErr: ErrInvalid},
		{raw: `{"top_k":null}`, wantErr: ErrInvalid},
		{raw: `{"min_p":null}`, wantErr: ErrInvalid},
		{raw: `{"temperature":NaN}`},
	}
	for _, test := range tests {
		var got Sampling
		err := json.Unmarshal([]byte(test.raw), &got)
		if test.wantErr != nil && !errors.Is(err, test.wantErr) {
			t.Errorf("Unmarshal(%s) error = %v, want %v", test.raw, err, test.wantErr)
		}
		if test.wantErr == nil && err == nil {
			t.Errorf("Unmarshal(%s) error = nil, want non-nil", test.raw)
		}
	}
}

func TestDispatchBaselineValidation(t *testing.T) {
	base := testDispatchBaseline(t, testSession)
	cases := []struct {
		name    string
		edit    func(*DispatchBaseline)
		wantErr error
	}{
		{name: "DescriptiveIntent", edit: func(b *DispatchBaseline) { b.Intent = "Review the ownership boundaries" }},
		{name: "DepthBeyondTwo", edit: func(b *DispatchBaseline) { b.Depth = 5; b.ParentDispatch = testDispatch }},
		{name: "DepthTwo", edit: func(b *DispatchBaseline) { b.Depth = 2; b.ParentDispatch = testDispatch }},
		{
			name:    "MissingDirectory",
			edit:    func(b *DispatchBaseline) { b.Directory = "" },
			wantErr: ErrInvalid,
		},
		{
			name:    "RelativeDirectory",
			edit:    func(b *DispatchBaseline) { b.Directory = "caller-directory" },
			wantErr: ErrInvalid,
		},
		{
			name:    "DepthOneParent",
			edit:    func(b *DispatchBaseline) { b.ParentDispatch = testDispatch },
			wantErr: ErrInvalid,
		},
		{
			name:    "TimeoutTooSmall",
			edit:    func(b *DispatchBaseline) { b.TimeoutSeconds = 0 },
			wantErr: ErrInvalid,
		},
		{
			name:    "UnknownSelector",
			edit:    func(b *DispatchBaseline) { b.EffortSelector = "session" },
			wantErr: ErrInvalid,
		},
		{
			name:    "UnsortedTools",
			edit:    func(b *DispatchBaseline) { b.Tools = []string{"tool_yield", "tool_read"} },
			wantErr: ErrInvalid,
		},
		{name: "NestedSubagentTool", edit: func(b *DispatchBaseline) {
			b.Depth = 2
			b.ParentDispatch = testDispatch
			b.Tools = []string{"tool_read", "tool_subagent", "tool_yield"}
		}},
		{name: "MultilineIntent", edit: func(b *DispatchBaseline) { b.Intent = "Review concurrency.\nReport evidence." }},
		{
			name:    "EmptyIntent",
			edit:    func(b *DispatchBaseline) { b.Intent = "" },
			wantErr: ErrInvalid,
		},
		{
			name:    "WhitespaceIntent",
			edit:    func(b *DispatchBaseline) { b.Intent = " \n" },
			wantErr: ErrInvalid,
		},
		{
			name:    "InvalidIntent",
			edit:    func(b *DispatchBaseline) { b.Intent = string([]byte{0xff}) },
			wantErr: ErrInvalid,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := base
			got.Tools = append([]string(nil), base.Tools...)
			tc.edit(&got)
			err := validateDispatchBaseline(&got, testSession)
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("validateDispatchBaseline error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

func TestDispatchBaselineBounds(t *testing.T) {
	cases := []struct {
		name    string
		claude  bool
		timeout int
		wantErr error
	}{
		{name: "YahMinimum", timeout: 1},
		{name: "YahMaximum", timeout: 7200},
		{name: "YahNoTimeout", wantErr: ErrInvalid},
		{
			name:    "YahLongTimeout",
			timeout: 7201,
			wantErr: ErrInvalid,
		},
		{
			name:    "ClaudeTimeoutOnly",
			claude:  true,
			timeout: 2700,
		},
		{
			name:    "ClaudeLongTimeout",
			claude:  true,
			timeout: 86400,
		},
		{
			name:    "ClaudeNoTimeout",
			claude:  true,
			wantErr: ErrInvalid,
		},
		{
			name:    "ClaudeNegativeTimeout",
			claude:  true,
			timeout: -1,
			wantErr: ErrInvalid,
		},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			baseline := testDispatchBaseline(t, testSession)
			baseline.TimeoutSeconds = tt.timeout
			if tt.claude {
				baseline.Claude = &ClaudeDispatch{SystemPrompt: "Review"}
				baseline.Inference = InferenceSettings{}
				baseline.Curator = nil
			}
			if err := validateDispatchBaseline(&baseline, testSession); !errors.Is(err, tt.wantErr) {
				t.Errorf("baseline error = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestTerminalFieldRules(t *testing.T) {
	valid := func(outcome, extra string) error {
		root := t.TempDir()
		store, err := NewStore(root)
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		j, lease, err := store.CreateDispatch(testSession, testDispatch, testDispatchBaseline(t, testSession), "p")
		if err != nil {
			t.Fatalf("CreateDispatch: %v", err)
		}
		defer lease.Close()
		path := j.Path()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		line := []byte(`{"seq":3,"type":"dispatch_terminal","outcome":"` + outcome + `"` + extra + `,"timestamp":"2026-08-02T00:01:00Z"}` + "\n")
		if err := os.WriteFile(path, append(raw, line...), 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		_, err = j.ReplayDispatch()
		return err
	}
	for _, tc := range []struct {
		name, outcome, extra string
		wantErr              bool
	}{
		{"OkWithNull", "ok", `,"error":null`, true},
		{"OkWithEmpty", "ok", `,"error":""`, true},
		{"ErrorMissing", "error", "", true},
		{"ErrorPresent", "error", `,"error":"boom"`, false},
		{"TimeoutWithError", "timeout", `,"error":"boom"`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := valid(tc.outcome, tc.extra)
			if got := err != nil; got != tc.wantErr {
				t.Errorf("error = %v, want error %v", err, tc.wantErr)
			}
		})
	}
}

func TestTerminalTimestampRules(t *testing.T) {
	tests := []struct {
		name      string
		timestamp string
		wantErr   bool
	}{
		{name: "Missing", wantErr: true},
		{
			name:      "Null",
			timestamp: `,"timestamp":null`,
			wantErr:   true,
		},
		{
			name:      "Zero",
			timestamp: `,"timestamp":"0001-01-01T00:00:00Z"`,
			wantErr:   true,
		},
		{
			name:      "Offset",
			timestamp: `,"timestamp":"2026-08-02T00:01:00+00:00"`,
			wantErr:   true,
		},
		{
			name:      "Noncanonical",
			timestamp: `,"timestamp":"2026-08-02T00:01:00.000Z"`,
			wantErr:   true,
		},
		{name: "UTC", timestamp: `,"timestamp":"2026-08-02T00:01:00Z"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, journal := createDispatch(t)
			line := []byte(`{"seq":3,"type":"dispatch_terminal","outcome":"cancelled"` + tt.timestamp + `}` + "\n")
			if err := AppendFile(journal.Path(), line); err != nil {
				t.Fatalf("AppendFile: %v", err)
			}
			_, err := journal.ReplayDispatch()
			if got := err != nil; got != tt.wantErr {
				t.Errorf("ReplayDispatch error = %v, want error %v", err, tt.wantErr)
			}
		})
	}
}

func parseHeader(line []byte) (*Header, error) {
	var h Header
	if err := json.Unmarshal(line, &h); err != nil {
		return nil, invalidf("header: %v", err)
	}
	scope, owner := ScopeMain, h.Session
	if h.Dispatch != "" {
		scope, owner = ScopeDispatch, h.Dispatch
	}
	h, err := decodeHeader(line, scope, owner)
	if err != nil {
		return nil, err
	}
	return &h, nil
}

func TestParseHeader(t *testing.T) {
	for _, tt := range []struct {
		name   string
		header Header
	}{
		{name: "Main", header: Header{
			Hostname: "test-host",
			Build:    "test",
			Session:  testSession,
		}},
		{name: "Rewind", header: Header{
			Hostname: "test-host",
			Build:    "test",
			Session:  childSession,
			Origin: &Origin{
				Session: testSession,
				Through: 2,
				Cause:   CauseRewind,
			},
		}},
		{name: "Fork", header: Header{
			Hostname: "test-host",
			Build:    "test",
			Session:  childSession,
			Origin: &Origin{
				Session: testSession,
				Through: 2,
				Cause:   CauseFork,
			},
		}},
		{name: "Dispatch", header: Header{
			Hostname: "test-host",
			Build:    "test",
			Dispatch: testDispatch,
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			line, err := json.Marshal(tt.header)
			if err != nil {
				t.Fatalf("marshal header: %v", err)
			}
			header, err := parseHeader(line)
			if err != nil {
				t.Fatalf("parseHeader: %v", err)
			}
			if got, want := *header, tt.header; !reflect.DeepEqual(got, want) {
				t.Errorf("header = %+v, want %+v", got, want)
			}
		})
	}
	for name, line := range map[string]string{
		"InvalidJSON":       `{`,
		"Record":            `{"seq":1,"type":"message"}`,
		"MissingBuild":      `{"session":"` + testSession + `"}`,
		"NullBuild":         `{"hostname":"test-host","build":null,"session":"` + testSession + `"}`,
		"EmptyBuild":        `{"hostname":"test-host","build":"","session":"` + testSession + `"}`,
		"InvalidSession":    `{"hostname":"test-host","build":"test","session":"not-a-uuid"}`,
		"ConflictingOwners": `{"hostname":"test-host","build":"test","session":"` + testSession + `","dispatch":"1234567"}`,
		"UnknownField":      `{"hostname":"test-host","build":"test","session":"` + testSession + `","text":"not a header"}`,
		"DuplicateField":    `{"hostname":"test-host","build":"one","build":"two","session":"` + testSession + `"}`,
		"NullSeq":           `{"hostname":"test-host","build":"test","session":"` + testSession + `","seq":null}`,
		"NullOrigin":        `{"hostname":"test-host","build":"test","session":"` + testSession + `","origin":null}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseHeader([]byte(line)); !errors.Is(err, ErrInvalid) {
				t.Errorf("parseHeader error = %v, want %v", err, ErrInvalid)
			}
		})
	}
}

func TestStrictFramingAndSequence(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, testSession, "main.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	header, err := encodeHeader(Header{
		Build:    "test-build",
		Session:  testSession,
		Hostname: "test-host",
	})
	if err != nil {
		t.Fatalf("encodeHeader: %v", err)
	}
	baseline, err := encodeBaseline(1, testRuntimeBaseline())
	if err != nil {
		t.Fatalf("encodeBaseline: %v", err)
	}
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{name: "NoFinalNewline", data: append(append([]byte{}, header...), baseline[:len(baseline)-1]...)},
		{name: "BlankLine", data: append(append(append([]byte{}, header...), baseline...), '\n')},
		{name: "Gap", data: append(append([]byte{}, header...), append(baseline, []byte(`{"seq":3,"type":"message","role":"user","msg":{"role":"user","text":"x"}}`+"\n")...)...)},
		{name: "UnknownRecord", data: append(append([]byte{}, header...), append(baseline, []byte(`{"seq":2,"type":"future"}`+"\n")...)...)},
		{name: "DuplicateHeader", data: []byte(`{"hostname":"test-host","build":"one","build":"two","session":"` + testSession + `"}` + "\n")},
		{name: "OldCompactionStart", data: append(append([]byte{}, header...), append(baseline, []byte(`{"seq":2,"type":"context_compaction_start"}`+"\n")...)...)},
		{name: "ZeroCompactThroughSeq", data: append(append([]byte{}, header...), append(baseline, []byte(`{"seq":2,"type":"context_compaction_start","compact_through_seq":0}`+"\n")...)...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, tc.data, 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			if _, err := Open(root, testSession); !errors.Is(err, ErrInvalid) {
				t.Errorf("Open error = %v, want %v", err, ErrInvalid)
			}
		})
	}
}

func TestAppendRawAssistantUnitReplay(t *testing.T) {
	root := t.TempDir()
	journal := mustCreateMain(t, root, testSession, testRuntimeBaseline())
	const (
		input  = `{"query":"\u00e9","n":900719925474099312345678901,"scale":1e400}`
		detail = `{"text":"\u0061","signature":"\u003c"}`
	)
	assistant := MessageInput{
		Role: llm.RoleAssistant,
		Msg: jsontext.Value(`{"role":"assistant","tool_calls":[{"ID":"call-1","ItemID":"","Name":"search","Input":` + input +
			`}],"reasoning":[{"model":"model","detail":` + detail + `}]}`),
	}
	const result = `{"role":"tool","tool_id":"call-1","text":"ok\nthen done"}`
	tool := MessageInput{
		Role: llm.RoleTool,
		Msg:  jsontext.Value(result),
	}
	if _, err := journal.CommitAssistantToolUnit(assistant, tool); err != nil {
		t.Fatalf("CommitAssistantToolUnit: %v", err)
	}
	data, err := os.ReadFile(journal.Path())
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	lines := bytes.Split(data, []byte{'\n'})
	if len(lines) != 5 || len(lines[4]) != 0 {
		t.Fatalf("journal = %q, want four records with final newline", data)
	}
	var toolWire struct {
		Nanos *int64         `json:"nanos"`
		Msg   jsontext.Value `json:"msg"`
	}
	if err := json.Unmarshal(lines[3], &toolWire); err != nil {
		t.Fatalf("decode tool record: %v", err)
	}
	if toolWire.Nanos == nil || *toolWire.Nanos != 0 {
		t.Errorf("tool duration = %v, want explicit zero", toolWire.Nanos)
	}
	if got := string(toolWire.Msg); got != result {
		t.Errorf("tool message = %s, want %s", got, result)
	}

	reopened, err := Open(root, testSession)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	replay, err := reopened.Replay()
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if len(replay.Messages) != 2 {
		t.Fatalf("replayed messages = %d, want 2", len(replay.Messages))
	}
	message := replay.Messages[0].Message
	if len(message.ToolCalls) != 1 || len(message.Reasoning) != 1 {
		t.Fatalf("replayed assistant = %+v, want one tool call and one reasoning block", message)
	}
	if got := string(message.ToolCalls[0].Input); got != input {
		t.Errorf("replayed input = %s, want %s", got, input)
	}
	if got := string(message.Reasoning[0].Detail); got != detail {
		t.Errorf("replayed reasoning detail = %s, want %s", got, detail)
	}
}

func TestNudgeMessageRoundTripsAsHistory(t *testing.T) {
	root := t.TempDir()
	journal := mustCreateMain(t, root, testSession, testRuntimeBaseline())
	user, err := json.Marshal(llm.UserMessage("inspect the latest result"))
	if err != nil {
		t.Fatalf("Marshal user message: %v", err)
	}
	if _, err := journal.CommitMessage(MessageInput{Role: llm.RoleUser, Msg: user}); err != nil {
		t.Fatalf("AppendMessage user: %v", err)
	}
	model := testInferenceSettings("evaluator").Model
	provenance := &llm.Provenance{Provider: "openrouter", GenerationID: "generation-1"}
	emission := NudgeEmission{
		Name:       "review",
		Origin:     NudgeOriginModel,
		From:       2,
		Through:    2,
		Model:      &model,
		Provenance: provenance,
	}
	nudge, err := json.Marshal(llm.Message{Role: llm.RoleSystem, Text: "Check the cited evidence."})
	if err != nil {
		t.Fatalf("Marshal nudge message: %v", err)
	}
	if _, err := journal.CommitMessage(MessageInput{
		Role:          llm.RoleSystem,
		Msg:           nudge,
		NudgeEmission: &emission,
	}); err != nil {
		t.Fatalf("AppendMessage nudge: %v", err)
	}
	reopened, err := Open(root, testSession)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	replay, err := reopened.Replay()
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if got, want := replay.Messages[len(replay.Messages)-1].Message.Text, "Check the cited evidence."; got != want {
		t.Errorf("nudge text = %q, want %q", got, want)
	}
	if got := replay.Records[len(replay.Records)-1].NudgeEmission; got == nil || !reflect.DeepEqual(*got, emission) {
		t.Errorf("record nudge metadata = %+v, want %+v", got, emission)
	}
	if got := replay.Messages[len(replay.Messages)-1].NudgeEmission; got == nil || !reflect.DeepEqual(*got, emission) {
		t.Errorf("message nudge metadata = %+v, want %+v", got, emission)
	}
	snapshot, err := reopened.SnapshotContext()
	if err != nil {
		t.Fatalf("SnapshotContext: %v", err)
	}
	if got := snapshot.Projection.Suffix[len(snapshot.Projection.Suffix)-1].NudgeEmission; got == nil || !reflect.DeepEqual(*got, emission) {
		t.Errorf("projection nudge metadata = %+v, want %+v", got, emission)
	}
}

func TestNudgeMessageValidation(t *testing.T) {
	tests := []struct {
		name     string
		text     string
		emission NudgeEmission
		wantErr  bool
	}{
		{
			name:     "ArbitraryOrigin",
			text:     "future hint",
			emission: NudgeEmission{Name: "future", Origin: "future-origin"},
		},
		{
			name:     "InvalidName",
			text:     "hint",
			emission: NudgeEmission{Name: "Invalid", Origin: NudgeOriginLoop},
			wantErr:  true,
		},
		{
			name:     "EmptyOrigin",
			text:     "hint",
			emission: NudgeEmission{Name: "hint"},
			wantErr:  true,
		},
		{
			name:     "BlankText",
			text:     " \t",
			emission: NudgeEmission{Name: "hint", Origin: NudgeOriginLoop},
			wantErr:  true,
		},
		{
			name:     "512Bytes",
			text:     strings.Repeat("x", 512),
			emission: NudgeEmission{Name: "limit", Origin: NudgeOriginLoop},
		},
		{
			name:     "513Bytes",
			text:     strings.Repeat("x", 513),
			emission: NudgeEmission{Name: "limit", Origin: NudgeOriginLoop},
			wantErr:  true,
		},
		{
			name: "ModelWindow",
			text: "review",
			emission: NudgeEmission{
				Name:    "review",
				Origin:  NudgeOriginModel,
				From:    1,
				Through: 1,
			},
		},
		{
			name: "ModelWindowFromZero",
			text: "review",
			emission: NudgeEmission{
				Name:    "review",
				Origin:  NudgeOriginModel,
				Through: 1,
			},
			wantErr: true,
		},
		{
			name: "ModelWindowReversed",
			text: "review",
			emission: NudgeEmission{
				Name:    "review",
				Origin:  NudgeOriginModel,
				From:    2,
				Through: 1,
			},
			wantErr: true,
		},
		{
			name: "ModelWindowAfterRecord",
			text: "review",
			emission: NudgeEmission{
				Name:    "review",
				Origin:  NudgeOriginModel,
				From:    1,
				Through: 2,
			},
			wantErr: true,
		},
		{
			name: "NonModelRange",
			text: "hint",
			emission: NudgeEmission{
				Name:   "hint",
				Origin: NudgeOriginSpill,
				From:   1,
			},
			wantErr: true,
		},
		{
			name: "NonModelModel",
			text: "hint",
			emission: NudgeEmission{
				Name:   "hint",
				Origin: NudgeOriginSpill,
				Model:  &llm.Model{},
			},
			wantErr: true,
		},
		{
			name: "NonModelProvenance",
			text: "hint",
			emission: NudgeEmission{
				Name:       "hint",
				Origin:     NudgeOriginSpill,
				Provenance: &llm.Provenance{},
			},
			wantErr: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			journal := mustCreateMain(t, t.TempDir(), testSession, testRuntimeBaseline())
			raw, err := json.Marshal(llm.Message{Role: llm.RoleSystem, Text: test.text})
			if err != nil {
				t.Fatalf("Marshal system message: %v", err)
			}
			_, err = journal.CommitMessage(MessageInput{
				Role:          llm.RoleSystem,
				Msg:           raw,
				NudgeEmission: &test.emission,
			})
			if got := errors.Is(err, ErrInvalid); got != test.wantErr {
				t.Errorf("invalid = %v, want %v (error %v)", got, test.wantErr, err)
			}
		})
	}
}

func TestMainReplaySerializesWithAppend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		journal := mustCreateMain(t, t.TempDir(), testSession, testRuntimeBaseline())
		data, err := os.ReadFile(journal.path)
		if err != nil {
			t.Fatalf("ReadFile: %v", err)
		}
		if err := os.Remove(journal.path); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		if err := syscall.Mkfifo(journal.path, 0o600); err != nil {
			t.Fatalf("Mkfifo: %v", err)
		}

		errc := make(chan error, 1)
		go func() {
			_, replayErr := journal.Replay()
			errc <- replayErr
		}()
		writer, err := os.OpenFile(journal.path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatalf("OpenFile: %v", err)
		}
		lockAcquired := journal.mu.TryLock()
		if lockAcquired {
			journal.mu.Unlock()
		}
		if got, want := lockAcquired, false; got != want {
			t.Errorf("journal lock acquired = %t, want %t", got, want)
		}
		if _, err := writer.Write(data); err != nil {
			t.Errorf("Write: %v", err)
		}
		if err := writer.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
		if replayErr := <-errc; replayErr != nil {
			t.Errorf("Replay: %v", replayErr)
		}
	})
}

func TestConcurrentAppendContiguous(t *testing.T) {
	j := mustCreateMain(t, t.TempDir(), testSession, testRuntimeBaseline())
	const goroutines, appends = 4, 3
	var wg sync.WaitGroup
	errs := make(chan error, goroutines*appends)
	for range goroutines {
		wg.Go(func() {
			for range appends {
				_, err := j.CommitMessage(MessageInput{Role: llm.RoleUser, Msg: jsontext.Value(`{"role":"user","text":"x"}`)})
				errs <- err
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
	}
	r, err := j.Replay()
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if got, want := len(r.Records), goroutines*appends+1; got != want {
		t.Fatalf("record count = %d, want %d", got, want)
	}
	for i, record := range r.Records {
		if got, want := record.Seq, uint64(i+1); got != want {
			t.Errorf("record %d sequence = %d, want %d", i, got, want)
		}
	}
}

func TestMainRewindPreservesRawPrefix(t *testing.T) {
	root := t.TempDir()
	j := mustCreateMain(t, root, testSession, testRuntimeBaseline())
	if _, err := j.CommitMessage(MessageInput{Role: llm.RoleUser, Msg: jsontext.Value(`{"role":"user","text":"x"}`)}); err != nil {
		t.Fatalf("CommitMessage: %v", err)
	}
	const profile = "code-review.md"
	if _, err := j.CommitSystemPrompt("review prompt", profile, ""); err != nil {
		t.Fatalf("CommitSystemPrompt: %v", err)
	}
	raw, err := os.ReadFile(j.Path())
	if err != nil {
		t.Fatalf("Raw: %v", err)
	}
	if _, err := j.CommitSystemPrompt("subsequent prompt", "default", ""); err != nil {
		t.Fatalf("CommitSystemPrompt after cut: %v", err)
	}
	rewound, err := j.PublishRewind(3, childSession)
	if err != nil {
		t.Fatalf("PublishRewind: %v", err)
	}
	childRaw, err := os.ReadFile(rewound.Path())
	if err != nil {
		t.Fatalf("child Raw: %v", err)
	}
	got := bytes.SplitN(childRaw, []byte("\n"), 2)[1]
	want := bytes.SplitN(raw, []byte("\n"), 2)[1]
	if !bytes.Equal(got, want) {
		t.Errorf("rewound prefix = %q, want %q", got, want)
	}
	replay, err := rewound.Replay()
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if got, want := replay.Records[len(replay.Records)-1].SystemProfile, profile; got != want {
		t.Errorf("retained transition profile = %q, want %q", got, want)
	}
}

func TestDispatchOKAllowsCompactionBoundaryAfterFinalAssistant(t *testing.T) {
	_, journal := createDispatch(t)
	started, err := journal.BeginContextCompaction(2)
	if err != nil {
		t.Fatalf("BeginContextCompaction: %v", err)
	}
	if _, err := journal.CommitMessage(MessageInput{Role: llm.RoleAssistant, Msg: jsontext.Value(`{"role":"assistant","text":"done"}`)}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	if _, err := journal.EndContextCompaction(started.StartSeq, testInferenceSettings("curator"), testSeed("seed")); err != nil {
		t.Fatalf("EndContextCompaction: %v", err)
	}
	if err := journal.AppendDispatchTerminal(DispatchTerminal{Outcome: DispatchOK}); err != nil {
		t.Errorf("AppendDispatchTerminal: %v", err)
	}
}

func TestDispatchOkRequiresFinalAssistant(t *testing.T) {
	_, journal := createDispatch(t)
	cases := []struct {
		name   string
		append func() error
	}{
		{"PromptOnly", func() error {
			return journal.AppendDispatchTerminal(DispatchTerminal{Outcome: DispatchOK})
		}},
		{"UserOnly", func() error {
			if _, err := journal.CommitMessage(MessageInput{Role: llm.RoleUser, Msg: jsontext.Value(`{"role":"user","text":"next"}`)}); err != nil {
				return err
			}
			return journal.AppendDispatchTerminal(DispatchTerminal{Outcome: DispatchOK})
		}},
		{"EmptyAssistant", func() error {
			if _, err := journal.CommitMessage(MessageInput{Role: llm.RoleAssistant, Msg: jsontext.Value(`{"role":"assistant"}`)}); err != nil {
				return err
			}
			return journal.AppendDispatchTerminal(DispatchTerminal{Outcome: DispatchOK})
		}},
		{"ToolCallingAssistant", func() error {
			assistant := MessageInput{Role: llm.RoleAssistant, Msg: jsontext.Value(`{"role":"assistant","text":"working","tool_calls":[{"ID":"call","ItemID":"","Name":"tool_read","Input":{}}]}`)}
			result := MessageInput{Role: llm.RoleTool, Msg: jsontext.Value(`{"role":"tool","text":"done","tool_id":"call"}`)}
			if _, err := journal.CommitAssistantToolUnit(assistant, result); err != nil {
				return err
			}
			return journal.AppendDispatchTerminal(DispatchTerminal{Outcome: DispatchOK})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.append(); !errors.Is(err, ErrInvalid) {
				t.Errorf("Append terminal error = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestDispatchMessageShapesAndInitialPrompt(t *testing.T) {
	cases := []struct {
		name string
		line string
	}{
		{"UserToolCalls", `{"seq":2,"type":"message","role":"user","msg":{"role":"user","text":"p","tool_calls":[{"ID":"c","Name":"tool_read","Input":{}}]}}`},
		{"InitialOuterReasoning", `{"seq":2,"type":"message","role":"user","msg":{"role":"user","text":"p"},"reasoning":"outer"}`},
		{"PromptTimestamp", `{"seq":2,"type":"message","role":"user","msg":{"role":"user","text":"p"},"timestamp":"2026-08-01T22:45:18Z"}`},
		{"SystemToolID", `{"seq":3,"type":"message","role":"system","msg":{"role":"system","text":"x","tool_id":"c"}}`},
		{"AssistantToolID", `{"seq":3,"type":"message","role":"assistant","msg":{"role":"assistant","text":"x","tool_id":"c"}}`},
		{"SystemOuterReasoning", `{"seq":3,"type":"message","role":"system","msg":{"role":"system","text":"x"},"reasoning":"outer"}`},
		{"AssistantMissingItemID", `{"seq":3,"type":"message","role":"assistant","msg":{"role":"assistant","tool_calls":[{"ID":"c","Name":"tool_read","Input":{}}]}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, journal := createDispatch(t)
			raw, err := os.ReadFile(journal.Path())
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			if err := os.WriteFile(journal.Path(), append(raw, []byte(tc.line+"\n")...), 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			if _, err := journal.ReplayDispatch(); !errors.Is(err, ErrInvalid) {
				t.Errorf("ReplayDispatch error = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestCanonicalReasoningRoundTrip(t *testing.T) {
	root := t.TempDir()
	journal := mustCreateMain(t, root, testSession, testRuntimeBaseline())
	if _, err := journal.CommitMessage(MessageInput{Role: llm.RoleUser, Msg: jsontext.Value(`{"role":"user","text":"before"}`)}); err != nil {
		t.Fatalf("CommitMessage: %v", err)
	}
	message := llm.Message{
		Role: llm.RoleAssistant,
		Text: "done",
		CodexOutput: &llm.CodexOutput{Model: "gpt-6.1-sol", Items: []jsontext.Value{
			jsontext.Value(`{"type":"message","id":"server-message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"done"}],"opaque":{"key":17}}`),
			jsontext.Value(`{"type":"reasoning","id":"reasoning-1","encrypted_content":"ciphertext","summary":[{"type":"summary_text","text":"summary"}],"unknown":true}`),
		}},
		Reasoning: []llm.ReasoningBlock{{
			Model: "gpt-6.1-sol", ID: "reasoning-1", Summary: []string{"summary"}, Encrypted: "ciphertext",
		}},
	}
	raw, err := json.Marshal(message)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if _, err := journal.CommitMessage(MessageInput{
		Role:      llm.RoleAssistant,
		Msg:       raw,
		Reasoning: "reasoning text",
	}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	started, err := journal.BeginContextCompaction(2)
	if err != nil {
		t.Fatalf("BeginContextCompaction: %v", err)
	}
	if _, err := journal.EndContextCompaction(started.StartSeq, testInferenceSettings("curator"), testSeed("seed")); err != nil {
		t.Fatalf("EndContextCompaction: %v", err)
	}
	store, err := NewStore(root)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	reopened, err := store.OpenMain(testSession)
	if err != nil {
		t.Fatalf("OpenMain: %v", err)
	}
	replay, err := reopened.SnapshotContext()
	if err != nil {
		t.Fatalf("SnapshotContext: %v", err)
	}
	if got, want := len(replay.Projection.Suffix), 2; got != want {
		t.Fatalf("suffix messages = %d, want %d", got, want)
	}
	if got, want := replay.Projection.Suffix[1].Message, message; !reflect.DeepEqual(got, want) {
		t.Errorf("message = %#v, want %#v", got, want)
	}
}

func TestDispatchChatReasoningRoundTrip(t *testing.T) {
	_, journal := createDispatch(t)
	message := llm.Message{
		Role: llm.RoleAssistant,
		Text: "done",
		Reasoning: []llm.ReasoningBlock{
			{Model: "deepseek/deepseek-v4-flash-0731", Detail: jsontext.Value(`{"type":"reasoning.text","text":"The user wants","format":"unknown","index":0}`)},
			{Model: "deepseek/deepseek-v4-flash-0731", Text: "The user wants"},
		},
	}
	raw, err := json.Marshal(message)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if _, err := journal.CommitMessage(MessageInput{
		Role:      llm.RoleAssistant,
		Msg:       raw,
		Reasoning: "The user wants",
	}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	replay, err := journal.ReplayDispatch()
	if err != nil {
		t.Fatalf("ReplayDispatch: %v", err)
	}
	if got, want := replay.Messages[len(replay.Messages)-1].Message, message; !reflect.DeepEqual(got, want) {
		t.Errorf("message = %#v, want %#v", got, want)
	}
}

func TestValidateAssistantMessageUsesTranscriptValidator(t *testing.T) {
	tests := []struct {
		name    string
		message llm.Message
		wantErr bool
	}{
		{
			name:    "Valid",
			message: llm.Message{Role: llm.RoleAssistant, Text: "done"},
		},
		{
			name: "DuplicateToolInput",
			message: llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
				ID: "call", Name: "probe", Input: jsontext.Value(`{"outer":{"key":1,"key":2}}`),
			}}},
			wantErr: true,
		},
		{
			name: "DuplicateReasoningDetail",
			message: llm.Message{Role: llm.RoleAssistant, Text: "done", Reasoning: []llm.ReasoningBlock{{
				Model: "model", Detail: jsontext.Value(`{"type":"first","type":"second"}`),
			}}},
			wantErr: true,
		},
		{
			name:    "WrongRole",
			message: llm.UserMessage("not assistant"),
			wantErr: true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateAssistantMessage(test.message)
			if got, want := err != nil, test.wantErr; got != want {
				t.Errorf("ValidateAssistantMessage error = %v, wantErr %t", err, want)
			}
			if err != nil && !errors.Is(err, ErrUnit) {
				t.Errorf("ValidateAssistantMessage error = %v, want ErrUnit", err)
			}
		})
	}
}

func TestDispatchRejectsMalformedReasoningBlocks(t *testing.T) {
	cases := []struct {
		name string
		msg  string
	}{
		{"NoPayload", `{"role":"assistant","text":"x","reasoning":[{"model":"m"}]}`},
		{"EncryptedWithoutID", `{"role":"assistant","text":"x","reasoning":[{"model":"m","encrypted":"ENC"}]}`},
		{"EmptyText", `{"role":"assistant","text":"x","reasoning":[{"model":"m","text":""}]}`},
		{"NonObjectDetail", `{"role":"assistant","text":"x","reasoning":[{"model":"m","detail":"raw"}]}`},
		{"UnknownBlockField", `{"role":"assistant","text":"x","reasoning":[{"model":"m","text":"t","extra":1}]}`},
		{"MissingModel", `{"role":"assistant","text":"x","reasoning":[{"text":"t"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, journal := createDispatch(t)
			_, err := journal.CommitMessage(MessageInput{Role: llm.RoleAssistant, Msg: jsontext.Value(tc.msg)})
			if !errors.Is(err, ErrUnit) {
				t.Errorf("AppendMessage error = %v, want ErrUnit", err)
			}
		})
	}
}

func TestDispatchProvenanceRoundTrip(t *testing.T) {
	_, journal := createDispatch(t)
	prov := &llm.Provenance{
		Provider:           "Novita",
		GenerationID:       "gen-abc123",
		YahGenerationID:    "yah-abc123",
		NativeFinishReason: "eos",
		Error: &llm.ProviderError{
			Code:     502,
			Message:  "endpoint fault",
			Type:     "server",
			Upstream: "1042",
		},
	}
	if _, err := journal.CommitMessage(MessageInput{
		Role:       llm.RoleAssistant,
		Msg:        jsontext.Value(`{"role":"assistant","text":"done"}`),
		Provenance: prov,
	}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	replay, err := journal.ReplayDispatch()
	if err != nil {
		t.Fatalf("ReplayDispatch: %v", err)
	}
	if got, want := len(replay.Records), 3; got != want {
		t.Fatalf("records = %d, want %d", got, want)
	}
	record := replay.Records[len(replay.Records)-1]
	if got, want := record.Type, RecordMessage; got != want {
		t.Fatalf("last record type = %q, want %q", got, want)
	}
	if got, want := record.Provenance, prov; !reflect.DeepEqual(got, want) {
		t.Errorf("provenance = %#v, want %#v", got, want)
	}
}

func TestDispatchAppendRejectsNonAssistantOuterProvenance(t *testing.T) {
	_, journal := createDispatch(t)
	_, err := journal.CommitMessage(MessageInput{
		Role:       llm.RoleUser,
		Msg:        jsontext.Value(`{"role":"user","text":"hi"}`),
		Provenance: &llm.Provenance{Provider: "Novita"},
	})
	if !errors.Is(err, ErrInvalid) {
		t.Errorf("AppendMessage error = %v, want ErrInvalid", err)
	}
}

func TestDispatchAppendRejectsNonAssistantOuterReasoning(t *testing.T) {
	_, journal := createDispatch(t)
	_, err := journal.CommitMessage(MessageInput{
		Role:      llm.RoleSystem,
		Msg:       jsontext.Value(`{"role":"system","text":"steer"}`),
		Reasoning: "outer",
	})
	if !errors.Is(err, ErrInvalid) {
		t.Errorf("AppendMessage error = %v, want ErrInvalid", err)
	}
	replay, err := journal.ReplayDispatch()
	if err != nil {
		t.Fatalf("ReplayDispatch: %v", err)
	}
	if got, want := len(replay.Records), 2; got != want {
		t.Errorf("records = %d, want %d", got, want)
	}
}

func TestDispatchCanonicalEmptyToolResult(t *testing.T) {
	_, journal := createDispatch(t)
	assistant := llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
		ID:    "call",
		Name:  "tool_read",
		Input: jsontext.Value(`{}`),
	}}}
	assistantRaw, err := json.Marshal(assistant)
	if err != nil {
		t.Fatalf("Marshal assistant: %v", err)
	}
	toolRaw, err := json.Marshal(llm.ToolMessage("call", ""))
	if err != nil {
		t.Fatalf("Marshal tool result: %v", err)
	}
	if _, err := journal.CommitAssistantToolUnit(
		MessageInput{Role: llm.RoleAssistant, Msg: assistantRaw},
		MessageInput{Role: llm.RoleTool, Msg: toolRaw},
	); err != nil {
		t.Fatalf("AppendAssistantToolUnit: %v", err)
	}
	replay, err := journal.ReplayDispatch()
	if err != nil {
		t.Fatalf("ReplayDispatch: %v", err)
	}
	if got, want := replay.Messages[len(replay.Messages)-1].Message, llm.ToolMessage("call", ""); !reflect.DeepEqual(got, want) {
		t.Errorf("tool result = %#v, want %#v", got, want)
	}
}

func TestDispatchAppendRejectsBaselineSessionChange(t *testing.T) {
	_, journal := createDispatch(t)
	raw, err := os.ReadFile(journal.Path())
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	raw = bytes.Replace(raw, []byte(`"session":"`+testSession+`"`), []byte(`"session":"`+childSession+`"`), 1)
	if err := os.WriteFile(journal.Path(), raw, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	before, err := os.ReadFile(journal.Path())
	if err != nil {
		t.Fatalf("ReadFile after mutation: %v", err)
	}
	if _, err := journal.CommitMessage(MessageInput{Role: llm.RoleUser, Msg: jsontext.Value(`{"role":"user","text":"late"}`)}); !errors.Is(err, ErrInvalid) {
		t.Errorf("AppendMessage error = %v, want ErrInvalid", err)
	}
	after, err := os.ReadFile(journal.Path())
	if err != nil {
		t.Fatalf("ReadFile after append: %v", err)
	}
	if got, want := bytes.Equal(after, before), true; got != want {
		t.Errorf("journal unchanged = %t, want %t", got, want)
	}
}

func TestDispatchPresenceAndToolYieldRules(t *testing.T) {
	cases := []struct {
		name   string
		mutate func([]byte) []byte
	}{
		{"EmptyTools", func(raw []byte) []byte {
			return bytes.Replace(raw, []byte(`"tools":["tool_read","tool_yield"]`), []byte(`"tools":[]`), 1)
		}},
		{"ExplicitEmptyParent", func(raw []byte) []byte {
			return bytes.Replace(raw, []byte(`"depth":1,"created_at"`), []byte(`"depth":1,"parent_dispatch":"","created_at"`), 1)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, journal := createDispatch(t)
			raw, err := os.ReadFile(journal.Path())
			if err != nil {
				t.Fatalf("ReadFile: %v", err)
			}
			if err := os.WriteFile(journal.Path(), tc.mutate(raw), 0o600); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			if _, err := journal.ReplayDispatch(); !errors.Is(err, ErrInvalid) {
				t.Errorf("ReplayDispatch error = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestCompactionStartIsInertAndLatestStartWins(t *testing.T) {
	j := mustCreateMain(t, t.TempDir(), testSession, testRuntimeBaseline())
	if _, err := j.CommitMessage(MessageInput{Role: llm.RoleUser, Msg: jsontext.Value(`{"role":"user","text":"A"}`)}); err != nil {
		t.Fatalf("AppendMessage A: %v", err)
	}
	if _, err := j.BeginContextCompaction(2); err != nil {
		t.Fatalf("BeginContextCompaction first: %v", err)
	}
	if _, err := j.CommitMessage(MessageInput{Role: llm.RoleAssistant, Msg: jsontext.Value(`{"role":"assistant","text":"B"}`)}); err != nil {
		t.Fatalf("AppendMessage B: %v", err)
	}
	// compact_through_seq=4: A(2) and B(4) are
	// sent to the curator; only messages with
	// seq > 4 are retained.
	second, err := j.BeginContextCompaction(4)
	if err != nil {
		t.Fatalf("BeginContextCompaction second: %v", err)
	}
	if second == nil {
		t.Fatalf("second snapshot = nil, want snapshot")
	}
	if got, want := len(second.Projection.Suffix), 2; got != want {
		t.Errorf("second projection suffix messages = %d, want %d", got, want)
	}
	if _, err := j.CommitMessage(MessageInput{Role: llm.RoleUser, Msg: jsontext.Value(`{"role":"user","text":"C"}`)}); err != nil {
		t.Fatalf("AppendMessage C: %v", err)
	}
	if _, err := j.EndContextCompaction(second.StartSeq, testInferenceSettings("curator"), testSeed("seed two")); err != nil {
		t.Fatalf("EndContextCompaction: %v", err)
	}
	snapshot, err := j.SnapshotContext()
	if err != nil {
		t.Fatalf("SnapshotContext: %v", err)
	}
	if got, want := suffixTexts(snapshot), []string{"seed two", "C"}; !slices.Equal(got, want) {
		t.Errorf("suffix = %q, want %q", got, want)
	}
}

func TestCompactionProjectionAndRewind(t *testing.T) {
	root := t.TempDir()
	j := mustCreateMain(t, root, testSession, testRuntimeBaseline())
	if _, err := j.CommitMessage(MessageInput{Role: llm.RoleUser, Msg: jsontext.Value(`{"role":"user","text":"before"}`)}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	// compact_through_seq=2: user "before" (seq
	// 2) sent to curator.
	started, err := j.BeginContextCompaction(2)
	if err != nil {
		t.Fatalf("BeginContextCompaction: %v", err)
	}
	if started == nil {
		t.Fatalf("started snapshot = nil, want snapshot")
	}
	if _, err := j.CommitMessage(MessageInput{Role: llm.RoleAssistant, Msg: jsontext.Value(`{"role":"assistant","text":"between"}`)}); err != nil {
		t.Fatalf("AppendMessage between: %v", err)
	}
	committed, err := j.EndContextCompaction(started.StartSeq, testInferenceSettings("curator"), testSeed("seed state"))
	if err != nil {
		t.Fatalf("EndContextCompaction: %v", err)
	}
	if committed == nil {
		t.Fatalf("committed snapshot = nil, want snapshot")
	}
	if got, want := committed.Projection.StartSeq, started.StartSeq; got != want {
		t.Errorf("start sequence = %d, want %d", got, want)
	}
	if got, want := committed.Projection.EndSeq, uint64(6); got != want {
		t.Errorf("end sequence = %d, want %d", got, want)
	}
	before, err := j.PublishRewind(started.StartSeq, childSession)
	if err != nil {
		t.Fatalf("PublishRewind at start: %v", err)
	}
	beforeSnapshot, err := before.SnapshotContext()
	if err != nil {
		t.Fatalf("SnapshotContext at start: %v", err)
	}
	if got, want := beforeSnapshot.Projection.EndSeq, uint64(0); got != want {
		t.Errorf("at-start end sequence = %d, want %d", got, want)
	}
	after, err := j.PublishRewind(committed.Projection.EndSeq, "33333333-3333-4333-8333-333333333333")
	if err != nil {
		t.Fatalf("PublishRewind after end: %v", err)
	}
	afterSnapshot, err := after.SnapshotContext()
	if err != nil {
		t.Fatalf("SnapshotContext after end: %v", err)
	}
	if got, want := suffixTexts(afterSnapshot), []string{"seed state", "between"}; !slices.Equal(got, want) {
		t.Errorf("after-end suffix = %q, want %q", got, want)
	}
}

func TestCompactionEndRequiresLatestStart(t *testing.T) {
	j := mustCreateMain(t, t.TempDir(), testSession, testRuntimeBaseline())
	if _, err := j.EndContextCompaction(2, testInferenceSettings("curator"), testSeed("seed")); !errors.Is(err, ErrStaleHead) {
		t.Errorf("EndContextCompaction error = %v, want %v", err, ErrStaleHead)
	}
}

func TestDispatchContextParity(t *testing.T) {
	_, j := createDispatch(t)
	if _, err := j.CommitMessage(MessageInput{Role: llm.RoleAssistant, Msg: jsontext.Value(`{"role":"assistant","text":"answer"}`)}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
	// compact_through_seq=3: user prompt (2)
	// + assistant answer (3) are sent to the
	// curator; nothing is retained.
	started, err := j.BeginContextCompaction(3)
	if err != nil {
		t.Fatalf("BeginContextCompaction: %v", err)
	}
	if started == nil {
		t.Fatalf("started snapshot = nil, want snapshot")
	}
	if _, err := j.EndContextCompaction(started.StartSeq, testInferenceSettings("curator"), testSeed("dispatch seed")); err != nil {
		t.Fatalf("EndContextCompaction: %v", err)
	}
	if err := j.AppendCompactionSetting(750); !errors.Is(err, ErrInvalid) {
		t.Errorf("dispatch setting append error = %v, want %v", err, ErrInvalid)
	}
	if _, err := j.ReplayDispatch(); err != nil {
		t.Fatalf("ReplayDispatch: %v", err)
	}
	snapshot, err := j.SnapshotContext()
	if err != nil {
		t.Fatalf("SnapshotContext: %v", err)
	}
	if got, want := suffixTexts(snapshot), []string{"dispatch seed"}; !slices.Equal(got, want) {
		t.Errorf("dispatch suffix = %q, want %q", got, want)
	}
}

func TestCompactThroughSeqSpliceRetainsTail(t *testing.T) {
	j := mustCreateMain(t, t.TempDir(), testSession, testRuntimeBaseline())
	for _, text := range []string{"A", "B", "C", "D", "E"} {
		role := llm.RoleUser
		if text == "B" || text == "D" {
			role = llm.RoleAssistant
		}
		if _, err := j.CommitMessage(MessageInput{Role: role, Msg: jsontext.Value(`{"role":"` + string(role) + `","text":"` + text + `"}`)}); err != nil {
			t.Fatalf("AppendMessage %s: %v", text, err)
		}
	}
	// compact_through_seq=4: A(2), B(3), C(4)
	// sent to curator; D(5), E(6) retained.
	started, err := j.BeginContextCompaction(4)
	if err != nil {
		t.Fatalf("BeginContextCompaction: %v", err)
	}
	if _, err := j.EndContextCompaction(started.StartSeq, testInferenceSettings("curator"), testSeed("seed")); err != nil {
		t.Fatalf("EndContextCompaction: %v", err)
	}
	snapshot, err := j.SnapshotContext()
	if err != nil {
		t.Fatalf("SnapshotContext: %v", err)
	}
	if got, want := suffixTexts(snapshot), []string{"seed", "D", "E"}; !slices.Equal(got, want) {
		t.Errorf("suffix = %q, want %q", got, want)
	}
}

func TestSecondCompactionCutsReorderedContext(t *testing.T) {
	j := mustCreateMain(t, t.TempDir(), testSession, testRuntimeBaseline())
	commit := func(role llm.Role, text string) {
		t.Helper()
		if _, err := j.CommitMessage(MessageInput{Role: role, Msg: jsontext.Value(`{"role":"` + string(role) + `","text":"` + text + `"}`)}); err != nil {
			t.Fatalf("CommitMessage %s: %v", text, err)
		}
	}
	commit(llm.RoleUser, "A")
	commit(llm.RoleAssistant, "B")
	first, err := j.BeginContextCompaction(2)
	if err != nil {
		t.Fatalf("BeginContextCompaction first: %v", err)
	}
	if _, err := j.EndContextCompaction(first.StartSeq, testInferenceSettings("curator"), testSeed("seed one")); err != nil {
		t.Fatalf("EndContextCompaction first: %v", err)
	}
	commit(llm.RoleUser, "C")
	second, err := j.BeginContextCompaction(3)
	if err != nil {
		t.Fatalf("BeginContextCompaction second: %v", err)
	}
	if got, want := suffixTexts(second), []string{"seed one", "B", "C"}; !slices.Equal(got, want) {
		t.Errorf("second source = %q, want %q", got, want)
	}
	ended, err := j.EndContextCompaction(second.StartSeq, testInferenceSettings("curator"), testSeed("seed two"))
	if err != nil {
		t.Fatalf("EndContextCompaction second: %v", err)
	}
	if got, want := suffixTexts(ended), []string{"seed two", "C"}; !slices.Equal(got, want) {
		t.Errorf("suffix = %q, want %q", got, want)
	}
	if _, err := j.BeginContextCompaction(1); err != nil {
		t.Fatalf("BeginContextCompaction outside context: %v", err)
	}
	if _, err := j.EndContextCompaction(11, testInferenceSettings("curator"), testSeed("seed three")); !errors.Is(err, ErrInvalid) {
		t.Errorf("EndContextCompaction outside context error = %v, want %v", err, ErrInvalid)
	}
}

func TestSpliceSplitsUnitInvalidJournal(t *testing.T) {
	j := mustCreateMain(t, t.TempDir(), testSession, testRuntimeBaseline())
	if _, err := j.CommitMessage(MessageInput{Role: llm.RoleUser, Msg: jsontext.Value(`{"role":"user","text":"q"}`)}); err != nil {
		t.Fatalf("AppendMessage user: %v", err)
	}
	if err := j.Append(
		Record{
			Type: RecordMessage,
			Role: llm.RoleAssistant,
			Msg:  jsontext.Value(`{"role":"assistant","text":"calling","tool_calls":[{"ID":"c1","ItemID":"","Name":"read","Input":{}}]}`),
		},
		Record{
			Type: RecordMessage,
			Role: llm.RoleTool,
			Msg:  jsontext.Value(`{"role":"tool","tool_id":"c1","text":"result"}`),
		},
	); err != nil {
		t.Fatalf("Append assistant+tool: %v", err)
	}
	// compact_through_seq=3: cuts between
	// assistant(3) and tool(4), which splits
	// the unit — the retained suffix starts
	// with a tool message.
	started, err := j.BeginContextCompaction(3)
	if err != nil {
		t.Fatalf("BeginContextCompaction: %v", err)
	}
	_, err = j.EndContextCompaction(started.StartSeq, testInferenceSettings("curator"), testSeed("seed"))
	if !errors.Is(err, ErrUnit) {
		t.Errorf("EndContextCompaction error = %v, want %v", err, ErrUnit)
	}
}

func TestLegacySkillsFieldRejected(t *testing.T) {
	runtimeBaseline := testRuntimeBaseline()
	dispatchBaseline := testDispatchBaseline(t, testSession)
	for _, tt := range []struct {
		name   string
		record Record
	}{
		{name: "RuntimeBaseline", record: Record{
			Seq:      1,
			Type:     RecordRuntimeBaseline,
			Baseline: &runtimeBaseline,
		}},
		{name: "DispatchBaseline", record: Record{
			Seq:              1,
			Type:             RecordDispatchBaseline,
			DispatchBaseline: &dispatchBaseline,
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			line, err := encodeRecord(tt.record)
			if err != nil {
				t.Fatalf("encodeRecord: %v", err)
			}
			var fields map[string]any
			if err := json.Unmarshal(line, &fields); err != nil {
				t.Fatalf("json.Unmarshal: %v", err)
			}
			fields["skills"] = map[string]any{"version": 1, "selected": 0}
			line, err = json.Marshal(fields)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			if _, err := decodeRecord(line); !errors.Is(err, ErrInvalid) {
				t.Errorf("decodeRecord error = %v, want %v", err, ErrInvalid)
			}
		})
	}
}

func encodeBaseline(seq uint64, baseline RuntimeBaseline) ([]byte, error) {
	return encodeRecord(Record{
		Seq:      seq,
		Type:     RecordRuntimeBaseline,
		Baseline: &baseline,
	})
}

func TestAppendMessagePreservesTimestamp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		journal := mustCreateMain(t, root, testSession, testRuntimeBaseline())
		now := time.Now()
		if _, err := journal.CommitMessage(MessageInput{
			Role: llm.RoleUser, Msg: jsontext.Value(`{"role":"user","text":"hello"}`),
		}); err != nil {
			t.Fatalf("CommitMessage: %v", err)
		}
		records, err := journal.Records()
		if err != nil {
			t.Fatalf("Records: %v", err)
		}
		committed := findMessageRecord(t, records, llm.RoleUser).Timestamp
		if !committed.Equal(now) {
			t.Errorf("committed timestamp = %v, want %v", committed, now)
		}

		time.Sleep(time.Second)
		reopened, err := Open(root, testSession)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		records2, err := reopened.Records()
		if err != nil {
			t.Fatalf("Records after reopen: %v", err)
		}
		if got, want := findMessageRecord(t, records2, llm.RoleUser).Timestamp, committed; !got.Equal(want) {
			t.Errorf("reopened timestamp = %v, want %v", got, want)
		}
	})
}

func TestMessageCommitsUseStoreClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		journal := mustCreateMain(t, root, testSession, testRuntimeBaseline())
		now := time.Now()
		if _, err := journal.CommitMessage(MessageInput{
			Role: llm.RoleUser, Msg: jsontext.Value(`{"role":"user","text":"hello"}`),
		}); err != nil {
			t.Fatalf("AppendMessage: %v", err)
		}
		assistantMsg, err := json.Marshal(llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{{
			ID:    "t1",
			Name:  "echo",
			Input: jsontext.Value(`{}`),
		}}})
		if err != nil {
			t.Fatalf("Marshal assistant message: %v", err)
		}
		toolMsg, err := json.Marshal(llm.ToolMessage("t1", "ok"))
		if err != nil {
			t.Fatalf("Marshal tool message: %v", err)
		}
		if _, err := journal.CommitAssistantToolUnit(
			MessageInput{Role: llm.RoleAssistant, Msg: assistantMsg},
			MessageInput{Role: llm.RoleTool, Msg: toolMsg},
		); err != nil {
			t.Fatalf("AppendAssistantToolUnit: %v", err)
		}
		records, err := journal.Records()
		if err != nil {
			t.Fatalf("Records: %v", err)
		}
		for _, r := range records {
			if r.Type != RecordMessage {
				continue
			}
			if got, want := r.Timestamp, now; !got.Equal(want) {
				t.Errorf("record seq %d timestamp = %v, want %v", r.Seq, got, want)
			}
		}
	})
}

func TestModelResolutionClearsCompactionOverride(t *testing.T) {
	model := *llm.CodexGPT56Luna
	model.URI = "http://model"
	journals, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	baseline := testRuntimeBaseline()
	baseline.Inference.Model.Compaction = 1
	journal, err := journals.CreateMain(testSession, baseline)
	if err != nil {
		t.Fatalf("CreateMain: %v", err)
	}
	assertSetting := func(want *int) {
		t.Helper()
		reopened, err := journals.OpenMain(testSession)
		if err != nil {
			t.Fatalf("OpenMain: %v", err)
		}
		snapshot, err := reopened.SnapshotContext()
		if err != nil {
			t.Fatalf("SnapshotContext: %v", err)
		}
		if (snapshot.CompactionOverride == nil) != (want == nil) {
			t.Errorf("has replayed compaction = %t, want %t", snapshot.CompactionOverride != nil, want != nil)
		} else if want != nil && *snapshot.CompactionOverride != *want {
			t.Errorf("replayed compaction = %d, want %d", *snapshot.CompactionOverride, *want)
		}
	}
	assertSetting(nil)
	if err := journal.AppendCompactionSetting(0); err != nil {
		t.Fatalf("AppendCompactionSetting: %v", err)
	}
	assertSetting(new(0))
	if err := journal.AppendModelResolved(model, "current prompt"); err != nil {
		t.Fatalf("AppendModelResolved: %v", err)
	}
	assertSetting(nil)
	if err := journal.AppendCompactionSetting(-1); err != nil {
		t.Fatalf("AppendCompactionSetting: %v", err)
	}
	assertSetting(new(-1))
}

func TestCompactionSettingRequiresCount(t *testing.T) {
	for _, test := range []struct {
		name, record string
	}{
		{"Missing", `{"seq":2,"type":"compaction_setting"}`},
		{"Null", `{"seq":2,"type":"compaction_setting","setting":null}`},
		{"String", `{"seq":2,"type":"compaction_setting","setting":"0"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			journal := mustCreateMain(t, t.TempDir(), testSession, testRuntimeBaseline())
			if err := AppendFile(journal.Path(), []byte(test.record+"\n")); err != nil {
				t.Fatalf("AppendFile: %v", err)
			}
			if _, err := journal.Replay(); !errors.Is(err, ErrInvalid) {
				t.Errorf("Replay error = %v, want %v", err, ErrInvalid)
			}
		})
	}
}

func TestClaudeDispatchRoundTrip(t *testing.T) {
	for _, tt := range []struct {
		name     string
		metadata *claude.Metadata
	}{
		{name: "Legacy"},
		{name: "MissingArgs", metadata: &claude.Metadata{
			Executable: "/bin/claude",
			Workspace:  "/workspace",
		}},
		{name: "Metadata", metadata: &claude.Metadata{
			Version:    "2.1.0 (Claude Code)",
			Executable: "/bin/claude",
			Args:       []string{"-p", "--settings", "{}", "--effort", "max"},
			Workspace:  "/workspace",
		}},
		{name: "VersionFailure", metadata: &claude.Metadata{
			VersionError: &claude.VersionError{Detail: "version probe failed"},
			Executable:   "/bin/claude",
			Args:         []string{"-p"},
			Workspace:    "/workspace",
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testClaudeDispatchRoundTrip(t, tt.metadata)
		})
	}
}

func testClaudeDispatchRoundTrip(t *testing.T, metadata *claude.Metadata) {
	t.Helper()
	root := t.TempDir()
	mustCreateMain(t, root, testSession, testRuntimeBaseline())
	store, err := NewStore(root)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	baseline := testDispatchBaseline(t, testSession)
	baseline.Claude = &ClaudeDispatch{
		Model:            "claude-opus-5-5[1m]",
		SystemPrompt:     "Review in the assigned workspace",
		SessionID:        "01953ee0-8b8a-77de-9419-f32ead4603c1",
		ArchiveDirectory: filepath.Join(root, "claude", "01953ee0-8b8a-77de-9419-f32ead4603c1"),
	}
	baseline.Inference = InferenceSettings{}
	baseline.Curator = nil
	baseline.Intent = "Review the assigned workspace"
	baseline.Tools = []string{"Bash", "Edit", "Glob", "Grep", "Read", "Write"}
	baseline.TimeoutSeconds = 86400
	baseline.Directory = filepath.Join(root, "directory")
	withCompaction := baseline
	withCompaction.Inference.Model.Compaction = 32_000
	if err := validateDispatchBaseline(&withCompaction, testSession); !errors.Is(err, ErrInvalid) {
		t.Errorf("Claude baseline with compaction error = %v, want %v", err, ErrInvalid)
	}
	journal, lease, err := store.CreateDispatch(testSession, testDispatch, baseline, "Review this revision")
	if err != nil {
		t.Fatalf("CreateDispatch: %v", err)
	}
	t.Cleanup(func() {
		if err := lease.Close(); err != nil {
			t.Errorf("close dispatch lease: %v", err)
		}
	})
	if _, err := journal.BeginContextCompaction(2); !errors.Is(err, ErrInvalid) {
		t.Errorf("Claude compaction start error = %v, want %v", err, ErrInvalid)
	}
	envelope := jsontext.Value(`{"type":"result","subtype":"error_during_execution","is_error":true,"result":"Verified finding","usage":{"native_field":123}}`)
	if err := journal.Append(Record{Type: RecordClaudeRun, ClaudeRun: &ClaudeRun{Envelope: envelope, Metadata: metadata}}); err != nil {
		t.Fatalf("append native envelope: %v", err)
	}
	linked := &ClaudeRun{
		Envelope:       envelope,
		Metadata:       metadata,
		TranscriptPath: filepath.Join(root, "native", "session.jsonl"),
	}
	if err := journal.Append(Record{Type: RecordClaudeRun, ClaudeRun: linked}); err != nil {
		t.Fatalf("append linked envelope: %v", err)
	}
	if err := journal.AppendDispatchTerminal(DispatchTerminal{Outcome: DispatchError, Error: "Native failure"}); err != nil {
		t.Fatalf("append terminal: %v", err)
	}
	replay, err := journal.ReplayDispatch()
	if err != nil {
		t.Fatalf("ReplayDispatch: %v", err)
	}
	if got, want := *replayDispatchInitialBaseline(t, replay), baseline; !reflect.DeepEqual(got, want) {
		t.Errorf("baseline = %+v, want %+v", got, want)
	}
	if got, want := len(replay.Messages), 1; got != want {
		t.Errorf("message count = %d, want %d", got, want)
	}
	var runs []*ClaudeRun
	for _, record := range replay.Records {
		if record.Type == RecordClaudeRun && record.ClaudeRun != nil {
			runs = append(runs, record.ClaudeRun)
		}
	}
	if got, want := runs, []*ClaudeRun{{Envelope: envelope, Metadata: metadata}, linked}; !reflect.DeepEqual(got, want) {
		t.Errorf("native runs = %+v, want %+v", got, want)
	}
	if replay.Terminal == nil {
		t.Fatalf("terminal = nil, want a failure terminal")
	}
	if got, want := replay.Terminal.Outcome, DispatchError; got != want {
		t.Errorf("terminal outcome = %v, want %v", got, want)
	}
	hosted := testDispatchBaseline(t, testSession)
	hosted.Intent = baseline.Intent
	otherModel := baseline
	otherModel.Claude = &ClaudeDispatch{
		Model:        "claude-sonnet-5-5",
		SystemPrompt: baseline.Claude.SystemPrompt,
	}
	for name, switched := range map[string]DispatchBaseline{"Hosted": hosted, "Model": otherModel} {
		if err := journal.Resume(switched, "Follow up"); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s resume error = %v, want %v", name, err, ErrInvalid)
		}
	}
	resumed := baseline
	resumed.Claude = &ClaudeDispatch{
		Model:            baseline.Claude.Model,
		Message:          "Follow up",
		SystemPrompt:     baseline.Claude.SystemPrompt,
		SessionID:        "01953ee0-8b8a-77de-9419-f32ead4603c2",
		ArchiveDirectory: filepath.Join(root, "claude", "01953ee0-8b8a-77de-9419-f32ead4603c2"),
	}
	if err := journal.Resume(resumed, "Follow up"); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	replay, err = journal.ReplayDispatch()
	if err != nil {
		t.Fatalf("ReplayDispatch after resume: %v", err)
	}
	if got, want := replay.EffectiveBaseline.Claude, resumed.Claude; !reflect.DeepEqual(got, want) {
		t.Errorf("resumed Claude = %+v, want %+v", got, want)
	}
}

func TestToolDurationSchema(t *testing.T) {
	for _, test := range []struct {
		name, role, duration string
		want                 int64
		invalid              bool
	}{
		{
			name:     "Zero",
			role:     "tool",
			duration: `,"nanos":0`,
		},
		{
			name:     "Positive",
			role:     "tool",
			duration: `,"nanos":123456789`,
			want:     123456789,
		},
		{
			name:     "MaxInt64",
			role:     "tool",
			duration: `,"nanos":9223372036854775807`,
			want:     9223372036854775807,
		},
		{
			name:    "Missing",
			role:    "tool",
			invalid: true,
		},
		{
			name:     "Null",
			role:     "tool",
			duration: `,"nanos":null`,
			invalid:  true,
		},
		{
			name:     "Negative",
			role:     "tool",
			duration: `,"nanos":-1`,
			invalid:  true,
		},
		{
			name:     "Overflow",
			role:     "tool",
			duration: `,"nanos":9223372036854775808`,
			invalid:  true,
		},
		{
			name:     "Fraction",
			role:     "tool",
			duration: `,"nanos":1.5`,
			invalid:  true,
		},
		{
			name:     "String",
			role:     "tool",
			duration: `,"nanos":"1"`,
			invalid:  true,
		},
		{
			name:     "User",
			role:     "user",
			duration: `,"nanos":0`,
			invalid:  true,
		},
		{
			name:     "Assistant",
			role:     "assistant",
			duration: `,"nanos":0`,
			invalid:  true,
		},
		{
			name:     "SystemNull",
			role:     "system",
			duration: `,"nanos":null`,
			invalid:  true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			msg := `{"role":"` + test.role + `","text":"done"}`
			if test.role == "tool" {
				msg = `{"role":"tool","tool_id":"call","text":"done"}`
			}
			record, err := decodeRecord([]byte(`{"seq":1,"type":"message","role":"` + test.role + `","msg":` + msg + test.duration + `}`))
			if test.invalid {
				if !errors.Is(err, ErrInvalid) {
					t.Errorf("decodeRecord error = %v, want %v", err, ErrInvalid)
				}
				return
			}
			if err != nil {
				t.Fatalf("decodeRecord: %v", err)
			}
			if got, want := record.Nanos, test.want; got != want {
				t.Errorf("duration = %d, want %d", got, want)
			}
		})
	}
}

func TestToolDurationRoundTrip(t *testing.T) {
	for _, scope := range []string{"Main", "Agent"} {
		t.Run(scope, func(t *testing.T) {
			var journal *Journal
			if scope == "Main" {
				journal = mustCreateMain(t, t.TempDir(), testSession, testRuntimeBaseline())
			} else {
				_, journal = createDispatch(t)
			}
			for _, duration := range []int64{0, 123456789, 9223372036854775807} {
				if _, err := journal.CommitAssistantToolUnit(
					MessageInput{Role: llm.RoleAssistant, Msg: jsontext.Value(`{"role":"assistant","tool_calls":[{"ID":"call","ItemID":"","Name":"tool_read","Input":{}}]}`)},
					MessageInput{
						Role:  llm.RoleTool,
						Msg:   jsontext.Value(`{"role":"tool","tool_id":"call","text":"done"}`),
						Nanos: duration,
					},
				); err != nil {
					t.Fatalf("CommitAssistantToolUnit: %v", err)
				}
				records, err := journal.Records()
				if err != nil {
					t.Fatalf("Records: %v", err)
				}
				if got, want := records[len(records)-1].Nanos, duration; got != want {
					t.Errorf("record duration = %d, want %d", got, want)
				}
				snapshot, err := journal.SnapshotContext()
				if err != nil {
					t.Fatalf("SnapshotContext: %v", err)
				}
				suffix := snapshot.Projection.Suffix
				if got, want := suffix[len(suffix)-1].Nanos, duration; got != want {
					t.Errorf("message duration = %d, want %d", got, want)
				}
			}
		})
	}
}

func TestDispatchSelectionRoundTripAndResume(t *testing.T) {
	journals, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	baseline := testDispatchBaseline(t, testSession)
	baseline.Intent = "Find concurrency lifecycle defects"
	baseline.SelectionRequest = &dispatch.Request{
		Intent:  baseline.Intent,
		Message: "Original assignment",
		Metadata: dispatch.Metadata{
			Models: []string{},
			Tools:  []string{"tool_read"},
			Effort: llm.EffortHigh,
		},
	}
	baseline.SelectionResponse = &dispatch.Response{
		Spec: dispatch.Spec{
			Message:  "Selected assignment",
			Guidance: "### Exact guidance\n\nLiteral {{text}}",
			Model:    llm.DefaultModelID,
			Effort:   "high",
		},
	}

	journal, lease, err := journals.CreateDispatch(testSession, testDispatch, baseline, "review the owner")
	if err != nil {
		t.Fatalf("CreateDispatch: %v", err)
	}
	serialized, err := os.ReadFile(journal.path)
	if err != nil {
		t.Fatalf("read dispatch journal: %v", err)
	}
	for _, want := range [][]byte{[]byte(`"selection_request"`), []byte(`"selection_response"`), []byte(`Literal {{text}}`)} {
		if !bytes.Contains(serialized, want) {
			t.Errorf("serialized baseline missing %s: %s", want, serialized)
		}
	}

	t.Cleanup(func() {
		if err := lease.Close(); err != nil {
			t.Errorf("lease Close: %v", err)
		}
	})
	replay, err := journal.ReplayDispatch()
	if err != nil {
		t.Fatalf("ReplayDispatch: %v", err)
	}
	if got, want := replay.EffectiveBaseline.SelectionResponse, baseline.SelectionResponse; !reflect.DeepEqual(got, want) {
		t.Errorf("definitions = %+v, want %+v", got, want)
	}
	if got, want := replay.EffectiveBaseline.SelectionRequest, baseline.SelectionRequest; !reflect.DeepEqual(got, want) {
		t.Errorf("selection = %#v, want %#v", got, want)
	}
	changed := baseline
	response := *baseline.SelectionResponse
	response.Spec.Guidance = "Changed guidance"
	changed.SelectionResponse = &response
	if err := journal.Resume(changed, "continue"); !errors.Is(err, ErrInvalid) {
		t.Errorf("changed selection Resume error = %v, want %v", err, ErrInvalid)
	}

	if err := journal.Resume(baseline, "continue exact selection"); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	replay, err = journal.ReplayDispatch()
	if err != nil {
		t.Fatalf("ReplayDispatch after resume: %v", err)
	}
	if got, want := replay.EffectiveBaseline.SelectionResponse, baseline.SelectionResponse; !reflect.DeepEqual(got, want) {
		t.Errorf("resumed definitions = %+v, want %+v", got, want)
	}
	if got, want := replay.EffectiveBaseline.SelectionRequest, baseline.SelectionRequest; !reflect.DeepEqual(got, want) {
		t.Errorf("resumed selection = %+v, want %+v", got, want)
	}
	if got, want := replay.EffectiveBaseline.Tools, baseline.Tools; !slices.Equal(got, want) {
		t.Errorf("resumed tools = %q, want %q", got, want)
	}
}

func TestPromptPolicyReopen(t *testing.T) {
	for _, policy := range []PromptPolicy{"", PromptLiteral} {
		name := "Composed"
		if policy == PromptLiteral {
			name = "Literal"
		}
		t.Run(name, func(t *testing.T) {
			s, err := NewStore(t.TempDir())
			if err != nil {
				t.Fatalf("NewStore: %v", err)
			}
			baseline := testRuntimeBaseline()
			baseline.Inference.SystemPrompt = ""
			baseline.PromptPolicy = policy
			j, err := s.CreateMain(testSession, baseline)
			if err != nil {
				t.Fatalf("CreateMain: %v", err)
			}
			if err := j.AppendSystemPromptPolicy("", PromptLiteral); err != nil {
				t.Fatalf("AppendSystemPromptPolicy: %v", err)
			}
			if _, err := j.CommitSystemPrompt("", "", ""); err != nil {
				t.Fatalf("CommitSystemPrompt: %v", err)
			}
			if err := j.AppendModelResolved(baseline.Inference.Model, ""); err != nil {
				t.Fatalf("AppendModelResolved: %v", err)
			}
			reopened, err := s.OpenMain(testSession)
			if err != nil {
				t.Fatalf("OpenMain: %v", err)
			}
			replay, err := reopened.Replay()
			if err != nil {
				t.Fatalf("Replay: %v", err)
			}
			if got, want := replay.Records[0].Baseline, &baseline; !reflect.DeepEqual(got, want) {
				t.Errorf("baseline = %+v, want %+v", got, want)
			}
			for i, want := range []PromptPolicy{PromptLiteral, "", ""} {
				r := replay.Records[i+1]
				if got := r.PromptPolicy; got != want {
					t.Errorf("record %d policy = %q, want %q", i+1, got, want)
				}
				if got, want := r.SystemPrompt, ""; got != want {
					t.Errorf("record %d prompt = %q, want %q", i+1, got, want)
				}
				if got, want := bytes.Contains(r.Raw, []byte(`"prompt_policy"`)), i == 0; got != want {
					t.Errorf("record %d has policy = %v, want %v", i+1, got, want)
				}
			}
		})
	}
}

func TestPromptFieldCodecs(t *testing.T) {
	baseline := testRuntimeBaseline()
	baseline.PromptPolicy = PromptLiteral
	runtime := ForkRuntime{
		Inference:    baseline.Inference,
		PromptPolicy: PromptLiteral,
		Speed:        llm.Fast,
	}
	for _, spec := range []struct {
		name   string
		record Record
	}{
		{"Baseline", Record{Type: RecordRuntimeBaseline, Baseline: &baseline}},
		{"Fork", Record{Type: RecordForkRuntime, ForkRuntime: &runtime}},
		{"Transition", Record{
			Type:         RecordSystemPrompt,
			SystemPrompt: "prompt",
			PromptPolicy: PromptLiteral,
		}},
	} {
		t.Run(spec.name, func(t *testing.T) {
			fixture, err := encodeRecord(spec.record)
			if err != nil {
				t.Fatalf("encodeRecord: %v", err)
			}
			marker := []byte(`"prompt_policy":"literal"`)
			if got, want := bytes.Count(fixture, marker), 1; got != want {
				t.Fatalf("policy marker count = %d, want %d", got, want)
			}
			for _, value := range []string{`null`, `"composed"`, `"unknown"`, `7`, `false`, `""`, `"literal"`} {
				line := bytes.Replace(fixture, marker, []byte(`"prompt_policy":`+value), 1)
				record, err := decodeRecord(line)
				if value == `""` || value == `"literal"` {
					if err != nil {
						t.Fatalf("decode policy %s: %v", value, err)
					}
					got := record.PromptPolicy
					if record.Baseline != nil {
						got = record.Baseline.PromptPolicy
					}
					if record.ForkRuntime != nil {
						got = record.ForkRuntime.PromptPolicy
					}
					if want := PromptPolicy(strings.Trim(value, `"`)); got != want {
						t.Errorf("decoded policy = %q, want %q", got, want)
					}
				} else if !errors.Is(err, ErrInvalid) {
					t.Errorf("policy %s decode error = %v, want %v", value, err, ErrInvalid)
				}
			}
		})
	}
	for _, typ := range []RecordType{RecordModelResolved, RecordSystemPrompt} {
		for _, prompt := range []string{"", `,"system_prompt":null`, `,"system_prompt":7`} {
			model, err := json.Marshal(baseline.Inference.Model)
			if err != nil {
				t.Fatalf("encode model: %v", err)
			}
			modelField := ""
			if typ == RecordModelResolved {
				modelField = `,"model":` + string(model)
			}
			line := []byte(`{"seq":2,"type":"` + string(typ) + `"` + modelField + prompt + `}`)
			if _, err := decodeRecord(line); !errors.Is(err, ErrInvalid) {
				t.Errorf("%s prompt %q decode error = %v, want %v", typ, prompt, err, ErrInvalid)
			}
		}
	}
}

func TestPromptValidationBoundaries(t *testing.T) {
	for _, prompt := range []string{"bad\x00prompt", "\xff"} {
		settings := testInferenceSettings(prompt)
		if err := settings.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("inference validation error = %v, want %v", err, ErrInvalid)
		}
		for _, typ := range []RecordType{RecordModelResolved, RecordSystemPrompt} {
			if err := validateRecord(Record{
				Type:         typ,
				SystemPrompt: prompt,
				Model:        &settings.Model,
			}, ScopeMain); !errors.Is(err, ErrInvalid) {
				t.Errorf("%s validation error = %v, want %v", typ, err, ErrInvalid)
			}
		}
	}
	for _, prompt := range []string{"", " \n"} {
		var want error
		if prompt == "" {
			want = ErrInvalid
		}
		baseline := testRuntimeBaseline()
		baseline.Curator.SystemPrompt = prompt
		if err := validateRuntimeBaseline(&baseline); !errors.Is(err, want) {
			t.Errorf("curator validation error = %v, want %v", err, want)
		}
		dispatch := testDispatchBaseline(t, testSession)
		dispatch.Inference.SystemPrompt = prompt
		if err := validateDispatchBaseline(&dispatch, testSession); !errors.Is(err, want) {
			t.Errorf("dispatch validation error = %v, want %v", err, want)
		}
		curator := testInferenceSettings(prompt)
		if err := validateCompactionEnd(Record{Curator: &curator, CompactionMessages: 1}); !errors.Is(err, want) {
			t.Errorf("compaction end validation error = %v, want %v", err, want)
		}
	}
	baseline := testRuntimeBaseline()
	baseline.PromptPolicy = "invalid"
	if err := validateRuntimeBaseline(&baseline); !errors.Is(err, ErrInvalid) {
		t.Errorf("baseline policy validation error = %v, want %v", err, ErrInvalid)
	}
	for _, r := range []Record{
		{Type: RecordSystemPrompt, PromptPolicy: "invalid"},
		{
			Type:         RecordModelResolved,
			Model:        &baseline.Inference.Model,
			PromptPolicy: PromptLiteral,
		},
		{Type: RecordForkRuntime, ForkRuntime: &ForkRuntime{Inference: baseline.Inference, PromptPolicy: "invalid"}},
	} {
		if err := validateRecord(r, ScopeMain); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s policy validation error = %v, want %v", r.Type, err, ErrInvalid)
		}
	}
}

func TestPromptDecodersRejectInvalidUTF8(t *testing.T) {
	settings, err := json.Marshal(testInferenceSettings("placeholder"))
	if err != nil {
		t.Fatalf("marshal inference: %v", err)
	}
	settings = bytes.ReplaceAll(settings, []byte("placeholder"), []byte{0xff})
	var inference InferenceSettings
	if err := strictDecode(settings, &inference); !errors.Is(err, ErrInvalid) {
		t.Errorf("inference decode error = %v, want %v", err, ErrInvalid)
	}
	baseline := testRuntimeBaseline()
	for _, typ := range []RecordType{RecordSystemPrompt, RecordModelResolved} {
		line, err := encodeRecord(Record{
			Seq:          2,
			Type:         typ,
			SystemPrompt: "placeholder",
			Model:        &baseline.Inference.Model,
		})
		if err != nil {
			t.Fatalf("encodeRecord: %v", err)
		}
		line = bytes.ReplaceAll(line, []byte("placeholder"), []byte{0xff})
		if _, err := decodeRecord(line); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s decode error = %v, want %v", typ, err, ErrInvalid)
		}
	}
}

func TestSystemPromptAnnouncementProjection(t *testing.T) {
	root := t.TempDir()
	journal := mustCreateMain(t, root, testSession, testRuntimeBaseline())
	notice := llm.Message{Role: llm.RoleSystem, Text: llm.YahHarness("Socratic mode is now active for subsequent replies.")}
	raw, err := json.Marshal(notice)
	if err != nil {
		t.Fatalf("marshal announcement: %v", err)
	}
	committed, err := journal.CommitSystemPrompt("questioning prompt", "socratic", notice.Text)
	if err != nil {
		t.Fatalf("CommitSystemPrompt: %v", err)
	}
	wantSuffix := []MessageRecord{{
		Seq:     2,
		Role:    llm.RoleSystem,
		Msg:     raw,
		Message: notice,
	}}
	if got, want := committed.Projection.Suffix, wantSuffix; !reflect.DeepEqual(got, want) {
		t.Errorf("committed suffix = %#v, want %#v", got, want)
	}
	if _, err := journal.CommitSystemPrompt("edited prompt", "socratic", ""); err != nil {
		t.Fatalf("CommitSystemPrompt: %v", err)
	}
	replay, err := journal.Replay()
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if got, want := len(replay.Records), 3; got != want {
		t.Fatalf("record count = %d, want %d", got, want)
	}
	transition := replay.Records[1]
	if transition.Type != RecordSystemPrompt || transition.SystemPrompt != "questioning prompt" || transition.SystemProfile != "socratic" || transition.Announcement != notice.Text {
		t.Errorf("transition = %+v, want prompt, profile name and exact announcement in one record", transition)
	}
	if got, want := replay.Records[2].Announcement, ""; got != want {
		t.Errorf("ordinary edit announcement = %q, want %q", got, want)
	}
	started, err := journal.BeginContextCompaction(2)
	if err != nil {
		t.Fatalf("BeginContextCompaction: %v", err)
	}
	if got, want := started.Projection.Suffix, wantSuffix; !reflect.DeepEqual(got, want) {
		t.Errorf("curator suffix = %#v, want %#v", got, want)
	}
	ended, err := journal.EndContextCompaction(started.StartSeq, testInferenceSettings("curator"), testSeed("seed"))
	if err != nil {
		t.Fatalf("EndContextCompaction: %v", err)
	}
	if got, want := suffixTexts(ended), []string{"seed"}; !slices.Equal(got, want) {
		t.Errorf("compacted suffix = %q, want %q", got, want)
	}
	reopened, err := Open(root, testSession)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	snapshot, err := reopened.SnapshotContext()
	if err != nil {
		t.Fatalf("SnapshotContext: %v", err)
	}
	if got, want := snapshot.Projection, ended.Projection; !reflect.DeepEqual(got, want) {
		t.Errorf("reopened projection = %#v, want %#v", got, want)
	}
	replay, err = reopened.Replay()
	if err != nil {
		t.Fatalf("reopened Replay: %v", err)
	}
	if got, want := len(replay.Messages), 2; got != want {
		t.Fatalf("historical message count = %d, want %d", got, want)
	}
	if got, want := replay.Messages[0].Message, notice; !reflect.DeepEqual(got, want) {
		t.Errorf("historical announcement = %#v, want %#v", got, want)
	}
}

func TestSystemPromptAnnouncementCodec(t *testing.T) {
	for _, test := range []struct {
		name string
		raw  string
	}{
		{"Null", `null`},
		{"NonString", `{"role":"system","text":"notice"}`},
		{"InvalidUTF8", "\"" + string([]byte{0xff}) + "\""},
	} {
		t.Run(test.name, func(t *testing.T) {
			line := []byte(`{"seq":2,"type":"system_prompt","system_prompt":"prompt","system_profile":"socratic","announcement":` + test.raw + `}`)
			if _, err := decodeRecord(line); !errors.Is(err, ErrInvalid) {
				t.Errorf("decodeRecord error = %v, want %v", err, ErrInvalid)
			}
		})
	}
	journal := mustCreateMain(t, t.TempDir(), testSession, testRuntimeBaseline())
	if _, err := journal.CommitSystemPrompt("prompt", "socratic", string([]byte{0xff})); !errors.Is(err, ErrInvalid) {
		t.Errorf("CommitSystemPrompt error = %v, want %v", err, ErrInvalid)
	}
	records, err := journal.Records()
	if err != nil {
		t.Fatalf("Records: %v", err)
	}
	if got, want := len(records), 1; got != want {
		t.Errorf("records after rejected announcement = %d, want %d", got, want)
	}
}

func TestForkAnnouncementProjection(t *testing.T) {
	journal := mustCreateMain(t, t.TempDir(), testSession, testRuntimeBaseline())
	notice := llm.Message{Role: llm.RoleSystem, Text: llm.YahHarness("This session is a fork.")}
	runtime := ForkRuntime{Inference: testInferenceSettings("system"), Announcement: notice.Text}
	if err := journal.Append(Record{Type: RecordForkRuntime, ForkRuntime: &runtime}); err != nil {
		t.Fatalf("Append fork: %v", err)
	}
	raw, err := json.Marshal(notice)
	if err != nil {
		t.Fatalf("marshal notice: %v", err)
	}
	wantSuffix := []MessageRecord{{
		Seq:     2,
		Role:    llm.RoleSystem,
		Msg:     raw,
		Message: notice,
	}}
	started, err := journal.BeginContextCompaction(2)
	if err != nil {
		t.Fatalf("BeginContextCompaction: %v", err)
	}
	if got, want := started.Projection.Suffix, wantSuffix; !reflect.DeepEqual(got, want) {
		t.Errorf("curator suffix = %#v, want %#v", got, want)
	}
	ended, err := journal.EndContextCompaction(started.StartSeq, testInferenceSettings("curator"), testSeed("seed"))
	if err != nil {
		t.Fatalf("EndContextCompaction: %v", err)
	}
	if got, want := suffixTexts(ended), []string{"seed"}; !slices.Equal(got, want) {
		t.Errorf("compacted suffix = %q, want %q", got, want)
	}
}

func TestForkAnnouncementCodec(t *testing.T) {
	runtime := ForkRuntime{Inference: testInferenceSettings("system"), Announcement: "notice"}
	line, err := encodeRecord(Record{
		Seq:         2,
		Type:        RecordForkRuntime,
		ForkRuntime: &runtime,
	})
	if err != nil {
		t.Fatalf("encodeRecord: %v", err)
	}
	decoded, err := decodeRecord(line)
	if err != nil {
		t.Fatalf("decodeRecord: %v", err)
	}
	if got, want := decoded.ForkRuntime, &runtime; !reflect.DeepEqual(got, want) {
		t.Errorf("decoded runtime = %#v, want %#v", got, want)
	}
	for _, test := range []struct {
		name string
		raw  string
	}{
		{"Null", `null`},
		{"NonString", `{"text":"notice"}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			invalid := bytes.Replace(line, []byte(`"announcement":"notice"`), []byte(`"announcement":`+test.raw), 1)
			if _, err := decodeRecord(invalid); !errors.Is(err, ErrInvalid) {
				t.Errorf("decodeRecord error = %v, want %v", err, ErrInvalid)
			}
		})
	}
	journal := mustCreateMain(t, t.TempDir(), testSession, testRuntimeBaseline())
	runtime.Announcement = string([]byte{0xff})
	if err := journal.Append(Record{Type: RecordForkRuntime, ForkRuntime: &runtime}); !errors.Is(err, ErrInvalid) {
		t.Errorf("Append invalid announcement error = %v, want %v", err, ErrInvalid)
	}
}

func testSeed(text string) MessageInput {
	return MessageInput{
		Role: llm.RoleAssistant,
		Msg:  jsontext.Value(`{"role":"assistant","text":"` + text + `"}`),
	}
}

func suffixTexts(snapshot *ContextSnapshot) []string {
	var texts []string
	for _, record := range snapshot.Projection.Suffix {
		texts = append(texts, record.Message.Text)
	}
	return texts
}
