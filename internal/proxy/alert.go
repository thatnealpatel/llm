package proxy

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"patel.codes/llm/internal/yetwork"
)

const (
	proxyCodexPacingSlug  = "proxy-codex-pacing"
	alertWindowDuration   = time.Hour
	alertBatchDuration    = time.Minute
	alertOperationTimeout = 10 * time.Second
	alertQueueCapacity    = 64
	githubAlertAPIURL     = "https://api.github.com"
)

var (
	errAlertGitHubStatus   = errors.New("github alert status")
	errAlertGitHubResponse = errors.New("github alert response")
)

type alertEvent struct {
	slug    string
	message string
	at      time.Time
	delay   time.Duration
}

type alertReport struct {
	alertEvent
	at       time.Time
	count    int
	first    time.Time
	last     time.Time
	maxDelay time.Duration
}

type alertBatch struct {
	slug     string
	message  string
	count    int
	first    time.Time
	last     time.Time
	maxDelay time.Duration
}

type alertWindow struct {
	issue   int
	started time.Time
}

type alertReporter struct {
	github  *githubAlertClient
	logger  *slog.Logger
	queue   chan alertEvent
	windows map[string]alertWindow
	batches map[string]alertBatch

	dropped   atomic.Uint64
	stopped   atomic.Bool
	admission sync.Mutex
	stop      sync.Once
	closing   chan struct{}
	done      chan struct{}
}

type alertWorker struct {
	reporter *alertReporter
	timer    *time.Timer
	timerC   <-chan time.Time
}

func newAlertReporter(github *githubAlertClient, logger *slog.Logger, queueCapacity int) *alertReporter {
	return &alertReporter{
		github:  github,
		logger:  logger,
		queue:   make(chan alertEvent, queueCapacity),
		windows: make(map[string]alertWindow),
		batches: make(map[string]alertBatch),
		closing: make(chan struct{}),
	}
}

func (r *alertReporter) start() {
	r.done = make(chan struct{})
	go func() {
		defer close(r.done)
		r.run()
	}()
}

func (r *alertReporter) close() {
	r.stop.Do(func() {
		r.admission.Lock()
		r.stopped.Store(true)
		close(r.closing)
		r.admission.Unlock()
		<-r.done
	})
}

func (r *alertReporter) enqueue(event alertEvent) bool {
	r.admission.Lock()
	defer r.admission.Unlock()
	if r.stopped.Load() {
		return false
	}
	if event.at.IsZero() {
		event.at = time.Now()
	}
	select {
	case r.queue <- event:
		return true
	default:
		r.dropped.Add(1)
		return false
	}
}

func (r *alertReporter) run() {
	worker := &alertWorker{
		reporter: r,
		timer:    time.NewTimer(time.Hour),
	}
	if !worker.timer.Stop() {
		<-worker.timer.C
	}
	defer worker.timer.Stop()
	defer r.logDrops()
	worker.run()
}

func (w *alertWorker) run() {
	for {
		select {
		case event := <-w.reporter.queue:
			w.reporter.addEvent(event)
			w.reporter.logDrops()
			w.resetTimer()
		case now := <-w.timerC:
			w.closeDue(now)
			w.resetTimer()
		case <-w.reporter.closing:
			w.drain()
			w.reporter.flushAll()
			return
		}
	}
}

func (w *alertWorker) closeDue(now time.Time) {
	w.reporter.admission.Lock()
	events := w.queuedEvents()
	w.reporter.admission.Unlock()
	for _, event := range events {
		w.reporter.addEvent(event)
	}
	w.reporter.flushDue(now)
}

func (w *alertWorker) drain() {
	w.reporter.admission.Lock()
	events := w.queuedEvents()
	w.reporter.admission.Unlock()
	for _, event := range events {
		w.reporter.addEvent(event)
	}
}

func (w *alertWorker) queuedEvents() []alertEvent {
	var events []alertEvent
	for {
		select {
		case event := <-w.reporter.queue:
			events = append(events, event)
		default:
			return events
		}
	}
}

func (w *alertWorker) resetTimer() {
	if !w.timer.Stop() {
		select {
		case <-w.timer.C:
		default:
		}
	}
	w.timerC = nil
	var next time.Time
	for _, batch := range w.reporter.batches {
		deadline := batch.first.Add(alertBatchDuration)
		if next.IsZero() || deadline.Before(next) {
			next = deadline
		}
	}
	if !next.IsZero() {
		w.timer.Reset(max(time.Until(next), 0))
		w.timerC = w.timer.C
	}
}

func (r *alertReporter) addEvent(event alertEvent) {
	batch, ok := r.batches[event.slug]
	if ok && !event.at.Before(batch.first.Add(alertBatchDuration)) {
		r.flushBatch(batch)
		delete(r.batches, event.slug)
		ok = false
	}
	if !ok {
		batch = alertBatch{
			slug:    event.slug,
			message: event.message,
			first:   event.at,
		}
	}
	batch.count++
	batch.last = event.at
	batch.message = event.message
	batch.maxDelay = max(batch.maxDelay, event.delay)
	r.batches[event.slug] = batch
}

func (r *alertReporter) flushDue(now time.Time) {
	for slug, batch := range r.batches {
		if !now.Before(batch.first.Add(alertBatchDuration)) {
			r.flushBatch(batch)
			delete(r.batches, slug)
		}
	}
}

func (r *alertReporter) flushAll() {
	for slug, batch := range r.batches {
		r.flushBatch(batch)
		delete(r.batches, slug)
	}
}

func (r *alertReporter) flushBatch(batch alertBatch) {
	event := alertEvent{slug: batch.slug, message: batch.message}
	report := alertReport{
		alertEvent: event,
		at:         batch.first,
		count:      batch.count,
		first:      batch.first,
		last:       batch.last,
		maxDelay:   batch.maxDelay,
	}
	r.file(context.Background(), report)
}

func (r *alertReporter) logDrops() {
	if dropped := r.dropped.Swap(0); dropped != 0 {
		r.logger.Warn("github alert queue saturated", "dropped", dropped)
	}
}

func (r *alertReporter) file(ctx context.Context, report alertReport) {
	operationCtx, cancel := context.WithTimeout(ctx, alertOperationTimeout)
	defer cancel()

	window, ok := r.windows[report.slug]
	if !ok || !report.at.Before(window.started.Add(alertWindowDuration)) {
		issue, err := r.github.createAlertIssue(operationCtx, report)
		if err != nil {
			r.logger.Warn("github alert issue create failed", "slug", report.slug, "err", err)
			return
		}
		r.windows[report.slug] = alertWindow{issue: issue, started: report.at}
		return
	}
	if err := r.github.commentAlertIssue(operationCtx, window.issue, report); err != nil {
		r.logger.Warn("github alert comment failed", "slug", report.slug, "err", err)
	}
}

type githubAlertClient struct {
	client *http.Client
	pat    string
}

func newGitHubAlertClient(client *http.Client, pat string) *githubAlertClient {
	return &githubAlertClient{client: client, pat: pat}
}

func (c *githubAlertClient) createAlertIssue(ctx context.Context, report alertReport) (int, error) {
	body, err := json.Marshal(struct {
		Title  string   `json:"title"`
		Body   string   `json:"body"`
		Labels []string `json:"labels"`
	}{
		Title:  "alert: " + report.slug,
		Body:   alertBody(report),
		Labels: []string{"alert", "auto-filed"},
	})
	if err != nil {
		return 0, fmt.Errorf("marshal github alert issue: %w", err)
	}
	requestURL, err := c.url("issues")
	if err != nil {
		return 0, err
	}
	resp, err := c.do(ctx, requestURL, body)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return 0, fmt.Errorf("%w: %d", errAlertGitHubStatus, resp.StatusCode)
	}
	var issue struct {
		Number int `json:"number"`
	}
	if err := json.UnmarshalRead(resp.Body, &issue); err != nil {
		return 0, fmt.Errorf("%w: %w", errAlertGitHubResponse, err)
	}
	if issue.Number <= 0 {
		return 0, errAlertGitHubResponse
	}
	return issue.Number, nil
}

func (c *githubAlertClient) commentAlertIssue(ctx context.Context, issue int, report alertReport) error {
	body, err := json.Marshal(struct {
		Body string `json:"body"`
	}{Body: alertBody(report)})
	if err != nil {
		return fmt.Errorf("marshal github alert comment: %w", err)
	}
	requestURL, err := c.url("issues", fmt.Sprint(issue), "comments")
	if err != nil {
		return err
	}
	resp, err := c.do(ctx, requestURL, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("%w: %d", errAlertGitHubStatus, resp.StatusCode)
	}
	return nil
}

func (c *githubAlertClient) url(elem ...string) (string, error) {
	requestURL, err := url.JoinPath(githubAlertAPIURL, append([]string{"repos", "thatnealpatel", "yah"}, elem...)...)
	if err != nil {
		return "", fmt.Errorf("build github alert URL: %w", err)
	}
	return requestURL, nil
}

func (c *githubAlertClient) do(ctx context.Context, requestURL string, body []byte) (*http.Response, error) {
	req, err := yetwork.NewRequest(ctx, http.MethodPost, requestURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build github alert request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+c.pat)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("send github alert request: %w", err)
	}
	return resp, nil
}

func alertBody(report alertReport) string {
	return fmt.Sprintf(
		"slug: %s\ntimestamp: %s\noccurrences: %d\nfirst: %s\nlast: %s\nmax delay: %s\n\n%s",
		report.slug,
		report.at.UTC().Format(time.RFC3339),
		report.count,
		report.first.UTC().Format(time.RFC3339),
		report.last.UTC().Format(time.RFC3339),
		report.maxDelay,
		report.message,
	)
}
