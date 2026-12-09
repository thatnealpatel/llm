package store

import (
	"path/filepath"
	"reflect"
	"testing"

	"patel.codes/llm/internal/llm"
)

func TestPublishForkTree(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	main, err := s.CreateMain(testSession, testRuntimeBaseline())
	if err != nil {
		t.Fatalf("CreateMain: %v", err)
	}
	originalPath := filepath.Join(t.TempDir(), "source")
	var sourceTerminal DispatchTerminal
	for _, spec := range []struct {
		id, parent  string
		depth       int
		resumed     bool
		interrupted bool
	}{{"childOne", "", 1, true, false}, {"childTwo", "", 1, false, false}, {"grandKid", "childOne", 2, true, false}, {"interrupted", "", 1, false, true}} {
		baseline := testDispatchBaseline(t, testSession)
		baseline.ParentDispatch, baseline.Depth, baseline.Recursive = spec.parent, spec.depth, true
		baseline.Directory = originalPath
		child, lease, err := s.CreateDispatch(testSession, spec.id, baseline, "Remember "+testSession+" "+originalPath)
		if err != nil {
			t.Fatalf("CreateDispatch: %v", err)
		}
		t.Cleanup(func() {
			if err := lease.Close(); err != nil {
				t.Errorf("close lease: %v", err)
			}
		})
		finish := func() {
			raw := []byte(`{"role":"assistant","text":"completed"}`)
			if _, err := child.CommitMessage(MessageInput{Role: llm.RoleAssistant, Msg: raw}); err != nil {
				t.Fatalf("CommitMessage: %v", err)
			}
			sourceTerminal = DispatchTerminal{Outcome: DispatchOK}
			if err := child.AppendDispatchTerminal(sourceTerminal); err != nil {
				t.Fatalf("terminal: %v", err)
			}
		}
		if !spec.interrupted {
			finish()
		}
		if spec.resumed {
			baseline.Inference.SystemPrompt = "exact edited child prompt"
			if err := child.Resume(baseline, "continue"); err != nil {
				t.Fatalf("Resume: %v", err)
			}
			finish()
		}
		if err := lease.Close(); err != nil {
			t.Fatalf("close source lease: %v", err)
		}
	}
	runtime := ForkRuntime{
		SystemProfile:  "code-review.md",
		Inference:      testInferenceSettings("edited main prompt"),
		Speed:          llm.Fast,
		SpeedRecursive: true,
	}
	id, err := main.PublishFork(runtime)
	if err != nil {
		t.Fatalf("PublishFork: %v", err)
	}
	fork, err := s.OpenMain(id)
	if err != nil {
		t.Fatalf("OpenMain: %v", err)
	}
	replay, err := fork.Replay()
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if got, want := replay.Records[len(replay.Records)-1].ForkRuntime, &runtime; !reflect.DeepEqual(got, want) {
		t.Errorf("runtime = %+v, want %+v", got, want)
	}
	if got, want := replay.Origin, (&Origin{
		Session: testSession,
		Through: 1,
		Cause:   CauseFork,
	}); !reflect.DeepEqual(got, want) {
		t.Errorf("origin = %v, want %v", got, want)
	}
	for _, dispatch := range []string{"childOne", "childTwo", "grandKid", "interrupted"} {
		copied := forkTestDispatch(t, s, id, dispatch)
		rep, err := copied.ReplayDispatch()
		if err != nil {
			t.Fatalf("ReplayDispatch: %v", err)
		}
		if dispatch == "interrupted" {
			if rep.Terminal != nil {
				t.Errorf("interrupted state = %+v, want no terminal", rep)
			}
		} else {
			if rep.Terminal == nil {
				t.Fatalf("dispatch %s missing terminal", dispatch)
			}
			if got, want := *rep.Terminal, sourceTerminal; got != want {
				t.Errorf("terminal = %v, want %v", got, want)
			}
		}
		if got, want := rep.Messages[0].Message.Text, "Remember "+testSession+" "+originalPath; got != want {
			t.Errorf("historical message = %q, want %q", got, want)
		}
		for _, r := range rep.Records {
			if r.DispatchBaseline != nil {
				if got, want := r.DispatchBaseline.Session, id; got != want {
					t.Errorf("session = %q, want %q", got, want)
				}
				if got, want := r.DispatchBaseline.Directory, originalPath; got != want {
					t.Errorf("recorded directory = %q, want %q", got, want)
				}
			}
		}
	}
	next, err := fork.PublishFork(runtime)
	if err != nil {
		t.Fatalf("fork of fork: %v", err)
	}
	copied := forkTestDispatch(t, s, next, "childOne")
	rep, err := copied.ReplayDispatch()
	if err != nil {
		t.Fatalf("ReplayDispatch second fork: %v", err)
	}
	if got, want := *rep.Terminal, sourceTerminal; got != want {
		t.Errorf("second fork terminal = %v, want %v", got, want)
	}
	original := forkTestDispatch(t, s, testSession, "childOne")
	source, err := original.ReplayDispatch()
	if err != nil {
		t.Fatalf("ReplayDispatch source: %v", err)
	}
	if got, want := source.EffectiveBaseline.Session, testSession; got != want {
		t.Errorf("source session = %q, want %q", got, want)
	}
}

func forkTestDispatch(t *testing.T, s *Store, session, id string) *Journal {
	t.Helper()
	lease, err := acquireLease(dispatchLockPath(s.root, session, id))
	if err != nil {
		t.Fatalf("acquire lease: %v", err)
	}
	t.Cleanup(func() {
		if err := lease.Close(); err != nil {
			t.Errorf("close lease: %v", err)
		}
	})
	return &Journal{
		store:   s,
		scope:   ScopeDispatch,
		id:      id,
		session: session,
		path:    dispatchPath(s.root, session, id),
		lease:   lease,
	}
}

func TestPublishForkAfterUnfinishedCompaction(t *testing.T) {
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	main, err := s.CreateMain(testSession, testRuntimeBaseline())
	if err != nil {
		t.Fatalf("CreateMain: %v", err)
	}
	if _, err := main.CommitMessage(MessageInput{Role: llm.RoleUser, Msg: []byte(`{"role":"user","text":"before"}`)}); err != nil {
		t.Fatalf("CommitMessage before: %v", err)
	}
	if _, err := main.BeginContextCompaction(2); err != nil {
		t.Fatalf("BeginContextCompaction: %v", err)
	}
	for _, message := range []MessageInput{
		{Role: llm.RoleUser, Msg: []byte(`{"role":"user","text":"continue"}`)},
		{Role: llm.RoleAssistant, Msg: []byte(`{"role":"assistant","text":"completed"}`)},
	} {
		if _, err := main.CommitMessage(message); err != nil {
			t.Fatalf("CommitMessage after: %v", err)
		}
	}
	if err := main.AppendSystemPromptPolicy("", PromptLiteral); err != nil {
		t.Fatalf("AppendSystemPromptPolicy: %v", err)
	}
	if _, err := main.CommitSystemPrompt("", "", ""); err != nil {
		t.Fatalf("CommitSystemPrompt: %v", err)
	}
	source, err := main.Replay()
	if err != nil {
		t.Fatalf("Replay source prompts: %v", err)
	}
	runtime := ForkRuntime{
		Inference:          testInferenceSettings(""),
		PromptPolicy:       PromptLiteral,
		CompactionOverride: new(0),
		Speed:              llm.Fast,
		SpeedRecursive:     true,
	}
	id, err := main.PublishFork(runtime)
	if err != nil {
		t.Fatalf("PublishFork: %v", err)
	}
	journal, err := s.OpenMain(id)
	if err != nil {
		t.Fatalf("OpenMain: %v", err)
	}
	fork, err := journal.Replay()
	if err != nil {
		t.Fatalf("Replay fork: %v", err)
	}
	if got, want := len(fork.Records), len(source.Records)+1; got != want {
		t.Fatalf("record count = %d, want %d", got, want)
	}
	if got, want := fork.Records[:len(source.Records)], source.Records; !reflect.DeepEqual(got, want) {
		t.Errorf("history = %+v, want %+v", got, want)
	}
	if got, want := fork.Messages, source.Messages; !reflect.DeepEqual(got, want) {
		t.Errorf("messages = %+v, want %+v", got, want)
	}
	if got, want := fork.Records[len(source.Records)].ForkRuntime, &runtime; !reflect.DeepEqual(got, want) {
		t.Errorf("runtime = %+v, want %+v", got, want)
	}
}
