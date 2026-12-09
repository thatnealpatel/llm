package proxy

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/yetwork"
)

type alertTestCall struct {
	kind   string
	report alertReport
	issue  int
}

type alertHTTPFixture struct {
	t               *testing.T
	calls           chan alertTestCall
	createStatuses  []int
	createIndex     int
	commentStatuses []int
	commentIndex    int
	nextIssue       int
	started         chan alertReport
}

func (c *alertHTTPFixture) github(t *testing.T) *githubAlertClient {
	t.Helper()
	c.t = t
	server := httptest.NewTestServer(t, c)
	p, err := testProxy(t, "", server.Client())
	if err != nil {
		t.Fatalf("new alert proxy: %v", err)
	}
	return newGitHubAlertClient(p.client, "test-pat")
}

func (c *alertHTTPFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if got, want := r.Host, "api.github.com"; got != want {
		c.t.Errorf("host = %q, want %q", got, want)
	}
	if r.TLS == nil {
		c.t.Errorf("TLS = nil, want HTTPS request")
	}
	if got, want := r.Method, http.MethodPost; got != want {
		c.t.Errorf("method = %q, want %q", got, want)
	}
	var payload struct {
		Body string `json:"body"`
	}
	if err := json.UnmarshalRead(r.Body, &payload); err != nil {
		c.t.Errorf("decode alert: %v", err)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	lines := strings.SplitN(payload.Body, "\n\n", 2)
	if len(lines) != 2 {
		c.t.Errorf("alert body = %q, want metadata and message", payload.Body)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	report := alertReport{alertEvent: alertEvent{message: lines[1]}}
	for _, line := range strings.Split(lines[0], "\n") {
		key, value, _ := strings.Cut(line, ": ")
		var err error
		switch key {
		case "slug":
			report.slug = value
		case "timestamp":
			report.at, err = time.Parse(time.RFC3339, value)
		case "occurrences":
			report.count, err = strconv.Atoi(value)
		case "first":
			report.first, err = time.Parse(time.RFC3339, value)
		case "last":
			report.last, err = time.Parse(time.RFC3339, value)
		case "max delay":
			report.maxDelay, err = time.ParseDuration(value)
		}
		if err != nil {
			c.t.Errorf("parse alert %s: %v", key, err)
		}
	}
	if c.started != nil {
		select {
		case c.started <- report:
		case <-r.Context().Done():
			return
		}
		<-r.Context().Done()
		return
	}
	call := alertTestCall{report: report}
	status := http.StatusCreated
	if r.URL.Path == "/repos/thatnealpatel/yah/issues" {
		call.kind = "create"
		if c.createIndex < len(c.createStatuses) {
			status = c.createStatuses[c.createIndex]
			c.createIndex++
		}
		if status < http.StatusMultipleChoices {
			c.nextIssue++
		}
	} else {
		call.kind = "comment"
		if _, err := fmt.Sscanf(r.URL.Path, "/repos/thatnealpatel/yah/issues/%d/comments", &call.issue); err != nil {
			c.t.Errorf("comment path: %v", err)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if c.commentIndex < len(c.commentStatuses) {
			status = c.commentStatuses[c.commentIndex]
			c.commentIndex++
		}
	}
	c.calls <- call
	w.WriteHeader(status)
	if err := json.MarshalWrite(w, map[string]int{"number": c.nextIssue}); err != nil {
		c.t.Errorf("write alert response: %v", err)
	}
}

func TestGitHubAlertClientCreateAndComment(t *testing.T) {
	type capturedRequest struct {
		path      string
		auth      string
		userAgent string
		body      []byte
	}
	requests := make(chan capturedRequest, 2)
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		requests <- capturedRequest{
			path:      r.URL.Path,
			auth:      r.Header.Get("Authorization"),
			userAgent: r.Header.Get("User-Agent"),
			body:      body,
		}
		switch r.URL.Path {
		case "/repos/thatnealpatel/yah/issues":
			w.WriteHeader(http.StatusCreated)
			if _, err := fmt.Fprint(w, `{"number":37}`); err != nil {
				t.Errorf("write create response: %v", err)
			}
		case "/repos/thatnealpatel/yah/issues/37/comments":
			w.WriteHeader(http.StatusCreated)
			if _, err := fmt.Fprint(w, `{}`); err != nil {
				t.Errorf("write comment response: %v", err)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	p, err := testProxy(t, "", server.Client())
	if err != nil {
		t.Fatalf("new alert proxy: %v", err)
	}
	client := newGitHubAlertClient(p.client, "test-pat")
	report := alertReport{
		slug:    proxyCodexPacingSlug,
		message: "codex pacing delayed",
		at:      time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC),
	}
	issue, err := client.createAlertIssue(t.Context(), report)
	if err != nil {
		t.Fatalf("create alert issue: %v", err)
	}
	if got, want := issue, 37; got != want {
		t.Errorf("issue = %d, want %d", got, want)
	}

	createRequest := <-requests
	if got, want := createRequest.path, "/repos/thatnealpatel/yah/issues"; got != want {
		t.Errorf("create path = %q, want %q", got, want)
	}
	if got, want := createRequest.auth, "Bearer test-pat"; got != want {
		t.Errorf("create authorization = %q, want %q", got, want)
	}
	if got, want := createRequest.userAgent, yetwork.UserAgent; got != want {
		t.Errorf("create user agent = %q, want %q", got, want)
	}
	var createBody struct {
		Title  string   `json:"title"`
		Body   string   `json:"body"`
		Labels []string `json:"labels"`
	}
	if err := json.Unmarshal(createRequest.body, &createBody); err != nil {
		t.Fatalf("decode create body: %v", err)
	}
	if got, want := createBody.Title, "alert: proxy-codex-pacing"; got != want {
		t.Errorf("create title = %q, want %q", got, want)
	}
	if got, want := strings.Join(createBody.Labels, ","), "alert,auto-filed"; got != want {
		t.Errorf("create labels = %q, want %q", got, want)
	}
	if got, want := strings.Contains(createBody.Body, "slug: proxy-codex-pacing"), true; got != want {
		t.Errorf("create body has slug = %v, want %v", got, want)
	}
	if got, want := strings.Contains(createBody.Body, "timestamp: 2026-01-02T03:04:05Z"), true; got != want {
		t.Errorf("create body has timestamp = %v, want %v", got, want)
	}
	if got, want := strings.Contains(createBody.Body, report.message), true; got != want {
		t.Errorf("create body has alert message = %v, want %v", got, want)
	}

	if err := client.commentAlertIssue(t.Context(), issue, report); err != nil {
		t.Fatalf("comment alert issue: %v", err)
	}
	commentRequest := <-requests
	if got, want := commentRequest.path, "/repos/thatnealpatel/yah/issues/37/comments"; got != want {
		t.Errorf("comment path = %q, want %q", got, want)
	}
	if got, want := commentRequest.auth, "Bearer test-pat"; got != want {
		t.Errorf("comment authorization = %q, want %q", got, want)
	}
	if got, want := commentRequest.userAgent, yetwork.UserAgent; got != want {
		t.Errorf("comment user agent = %q, want %q", got, want)
	}
	var commentBody struct {
		Body string `json:"body"`
	}
	if err := json.Unmarshal(commentRequest.body, &commentBody); err != nil {
		t.Fatalf("decode comment body: %v", err)
	}
	if got, want := commentBody.Body, createBody.Body; got != want {
		t.Errorf("comment body = %q, want %q", got, want)
	}
}

func TestGitHubAlertClientFailures(t *testing.T) {
	at := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	tests := []struct {
		name string
		path string
		call func(*githubAlertClient, context.Context) error
	}{
		{
			name: "Create",
			path: "/repos/thatnealpatel/yah/issues",
			call: func(client *githubAlertClient, ctx context.Context) error {
				_, err := client.createAlertIssue(ctx, alertReport{slug: proxyCodexPacingSlug, at: at})
				return err
			},
		},
		{
			name: "Comment",
			path: "/repos/thatnealpatel/yah/issues/9/comments",
			call: func(client *githubAlertClient, ctx context.Context) error {
				return client.commentAlertIssue(ctx, 9, alertReport{slug: proxyCodexPacingSlug, at: at})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotPath string
			server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				w.WriteHeader(http.StatusBadGateway)
			}))
			defer server.Close()

			p, err := testProxy(t, "", server.Client())
			if err != nil {
				t.Fatalf("new alert proxy: %v", err)
			}
			err = tt.call(newGitHubAlertClient(p.client, "test-pat"), t.Context())
			if got, want := errors.Is(err, errAlertGitHubStatus), true; got != want {
				t.Errorf("error is github status = %v, want %v", got, want)
			}
			if got, want := gotPath, tt.path; got != want {
				t.Errorf("path = %q, want %q", got, want)
			}
		})
	}
}

func TestAlertReporterBatchesIndependently(t *testing.T) {
	client := &alertHTTPFixture{calls: make(chan alertTestCall, 3)}
	reporter := newAlertReporter(client.github(t), discardLogger(), 3)
	at := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	reporter.addEvent(alertEvent{
		slug:    proxyCodexPacingSlug,
		message: "pace",
		at:      at,
		delay:   500 * time.Millisecond,
	})
	reporter.addEvent(alertEvent{
		slug:    "other-alert",
		message: "gauge",
		at:      at.Add(30 * time.Second),
	})
	reporter.addEvent(alertEvent{
		slug:    proxyCodexPacingSlug,
		message: "pace",
		at:      at.Add(59 * time.Second),
		delay:   time.Second,
	})

	reporter.flushDue(at.Add(time.Minute))
	first := <-client.calls
	if got, want := first.report.slug, proxyCodexPacingSlug; got != want {
		t.Errorf("first slug = %q, want %q", got, want)
	}
	if got, want := first.report.count, 2; got != want {
		t.Errorf("first count = %d, want %d", got, want)
	}
	if got, want := first.report.first, at; got != want {
		t.Errorf("first occurrence = %v, want %v", got, want)
	}
	if got, want := first.report.last, at.Add(59*time.Second); got != want {
		t.Errorf("last occurrence = %v, want %v", got, want)
	}
	if got, want := first.report.maxDelay, time.Second; got != want {
		t.Errorf("maximum delay = %v, want %v", got, want)
	}
	select {
	case call := <-client.calls:
		t.Errorf("premature call = %+v, want none", call)
	default:
	}

	reporter.flushDue(at.Add(90 * time.Second))
	second := <-client.calls
	if got, want := second.report.slug, "other-alert"; got != want {
		t.Errorf("second slug = %q, want %q", got, want)
	}

	reporter.addEvent(alertEvent{
		slug:    proxyCodexPacingSlug,
		message: "pace",
		at:      at.Add(time.Minute),
		delay:   500 * time.Millisecond,
	})
	reporter.flushDue(at.Add(2 * time.Minute))
	third := <-client.calls
	if got, want := third.kind, "comment"; got != want {
		t.Errorf("third operation = %q, want %q", got, want)
	}
	if got, want := third.issue, 1; got != want {
		t.Errorf("third issue = %d, want %d", got, want)
	}
}

func TestAlertReporterPacingTimestampAtAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &alertHTTPFixture{calls: make(chan alertTestCall, 2)}
		reporter := newAlertReporter(client.github(t), discardLogger(), 1)
		first := time.Now()
		reporter.addEvent(alertEvent{
			slug:    proxyCodexPacingSlug,
			message: "pace",
			at:      first,
		})
		admit := make(chan struct{})
		p := &proxy{codexAlerts: reporter}

		done := make(chan struct{})
		go func() {
			<-admit
			p.notifyCodexPacing(time.Second)
			close(done)
		}()
		synctest.Wait()
		time.Sleep(alertBatchDuration)
		worker := &alertWorker{reporter: reporter}
		reporter.flushDue(time.Now())
		<-client.calls
		close(admit)
		<-done
		worker.closeDue(time.Now())

		select {
		case call := <-client.calls:
			t.Errorf("premature operation = %+v, want none", call)
		default:
		}
		batch := reporter.batches[proxyCodexPacingSlug]
		if got, want := batch.first, time.Now(); got != want {
			t.Errorf("first occurrence = %v, want %v", got, want)
		}
	})
}

func TestAlertWorkerCloseDueDrainsAdmittedBoundaryEvent(t *testing.T) {
	client := &alertHTTPFixture{calls: make(chan alertTestCall, 1)}
	reporter := newAlertReporter(client.github(t), discardLogger(), 1)
	first := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	reporter.addEvent(alertEvent{
		slug:    proxyCodexPacingSlug,
		message: "pace",
		at:      first,
	})
	if got, want := reporter.enqueue(alertEvent{
		slug:    proxyCodexPacingSlug,
		message: "pace",
		at:      first.Add(alertBatchDuration - time.Nanosecond),
	}), true; got != want {
		t.Fatalf("enqueue boundary event = %v, want %v", got, want)
	}

	worker := &alertWorker{reporter: reporter}
	worker.closeDue(first.Add(alertBatchDuration))

	call := <-client.calls
	if got, want := call.report.count, 2; got != want {
		t.Errorf("batch count = %d, want %d", got, want)
	}
	select {
	case extra := <-client.calls:
		t.Errorf("extra operation = %+v, want none", extra)
	default:
	}
	if got, want := len(reporter.queue), 0; got != want {
		t.Errorf("queued events = %d, want %d", got, want)
	}
}

func TestAlertReporterCloseDrainsAndFlushesPartialBatches(t *testing.T) {
	client := &alertHTTPFixture{calls: make(chan alertTestCall, 2)}
	reporter := newAlertReporter(client.github(t), discardLogger(), 3)
	reporter.start()
	if got, want := reporter.enqueue(alertEvent{
		slug:    proxyCodexPacingSlug,
		message: "pace",
		delay:   500 * time.Millisecond,
	}), true; got != want {
		t.Fatalf("enqueue first pacing event = %v, want %v", got, want)
	}
	if got, want := reporter.enqueue(alertEvent{
		slug:    proxyCodexPacingSlug,
		message: "pace",
		delay:   time.Second,
	}), true; got != want {
		t.Fatalf("enqueue second pacing event = %v, want %v", got, want)
	}
	if got, want := reporter.enqueue(alertEvent{slug: "other-alert", message: "gauge"}), true; got != want {
		t.Fatalf("enqueue gauge event = %v, want %v", got, want)
	}
	reporter.close()

	calls := []alertTestCall{<-client.calls, <-client.calls}
	counts := make(map[string]int)
	for _, call := range calls {
		counts[call.report.slug] = call.report.count
	}
	if got, want := counts[proxyCodexPacingSlug], 2; got != want {
		t.Errorf("pacing count = %d, want %d", got, want)
	}
	if got, want := counts["other-alert"], 1; got != want {
		t.Errorf("gauge count = %d, want %d", got, want)
	}
	if got, want := reporter.enqueue(alertEvent{slug: proxyCodexPacingSlug}), false; got != want {
		t.Errorf("enqueue after close = %v, want %v", got, want)
	}
}

func TestAlertReporterWindow(t *testing.T) {
	client := &alertHTTPFixture{calls: make(chan alertTestCall, 3)}
	reporter := newAlertReporter(client.github(t), discardLogger(), 3)
	at := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	for _, report := range []struct {
		event alertEvent
		at    time.Time
	}{
		{event: alertEvent{slug: "other-alert", message: "warn"}, at: at},
		{event: alertEvent{slug: "other-alert", message: "recovery"}, at: at.Add(time.Hour - time.Nanosecond)},
		{event: alertEvent{slug: "other-alert", message: "trip"}, at: at.Add(time.Hour)},
	} {
		reporter.report(t.Context(), report.event, report.at)
	}

	calls := []alertTestCall{<-client.calls, <-client.calls, <-client.calls}
	if got, want := calls[0].kind, "create"; got != want {
		t.Errorf("first call = %q, want %q", got, want)
	}
	if got, want := calls[1].kind, "comment"; got != want {
		t.Errorf("second call = %q, want %q", got, want)
	}
	if got, want := calls[1].issue, 1; got != want {
		t.Errorf("second issue = %d, want %d", got, want)
	}
	if got, want := calls[2].kind, "create"; got != want {
		t.Errorf("third call = %q, want %q", got, want)
	}
}

func TestAlertReporterFailureDoesNotAdvanceWindow(t *testing.T) {
	client := &alertHTTPFixture{
		calls:          make(chan alertTestCall, 2),
		createStatuses: []int{http.StatusBadGateway},
	}
	reporter := newAlertReporter(client.github(t), discardLogger(), 2)
	at := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	reporter.report(t.Context(), alertEvent{slug: proxyCodexPacingSlug, message: "first"}, at)
	reporter.report(t.Context(), alertEvent{slug: proxyCodexPacingSlug, message: "second"}, at.Add(time.Minute))

	calls := []alertTestCall{<-client.calls, <-client.calls}
	if got, want := calls[0].kind, "create"; got != want {
		t.Errorf("first call = %q, want %q", got, want)
	}
	if got, want := calls[1].kind, "create"; got != want {
		t.Errorf("second call = %q, want %q", got, want)
	}
}

func TestAlertReporterCommentFailureKeepsWindow(t *testing.T) {
	client := &alertHTTPFixture{
		calls:           make(chan alertTestCall, 3),
		commentStatuses: []int{http.StatusBadGateway},
	}
	reporter := newAlertReporter(client.github(t), discardLogger(), 3)
	at := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	reporter.report(t.Context(), alertEvent{slug: proxyCodexPacingSlug, message: "first"}, at)
	reporter.report(t.Context(), alertEvent{slug: proxyCodexPacingSlug, message: "second"}, at.Add(time.Minute))
	reporter.report(t.Context(), alertEvent{slug: proxyCodexPacingSlug, message: "third"}, at.Add(2*time.Minute))

	calls := []alertTestCall{<-client.calls, <-client.calls, <-client.calls}
	if got, want := calls[0].kind, "create"; got != want {
		t.Errorf("first call = %q, want %q", got, want)
	}
	if got, want := calls[1].kind, "comment"; got != want {
		t.Errorf("second call = %q, want %q", got, want)
	}
	if got, want := calls[2].kind, "comment"; got != want {
		t.Errorf("third call = %q, want %q", got, want)
	}
	if got, want := calls[2].issue, 1; got != want {
		t.Errorf("third issue = %d, want %d", got, want)
	}
}

func TestAlertReporterNonblockingLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &alertHTTPFixture{started: make(chan alertReport)}
		at := time.Now()
		reporter := newAlertReporter(client.github(t), discardLogger(), 1)
		reporter.start()

		if !reporter.enqueue(alertEvent{slug: proxyCodexPacingSlug}) {
			t.Fatalf("enqueue first alert")
		}
		time.Sleep(alertBatchDuration)
		synctest.Wait()
		if !reporter.enqueue(alertEvent{slug: proxyCodexPacingSlug}) {
			t.Fatalf("enqueue queued alert")
		}
		if got, want := reporter.enqueue(alertEvent{slug: proxyCodexPacingSlug}), false; got != want {
			t.Errorf("enqueue saturated alert = %v, want %v", got, want)
		}
		if got, want := reporter.dropped.Load(), uint64(1); got != want {
			t.Errorf("dropped alerts = %d, want %d", got, want)
		}
		report := <-client.started
		if got, want := report.at, at; !got.Equal(want) {
			t.Errorf("worker timestamp = %s, want %s", got, want)
		}
		reporter.close()
		select {
		case <-reporter.done:
		default:
			t.Errorf("reporter done = open, want closed")
		}
		if got, want := reporter.dropped.Load(), uint64(0); got != want {
			t.Errorf("dropped alerts after close = %d, want %d", got, want)
		}
		if got, want := reporter.enqueue(alertEvent{slug: proxyCodexPacingSlug}), false; got != want {
			t.Errorf("enqueue stopped alert = %v, want %v", got, want)
		}
	})
}

func (r *alertReporter) report(ctx context.Context, event alertEvent, at time.Time) {
	r.file(ctx, alertReport{
		alertEvent: event,
		at:         at,
		count:      1,
		first:      at,
		last:       at,
		maxDelay:   event.delay,
	})
}
