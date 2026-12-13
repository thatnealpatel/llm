package proxy

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"uuid"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/supermarket"
)

type inferenceOutcome string

const (
	outcomeOK            inferenceOutcome = "ok"
	outcomeRejected      inferenceOutcome = "rejected"
	outcomeUpstreamError inferenceOutcome = "upstream_error"
	outcomeCanceled      inferenceOutcome = "canceled"
	outcomeRelayError    inferenceOutcome = "relay_error"
)

type inferenceAttemptDisposition string

const (
	dispositionFinal      inferenceAttemptDisposition = "final"
	dispositionSuperseded inferenceAttemptDisposition = "superseded"
)

type inferenceRecord struct {
	Peer         string
	Session      string
	Backend      string
	Transport    string
	Model        string
	RequestBytes int
	Status       int
	Outcome      inferenceOutcome
	FirstOutput  *int64
	TotalMs      int64
	Attempts     []inferenceAttempt
}

type inferenceAttempt struct {
	UUID              string
	CreatedAtMillis   int64
	QueueMs           *int64
	UpstreamHeadersMs *int64
	Status            int
	RequestID         string
	Error             string
	Disposition       inferenceAttemptDisposition
}

type inferenceUsage struct {
	ProviderGenerationID string
	ServingProvider      string
	ReturnedModel        string
	FinishReason         string
	NativeFinishReason   string
	InputTokens          *int64
	OutputTokens         *int64
	TotalTokens          *int64
	CacheReadTokens      *int64
	CacheWriteTokens     *int64
	ReasoningTokens      *int64
	InputAudioTokens     *int64
	InputVideoTokens     *int64
	OutputAudioTokens    *int64
	OutputImageTokens    *int64
}

type inferenceJournal struct {
	logger    *slog.Logger
	publisher *generationPublisher
	traffic   *inferenceTraffic
}

func (j *inferenceJournal) emit(rec inferenceRecord) {
	j.logger.Info("inference complete",
		"peer", rec.Peer, "session", rec.Session, "backend", rec.Backend,
		"transport", rec.Transport, "model", rec.Model, "request_bytes", rec.RequestBytes, "status", rec.Status,
		"outcome", rec.Outcome, "first_output_ms", rec.FirstOutput,
		"total_ms", rec.TotalMs, "attempts", rec.Attempts)
}

type inferenceObs struct {
	journal         *inferenceJournal
	start           time.Time
	peer            string
	session         string
	backend         string
	transport       string
	model           string
	requestBytes    int
	attempts        []inferenceAttempt
	attemptStarts   []time.Time
	attemptMetadata []inferenceUsage
	attemptUsages   []*inferenceUsage
	firstOutput     *time.Time
	finalDispatch   time.Time
	relayErr        error
	clientCanceled  bool
}

func (j *inferenceJournal) begin(now time.Time, peer, session, backend string, requestBytes int) *inferenceObs {
	return &inferenceObs{
		journal:      j,
		start:        now,
		peer:         peer,
		session:      session,
		backend:      backend,
		requestBytes: requestBytes,
	}
}

func (obs *inferenceObs) setModel(model string) { obs.model = model }
func (obs *inferenceObs) setTransport(transport string) {
	obs.transport = transport
}
func (obs *inferenceObs) setRequestBytes(n int) { obs.requestBytes = n }
func (obs *inferenceObs) setRelayErr(err error) { obs.relayErr = err }
func (obs *inferenceObs) currentAttemptIndex() int {
	for i := len(obs.attempts) - 1; i >= 0; i-- {
		if obs.attempts[i].UUID != "" {
			return i
		}
	}
	return -1
}

func (obs *inferenceObs) observeMetadata(providerID, provider, model, finishReason, nativeFinishReason string) {
	i := obs.currentAttemptIndex()
	if i < 0 {
		return
	}
	metadata := &obs.attemptMetadata[i]
	if providerID != "" {
		metadata.ProviderGenerationID = providerID
	}
	if provider != "" {
		metadata.ServingProvider = provider
	}
	if model != "" {
		metadata.ReturnedModel = model
	}
	if finishReason != "" {
		metadata.FinishReason = finishReason
	}
	if nativeFinishReason != "" {
		metadata.NativeFinishReason = nativeFinishReason
	}
}

func (obs *inferenceObs) setUsage(u *inferenceUsage) {
	i := obs.currentAttemptIndex()
	if i < 0 {
		return
	}
	metadata := obs.attemptMetadata[i]
	if u.ProviderGenerationID == "" {
		u.ProviderGenerationID = metadata.ProviderGenerationID
	}
	if u.ServingProvider == "" {
		u.ServingProvider = metadata.ServingProvider
	}
	if u.ReturnedModel == "" {
		u.ReturnedModel = metadata.ReturnedModel
	}
	obs.attemptUsages[i] = u
}
func (obs *inferenceObs) beginAttempt(now time.Time) int {
	obs.attempts = append(obs.attempts, inferenceAttempt{})
	obs.attemptStarts = append(obs.attemptStarts, now)
	obs.attemptMetadata = append(obs.attemptMetadata, inferenceUsage{})
	obs.attemptUsages = append(obs.attemptUsages, nil)
	return len(obs.attempts) - 1
}

func (obs *inferenceObs) stampDispatch(idx int, now time.Time) {
	a := &obs.attempts[idx]
	a.UUID = uuid.NewV7().String()
	a.CreatedAtMillis = now.UnixMilli()
	qms := now.Sub(obs.attemptStarts[idx]).Milliseconds()
	a.QueueMs = &qms
	obs.finalDispatch = now
	if idx == 0 {
		obs.journal.traffic.record(now, inferenceCounts{Requests: 1})
	} else {
		obs.journal.traffic.record(now, inferenceCounts{Retries: 1})
	}
}

func (obs *inferenceObs) stampHeaders(idx int, now time.Time, status int, requestID string) {
	a := &obs.attempts[idx]
	ms := now.Sub(obs.finalDispatch).Milliseconds()
	a.UpstreamHeadersMs = &ms
	a.Status = status
	a.RequestID = requestID
}

func (obs *inferenceObs) finalizeAttempt(idx int, disposition inferenceAttemptDisposition, errClass string) {
	a := &obs.attempts[idx]
	a.Disposition = disposition
	a.Error = errClass
}

func (obs *inferenceObs) stampFirstOutput(now time.Time) {
	if obs.firstOutput == nil {
		obs.firstOutput = &now
	}
}

func (obs *inferenceObs) emitProbe(idx int, probe codexProbeObservation) {
	obs.journal.logger.Info("codex overload probe",
		"uuid", obs.attempts[idx].UUID,
		"attempt", idx+1,
		"session", obs.session,
		"peer", obs.peer,
		"model", obs.model,
		"probe_exit", probe.exit,
		"probe_elapsed_ms", probe.end.Sub(probe.start).Milliseconds(),
		"probe_bytes", probe.bytes,
		"probe_event_count", probe.eventCount,
		"first_event_type", probe.firstEventType,
		"last_event_type", probe.lastEventType,
		"upstream_first_byte_ms", millisAttr(obs.finalDispatch, probe.firstByte),
		"upstream_first_event_ms", millisAttr(obs.finalDispatch, probe.firstEvent),
	)
}

func millisAttr(origin time.Time, at *time.Time) any {
	if at == nil || origin.IsZero() {
		return nil
	}
	return at.Sub(origin).Milliseconds()
}

func (obs *inferenceObs) finalAttempt() *inferenceAttempt {
	for i := len(obs.attempts) - 1; i >= 0; i-- {
		if obs.attempts[i].UUID != "" {
			return &obs.attempts[i]
		}
	}
	return nil
}

func (obs *inferenceObs) emit(now time.Time, statusCode int) {
	var firstOutputMs *int64
	if obs.firstOutput != nil && !obs.finalDispatch.IsZero() {
		ms := obs.firstOutput.Sub(obs.finalDispatch).Milliseconds()
		firstOutputMs = &ms
	}
	obs.recordResult(now, statusCode)
	obs.journal.emit(inferenceRecord{
		Peer: obs.peer, Session: obs.session, Backend: obs.backend,
		Transport: obs.transport, Model: obs.model, RequestBytes: obs.requestBytes, Status: statusCode,
		Outcome: obs.deriveOutcome(statusCode), FirstOutput: firstOutputMs,
		TotalMs: now.Sub(obs.start).Milliseconds(), Attempts: obs.attempts,
	})
	for i := range obs.attempts {
		attempt := &obs.attempts[i]
		if attempt.UUID == "" {
			continue
		}
		metadata := obs.attemptMetadata[i]
		if metadata.FinishReason != "" || metadata.NativeFinishReason != "" {
			obs.journal.logger.Info("generation finish", "uuid", attempt.UUID,
				"finish_reason", metadata.FinishReason, "native_finish_reason", metadata.NativeFinishReason)
		}
		u := obs.attemptUsages[i]
		if u == nil {
			obs.journal.logger.Info("generation usage unavailable", "uuid", attempt.UUID)
			continue
		}
		totalMs := now.Sub(obs.start).Milliseconds()
		generation := &supermarket.Generation{
			UUID: attempt.UUID, CreatedAtMillis: attempt.CreatedAtMillis, SessionID: obs.session,
			RequestingHost: obs.peer, Backend: obs.backend, Model: obs.model,
			FirstOutputMillis: firstOutputMs, TotalMillis: &totalMs,
		}
		generation.ProviderGenerationID = u.ProviderGenerationID
		generation.ServingProvider = u.ServingProvider
		generation.InputTokens = u.InputTokens
		generation.OutputTokens = u.OutputTokens
		generation.TotalTokens = u.TotalTokens
		generation.CachedInputTokens = u.CacheReadTokens
		generation.CacheWriteTokens = u.CacheWriteTokens
		generation.ReasoningTokens = u.ReasoningTokens
		generation.InputAudioTokens = u.InputAudioTokens
		generation.InputVideoTokens = u.InputVideoTokens
		generation.OutputAudioTokens = u.OutputAudioTokens
		generation.OutputImageTokens = u.OutputImageTokens
		if u.ReturnedModel != "" {
			generation.Model = u.ReturnedModel
		}
		if u.ReturnedModel != "" && obs.model != "" && u.ReturnedModel != obs.model {
			obs.journal.logger.Info("generation model differs", "uuid", attempt.UUID, "requested", obs.model, "returned", u.ReturnedModel)
		}
		obs.journal.publisher.publish(context.Background(), generation)
	}
}

func (obs *inferenceObs) deriveOutcome(statusCode int) inferenceOutcome {
	if obs.relayErr != nil {
		return outcomeRelayError
	}
	if statusCode == 0 {
		return outcomeCanceled
	}
	if len(obs.attempts) == 0 {
		return outcomeRejected
	}
	if statusCode >= 400 {
		return outcomeUpstreamError
	}
	if attempt := obs.finalAttempt(); attempt != nil && attempt.Disposition == dispositionFinal && attempt.Error != "" {
		return outcomeUpstreamError
	}
	return outcomeOK
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (sr *statusRecorder) WriteHeader(code int) {
	if sr.code == 0 {
		sr.code = code
	}
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Write(b []byte) (int, error) {
	if sr.code == 0 {
		sr.code = http.StatusOK
	}
	return sr.ResponseWriter.Write(b)
}

func (sr *statusRecorder) Flush() {
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func isOutputEvent(event string, data []byte, backend string) bool {
	if backend == "ant" {
		return event == "content_block_start" || event == "content_block_delta"
	}
	if backend == string(llm.Codex) {
		return strings.HasPrefix(event, "response.output_")
	}
	return len(data) > 0 && data[0] == '{'
}
