package yah

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"golang.org/x/sys/unix"

	"patel.codes/llm/internal/agent"
	"patel.codes/llm/internal/cortex"
	"patel.codes/llm/internal/debug"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/store"
)

func testBaseline(t *testing.T) store.RuntimeBaseline {
	t.Helper()
	model := llm.Model{
		URI:             "http://model",
		Backend:         llm.OpenRouter,
		ModelID:         "model",
		MaxOutputTokens: 1,
		ContextWindow:   2,
		Temperature:     0.5,
	}
	temperature := model.Temperature
	return store.RuntimeBaseline{
		Inference: store.InferenceSettings{
			Model: model, Sampling: store.Sampling{Temperature: &temperature}, SystemPrompt: "system",
		},
	}
}

func TestWriteJSONAnswer(t *testing.T) {
	const raw = " \n9007199254740993\n"
	var out bytes.Buffer
	if err := writeJSONAnswer(&out, []byte(raw)); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != raw {
		t.Errorf("stdout = %q, want %q", got, raw)
	}
	for _, invalid := range []string{"1 null", "```json\n1\n```"} {
		out.Reset()
		err := writeJSONAnswer(&out, []byte(invalid))
		if err == nil || out.Len() != 0 {
			t.Errorf("answer %q: stdout %q, error %v", invalid, out.String(), err)
		}
	}
}

func TestFreshMainCompactionUsesStartupModel(t *testing.T) {
	t.Parallel()
	noDefault := *llm.CodexGPT56Luna
	noDefault.Compaction = 0
	for _, test := range []struct {
		name  string
		model *llm.Model
		want  *int
	}{
		{
			name:  "LargeWindow",
			model: llm.CodexGPT61Sol,
			want:  new(262_500),
		},
		{
			name:  "SmallWindow",
			model: llm.PIUltramarine1Flash,
			want:  new(32_768),
		},
		{name: "NoModelDefault", model: &noDefault},
	} {
		t.Run(test.name, func(t *testing.T) {
			model := *test.model
			model.URI = "http://model.example"
			var baseline store.RuntimeBaseline
			baseline.Inference = inferenceSettings(&model, "system")

			st, err := store.NewStore(t.TempDir())
			if err != nil {
				t.Fatalf("store.NewStore: %v", err)
			}
			id := uuid.NewV7().String()
			journal, err := st.CreateMain(id, baseline)
			if err != nil {
				t.Fatalf("store.CreateMain: %v", err)
			}
			registry, err := llm.NewRegistry(model.URI)
			if err != nil {
				t.Fatalf("llm.NewRegistry: %v", err)
			}
			a, err := agent.New(t.Context(), &agent.Params{
				SessionID: id,
				Inference: &baseline.Inference,
				Models:    registry,
				Catalog:   llm.NewFrozenCatalog(map[string]llm.Caps{model.ModelID: {}}),
				Persister: journal,
			})
			if err != nil {
				t.Fatalf("agent.New: %v", err)
			}
			status := a.InitialRuntimeStatus()
			if got, want := status.Model.ModelID, model.ModelID; got != want {
				t.Errorf("startup model = %q, want %q", got, want)
			}
			if got := status.CompactionSetting; (got == nil) != (test.want == nil) {
				t.Errorf("has compaction threshold = %t, want %t", got != nil, test.want != nil)
			} else if got != nil && *got != *test.want {
				t.Errorf("compaction threshold = %d, want %d tokens", *got, *test.want)
			}
		})
	}
}

func seedSession(t *testing.T, dir, id string, msgs ...llm.Message) string {
	t.Helper()
	root := filepath.Join(dir, "sessions")
	st, err := store.NewStore(root)
	if err != nil {
		t.Fatalf("store.NewStore: %v", err)
	}
	conv, err := st.CreateMain(id, testBaseline(t))
	if err != nil {
		t.Fatalf("store.CreateMain: %v", err)
	}
	for i, m := range msgs {
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("marshal message %d: %v", i, err)
		}
		if _, err := conv.CommitMessage(store.MessageInput{Role: m.Role, Msg: raw}); err != nil {
			t.Fatalf("AppendMessage %d: %v", i, err)
		}
	}
	return id
}

func TestLockSessionContention(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sessions", "test-session")
	f1, err := lockSession(dir, "test-session")
	if err != nil {
		t.Fatalf("first lockSession: %v", err)
	}
	defer f1.Close()

	_, err = lockSession(dir, "test-session")
	if err == nil {
		t.Fatal("second lockSession = nil error, want EWOULDBLOCK")
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Errorf("second lockSession error = %v, want wrapping EWOULDBLOCK", err)
	}
}

func TestClaimSessionCollision(t *testing.T) {
	root := t.TempDir()
	id := uuid.NewV7().String()
	dir := filepath.Join(root, id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatalf("create competing session directory: %v", err)
	}
	lock, err := claimSession(root, id)
	if lock != nil {
		defer lock.Close()
		t.Error("claimSession returned a lock for a competing session")
	}
	if !errors.Is(err, os.ErrExist) {
		t.Errorf("claimSession error = %v, want %v", err, os.ErrExist)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read competing session directory: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("competing session directory entries = %v, want none", entries)
	}
}

func TestDecodeHistoryFromReplay(t *testing.T) {
	dir := t.TempDir()
	want := []llm.Message{
		llm.UserMessage("hello"),
		{Role: llm.RoleAssistant, Text: "hi there"},
	}
	id := seedSession(t, dir, uuid.NewV7().String(), want...)
	conv, err := store.Open(filepath.Join(dir, "sessions"), id)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	replay, err := conv.Replay()
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	got, err := decodeHistory(replay)
	if err != nil {
		t.Fatalf("decodeHistory: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("history has %d messages, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Text != want[i].Text || got[i].Role != want[i].Role {
			t.Errorf("history[%d] role/text = %s/%q, want %s/%q", i, got[i].Role, got[i].Text, want[i].Role, want[i].Text)
		}
	}
}

func TestDecodeHistoryWire(t *testing.T) {
	const input = `{"n":9007199254740993}`
	message := `{"role":"assistant","tool_calls":[{"ID":"call","ItemID":"","Name":"lookup","Input":` + input + `}]}`
	replay := &store.Replay{Messages: []store.MessageRecord{{Seq: 9, Msg: jsontext.Value(message)}}}
	got, err := decodeHistory(replay)
	if err != nil {
		t.Fatalf("decode history: %v", err)
	}
	if len(got) != 1 || len(got[0].ToolCalls) != 1 {
		t.Fatalf("history = %+v, want one message with one tool call", got)
	}
	if got := string(got[0].ToolCalls[0].Input); got != input {
		t.Errorf("tool input = %q, want %q", got, input)
	}
	for _, test := range []struct {
		name, wire string
		want       error
	}{
		{"UnknownMember", `{"role":"user","unknown":true}`, json.ErrUnknownName},
		{"WrongCase", `{"Role":"user"}`, json.ErrUnknownName},
		{"DuplicateMember", `{"role":"user","role":"assistant"}`, jsontext.ErrDuplicateName},
	} {
		t.Run(test.name, func(t *testing.T) {
			replay := &store.Replay{Messages: []store.MessageRecord{{Seq: 9, Msg: jsontext.Value(test.wire)}}}
			if _, err := decodeHistory(replay); !errors.Is(err, test.want) {
				t.Errorf("decode history error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestBuildTools(t *testing.T) {
	all := cortex.ToolTemplateNames()
	if got, want := len(all), 12; got != want {
		t.Errorf("maximal tool count = %d, want %d (Codex catalog budget; #998)", got, want)
	}
	for _, tt := range []struct {
		name     string
		noTools  string
		bashOnly string
		want     []string
	}{
		{name: "Default", want: all},
		{
			name:     "BashOnly",
			bashOnly: "1",
			want:     []string{"tool_bash", "tool_task", "tool_yield"},
		},
		{name: "NoTools", noTools: "1"},
		{
			name:     "NoToolsWins",
			noTools:  "1",
			bashOnly: "1",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("YAH_NO_TOOLS", tt.noTools)
			t.Setenv("YAH_BASH_ONLY", tt.bashOnly)
			got, err := agent.RegisteredToolNames(buildTools("s", &buildToolsDeps{}))
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("registered tools = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestBuildToolsCodexStrictSchemas(t *testing.T) {
	t.Setenv("YAH_NO_TOOLS", "")
	t.Setenv("YAH_BASH_ONLY", "")
	synctest.Test(t, func(t *testing.T) {
		configured := buildTools("session", &buildToolsDeps{})
		wantNames, err := agent.RegisteredToolNames(configured)
		if err != nil {
			t.Fatalf("RegisteredToolNames: %v", err)
		}
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if rejectUpgrade(w, r) {
				return
			}
			var request struct {
				Tools []struct {
					Name       string         `json:"name"`
					Strict     *bool          `json:"strict"`
					Parameters map[string]any `json:"parameters"`
				} `json:"tools"`
			}
			if err := json.UnmarshalRead(r.Body, &request); err != nil {
				t.Errorf("decode Codex request: %v", err)
				return
			}
			var names []string
			strictCount := 0
			for _, tool := range request.Tools {
				names = append(names, tool.Name)
				if tool.Strict == nil {
					t.Errorf("%s strict = nil, want explicitly serialized bool", tool.Name)
					continue
				}
				if *tool.Strict {
					strictCount++
					checkCodexStrictSchema(t, tool.Name, "parameters", tool.Parameters)
				}
			}
			slices.Sort(names)
			if !slices.Equal(names, wantNames) {
				t.Errorf("tool names = %q, want %q", names, wantNames)
			}
			if strictCount == 0 {
				t.Errorf("strict tool count = %d, want > 0", strictCount)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			if _, err := fmt.Fprint(w, "event: response.output_item.done\ndata: {\"item\":{\"type\":\"message\",\"content\":[{\"type\":\"output_text\",\"text\":\"done\"}]}}\n\nevent: response.completed\ndata: {\"response\":{\"status\":\"completed\"}}\n\n"); err != nil {
				t.Errorf("write Codex response: %v", err)
			}
		}))
		client := server.Client()
		model := *llm.CodexGPT61Sol
		model.URI = server.URL
		inference := inferenceSettings(&model, "system")
		a, err := agent.New(t.Context(), &agent.Params{
			SessionID: "session", Inference: &inference,
			HTTPClient: client, Catalog: llm.NewFrozenCatalog(map[string]llm.Caps{model.ModelID: {}}),
			Tools: configured,
		})
		if err != nil {
			t.Fatalf("agent.New: %v", err)
		}
		runDone := make(chan error, 1)
		go func() { runDone <- a.Run(context.WithoutCancel(t.Context())) }()
		t.Cleanup(func() {
			shutdown := &agent.ShutdownRequest{Response: make(chan error, 1)}
			if err := a.Ask(context.WithoutCancel(t.Context()), shutdown); err != nil {
				t.Errorf("Ask shutdown: %v", err)
				return
			}
			if err := <-shutdown.Response; err != nil {
				t.Errorf("shutdown: %v", err)
			}
			if err := <-runDone; err != nil {
				t.Errorf("Run: %v", err)
			}
		})
		response, err := a.Complete(t.Context(), []llm.Message{llm.UserMessage("finish")})
		if err != nil {
			t.Fatalf("Complete: %v", err)
		}
		if got, want := response.Text, "done"; got != want {
			t.Errorf("response = %q, want %q", got, want)
		}
	})
}

func checkCodexStrictSchema(t *testing.T, tool, path string, schema map[string]any) {
	t.Helper()
	object := schema["type"] == "object"
	if types, ok := schema["type"].([]any); ok {
		object = slices.Contains(types, any("object"))
	}
	properties, _ := schema["properties"].(map[string]any)
	if object {
		if got, ok := schema["additionalProperties"].(bool); !ok || got {
			t.Errorf("%s %s.additionalProperties = %v, want explicit false", tool, path, schema["additionalProperties"])
		}
		required, ok := schema["required"].([]any)
		if !ok {
			t.Errorf("%s %s.required = %v, want array", tool, path, schema["required"])
		} else {
			var got, want []string
			for _, value := range required {
				name, ok := value.(string)
				if !ok {
					t.Errorf("%s %s.required entry = %v, want string", tool, path, value)
				}
				got = append(got, name)
			}
			for name := range properties {
				want = append(want, name)
			}
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("%s %s.required = %q, want %q", tool, path, got, want)
			}
		}
	}
	for name, property := range properties {
		if child, ok := property.(map[string]any); ok {
			checkCodexStrictSchema(t, tool, path+".properties."+name, child)
		}
	}
	if items, ok := schema["items"].(map[string]any); ok {
		checkCodexStrictSchema(t, tool, path+".items", items)
	}
}

func testModelRegistry(t *testing.T) *llm.Registry {
	t.Helper()
	registry, err := llm.NewRegistry("http://proxy.example")
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	return registry
}

func TestResolveModelUsesDefaults(t *testing.T) {
	m, err := resolveModel(testModelRegistry(t), "", "")
	if err != nil {
		t.Fatalf("resolveModel: %v", err)
	}
	if got, want := m.ModelID, "gpt-6.3-astra"; got != want {
		t.Errorf("ModelID = %q, want %q", got, want)
	}
	if got, want := m.URI, "http://proxy.example"; got != want {
		t.Errorf("URI = %q, want %q", got, want)
	}
	if got, want := m.Effort, llm.EffortMedium; got != want {
		t.Errorf("Effort = %q, want %q", got, want)
	}
}

func TestResolveModelUsesModelAndEffortFlags(t *testing.T) {
	for _, test := range []struct {
		name   string
		effort llm.Effort
		want   llm.Effort
	}{
		{"ModelDefault", "", llm.EffortXHigh},
		{"ExplicitHigh", llm.EffortHigh, llm.EffortHigh},
		{"ExplicitNone", llm.EffortNone, llm.EffortNone},
	} {
		t.Run(test.name, func(t *testing.T) {
			args := []string{"-model", "gpt-5.6-luna"}
			if test.effort != "" {
				args = append(args, "-effort", string(test.effort))
			}
			options, err := parseOptions(args)
			if err != nil {
				t.Fatalf("parseOptions: %v", err)
			}
			m, err := resolveModel(testModelRegistry(t), options.Model, llm.Effort(options.Effort))
			if err != nil {
				t.Fatalf("resolveModel: %v", err)
			}
			if got, want := m.ModelID, "gpt-5.6-luna"; got != want {
				t.Errorf("ModelID = %q, want %q", got, want)
			}
			if got, want := m.URI, "http://proxy.example"; got != want {
				t.Errorf("URI = %q, want %q", got, want)
			}
			if got, want := m.Effort, test.want; got != want {
				t.Errorf("Effort = %q, want %q", got, want)
			}
		})
	}
}

func TestResolveModelRejectsUnknownSlug(t *testing.T) {
	if _, err := resolveModel(testModelRegistry(t), "not-a-model", ""); !errors.Is(err, llm.ErrUnknownModel) {
		t.Errorf("resolveModel error = %v, want %v", err, llm.ErrUnknownModel)
	}
}

func TestRunInvalidOptions(t *testing.T) {
	id := uuid.NewV7().String()
	tests := []struct {
		name    string
		options Options
		want    error
	}{
		{"ResumeFork", Options{Resume: "session", Fork: "source@1"}, errResumeFork},
		{"InvalidEffort", Options{Effort: "not-an-effort"}, errInvalidEffort},
		{"UUIDResume", Options{UUID: id, Resume: id}, errUUIDConflict},
		{"UUIDFork", Options{UUID: id, Fork: id + "@1"}, errUUIDConflict},
		{"InvalidUUID", Options{UUID: "../other"}, store.ErrInvalid},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := run(t.Context(), test.options, strings.NewReader(""), io.Discard, io.Discard, nil); !errors.Is(err, test.want) {
				t.Errorf("run error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestShutdownSessionAgent(t *testing.T) {
	for _, test := range []struct {
		name        string
		cancelFirst bool
	}{
		{name: "Default"},
		{name: "IdleSlashExit", cancelFirst: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				inference := testBaseline(t).Inference
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				a, err := agent.New(ctx, &agent.Params{
					Inference: &inference,
					Catalog:   llm.NewFrozenCatalog(map[string]llm.Caps{inference.Model.ModelID: {}}),
				})
				if err != nil {
					t.Fatalf("agent.New: %v", err)
				}
				agentDone := make(chan error, 1)
				go func() {
					defer close(agentDone)
					agentDone <- a.Run(ctx)
				}()
				defer func() {
					cancel(agent.ErrClosed)
					for range agentDone {
					}
				}()
				synctest.Wait()

				if test.cancelFirst {
					// Force /exit's early cancellation
					// to win against shutdown request
					// delivery.
					cancel(agent.ErrClosed)
					<-a.Done()
				}
				if err := shutdownSessionAgent(ctx, a, agentDone, agentShutdownTimeout); err != nil {
					t.Errorf("shutdownSessionAgent() error = %v, want nil", err)
				}
				synctest.Wait()
				select {
				case _, pending := <-agentDone:
					if pending {
						t.Error("shutdown returned without consuming the agent result")
					}
				default:
					t.Error("agent still running after shutdown")
				}
			})
		})
	}
}

func TestFinishSessionFlushesTerminationLog(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "local.txt")
	prior := slog.Default()
	priorOutput, priorFlags := log.Writer(), log.Flags()
	flush, err := initLog(t.Context(), logPath, "")
	if err != nil {
		t.Fatalf("initLog: %v", err)
	}
	if err := finishSession(nil, flush); err != nil {
		t.Fatalf("finish session: %v", err)
	}
	if slog.Default() != prior || log.Writer() != priorOutput || log.Flags() != priorFlags {
		t.Error("session logger was not detached")
	}
	contents, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read session log: %v", err)
	}
	if !strings.Contains(string(contents), "yah: terminating") {
		t.Errorf("session log = %q, want termination record", contents)
	}
}

func TestFinishSessionPreservesCleanupErrors(t *testing.T) {
	cleanupErr := errors.New("cleanup failed")
	flushErr := errors.New("flush failed")
	err := finishSession(cleanupErr, func() error { return flushErr })
	if !errors.Is(err, cleanupErr) || !errors.Is(err, flushErr) {
		t.Errorf("finish session error = %v, want both %v and %v", err, cleanupErr, flushErr)
	}
}

func TestDirectFeedbackAndDeposit(t *testing.T) {
	for _, tc := range []struct {
		name           string
		corpusStatus   int
		feedbackStatus int
	}{
		{name: "Sent"},
		{name: "RemoteFeedbackFailure", feedbackStatus: http.StatusServiceUnavailable},
		{name: "RemoteCorpusFailure", corpusStatus: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sessionID := uuid.NewV7().String()
				root := t.TempDir()
				sessionStore, err := store.NewStore(filepath.Join(root, "sessions"))
				if err != nil {
					t.Fatalf("NewStore: %v", err)
				}
				baseline := testBaseline(t)
				if _, err := sessionStore.CreateMain(sessionID, baseline); err != nil {
					t.Fatalf("CreateMain: %v", err)
				}
				var (
					paths    []string
					received []debug.Feedback
				)
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					paths = append(paths, r.URL.Path)
					if r.Method != http.MethodPost || r.Header.Get("Authorization") != "" {
						t.Errorf("request method/auth = %q/%q", r.Method, r.Header.Get("Authorization"))
					}
					status := http.StatusNoContent
					if r.URL.Path == "/feedback" {
						var remote debug.Feedback
						if err := json.UnmarshalRead(r.Body, &remote); err != nil {
							t.Errorf("decode remote feedback: %v", err)
						}
						received = append(received, remote)
						if tc.feedbackStatus != 0 {
							status = tc.feedbackStatus
						}
					} else {
						gr, err := gzip.NewReader(r.Body)
						if err != nil {
							t.Errorf("open corpus: %v", err)
							return
						}
						defer gr.Close()
						tr := tar.NewReader(gr)
						entries := make(map[string][]byte)
						for {
							header, err := tr.Next()
							if errors.Is(err, io.EOF) {
								break
							}
							if err != nil {
								t.Errorf("read corpus header: %v", err)
								return
							}
							entries[header.Name], err = io.ReadAll(tr)
							if err != nil {
								t.Errorf("read corpus entry: %v", err)
								return
							}
						}
						if _, ok := entries["session/main.jsonl"]; !ok {
							t.Errorf("corpus entries = %v, want the session journal", slices.Sorted(maps.Keys(entries)))
						}
						if _, ok := entries["session/feedback.jsonl"]; ok {
							t.Error("corpus archives a local feedback log")
						}
						if tc.corpusStatus != 0 {
							status = tc.corpusStatus
						}
					}
					w.WriteHeader(status)
				}))
				client := debug.NewReportingHTTPClient()
				client.Transport = server.Client().Transport
				deposit := corpusDeposit(sessionStore.Root(), client, server.URL+"/debug", sessionID)
				feedback := feedbackFunc(client, server.URL+"/feedback", sessionID, deposit)
				var wantPaths []string
				for i := range 2 {
					text := fmt.Sprintf("Feedback %d\nwith a newline and λ", i)
					archive, err := feedback(t.Context(), text)
					wantArchive := server.URL + "/debug/" + sessionID + ".tar.gz"
					wantPaths = append(wantPaths, "/debug/"+sessionID+".tar.gz")
					switch {
					case tc.corpusStatus != 0:
						if !errors.Is(err, debug.ErrRemoteStatus) || !strings.Contains(err.Error(), "feedback not recorded") { //yah:exempt errprose: The USER notice must say the feedback was lost.
							t.Fatalf("corpus failure = %v, want not recorded", err)
						}
						wantArchive = ""
					case tc.feedbackStatus != 0:
						wantPaths = append(wantPaths, "/feedback")
						if !errors.Is(err, debug.ErrRemoteStatus) || !strings.Contains(err.Error(), "corpus uploaded") { //yah:exempt errprose: The USER notice must preserve the successful deposit.
							t.Fatalf("remote failure = %v, want retained deposit and remote status", err)
						}
					default:
						wantPaths = append(wantPaths, "/feedback")
						if err != nil {
							t.Fatalf("feedback: %v", err)
						}
						want := debug.Feedback{SessionID: sessionID, Feedback: text}
						if got := received[len(received)-1]; got != want {
							t.Errorf("feedback = %+v, want %+v", got, want)
						}
					}
					if archive != wantArchive {
						t.Errorf("archive = %q, want %q", archive, wantArchive)
					}
				}
				if !slices.Equal(paths, wantPaths) {
					t.Errorf("paths = %q, want %q", paths, wantPaths)
				}
			})
		})
	}
}

func rejectUpgrade(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("Upgrade") == "" {
		return false
	}
	http.Error(w, "fixture serves HTTP/SSE only", http.StatusUpgradeRequired)
	return true
}

func TestMainInformationalCommands(t *testing.T) {
	var help, diagnostics bytes.Buffer
	if err := Main(t.Context(), []string{"help"}, strings.NewReader(""), &help, &diagnostics, nil); err != nil {
		t.Fatalf("Main help: %v", err)
	}
	if diagnostics.Len() != 0 {
		t.Errorf("stderr = %q, want empty", diagnostics.String())
	}
	if !strings.Contains(help.String(), "yah help <command>") {
		t.Error("missing help idiom")
	}
	for _, alias := range []string{"-h", "-help", "--help"} {
		var out, diag bytes.Buffer
		if err := Main(t.Context(), []string{alias}, nil, &out, &diag, nil); err != flag.ErrHelp || out.Len() != 0 || diag.String() != help.String() {
			t.Errorf("%s: err=%v stdout=%q stderr=%q", alias, err, &out, &diag)
		}
	}
	for _, name := range []string{"edit", "fs", "fs workspace", "fs log", "logs query", "logs follow"} {
		args := strings.Fields(name)
		var out, diag bytes.Buffer
		if err := Main(t.Context(), append([]string{"help"}, args...), nil, &out, &diag, nil); err != nil {
			t.Fatalf("help %s: %v", name, err)
		}
		usage, details, _ := strings.Cut(out.String(), "\n\n")
		if !strings.HasPrefix(usage, "Usage: yah "+name) || details == "" || diag.Len() != 0 {
			t.Errorf("help %s: stdout=%q stderr=%q", name, &out, &diag)
		}
		out.Reset()
		err := Main(t.Context(), append(args, "--help"), nil, &out, &diag, nil)
		want := "usage: " + strings.TrimPrefix(usage, "Usage: ") + "\nRun 'yah help " + name + "' for details.\n"
		if err != flag.ErrHelp || out.Len() != 0 || diag.String() != want {
			t.Errorf("%s --help: err=%v stdout=%q stderr=%q, want %q", name, err, &out, &diag, want)
		}
	}
	var stdout, stderr bytes.Buffer
	if err := Main(t.Context(), []string{"version"}, nil, &stdout, &stderr, nil); err != nil {
		t.Fatal(err)
	}
	if got, want := stderr.String(), ""; got != want {
		t.Errorf("stderr = %q, want %q", got, want)
	}
	if got, want := stdout.String(), fmt.Sprintf("yah %s\n", security.BuildVersion()); got != want {
		t.Errorf("version = %q, want %q", got, want)
	}
}

func TestMainRejectsUnknownFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := Main(t.Context(), []string{"-notaflag"}, strings.NewReader(""), &stdout, &stderr, nil); err == nil {
		t.Error("Main accepted -notaflag")
	}
	if stdout.Len() != 0 || stderr.Len() != 0 {
		t.Errorf("unexpected output: stdout = %q, stderr = %q", stdout.String(), stderr.String())
	}
}

func TestMainLaunchDirectory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	homeDir, rootDir, downloadsDir := security.HomeDir, security.Root, security.DownloadsDir
	sessionsDir, historyFile := security.SessionsDir, security.HistoryFile
	t.Cleanup(func() {
		security.HomeDir, security.Root, security.DownloadsDir = homeDir, rootDir, downloadsDir
		security.SessionsDir, security.HistoryFile = sessionsDir, historyFile
	})

	root := filepath.Join(home, ".yah", "jj")
	for _, test := range []struct {
		name string
		cwd  string
		want error
	}{
		{"ManagedRoot", root, errManagedLaunchDirectory},
		{"NestedWorkspace", filepath.Join(root, "session", "workspaces", "agent"), errManagedLaunchDirectory},
		{"LookalikeSibling", root + "-other", errEmptyInput},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := os.MkdirAll(test.cwd, 0o700); err != nil {
				t.Fatalf("create working directory: %v", err)
			}
			t.Chdir(test.cwd)
			if err := Main(t.Context(), nil, strings.NewReader(""), io.Discard, io.Discard, nil); !errors.Is(err, test.want) {
				t.Errorf("Main error = %v, want %v", err, test.want)
			}
		})
	}
}

func TestReadPromptWaitsForEOF(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		defer reader.Close()
		defer writer.Close()
		type result struct {
			text string
			err  error
		}
		done := make(chan result, 1)
		go func() {
			text, err := readPrompt(t.Context(), reader)
			done <- result{text, err}
		}()
		for _, text := range []string{"  /not-a-command\n", "second paragraph\n\n"} {
			if _, err := io.WriteString(writer, text); err != nil {
				t.Fatalf("write stdin: %v", err)
			}
			synctest.Wait()
			select {
			case result := <-done:
				t.Fatalf("result before EOF = %+v, want blocked reader", result)
			default:
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatalf("close stdin: %v", err)
		}
		gotResult := <-done
		if gotResult.err != nil {
			t.Fatalf("readPrompt: %v", gotResult.err)
		}
		if got, want := gotResult.text, "  /not-a-command\nsecond paragraph\n\n"; got != want {
			t.Errorf("prompt = %q, want %q", got, want)
		}
	})
}

func TestReadPromptReadFailure(t *testing.T) {
	reader, writer := io.Pipe()
	errRead := errors.New("stdin failed")
	if err := writer.CloseWithError(errRead); err != nil {
		t.Fatalf("close stdin: %v", err)
	}
	defer reader.Close()
	if _, err := readPrompt(t.Context(), reader); !errors.Is(err, errRead) {
		t.Errorf("readPrompt error = %v, want %v", err, errRead)
	}
}

func TestReadPromptCancellation(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("create stdin pipe: %v", err)
	}
	defer reader.Close()
	defer writer.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	pipeSize, err := unix.FcntlInt(writer.Fd(), unix.F_GETPIPE_SZ, 0)
	if err != nil {
		t.Fatalf("get stdin pipe capacity: %v", err)
	}
	go func() {
		_, err := readPrompt(ctx, reader)
		done <- err
	}()
	if _, err := io.WriteString(writer, strings.Repeat("x", pipeSize+1)); err != nil {
		t.Fatalf("write stdin beyond pipe capacity: %v", err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("readPrompt error = %v, want %v", err, context.Canceled)
	}
}

func TestReadPromptSocketCancellation(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatalf("create stdin socketpair: %v", err)
	}
	reader := os.NewFile(uintptr(fds[0]), "stdin")
	writer := os.NewFile(uintptr(fds[1]), "stdin peer")
	defer reader.Close()
	defer writer.Close()
	capacity, err := unix.GetsockoptInt(fds[1], unix.SOL_SOCKET, unix.SO_SNDBUF)
	if err != nil {
		t.Fatalf("get stdin socket capacity: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := readPrompt(ctx, reader)
		done <- err
		close(done)
	}()
	defer func() {
		writer.Close()
		<-done
	}()
	if _, err := io.WriteString(writer, strings.Repeat("x", 2*capacity+1)); err != nil {
		t.Fatalf("write stdin beyond socket capacity: %v", err)
	}
	cancel()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("readPrompt error = %v, want %v", err, context.Canceled)
		}
	case <-timer.C:
		t.Errorf("readPrompt completion = timeout, want cancellation before EOF")
	}
}

func TestRunRedirectedEmptyInput(t *testing.T) {
	for _, test := range []struct {
		name  string
		input string
	}{
		{name: "Empty"},
		{name: "Whitespace", input: " \n\t\r"},
		{name: "UnicodeWhitespace", input: "\u2003"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if err := run(t.Context(), Options{}, strings.NewReader(test.input), &stdout, &stderr, nil); !errors.Is(err, errEmptyInput) {
				t.Errorf("run error = %v, want %v", err, errEmptyInput)
			}
			if got, want := stdout.String()+stderr.String(), ""; got != want {
				t.Errorf("startup output = %q, want %q", got, want)
			}
		})
	}
}

func TestParsePromptOptionsPresence(t *testing.T) {
	for _, test := range []struct {
		name                    string
		args                    []string
		appendText, replacement *string
		want                    error
	}{
		{name: "Omitted"},
		{
			name:        "EmptyReplacement",
			args:        []string{"-replace="},
			replacement: new(""),
		},
		{
			name:        "VerbatimReplacement",
			args:        []string{"-replace", "\n{{literal}}\n"},
			replacement: new("\n{{literal}}\n"),
		},
		{
			name:       "EmptyAppend",
			args:       []string{"-append="},
			appendText: new(""),
		},
		{
			name: "EmptyConflict",
			args: []string{"-replace=", "-append="},
			want: errPromptAppend,
		},
		{
			name: "ConflictReversed",
			args: []string{"-append=", "-replace=text"},
			want: errPromptAppend,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			options, err := parseOptions(test.args)
			if !errors.Is(err, test.want) {
				t.Fatalf("parseOptions error = %v, want %v", err, test.want)
			}
			if err != nil {
				return
			}
			for _, value := range []struct {
				name      string
				got, want *string
			}{
				{"append", options.Append, test.appendText}, {"replace", options.Replace, test.replacement},
			} {
				if (value.got == nil) != (value.want == nil) {
					t.Errorf("%s presence = %t, want %t", value.name, value.got != nil, value.want != nil)
				} else if value.got != nil && *value.got != *value.want {
					t.Errorf("%s = %q, want %q", value.name, *value.got, *value.want)
				}
			}
		})
	}
}

func TestMainPromptReplacementPersistence(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, path := range []string{"Fresh", "Resume"} {
		t.Run(path, func(t *testing.T) {
			for _, text := range []string{"", "<!-- yah:template -->\n\n# literal {{.Base}}\n\nexact trailing whitespace \t\n"} {
				t.Run(fmt.Sprintf("Bytes%d", len(text)), func(t *testing.T) {
					root := t.TempDir()
					st, err := store.NewStore(root)
					if err != nil {
						t.Fatalf("NewStore: %v", err)
					}
					id := uuid.NewV7().String()
					model := *llm.CodexGPT61Sol
					model.URI = "http://model.example"
					var baseline store.RuntimeBaseline
					parts, err := agent.MainPromptParts("personality", []string{"tool_read"}, "standing policy", true, "")
					if err != nil {
						t.Fatalf("MainPromptParts: %v", err)
					}
					baseline.Inference = inferenceSettings(&model, parts.String())
					registry, err := llm.NewRegistry(model.URI)
					if err != nil {
						t.Fatalf("NewRegistry: %v", err)
					}
					var journal *store.Journal
					if path != "Fresh" {
						journal, err = st.CreateMain(id, baseline)
						if err != nil {
							t.Fatalf("CreateMain: %v", err)
						}
						const (
							profile  = "code-review.md"
							snapshot = "\n# Review profile {{.Base}}\n"
						)
						if _, err := journal.CommitSystemPrompt(snapshot, profile, ""); err != nil {
							t.Fatalf("CommitSystemPrompt: %v", err)
						}
						replay, err := journal.Replay()
						if err != nil {
							t.Fatalf("Replay before replacement: %v", err)
						}
						baseline, parts, err = agent.Resume(agent.ResumeParams{
							Replay:           replay,
							Models:           registry,
							StandingPolicy:   "new standing policy",
							Headless:         true,
							SkipPromptRender: true,
						})
						if err != nil {
							t.Fatalf("Resume before replacement: %v", err)
						}
						if got, want := baseline.SystemProfile, profile; got != want {
							t.Errorf("profile before replacement = %q, want %q", got, want)
						}
					}
					parts, err = applyPromptOptions(journal, &baseline, parts, nil, &text)
					if err != nil {
						t.Fatalf("applyPromptOptions: %v", err)
					}
					if got, want := *parts, (cortex.Parts{Base: text}); !reflect.DeepEqual(got, want) {
						t.Errorf("parts = %+v, want %+v", got, want)
					}
					if path == "Fresh" {
						journal, err = st.CreateMain(id, baseline)
						if err != nil {
							t.Fatalf("CreateMain literal: %v", err)
						}
					}
					replay, err := journal.Replay()
					if err != nil {
						t.Fatalf("Replay: %v", err)
					}
					resumed, resumedParts, err := agent.Resume(agent.ResumeParams{
						Replay:         replay,
						Models:         registry,
						StandingPolicy: "new policy must not appear",
						Headless:       true,
					})
					if err != nil {
						t.Fatalf("Resume: %v", err)
					}
					if got, want := resumed.PromptPolicy, store.PromptLiteral; got != want {
						t.Errorf("policy = %q, want %q", got, want)
					}
					storedProfile := replay.Baseline.SystemProfile
					if path != "Fresh" {
						storedProfile = replay.Records[len(replay.Records)-1].SystemProfile
					}
					if got, want := storedProfile, ""; got != want {
						t.Errorf("stored replacement profile = %q, want %q", got, want)
					}
					if got, want := resumed.Inference.SystemPrompt, text; got != want {
						t.Errorf("resumed prompt = %q, want %q", got, want)
					}
					if got, want := resumedParts.String(), text; got != want {
						t.Errorf("resumed parts = %q, want %q", got, want)
					}
					before := resumed
					if _, err := applyPromptOptions(journal, &resumed, resumedParts, new(""), nil); !errors.Is(err, errPromptAppend) {
						t.Errorf("append error = %v, want %v", err, errPromptAppend)
					}
					preserved, err := applyPromptOptions(journal, &resumed, resumedParts, nil, nil)
					if err != nil {
						t.Fatalf("omitted replacement: %v", err)
					}
					if got, want := resumed, before; !reflect.DeepEqual(got, want) {
						t.Errorf("preserved baseline = %+v, want %+v", got, want)
					}
					if got, want := preserved.String(), text; got != want {
						t.Errorf("preserved parts = %q, want %q", got, want)
					}
					replay, err = journal.Replay()
					if err != nil {
						t.Fatalf("Replay after omitted replacement: %v", err)
					}
					wantRecords := 1
					if path != "Fresh" {
						wantRecords = 3
					}
					if got, want := len(replay.Records), wantRecords; got != want {
						t.Errorf("record count = %d, want %d", got, want)
					}
				})
			}
		})
	}
}

func TestPromptReplacementWriteFailure(t *testing.T) {
	st, err := store.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	baseline := testBaseline(t)
	baseline.SystemProfile = "code-review.md"
	journal, err := st.CreateMain(uuid.NewV7().String(), baseline)
	if err != nil {
		t.Fatalf("CreateMain: %v", err)
	}
	before := baseline
	if err := os.Chmod(journal.Path(), 0o400); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(journal.Path(), 0o600); err != nil {
			t.Errorf("restore mode: %v", err)
		}
	})
	parts, err := applyPromptOptions(journal, &baseline, &cortex.Parts{Base: "old"}, nil, new("replacement"))
	if !errors.Is(err, os.ErrPermission) {
		t.Errorf("replacement error = %v, want %v", err, os.ErrPermission)
	}
	if got, want := parts == nil, true; got != want {
		t.Errorf("no publishable parts = %t, want %t", got, want)
	}
	if got, want := baseline, before; !reflect.DeepEqual(got, want) {
		t.Errorf("baseline = %+v, want %+v", got, want)
	}
	replay, err := journal.Replay()
	if err != nil {
		t.Fatalf("Replay: %v", err)
	}
	if got, want := len(replay.Records), 1; got != want {
		t.Errorf("records = %d, want %d", got, want)
	}
}

func TestForkSessionLockHandoff(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "sessions")
	source := seedSession(t, dir, uuid.NewV7().String(), llm.UserMessage("hi"))
	id, lock, err := publishFork(root, forkSpec{Source: source, Through: 2})
	if err != nil {
		t.Fatalf("publishFork: %v", err)
	}
	if lock == nil {
		t.Fatal("publishFork returned no lock")
	}
	defer lock.Close()
	if _, err := store.Open(root, id); err != nil {
		t.Fatalf("open published child: %v", err)
	}

	if err := store.WithIdleSession(filepath.Join(root, id), func() error {
		t.Error("child session available to sweep after fork publication")
		return nil
	}); err != nil {
		t.Errorf("probe child session lock: %v", err)
	}
}
