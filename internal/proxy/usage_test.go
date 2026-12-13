package proxy

import (
	"context"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/supermarket"
)

func beginDispatchedObservation(t *testing.T, backend string) (*inferenceObs, int) {
	t.Helper()
	obs := newTestInferenceJournal(t).begin(time.Unix(1, 0), "host", "session", backend, 0)
	obs.setModel("requested")
	idx := obs.beginAttempt(time.Unix(2, 0))
	obs.stampDispatch(idx, time.Unix(3, 0))
	return obs, idx
}

func TestExtractUsageJSONAndSSEMetadata(t *testing.T) {
	tests := []struct {
		name               string
		backend            string
		extract            func(*proxy, []byte, relayMeta)
		chunks             []string
		finishReason       string
		nativeFinishReason string
	}{
		{
			name:               "OpenAIJSON",
			backend:            "openrouter",
			extract:            (*proxy).extractUsage,
			chunks:             []string{`{"id":"provider-id","model":"returned","provider":"route","choices":[{"finish_reason":"stop","native_finish_reason":"eos"}],"usage":{"prompt_tokens":12,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":5}}}`},
			finishReason:       "stop",
			nativeFinishReason: "eos",
		},
		{
			name:    "OpenAISSEMetadataPrecedesUsage",
			backend: "openrouter",
			extract: (*proxy).extractUsage,
			chunks: []string{
				`{"id":"provider-id","model":"returned","provider":"route"}`,
				`{"choices":[{"finish_reason":"tool_calls","native_finish_reason":"tool_use"}],"usage":{"prompt_tokens":12,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":5}}}`,
			},
			finishReason:       "tool_calls",
			nativeFinishReason: "tool_use",
		},
		{
			name:    "CodexSSEMetadataPrecedesUsage",
			backend: "codex",
			extract: (*proxy).extractCodexUsage,
			chunks: []string{
				`{"response":{"id":"provider-id","model":"returned"}}`,
				`{"response":{"status":"completed","usage":{"input_tokens":12,"output_tokens":3,"input_tokens_details":{"cached_tokens":5}}}}`,
			},
			finishReason: "completed",
		},
		{
			name:               "CodexJSON",
			backend:            "codex",
			extract:            (*proxy).extractCodexUsage,
			chunks:             []string{`{"id":"provider-id","model":"returned","status":"incomplete","incomplete_details":{"reason":"max_output_tokens"},"usage":{"input_tokens":12,"output_tokens":3,"input_tokens_details":{"cached_tokens":5}}}`},
			finishReason:       "incomplete",
			nativeFinishReason: "max_output_tokens",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			obs, idx := beginDispatchedObservation(t, tc.backend)
			p := &proxy{}
			meta := relayMeta{backend: tc.backend, obs: obs}
			for _, chunk := range tc.chunks {
				tc.extract(p, []byte(chunk), meta)
			}
			u := obs.attemptUsages[idx]
			if u == nil {
				t.Fatalf("usage = nil, want populated")
			}
			if u.InputTokens == nil || u.OutputTokens == nil || u.CacheReadTokens == nil {
				t.Fatalf("usage token fields = %+v, want populated", u)
			}
			if got, want := *u.InputTokens, int64(12); got != want {
				t.Errorf("input tokens = %d, want %d", got, want)
			}
			if got, want := *u.OutputTokens, int64(3); got != want {
				t.Errorf("output tokens = %d, want %d", got, want)
			}
			if got, want := *u.CacheReadTokens, int64(5); got != want {
				t.Errorf("cached input tokens = %d, want %d", got, want)
			}
			if u.TotalTokens != nil {
				t.Errorf("total tokens = %v, want nil", u.TotalTokens)
			}
			if got, want := u.ProviderGenerationID, "provider-id"; got != want {
				t.Errorf("provider generation ID = %q, want %q", got, want)
			}
			if got, want := u.ReturnedModel, "returned"; got != want {
				t.Errorf("returned model = %q, want %q", got, want)
			}
			metadata := obs.attemptMetadata[idx]
			if got, want := metadata.FinishReason, tc.finishReason; got != want {
				t.Errorf("finish reason = %q, want %q", got, want)
			}
			if got, want := metadata.NativeFinishReason, tc.nativeFinishReason; got != want {
				t.Errorf("native finish reason = %q, want %q", got, want)
			}
			if tc.backend == string(llm.OpenRouter) {
				if got, want := u.ServingProvider, "route"; got != want {
					t.Errorf("serving provider = %q, want %q", got, want)
				}
			}
		})
	}
}

func TestInferenceEmitPublishesUsageRowsOnly(t *testing.T) {
	var delivered []supermarket.Generation
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got, want := r.Method, http.MethodPost; got != want {
			t.Errorf("method = %q, want %q", got, want)
		}
		if got, want := r.URL.Path, "/generations"; got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
		var generation supermarket.Generation
		if err := json.UnmarshalRead(r.Body, &generation); err != nil {
			t.Errorf("decode generation: %v", err)
		}
		delivered = append(delivered, generation)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	journal := &inferenceJournal{
		traffic: new(inferenceTraffic),
		logger:  slog.New(slog.DiscardHandler),
		publisher: &generationPublisher{
			endpoint: srv.URL + "/generations",
			client:   srv.Client(),
			logger:   slog.New(slog.DiscardHandler),
		},
	}
	obs := journal.begin(time.Unix(1, 0), "host", "session", "openrouter", 0)
	obs.setModel("requested")
	missing := obs.beginAttempt(time.Unix(2, 0))
	obs.stampDispatch(missing, time.Unix(3, 0))
	used := obs.beginAttempt(time.Unix(4, 0))
	obs.stampDispatch(used, time.Unix(5, 0))
	obs.observeMetadata("provider-id", "route", "returned", "stop", "eos")
	total := int64(19)
	obs.setUsage(&inferenceUsage{
		ProviderGenerationID: "provider-id",
		ServingProvider:      "route",
		ReturnedModel:        "returned",
		TotalTokens:          &total,
	})
	obs.emit(time.Unix(6, 0), http.StatusOK)

	if got, want := len(delivered), 1; got != want {
		t.Fatalf("delivered rows = %d, want %d", got, want)
	}
	if got, want := obs.attemptUsages[missing], (*inferenceUsage)(nil); got != want {
		t.Errorf("usage-less attempt = %+v, want nil", got)
	}
	if got, want := delivered[0].UUID, obs.attempts[used].UUID; got != want {
		t.Errorf("UUID = %q, want %q", got, want)
	}
	if got, want := delivered[0].ProviderGenerationID, "provider-id"; got != want {
		t.Errorf("provider generation ID = %q, want %q", got, want)
	}
	if got, want := delivered[0].Model, "returned"; got != want {
		t.Errorf("model = %q, want %q", got, want)
	}
	if delivered[0].TotalTokens == nil || *delivered[0].TotalTokens != total {
		t.Errorf("total tokens = %v, want %d", delivered[0].TotalTokens, total)
	}
	if delivered[0].TotalMillis == nil || *delivered[0].TotalMillis != 5000 {
		t.Errorf("total_millis = %v, want 5000", delivered[0].TotalMillis)
	}
	if delivered[0].FirstOutputMillis != nil {
		t.Errorf("first_output_millis = %v, want nil", delivered[0].FirstOutputMillis)
	}
}

func TestInferenceEmitPopulatesLatency(t *testing.T) {
	var delivered []supermarket.Generation
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var generation supermarket.Generation
		if err := json.UnmarshalRead(r.Body, &generation); err != nil {
			t.Errorf("decode generation: %v", err)
		}
		delivered = append(delivered, generation)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	journal := &inferenceJournal{
		traffic: new(inferenceTraffic),
		logger:  slog.New(slog.DiscardHandler),
		publisher: &generationPublisher{
			endpoint: srv.URL + "/generations",
			client:   srv.Client(),
			logger:   slog.New(slog.DiscardHandler),
		},
	}
	obs := journal.begin(time.Unix(1, 0), "host", "session", "openrouter", 0)
	obs.setModel("model")
	idx := obs.beginAttempt(time.Unix(2, 0))
	obs.stampDispatch(idx, time.Unix(3, 0))
	obs.stampFirstOutput(time.Unix(3, int64(150*time.Millisecond)))
	total := int64(10)
	obs.setUsage(&inferenceUsage{TotalTokens: &total})
	obs.emit(time.Unix(4, 0), http.StatusOK)

	if got, want := len(delivered), 1; got != want {
		t.Fatalf("delivered rows = %d, want %d", got, want)
	}
	if delivered[0].FirstOutputMillis == nil || *delivered[0].FirstOutputMillis != 150 {
		t.Errorf("first_output_millis = %v, want 150", delivered[0].FirstOutputMillis)
	}
	if delivered[0].TotalMillis == nil || *delivered[0].TotalMillis != 3000 {
		t.Errorf("total_millis = %v, want 3000", delivered[0].TotalMillis)
	}
}

func TestRetryUsageStaysWithDispatchAndFinalIDIsRelayed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		obs := newTestInferenceJournal(t).begin(time.Unix(1, 0), "host", "session", "openrouter", 0)
		obs.setModel("requested")
		var calls int
		up := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			status := http.StatusOK
			providerID := "final-provider-id"
			if calls == 1 {
				status = http.StatusInternalServerError
				providerID = "retry-provider-id"
			}
			body := `{"id":"` + providerID + `","model":"returned","choices":[{"finish_reason":"stop","native_finish_reason":"eos"}],"usage":{"prompt_tokens":2,"completion_tokens":1,"total_tokens":3}}`
			header := w.Header()
			header.Set("X-Request-ID", providerID+"-request")
			if calls == 1 {
				header.Set("Content-Type", "text/event-stream")
				body = "data: {\"id\":\"retry-provider-id\",\n" +
					"data: \"model\":\"returned\",\"choices\":[{\"finish_reason\":\"length\",\"native_finish_reason\":\"max_tokens\"}],\"usage\":{\"prompt_tokens\":2,\"completion_tokens\":1,\"total_tokens\":3}}\n\n"
			}
			w.WriteHeader(status)
			if _, err := io.WriteString(w, body); err != nil {
				t.Errorf("write upstream response: %v", err)
			}
		}))
		p, err := testProxy(t, "", up.Client())
		if err != nil {
			t.Fatalf("newProxy: %v", err)
		}
		obs.journal.logger = p.logger
		resp, err := p.inferenceRoundTrip(t.Context(), p.client.Transport, func() (*http.Request, error) {
			return http.NewRequestWithContext(t.Context(), http.MethodPost, "http://provider.test", nil)
		}, "openrouter", obs)
		if err != nil {
			t.Fatalf("inferenceRoundTrip: %v", err)
		}
		w := httptest.NewRecorder()
		p.relayResponse(w, resp, relayMeta{backend: "openrouter", obs: obs}, p.extractUsage)
		obs.emit(time.Unix(7, 0), http.StatusOK)

		if got, want := calls, 2; got != want {
			t.Errorf("calls = %d, want %d", got, want)
		}
		if got, want := len(obs.attempts), 2; got != want {
			t.Fatalf("attempts = %d, want %d", got, want)
		}
		if obs.attempts[0].UUID == obs.attempts[1].UUID {
			t.Errorf("attempt UUIDs = %q, want distinct", obs.attempts[0].UUID)
		}
		if obs.attemptUsages[0] == nil || obs.attemptUsages[1] == nil {
			t.Fatalf("attempt usages = %+v, want both populated", obs.attemptUsages)
		}
		if got, want := obs.attemptUsages[0].ProviderGenerationID, "retry-provider-id"; got != want {
			t.Errorf("retry provider ID = %q, want %q", got, want)
		}
		if got, want := obs.attemptUsages[1].ProviderGenerationID, "final-provider-id"; got != want {
			t.Errorf("final provider ID = %q, want %q", got, want)
		}
		if got, want := obs.attemptMetadata[0].FinishReason, "length"; got != want {
			t.Errorf("attempt 0 finish reason = %q, want %q", got, want)
		}
		if got, want := obs.attemptMetadata[0].NativeFinishReason, "max_tokens"; got != want {
			t.Errorf("attempt 0 native finish reason = %q, want %q", got, want)
		}
		if got, want := obs.attemptMetadata[1].FinishReason, "stop"; got != want {
			t.Errorf("attempt 1 finish reason = %q, want %q", got, want)
		}
		if got, want := obs.attemptMetadata[1].NativeFinishReason, "eos"; got != want {
			t.Errorf("attempt 1 native finish reason = %q, want %q", got, want)
		}
		if got, want := obs.attempts[0].RequestID, "retry-provider-id-request"; got != want {
			t.Errorf("retry request ID = %q, want %q", got, want)
		}
		if got, want := w.Header().Get(llm.GenerationIDHeader), obs.attempts[1].UUID; got != want {
			t.Errorf("generation header = %q, want %q", got, want)
		}
	})
}

func TestTerminalUsageObservationsDeduplicate(t *testing.T) {
	obs, idx := beginDispatchedObservation(t, "openrouter")
	p := &proxy{}
	meta := relayMeta{obs: obs}
	p.extractUsage([]byte(`{"id":"first","usage":{"total_tokens":3}}`), meta)
	p.extractUsage([]byte(`{"id":"last","usage":{"total_tokens":4}}`), meta)
	if got, want := len(obs.attemptUsages), 1; got != want {
		t.Fatalf("usage observations = %d, want %d", got, want)
	}
	if obs.attemptUsages[idx] == nil || obs.attemptUsages[idx].TotalTokens == nil {
		t.Fatalf("terminal usage = %+v, want total tokens", obs.attemptUsages[idx])
	}
	if got, want := obs.attemptUsages[idx].ProviderGenerationID, "last"; got != want {
		t.Errorf("provider generation ID = %q, want %q", got, want)
	}
	if got, want := *obs.attemptUsages[idx].TotalTokens, int64(4); got != want {
		t.Errorf("total tokens = %d, want %d", got, want)
	}
}

func TestObserveResponsePayloadReportsOversizedSSELine(t *testing.T) {
	payload := []byte("data: " + strings.Repeat("x", 16*1024*1024) + "\n\n")
	resp := &http.Response{Header: http.Header{"Content-Type": []string{"text/event-stream"}}}
	err := observeResponsePayload(resp, payload, relayMeta{}, func([]byte, relayMeta) {})
	if err == nil {
		t.Fatal("observeResponsePayload: got nil, want scanner error")
	}
}

func TestRelayResponseExtractsSplitSSEData(t *testing.T) {
	obs, idx := beginDispatchedObservation(t, "openrouter")
	body := "data: {\"id\":\"provider-id\",\r\n" +
		"data: \"usage\":{\"prompt_tokens\":12,\"completion_tokens\":3}}\r\n\r\n"
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
	w := httptest.NewRecorder()
	p := &proxy{logger: slog.New(slog.DiscardHandler)}
	p.relayResponse(w, resp, relayMeta{backend: "openrouter", obs: obs}, p.extractUsage)

	if got, want := w.Body.String(), body; got != want {
		t.Errorf("relayed body = %q, want %q", got, want)
	}
	u := obs.attemptUsages[idx]
	if u == nil {
		t.Fatalf("usage = nil, want populated")
	}
	if u.InputTokens == nil || u.OutputTokens == nil {
		t.Fatalf("usage token fields = %+v, want populated", u)
	}
	if got, want := *u.InputTokens, int64(12); got != want {
		t.Errorf("input tokens = %d, want %d", got, want)
	}
	if got, want := *u.OutputTokens, int64(3); got != want {
		t.Errorf("output tokens = %d, want %d", got, want)
	}
}

func TestGenerationPublishDeadline(t *testing.T) {
	for _, body := range []bool{false, true} {
		name := "BeforeHeaders"
		if body {
			name = "ResponseBody"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					if body {
						w.WriteHeader(http.StatusOK)
						w.(http.Flusher).Flush()
					}
					<-r.Context().Done()
				}))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				publisher := &generationPublisher{
					endpoint: "http://supermarket.test/generations",
					client:   proxyTestClient(srv.Client()),
					logger:   discardLogger(),
				}
				done := make(chan struct{})
				var elapsed time.Duration
				start := time.Now()
				go func() {
					defer close(done)
					publisher.publish(ctx, &supermarket.Generation{UUID: testUUIDA})
					elapsed = time.Since(start)
				}()
				synctest.Wait()
				time.Sleep(3 * time.Second)
				synctest.Wait()
				select {
				case <-done:
				default:
					t.Errorf("publish completed = %t, want %t", false, true)
				}
				cancel()
				<-done
				if got, want := elapsed, 2*time.Second; got != want {
					t.Errorf("elapsed = %v, want %v", got, want)
				}
			})
		})
	}
}
