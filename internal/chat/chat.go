package chat

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"html/template"
	"maps"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/websocket"
	"patel.codes/llm/internal/chat/templates"
	"patel.codes/llm/internal/hermes"
	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/store"
	"patel.codes/llm/internal/tools"
	"patel.codes/llm/internal/tui"
)

const streamInterval = 250 * time.Millisecond

// liveFragments names each replacement template for the page element of the
// same ID.
var liveFragments = []string{"live", "status", "agents", "overlay", "command-status"}

var (
	errSubmitInvalid     = errors.New("invalid submission")
	errSubmitBusy        = errors.New("submission modal is busy")
	errSubmitQuota       = errors.New("submission quota exceeded")
	errSubmitUnavailable = errors.New("submission unavailable")
	errSubmitCanceled    = errors.New("submission canceled")
	errSubmitFailed      = errors.New("submission failed")
)

type Submitter interface {
	Submit(context.Context, string) tui.SubmitKind
	SubmitFeedback(context.Context, string) tui.SubmitKind
	Cancel()
	CancelWork()
	Pick(int)
	Dismiss()
	Directory() string
	Working() bool
	Live() tui.Live
}

type RecordView struct {
	Seq           uint64
	Cursor        uint64
	User          bool
	Assistant     bool
	Compaction    bool
	System        bool
	Text          string
	AssistantHTML template.HTML
	Interruption  *interruptedCompletion
	ToolCalls     []ToolCallView
}

type liveView struct {
	tui.Live
	HTML        template.HTML
	PickerTitle string
}

type interruptedCompletion struct {
	Reason     string `json:"reason"`
	Text       string `json:"text"`
	StreamText string `json:"stream_text"`
	Message    *struct {
		Text      string `json:"text"`
		ToolCalls []struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Input string `json:"input"`
		} `json:"tool_calls"`
	} `json:"message"`
	ToolResults []llm.ToolResult `json:"tool_results"`
}

type ToolCallView struct {
	Verb    string
	Detail  string
	PopupID string
	Bare    bool
	Failed  bool
}

type handler struct {
	submitter Submitter
	journal   *store.Journal
	displays  map[string]tools.Display
	socket    websocket.Server
}

type clientMessage struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	Index int    `json:"index"`
}

type serverMessage struct {
	Type    string `json:"type"`
	Cursor  uint64 `json:"cursor,omitzero"`
	HTML    string `json:"html,omitempty"`
	Working bool   `json:"working,omitzero"`
	Result  string `json:"result,omitempty"`
	Error   string `json:"error,omitempty"`
}

type socketRead struct {
	message clientMessage
}

func NewHandler(submitter Submitter, journal *store.Journal, displays map[string]tools.Display) http.Handler {
	h := &handler{
		submitter: submitter,
		journal:   journal,
		displays:  maps.Clone(displays),
	}
	h.socket = websocket.Server{Handler: h.serveSocket}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /yah/chat", h.serveChat)
	return mux
}

func serveShell(w http.ResponseWriter) {
	body, err := templates.Render("shell", tui.SlashCommands)
	if err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Security-Policy", "img-src 'none'")
	writeHTML(w, body)
}

func (h *handler) serveChat(w http.ResponseWriter, r *http.Request) {
	if id := r.URL.Query().Get("session"); id != "" && id != h.journal.Session() {
		http.NotFound(w, r)
		return
	}
	if r.Method == http.MethodHead {
		w.Header().Set("Yah-Session", h.journal.Session())
		w.Header().Set("Yah-Directory", strings.Map(func(r rune) rune {
			if r < ' ' || r == '\x7f' {
				return ' '
			}
			return r
		}, h.submitter.Directory()))
		w.Header().Set("Yah-Working", strconv.FormatBool(h.submitter.Working()))
		w.WriteHeader(http.StatusOK)
		return
	}
	if !isWebSocketUpgrade(r) {
		serveShell(w)
		return
	}
	if _, err := parseAfter(r); err != nil {
		http.Error(w, http.StatusText(http.StatusBadRequest), http.StatusBadRequest)
		return
	}
	h.socket.ServeHTTP(w, r)
}

func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket") && headerHasToken(r.Header.Values("Connection"), "upgrade")
}

func headerHasToken(values []string, token string) bool {
	for _, value := range values {
		for part := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return true
			}
		}
	}
	return false
}

func (h *handler) serveSocket(ws *websocket.Conn) {
	after, _ := parseAfter(ws.Request())
	reads := make(chan socketRead, 1)
	ctx, cancel := context.WithCancel(ws.Request().Context())
	defer cancel()
	go readSocket(ctx, cancel, ws, reads)

	working := h.submitter.Working()
	if hermes.Frame.Send(ws, serverMessage{Type: "working", Working: working}) != nil {
		return
	}
	size := int64(-1)
	if err := h.sendRecords(ws, &after, &size); err != nil {
		return
	}
	var live tui.Live
	sent := make(map[string]string)
	if err := h.sendLive(ws, &live, sent); err != nil {
		return
	}

	ticker := time.NewTicker(streamInterval)
	defer ticker.Stop()
	for {
		select {
		case read := <-reads:
			var submission tui.SubmitKind
			switch read.message.Type {
			case "cancel":
				h.submitter.Cancel()
				continue
			case "cancel-work":
				h.submitter.CancelWork()
				continue
			case "pick":
				h.submitter.Pick(read.message.Index)
				continue
			case "dismiss":
				h.submitter.Dismiss()
				continue
			case "feedback":
				submission = h.submitter.SubmitFeedback(ctx, read.message.Text)
			default:
				submission = h.submitter.Submit(ctx, read.message.Text)
			}
			if ctx.Err() != nil {
				return
			}
			result, failure := submitResult(submission)
			if hermes.Frame.Send(ws, submissionMessage(result, failure)) != nil {
				return
			}
		case <-ticker.C:
			if next := h.submitter.Working(); next != working {
				working = next
				if hermes.Frame.Send(ws, serverMessage{Type: "working", Working: working}) != nil {
					return
				}
			}
			if err := h.sendRecords(ws, &after, &size); err != nil {
				return
			}
			if err := h.sendLive(ws, &live, sent); err != nil {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

func readSocket(ctx context.Context, cancel context.CancelFunc, ws *websocket.Conn, reads chan<- socketRead) {
	for {
		var body string
		err := websocket.Message.Receive(ws, &body)
		var message clientMessage
		if err == nil {
			err = decodeClientMessage(body, &message)
		}
		if err != nil {
			cancel()
			return
		}
		select {
		case reads <- socketRead{message: message}:
		case <-ctx.Done():
			return
		default:
			cancel()
			return
		}
	}
}

func decodeClientMessage(body string, message *clientMessage) error {
	return json.Unmarshal([]byte(body), message, json.RejectUnknownMembers(true))
}

func submitResult(kind tui.SubmitKind) (string, error) {
	switch kind {
	case tui.SubmitAccepted:
		return "accepted", nil
	case tui.SubmitQueued:
		return "queued", nil
	case tui.SubmitInvalid:
		return "", errSubmitInvalid
	case tui.SubmitCommand:
		return "command", nil
	case tui.SubmitModalBusy:
		return "", errSubmitBusy
	case tui.SubmitQuota:
		return "", errSubmitQuota
	case tui.SubmitUnavailable:
		return "", errSubmitUnavailable
	case tui.SubmitCanceled:
		return "", errSubmitCanceled
	default:
		return "", errSubmitFailed
	}
}

func submissionMessage(result string, err error) serverMessage {
	code := ""
	switch {
	case errors.Is(err, errSubmitInvalid):
		code = "invalid"
	case errors.Is(err, errSubmitBusy):
		code = "busy"
	case errors.Is(err, errSubmitQuota):
		code = "quota"
	case errors.Is(err, errSubmitUnavailable):
		code = "unavailable"
	case errors.Is(err, errSubmitCanceled):
		code = "canceled"
	case err != nil:
		code = "failed"
	}
	return serverMessage{
		Type:   "submit",
		Result: result,
		Error:  code,
	}
}

func parseAfter(r *http.Request) (uint64, error) {
	values, present := r.URL.Query()["after"]
	if !present {
		return 0, nil
	}
	if len(values) != 1 || values[0] == "" {
		return 0, errors.New("invalid after cursor")
	}
	return strconv.ParseUint(values[0], 10, 64)
}

func (h *handler) sendRecords(ws *websocket.Conn, after *uint64, size *int64) error {
	info, err := os.Stat(h.journal.Path())
	if err != nil {
		return err
	}
	if info.Size() == *size {
		return nil
	}
	records, reset, err := h.recordsAfter(*after)
	if err != nil {
		return err
	}
	if reset {
		if err := hermes.Frame.Send(ws, serverMessage{Type: "reset"}); err != nil {
			return err
		}
		*after = 0
	}
	for _, record := range records {
		body, err := templates.Render("record", record)
		if err != nil {
			return err
		}
		if err := hermes.Frame.Send(ws, serverMessage{
			Type:   "record",
			Cursor: record.Cursor,
			HTML:   string(body),
		}); err != nil {
			return err
		}
		*after = record.Cursor
	}
	*size = info.Size()
	return nil
}

func (h *handler) sendLive(ws *websocket.Conn, last *tui.Live, sent map[string]string) error {
	live := h.submitter.Live()
	if reflect.DeepEqual(live, *last) {
		return nil
	}
	*last = live
	view := liveView{Live: live}
	if live.Picker != nil {
		view.PickerTitle, _, _ = strings.Cut(live.Picker.Title, " — ")
	}
	if rendered, err := renderAssistantMarkdown(live.Response, 0); err == nil {
		view.HTML = rendered
	}
	for _, name := range liveFragments {
		body, err := templates.Render(name, view)
		if err != nil {
			return err
		}
		if string(body) == sent[name] {
			continue
		}
		sent[name] = string(body)
		if err := hermes.Frame.Send(ws, serverMessage{
			Type: name,
			HTML: string(body),
		}); err != nil {
			return err
		}
	}
	return nil
}

// recordsAfter resets a cursor outside the active history, such as one a rewind
// abandoned, and returns every view.
func (h *handler) recordsAfter(after uint64) (_ []RecordView, reset bool, _ error) {
	replay, err := h.journal.Replay()
	if err != nil {
		return nil, false, err
	}
	if after != 0 && !slices.ContainsFunc(replay.Records, func(r store.Record) bool { return r.Seq == after }) {
		after, reset = 0, true
	}
	views := make([]RecordView, 0, len(replay.Messages))
	for i := 0; i < len(replay.Messages); i++ {
		record := replay.Messages[i]
		if record.Role == llm.RoleTool {
			continue
		}

		cursor := record.Seq
		var results []llm.Message
		if record.Role == llm.RoleAssistant && len(record.Message.ToolCalls) > 0 {
			results = make([]llm.Message, len(record.Message.ToolCalls))
			consumed := 0
			for callIndex, call := range record.Message.ToolCalls {
				next := i + callIndex + 1
				if next >= len(replay.Messages) {
					break
				}
				toolRecord := replay.Messages[next]
				if toolRecord.Role != llm.RoleTool || toolRecord.Message.ToolID != call.ID {
					break
				}
				results[callIndex] = toolRecord.Message
				cursor = toolRecord.Seq
				consumed++
			}
			i += consumed
		}
		if cursor <= after {
			continue
		}
		views = append(views, h.recordView(record, cursor, results))
	}
	for _, record := range replay.Records {
		if record.Type == store.RecordRewind && record.Seq > after {
			views = append(views, RecordView{
				Seq:    record.Seq,
				Cursor: record.Seq,
				System: true,
				Text:   fmt.Sprintf("Rewound. Last entry kept: %d. Files, commands, and other external effects were not undone.", record.RewindThrough),
			})
		}
		if record.Type != store.RecordDiagnostic {
			continue
		}
		if record.Name == tui.NoticeDiagnostic {
			var notice tui.Notice
			if json.Unmarshal(record.Data, &notice) != nil {
				continue
			}
			if record.Seq > after {
				views = append(views, RecordView{
					Seq:    record.Seq,
					Cursor: record.Seq,
					User:   notice.Kind == "command",
					System: notice.Kind != "command",
					Text:   notice.Text,
				})
			}
			continue
		}
		if record.Name != "completion_anomaly" {
			continue
		}
		var evidence interruptedCompletion
		if json.Unmarshal(record.Data, &evidence) != nil {
			continue
		}
		if evidence.Reason != "cancelled" && evidence.Reason != "deadline_exceeded" {
			continue
		}
		if record.Seq > after {
			views = append(views, RecordView{
				Seq:          record.Seq,
				Cursor:       record.Seq,
				System:       true,
				Interruption: &evidence,
			})
		}
	}
	slices.SortFunc(views, func(a, b RecordView) int { return cmp.Compare(a.Seq, b.Seq) })
	return views, reset, nil
}

func (h *handler) recordView(record store.MessageRecord, cursor uint64, results []llm.Message) RecordView {
	view := RecordView{
		Seq:       record.Seq,
		Cursor:    cursor,
		User:      record.Role == llm.RoleUser,
		Assistant: record.Role == llm.RoleAssistant,
		System:    record.Role == llm.RoleSystem,
		Text:      record.Message.Text,
	}
	if view.Assistant && view.Text != "" {
		_, tail, closed := strings.Cut(view.Text, "</yah>")
		view.Compaction = strings.HasPrefix(view.Text, `<yah type="compaction" model="`) && closed && tail == ""
		rendered, err := renderAssistantMarkdown(view.Text, view.Seq)
		if err == nil {
			view.AssistantHTML = rendered
		}
	}
	for i, call := range record.Message.ToolCalls {
		var result llm.Message
		if i < len(results) {
			result = results[i]
		}
		display, registered := h.displays[call.Name]
		verb := display.Verb
		if !registered {
			verb = "tool not in current registry: " + strconv.Quote(call.Name)
		} else if verb == "" {
			verb = strings.TrimPrefix(call.Name, tools.NamePrefix)
		}
		detail := ""
		if display.Formatter != nil {
			detail = display.Formatter.Summary(call.Input, result.Text)
		}
		view.ToolCalls = append(view.ToolCalls, ToolCallView{
			Verb: verb, Detail: detail, PopupID: fmt.Sprintf("tool-detail-%d-%d", record.Seq, i),
			Bare: verb == "%" || verb == "&", Failed: result.IsError,
		})
	}
	return view
}

func writeHTML(w http.ResponseWriter, body []byte) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(body)
}
