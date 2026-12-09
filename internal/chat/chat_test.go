package chat

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"golang.org/x/net/websocket"
	markup "patel.codes/render"
	"patel.codes/llm/internal/hermes"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
	"patel.codes/llm/internal/tui"
)

const testUUID = "11111111-1111-4111-8111-111111111111"

type stubSubmitter struct {
	result  tui.SubmitKind
	mu      sync.Mutex
	texts   []string
	working atomic.Bool
}

func (s *stubSubmitter) Submit(_ context.Context, text string) tui.SubmitKind {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.texts = append(s.texts, text)
	return s.result
}

func (*stubSubmitter) Cancel() {}

func (*stubSubmitter) Pick(int) {}

func (*stubSubmitter) Dismiss() {}

func (*stubSubmitter) CancelWork() {}

func (*stubSubmitter) Live() tui.Live { return tui.Live{} }

func (s *stubSubmitter) Working() bool { return s.working.Load() }

func (s *stubSubmitter) submitted() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.texts...)
}

type blockedSubmitter struct {
	entered  chan struct{}
	canceled chan struct{}
	release  chan struct{}
	admitted atomic.Bool
}

func (s *blockedSubmitter) Submit(ctx context.Context, _ string) tui.SubmitKind {
	close(s.entered)
	select {
	case <-ctx.Done():
		close(s.canceled)
		return tui.SubmitCanceled
	case <-s.release:
		s.admitted.Store(true)
		return tui.SubmitAccepted
	}
}

func (*blockedSubmitter) Cancel() {}

func (*blockedSubmitter) Pick(int) {}

func (*blockedSubmitter) Dismiss() {}

func (*blockedSubmitter) CancelWork() {}

func (*blockedSubmitter) Live() tui.Live { return tui.Live{} }

func (*blockedSubmitter) Working() bool { return false }

func TestShellIsStateIndependent(t *testing.T) {
	journal := testJournal(t)
	appendMessage(t, journal, llm.UserMessage("private transcript"), "")
	submitter := &stubSubmitter{}
	submitter.working.Store(true)
	response := serve(t, NewHandler(submitter, journal, nil), http.MethodGet, chatPath())
	if got, want := response.Code, http.StatusOK; got != want {
		t.Fatalf("status = %d, want %d", got, want)
	}
	if got, want := response.Header().Get("Content-Security-Policy"), "img-src 'none'"; got != want {
		t.Errorf("Content-Security-Policy = %q, want %q", got, want)
	}
	body := response.Body.String()
	if got := strings.Count(body, string(markup.Stylesheet())); got != 1 {
		t.Errorf("shared stylesheet count = %d, want 1", got)
	}
	for _, selector := range []string{":root {", ".markdown {"} {
		if got := strings.Count(body, selector); got != 1 {
			t.Errorf("%q count = %d, want 1", selector, got)
		}
	}
	if got, want := strings.Contains(body, `id="transcript" data-after="0"`), true; got != want {
		t.Errorf("shell starts at cursor zero = %t, want %t", got, want)
	}
	if got, want := strings.Contains(body, "private transcript"), false; got != want {
		t.Errorf("shell contains transcript state = %t, want %t", got, want)
	}
}

func TestAgentActivityPreview(t *testing.T) {
	view := liveView{Live: tui.Live{Rows: []tui.Row{
		{Label: "main"},
		{Key: "child-id", Label: "worker"},
		{Key: "task:123", Task: true, Label: "worker", Preview: "running\n<script>"},
	}}}
	body, err := render("agents", view)
	if err != nil {
		t.Fatal(err)
	}
	s := string(body)
	for _, want := range []string{
		`aria-describedby="activity-child-id"`,
		`id="activity-child-id">`,
		`<legend><span class="agent-glyph">○</span> worker</legend>`,
		`class="agent-activity">No activity yet.`,
		`aria-describedby="activity-task:123"`,
		`id="activity-task:123">`,
		`<legend><span class="agent-glyph">◇</span> worker</legend>`,
		`class="agent-activity">running` + "\n" + `&lt;script&gt;`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("agents fragment lacks %q: %s", want, s)
		}
	}
	if got := strings.Count(s, `tabindex="0"`); got != 2 {
		t.Errorf("focusable rows = %d, want 2", got)
	}
}

func TestBTWLiveFragments(t *testing.T) {
	view := liveView{Live: tui.Live{BTWPending: true}}
	body, err := render("live", view)
	if err != nil || !strings.Contains(string(body), "btw-spinner") {
		t.Fatalf("pending indicator: %q, %v", body, err)
	}
	view.Live = tui.Live{Overlay: "btw", Text: "answer <example>"}
	body, err = render("overlay", view)
	if err != nil || !strings.Contains(string(body), "<dialog") || !strings.Contains(string(body), "answer &lt;example&gt;") {
		t.Fatalf("answer dialog: %q, %v", body, err)
	}
}

func TestDecodeClientMessageRejectsAmbiguousJSON(t *testing.T) {
	for name, body := range map[string]string{
		"Duplicate": `{"type":"submit","text":"first","text":"second"}`,
		"Unknown":   `{"type":"submit","text":"first","unknown":true}`,
		"Trailing":  `{"type":"submit","text":"first"} {}`,
	} {
		t.Run(name, func(t *testing.T) {
			var message clientMessage
			if err := decodeClientMessage(body, &message); err == nil {
				t.Errorf("decodeClientMessage(%q) accepted invalid frame", body)
			}
		})
	}
}

func TestSocketSubmitUpdateAndReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		journal := testJournal(t)
		appendMessage(t, journal, llm.UserMessage("first"), "")
		submitter := &stubSubmitter{result: tui.SubmitAccepted}
		srv := httptest.NewTestServer(t, NewHandler(submitter, journal, nil))

		ws := dialSocket(t, srv, "?after=0", "http://example.com")
		defer ws.Close()
		if got, want := receiveMessage(t, ws), (serverMessage{Type: "working"}); got != want {
			t.Errorf("status message = %+v, want %+v", got, want)
		}
		first := receiveMessage(t, ws)
		if got, want := first.Type, "record"; got != want {
			t.Fatalf("message type = %q, want %q", got, want)
		}
		if got, want := first.Cursor, uint64(2); got != want {
			t.Errorf("cursor = %d, want %d", got, want)
		}
		if got, want := strings.Contains(first.HTML, "first"), true; got != want {
			t.Errorf("record contains first = %t, want %t", got, want)
		}

		submitter.working.Store(true)
		if got, want := receiveMessage(t, ws), (serverMessage{Type: "working", Working: true}); got != want {
			t.Errorf("idle tick status = %+v, want %+v", got, want)
		}

		if err := hermes.Frame.Send(ws, clientMessage{Text: " hello "}); err != nil {
			t.Fatalf("send submission: %v", err)
		}
		if got, want := receiveMessage(t, ws), (serverMessage{Type: "submit", Result: "accepted"}); got != want {
			t.Errorf("submission message = %+v, want %+v", got, want)
		}
		if got, want := submitter.submitted(), []string{" hello "}; !slices.Equal(got, want) {
			t.Errorf("submitted texts = %q, want %q", got, want)
		}

		appendMessage(t, journal, llm.Message{Role: llm.RoleAssistant, Text: "second"}, "")
		second := receiveMessage(t, ws)
		if got, want := second.Cursor, uint64(3); got != want {
			t.Errorf("incremental cursor = %d, want %d", got, want)
		}
		if got, want := strings.Contains(second.HTML, "second"), true; got != want {
			t.Errorf("incremental record contains second = %t, want %t", got, want)
		}
		if err := ws.Close(); err != nil {
			t.Errorf("close first socket: %v", err)
		}

		reconnected := dialSocket(t, srv, "?after=2", "http://example.com")
		defer reconnected.Close()
		if got, want := receiveMessage(t, reconnected).Type, "working"; got != want {
			t.Fatalf("reconnect first message = %q, want %q", got, want)
		}
		replay := receiveMessage(t, reconnected)
		if got, want := replay.Cursor, uint64(3); got != want {
			t.Errorf("replay cursor = %d, want %d", got, want)
		}
		if got, want := strings.Contains(replay.HTML, "second"), true; got != want {
			t.Errorf("replay contains second = %t, want %t", got, want)
		}
		if got, want := strings.Contains(replay.HTML, "first"), false; got != want {
			t.Errorf("replay contains first = %t, want %t", got, want)
		}
	})
}

func TestSocketBackpressureCancelsBlockedSubmit(t *testing.T) {
	submitter := &blockedSubmitter{
		entered:  make(chan struct{}),
		canceled: make(chan struct{}),
		release:  make(chan struct{}),
	}
	defer close(submitter.release)
	srv := httptest.NewTestServer(t, NewHandler(submitter, testJournal(t), nil))
	ws := dialSocket(t, srv, "", "http://example.com")
	defer ws.Close()
	receiveMessage(t, ws)
	if err := hermes.Frame.Send(ws, clientMessage{Text: "obsolete"}); err != nil {
		t.Fatalf("send submission: %v", err)
	}
	<-submitter.entered
	for _, text := range []string{"queued", "overflow"} {
		if err := hermes.Frame.Send(ws, clientMessage{Text: text}); err != nil {
			t.Fatalf("send %q submission: %v", text, err)
		}
	}
	<-submitter.canceled
	if got, want := submitter.admitted.Load(), false; got != want {
		t.Errorf("stale text admitted = %t, want %t", got, want)
	}
}

func TestSocketResetsCursorAheadOfJournal(t *testing.T) {
	journal := testJournal(t)
	appendMessage(t, journal, llm.UserMessage("replacement"), "")
	srv := httptest.NewTestServer(t, NewHandler(&stubSubmitter{}, journal, nil))
	ws := dialSocket(t, srv, "?after=99", "http://example.com")
	defer ws.Close()
	receiveMessage(t, ws)
	if got, want := receiveMessage(t, ws).Type, "reset"; got != want {
		t.Fatalf("message type = %q, want %q", got, want)
	}
	replay := receiveMessage(t, ws)
	if got, want := replay.Cursor, uint64(2); got != want {
		t.Errorf("replay cursor = %d, want %d", got, want)
	}
	if got, want := strings.Contains(replay.HTML, "replacement"), true; got != want {
		t.Errorf("replay contains replacement = %t, want %t", got, want)
	}
}

func TestSocketSubmissionResults(t *testing.T) {
	for _, test := range []struct {
		name string
		kind tui.SubmitKind
		want serverMessage
	}{
		{
			name: "Queued",
			kind: tui.SubmitQueued,
			want: serverMessage{Type: "submit", Result: "queued"},
		},
		{
			name: "Invalid",
			kind: tui.SubmitInvalid,
			want: serverMessage{Type: "submit", Error: "invalid"},
		},
		{
			name: "Command",
			kind: tui.SubmitCommand,
			want: serverMessage{Type: "submit", Result: "command"},
		},
		{
			name: "Busy",
			kind: tui.SubmitModalBusy,
			want: serverMessage{Type: "submit", Error: "busy"},
		},
		{
			name: "Quota",
			kind: tui.SubmitQuota,
			want: serverMessage{Type: "submit", Error: "quota"},
		},
		{
			name: "Unavailable",
			kind: tui.SubmitUnavailable,
			want: serverMessage{Type: "submit", Error: "unavailable"},
		},
		{
			name: "Canceled",
			kind: tui.SubmitCanceled,
			want: serverMessage{Type: "submit", Error: "canceled"},
		},
		{
			name: "Unknown",
			kind: tui.SubmitKind(255),
			want: serverMessage{Type: "submit", Error: "failed"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			srv := httptest.NewTestServer(t, NewHandler(&stubSubmitter{result: test.kind}, testJournal(t), nil))
			ws := dialSocket(t, srv, "", "http://example.com")
			defer ws.Close()
			receiveMessage(t, ws)
			if err := hermes.Frame.Send(ws, clientMessage{Text: "hello"}); err != nil {
				t.Fatalf("send submission: %v", err)
			}
			if got := receiveMessage(t, ws); got != test.want {
				t.Errorf("submission message = %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestSocketRejectsInvalidCursorBeforeUpgrade(t *testing.T) {
	tests := []struct {
		name   string
		cursor string
	}{
		{name: "Empty"},
		{name: "Negative", cursor: "-1"},
		{name: "NonNumeric", cursor: "one"},
		{name: "Overflow", cursor: "18446744073709551616"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			srv := httptest.NewTestServer(t, NewHandler(&stubSubmitter{}, testJournal(t), nil))
			if ws, err := openSocket(t, srv, "?after="+test.cursor, "http://example.com"); err == nil {
				if err := ws.Close(); err != nil {
					t.Errorf("close rejected socket: %v", err)
				}
				t.Errorf("dial error = nil, want invalid cursor rejection")
			}
		})
	}
}

func TestCompactionStyle(t *testing.T) {
	summary := llm.YahCompaction("curator", "summary")
	for _, tc := range []struct {
		role llm.Role
		text string
		want bool
	}{
		{llm.RoleAssistant, summary, true},
		{llm.RoleAssistant, "Example: " + summary, false},
		{llm.RoleAssistant, summary + " is an example", false},
		{llm.RoleUser, summary, false},
	} {
		view := (&handler{}).recordView(store.MessageRecord{Role: tc.role, Message: llm.Message{Text: tc.text}}, 1, nil)
		body, err := render("record", view)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(body), `class="message assistant prose compaction"`); got != tc.want {
			t.Errorf("compaction style for %s %q = %t, want %t", tc.role, tc.text, got, tc.want)
		}
	}
}

func TestRecordViewPreservesEnvelopeText(t *testing.T) {
	text := `Example: <yah type="external" source="tool_bash">quoted</yah> loose</yah>`
	roles := []struct {
		name string
		role llm.Role
	}{
		{name: "User", role: llm.RoleUser},
		{name: "Assistant", role: llm.RoleAssistant},
		{name: "System", role: llm.RoleSystem},
		{name: "Tool", role: llm.RoleTool},
	}
	for _, tc := range roles {
		t.Run(tc.name, func(t *testing.T) {
			h := &handler{}
			view := h.recordView(store.MessageRecord{
				Seq:     1,
				Role:    tc.role,
				Message: llm.Message{Role: tc.role, Text: text},
			}, 1, nil)
			if got, want := view.Text, text; got != want {
				t.Errorf("text = %q, want %q", got, want)
			}
			body, err := render("record", view)
			if err != nil {
				t.Fatalf("render record: %v", err)
			}
			if got, want := strings.Contains(html.UnescapeString(string(body)), text), true; got != want {
				t.Errorf("rendered text preserved = %t, want %t: %s", got, want, body)
			}
		})
	}
}

func TestTranscriptProjectsCompactMessages(t *testing.T) {
	journal := testJournal(t)
	appendMessage(t, journal, llm.UserMessage("first\n<script>alert(1)</script>"), "")
	assistant := llm.Message{
		Role: llm.RoleAssistant,
		Text: "answer <img src=x onerror=alert(1)>",
		ToolCalls: []llm.ToolCall{{
			ID: "call_1", Name: tools.ReadName, Input: jsontext.Value(`{"path":"<secret>"}`),
		}},
		Reasoning: []llm.ReasoningBlock{
			{
				Model:     "model",
				ID:        "reasoning_1",
				Encrypted: "ENCRYPTED_SECRET",
			},
			{Model: "model", Detail: jsontext.Value(`{"text":"DETAIL_SECRET"}`)},
		},
	}
	tool := llm.ToolMessage("call_1", "TOOL_OUTPUT_SECRET")
	if _, err := journal.CommitAssistantToolUnit(
		store.MessageInput{
			Role:      assistant.Role,
			Msg:       marshalMessage(t, assistant),
			Reasoning: "VISIBLE_REASONING_SECRET",
		},
		store.MessageInput{Role: tool.Role, Msg: marshalMessage(t, tool)},
	); err != nil {
		t.Fatalf("AppendAssistantToolUnit: %v", err)
	}
	displays := map[string]tools.Display{tools.ReadName: displayFor(tools.ReadTool())}
	body := renderTranscript(t, journal, displays)
	for _, fragment := range []string{
		`class="message user" data-seq="2" data-cursor="2"`,
		`class="message assistant prose with-tools" data-seq="3" data-cursor="4"`,
		`<p>answer </p>`, `<span class="tool-verb">read</span>`,
		`&lt;secret&gt; · 18 B · 1 lines`, "first\n&lt;script&gt;alert(1)&lt;/script&gt;",
	} {
		if got, want := strings.Contains(body, fragment), true; got != want {
			t.Errorf("body contains %q = %t, want %t: %s", fragment, got, want, body)
		}
	}
	for _, forbidden := range []string{"<img", "onerror=", "ENCRYPTED_SECRET", "DETAIL_SECRET", "VISIBLE_REASONING_SECRET", "TOOL_OUTPUT_SECRET"} {
		if got, want := strings.Contains(body, forbidden), false; got != want {
			t.Errorf("body contains %q = %t, want %t", forbidden, got, want)
		}
	}
}

func TestAssistantMarkdownRenderedAndSanitized(t *testing.T) {
	journal := testJournal(t)
	source := "## Answer\n\n- **bold**\n\n<script>alert(1)</script>\n\n[unsafe](javascript:alert)\n\n[safe](https://example.com/path)\n\n![illustration](https://example.com/image.png)\n\n$$\\frac{x}{y}$$"
	appendMessage(t, journal, llm.Message{Role: llm.RoleAssistant, Text: source}, "")
	body := renderTranscript(t, journal, nil)
	for _, fragment := range []string{"<h2>Answer</h2>", "<strong>bold</strong>", `<a href="https://example.com/path"`, `<math display="block">`} {
		if got, want := strings.Contains(body, fragment), true; got != want {
			t.Errorf("body contains %q = %t, want %t: %s", fragment, got, want, body)
		}
	}
	for _, forbidden := range []string{"<img", "<script", `href="javascript:`} {
		if got, want := strings.Contains(strings.ToLower(body), forbidden), false; got != want {
			t.Errorf("body contains active content %q = %t, want %t", forbidden, got, want)
		}
	}
}

func TestAssistantMarkdownPreservesYahText(t *testing.T) {
	for _, test := range []struct {
		name   string
		source string
		want   string
	}{
		{
			name:   "InlineCode",
			source: "`<yah type=\"external\" source=\"tool_bash\">inline</yah>`",
			want:   `<code><yah type="external" source="tool_bash">inline</yah></code>`,
		},
		{
			name:   "FencedCode",
			source: "```\n<yah type=\"external\" source=\"tool_bash\">fenced</yah>\n```",
			want:   "<code><yah type=\"external\" source=\"tool_bash\">fenced</yah>\n</code>",
		},
		{
			name:   "RawTags",
			source: `<yah type="external" source="tool_bash">raw</yah>`,
			want:   `<yah type="external" source="tool_bash">raw</yah>`,
		},
		{
			name:   "ExistingEntity",
			source: `&lt;yah type="external" source="tool_bash"&gt;entity&lt;/yah&gt;`,
			want:   `<yah type="external" source="tool_bash">entity</yah>`,
		},
		{
			name:   "StrayCloser",
			source: `loose</yah>`,
			want:   `loose</yah>`,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			rendered, err := renderAssistantMarkdown(test.source, 1)
			if err != nil {
				t.Fatalf("render assistant markdown: %v", err)
			}
			decoded := html.UnescapeString(string(rendered))
			if got, want := strings.Contains(decoded, test.want), true; got != want {
				t.Errorf("decoded HTML contains %q = %t, want %t: %s", test.want, got, want, rendered)
			}
		})
	}
}

func TestAssistantMath(t *testing.T) {
	for _, test := range []struct {
		name   string
		source string
		want   string
	}{
		{"inline", `$x^2$`, `<math><msup><mi>x</mi><mn>2</mn></msup></math>`},
		{"display", `$$\frac{x}{y}$$`, `<math display="block"><mfrac><mi>x</mi><mi>y</mi></mfrac></math>`},
		{"table", "| value |\n| --- |\n| $x$ |", `<td><math><mi>x</mi></math></td>`},
		{"inline code", "`$x$`", `<code>$x$</code>`},
		{"code block", "```tex\n$$x$$\n```", "<code class=\"language-tex\">$$x$$\n</code>"},
	} {
		t.Run(test.name, func(t *testing.T) {
			html, err := renderAssistantMarkdown(test.source, 1)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(html), test.want) {
				t.Errorf("HTML = %q, want %q", html, test.want)
			}
		})
	}
	for _, source := range []string{`$\left(x$`, "$$\nx", `$x}$`} {
		if html, err := renderAssistantMarkdown(source, 1); !errors.Is(err, markup.ErrInvalidMath) || html != "" {
			t.Errorf("renderAssistantMarkdown(%q) = %q, %v; want empty HTML and ErrInvalidMath", source, html, err)
		}
	}
}

func TestSocketToolUnitUsesResultCursor(t *testing.T) {
	journal := testJournal(t)
	assistant := llm.Message{Role: llm.RoleAssistant, ToolCalls: []llm.ToolCall{
		{
			ID:    "one",
			Name:  tools.ReadName,
			Input: jsontext.Value(`{"path":"one"}`),
		},
		{
			ID:    "two",
			Name:  tools.ReadName,
			Input: jsontext.Value(`{"path":"two"}`),
		},
	}}
	if _, err := journal.CommitAssistantToolUnit(
		store.MessageInput{Role: assistant.Role, Msg: marshalMessage(t, assistant)},
		store.MessageInput{Role: llm.RoleTool, Msg: marshalMessage(t, llm.ToolMessage("one", "1"))},
		store.MessageInput{Role: llm.RoleTool, Msg: marshalMessage(t, llm.ToolMessage("two", "2"))},
	); err != nil {
		t.Fatalf("AppendAssistantToolUnit: %v", err)
	}
	srv := httptest.NewTestServer(t, NewHandler(&stubSubmitter{}, journal, nil))
	ws := dialSocket(t, srv, "", "http://example.com")
	defer ws.Close()
	receiveMessage(t, ws)
	message := receiveMessage(t, ws)
	if got, want := message.Cursor, uint64(4); got != want {
		t.Errorf("tool unit cursor = %d, want %d", got, want)
	}
	for _, split := range []string{`data-seq="3"`, `data-seq="4"`} {
		if got, want := strings.Contains(message.HTML, split), false; got != want {
			t.Errorf("record contains split tool %q = %t, want %t", split, got, want)
		}
	}
}

func TestCancellationReplayOrderingAndCursor(t *testing.T) {
	t.Parallel()
	journal := testJournal(t)
	appendMessage(t, journal, llm.UserMessage("first request"), "")
	if err := journal.AppendDiagnostic("completion_anomaly", jsontext.Value(`{"reason":"cancelled","stream_text":"partial answer","message":{"tool_calls":[{"id":"call1","name":"read","input":"<input>"}]},"tool_results":[{"id":"call1","output":"<collected>","is_error":true}]}`)); err != nil {
		t.Fatal(err)
	}
	h := &handler{journal: journal}
	if _, cursor, err := h.recordsAfter(2); err != nil || cursor != 3 {
		t.Errorf("records after user: cursor = %d, err = %v, want 3, nil", cursor, err)
	}
	appendMessage(t, journal, llm.UserMessage("next request"), "")
	records, latest, err := h.recordsAfter(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 3 {
		t.Fatalf("record count = %d, want 3", len(records))
	}
	if got := []uint64{records[0].Seq, records[1].Seq, records[2].Seq}; !slices.Equal(got, []uint64{2, 3, 4}) {
		t.Errorf("replay order = %v, want [2 3 4]", got)
	}
	if got := records[1]; !got.System || got.Cursor != 3 || got.Interruption == nil {
		t.Errorf("cancellation record = %+v, want system evidence at cursor 3", got)
	}
	if latest != 4 {
		t.Errorf("latest = %d, want 4", latest)
	}
	records, _, err = h.recordsAfter(3)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 || records[0].Seq != 4 {
		t.Errorf("records after cancellation = %+v, want only next request", records)
	}
	body := renderTranscript(t, journal, nil)
	for _, want := range []string{"cancelled", "partial answer", "read (call1): &lt;input&gt;", "call1 (error=true): &lt;collected&gt;"} {
		if !strings.Contains(body, want) {
			t.Errorf("rendered transcript = %q, want %q", body, want)
		}
	}
}

func renderTranscript(t *testing.T, journal *store.Journal, displays map[string]tools.Display) string {
	t.Helper()
	h := &handler{journal: journal, displays: displays}
	records, _, err := h.recordsAfter(0)
	if err != nil {
		t.Fatalf("records after: %v", err)
	}
	body, err := render("records", records)
	if err != nil {
		t.Fatalf("render records: %v", err)
	}
	return string(body)
}

func dialSocket(t *testing.T, srv *httptest.Server, query, origin string) *websocket.Conn {
	t.Helper()
	ws, err := openSocket(t, srv, query, origin)
	if err != nil {
		t.Fatalf("dial WebSocket: %v", err)
	}
	return ws
}

func openSocket(t *testing.T, srv *httptest.Server, query, origin string) (*websocket.Conn, error) {
	t.Helper()
	transport, ok := srv.Client().Transport.(*http.Transport)
	if !ok {
		t.Fatalf("test server transport = %T, want *http.Transport", srv.Client().Transport)
	}
	conn, err := transport.DialContext(t.Context(), "tcp", "example.com:80")
	if err != nil {
		return nil, err
	}
	config, err := websocket.NewConfig("ws://example.com"+chatPath()+query, origin)
	if err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	ws, err := websocket.NewClient(config, conn)
	if err != nil {
		return nil, errors.Join(err, conn.Close())
	}
	return ws, nil
}

func receiveMessage(t *testing.T, ws *websocket.Conn) serverMessage {
	t.Helper()
	var message serverMessage
	if err := hermes.Frame.Receive(ws, &message); err != nil {
		t.Fatalf("receive WebSocket message: %v", err)
	}
	return message
}

func serve(t *testing.T, handler http.Handler, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequestWithContext(t.Context(), method, path, nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func displayFor(tool tools.Tool) tools.Display {
	definition := tool.Definition()
	return tools.Display{Verb: definition.Verb, Formatter: definition.Formatter}
}

func chatPath() string { return "/yah/chat" }

func testJournal(t *testing.T) *store.Journal {
	t.Helper()
	model := llm.Model{
		URI: "http://model", Backend: llm.OpenRouter, ModelID: "model",
		MaxOutputTokens: 1, ContextWindow: 2, Temperature: 0.5,
	}
	temperature := model.Temperature
	st, err := store.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	journal, err := st.CreateMain(testUUID, store.RuntimeBaseline{
		Inference: store.InferenceSettings{
			Model: model, Sampling: store.Sampling{Temperature: &temperature}, SystemPrompt: "system",
		},
	})
	if err != nil {
		t.Fatalf("CreateMain: %v", err)
	}
	return journal
}

func appendMessage(t *testing.T, journal *store.Journal, message llm.Message, reasoning string) {
	t.Helper()
	if _, err := journal.CommitMessage(store.MessageInput{
		Role: message.Role, Msg: marshalMessage(t, message), Reasoning: reasoning,
	}); err != nil {
		t.Fatalf("AppendMessage: %v", err)
	}
}

func marshalMessage(t *testing.T, message llm.Message) jsontext.Value {
	t.Helper()
	raw, err := json.Marshal(message)
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	return raw
}

func TestLiveFrameReplacesInvalidDisplayBytes(t *testing.T) {
	body, err := render("live", liveView{Live: tui.Live{Notice: "a\xffb"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "a\uFFFDb") {
		t.Errorf("live notice = %q, want replacement character between a and b", body)
	}
}
