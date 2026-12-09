package supermarket

import (
	"bufio"
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"patel.codes/llm/internal/debug"
)

func TestFeedbackRestartAndPagination(t *testing.T) {
	root, spool := t.TempDir(), t.TempDir()
	path := filepath.Join(root, "feedback.jsonl")
	seed := "{\"seq\":1,\"received_at\":\"2026-11-15T12:00:00Z\",\"feedback\":\"This feedback was produced by a human.\\nSeed λ\"}\n" +
		"{\"seq\":2,\"received_at\":\"2020-01-01T00:00:00.123Z\",\"feedback\":\"older time, later sequence\"}\n"
	if err := os.WriteFile(path, []byte(seed+`{"seq":3,"feedback":"unfinished`), 0o600); err != nil {
		t.Fatalf("seed log: %v", err)
	}
	s, err := newStore(t.Context(), root, spool)
	if err != nil {
		t.Fatalf("newStore: %v", err)
	}
	for range 2 {
		if err := s.PutFeedback(t.Context(), &debug.Feedback{Feedback: "identical\ntext λ"}); err != nil {
			t.Fatalf("PutFeedback: %v", err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := s.PutFeedback(t.Context(), &debug.Feedback{Feedback: "closed"}); !errors.Is(err, ErrStoreClosed) {
		t.Errorf("closed append error = %v, want %v", err, ErrStoreClosed)
	}
	if _, err := s.Feedback(t.Context(), 0, 1); !errors.Is(err, ErrStoreClosed) {
		t.Errorf("closed read error = %v, want %v", err, ErrStoreClosed)
	}
	s, err = newStore(t.Context(), root, spool)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	if err := s.PutFeedback(t.Context(), &debug.Feedback{Feedback: "after restart"}); err != nil {
		t.Fatalf("PutFeedback after restart: %v", err)
	}
	var (
		after   uint64
		records []debug.FeedbackRecord
	)
	for {
		page, err := s.Feedback(t.Context(), after, 2)
		if err != nil {
			t.Fatalf("Feedback: %v", err)
		}
		if len(page) == 0 {
			break
		}
		records = append(records, page...)
		after = page[len(page)-1].Seq
	}
	if got, want := len(records), 5; got != want {
		t.Fatalf("records = %d, want %d", got, want)
	}
	for i, record := range records {
		if got, want := record.Seq, uint64(i+1); got != want {
			t.Errorf("sequence = %d, want %d", got, want)
		}
		if _, err := time.Parse(time.RFC3339Nano, record.ReceivedAt); err != nil || !strings.HasSuffix(record.ReceivedAt, "Z") {
			t.Errorf("timestamp = %q, want RFC3339 UTC", record.ReceivedAt)
		}
	}
	if got, want := records[2].Feedback, "identical\ntext λ"; got != want {
		t.Errorf("feedback = %q, want %q", got, want)
	}
	if records[2].Feedback != records[3].Feedback {
		t.Errorf("duplicate feedback = %q, want %q", records[3].Feedback, records[2].Feedback)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if !bytes.HasPrefix(data, []byte(seed)) {
		t.Errorf("log prefix = %q, want original seed %q", data, seed)
	}
	if got, want := bytes.Count(data, []byte{'\n'}), 5; got != want {
		t.Errorf("physical lines = %d, want %d", got, want)
	}
}

func TestFeedbackServesLargeSeed(t *testing.T) {
	root := t.TempDir()
	want := debug.FeedbackRecord{
		Seq:        1,
		ReceivedAt: "2026-11-15T12:00:00Z",
		Feedback:   strings.Repeat("x", 65<<20),
	}
	file, err := os.Create(filepath.Join(root, "feedback.jsonl"))
	if err != nil {
		t.Fatalf("create seed: %v", err)
	}
	if err := errors.Join(json.MarshalEncode(jsontext.NewEncoder(file), &want), file.Close()); err != nil {
		t.Fatalf("write seed: %v", err)
	}
	s, err := newStore(t.Context(), root, t.TempDir())
	if err != nil {
		t.Fatalf("newStore: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	h := &handlers{store: s, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	mux := http.NewServeMux()
	h.routeFeedback(mux)
	server := httptest.NewTestServer(t, mux)
	got := getSingleFeedbackRecord(t, server, "?after=0&limit=1")
	if got.Feedback != want.Feedback {
		t.Errorf("feedback: got %d bytes, want original %d-byte text", len(got.Feedback), len(want.Feedback))
	}
	got.Feedback = ""
	want.Feedback = ""
	if got != want {
		t.Errorf("record metadata = %+v, want %+v", got, want)
	}
}

func getSingleFeedbackRecord(t *testing.T, server *httptest.Server, query string) debug.FeedbackRecord {
	t.Helper()
	client := server.Client()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL+"/feedback"+query, nil)
	if err != nil {
		t.Fatalf("build GET /feedback%s: %v", query, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET /feedback%s: %v", query, err)
	}
	defer resp.Body.Close()
	if got, want := resp.StatusCode, http.StatusOK; got != want {
		t.Fatalf("GET /feedback%s status = %d, want %d", query, got, want)
	}
	if got, want := resp.Header.Get("Content-Type"), "application/x-ndjson"; got != want {
		t.Errorf("GET /feedback%s Content-Type = %q, want %q", query, got, want)
	}
	reader := bufio.NewReader(resp.Body)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read newline-terminated feedback record: %v", err)
	}
	var record debug.FeedbackRecord
	if err := json.Unmarshal(line, &record); err != nil {
		t.Fatalf("decode feedback record: %v", err)
	}
	if _, err := reader.ReadByte(); !errors.Is(err, io.EOF) {
		t.Errorf("read after single feedback record error = %v, want %v", err, io.EOF)
	}
	return record
}

func TestFeedbackSeedValidation(t *testing.T) {
	root := t.TempDir()
	data := []byte(`{"seq":1` + "\n")
	path := filepath.Join(root, "feedback.jsonl")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	s, err := newStore(t.Context(), root, t.TempDir())
	if err == nil {
		s.Close()
		t.Fatal("newStore error = nil, want invalid seed")
	}
	if !errors.Is(err, ErrInvalidRecord) {
		t.Errorf("newStore error = %v, want %v", err, ErrInvalidRecord)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read seed: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Errorf("seed = %q, want unchanged %q", got, data)
	}
}

func TestFeedbackConcurrentAppend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newTestStore(t)
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() {
				if err := s.PutFeedback(t.Context(), &debug.Feedback{Feedback: "same"}); err != nil {
					t.Errorf("PutFeedback: %v", err)
				}
			})
		}
		wg.Wait()
		records, err := s.Feedback(t.Context(), 0, 100)
		if err != nil {
			t.Fatalf("Feedback: %v", err)
		}
		if got, want := len(records), 20; got != want {
			t.Fatalf("records = %d, want %d", got, want)
		}
		for i, record := range records {
			if got, want := record.Seq, uint64(i+1); got != want {
				t.Errorf("sequence = %d, want %d", got, want)
			}
		}
	})
}

func TestPutFeedbackValidation(t *testing.T) {
	s := newTestStore(t)
	for _, feedback := range []debug.Feedback{{}, {SessionID: "bad", Feedback: "text"}, {Feedback: "\xff"}} {
		if err := s.PutFeedback(t.Context(), &feedback); !errors.Is(err, ErrInvalidRecord) {
			t.Errorf("PutFeedback error = %v, want %v", err, ErrInvalidRecord)
		}
	}
	for _, feedback := range []debug.Feedback{{Feedback: " "}, {SessionID: "018f1e2d-3c4b-7a69-8f0e-1d2c3b4a5f60", Feedback: "text"}} {
		if err := s.PutFeedback(t.Context(), &feedback); err != nil {
			t.Errorf("PutFeedback: %v", err)
		}
	}
}

func TestFeedbackRoutes(t *testing.T) {
	s := newTestStore(t)
	h := &handlers{store: s, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	mux := http.NewServeMux()
	h.routeFeedback(mux)
	for _, tc := range []struct {
		name, method, target, body string
		status                     int
	}{
		{"InvalidJSON", "POST", "/feedback", `{`, http.StatusBadRequest},
		{"InvalidSession", "POST", "/feedback", `{"session_id":"bad","feedback":"text"}`, http.StatusBadRequest},
		{"EmptyFeedback", "POST", "/feedback", `{"feedback":""}`, http.StatusBadRequest},
		{"Oversize", "POST", "/feedback", strings.Repeat("x", debug.MaxFeedbackRequestBytes+1), http.StatusRequestEntityTooLarge},
		{"InvalidAfter", "GET", "/feedback?after=invalid", "", http.StatusBadRequest},
		{"NegativeAfter", "GET", "/feedback?after=-1", "", http.StatusBadRequest},
		{"InvalidLimit", "GET", "/feedback?limit=0", "", http.StatusBadRequest},
		{"LargeLimit", "GET", "/feedback?limit=1001", "", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body)))
			if got, want := w.Code, tc.status; got != want {
				t.Errorf("status = %d, want %d", got, want)
			}
		})
	}
	server := httptest.NewTestServer(t, mux)
	for range 3 {
		if err := debug.PostFeedback(t.Context(), server.Client(), server.URL+"/feedback", debug.Feedback{Feedback: "same\ntext"}); err != nil {
			t.Fatalf("PostFeedback: %v", err)
		}
	}
	pageRecord := getSingleFeedbackRecord(t, server, "?after=1&limit=1")
	if got, want := pageRecord.Seq, uint64(2); got != want {
		t.Errorf("page sequence = %d, want %d", got, want)
	}
	if got, want := pageRecord.Feedback, "same\ntext"; got != want {
		t.Errorf("page feedback = %q, want %q", got, want)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest("GET", "/feedback", nil))
	if got, want := w.Header().Get("Content-Type"), "application/x-ndjson"; got != want {
		t.Errorf("Content-Type = %q, want %q", got, want)
	}
	if got, want := bytes.Count(w.Body.Bytes(), []byte{'\n'}), 3; got != want {
		t.Errorf("response lines = %d, want %d", got, want)
	}
	var record debug.FeedbackRecord
	if err := json.UnmarshalDecode(jsontext.NewDecoder(w.Body), &record); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got, want := record.Seq, uint64(1); got != want {
		t.Errorf("first sequence = %d, want %d", got, want)
	}
}

func TestFeedbackHTTPStreamWire(t *testing.T) {
	h, mux, _ := testHandlers(t)
	h.routeFeedback(mux)
	server := httptest.NewTestServer(t, mux)
	for _, body := range []string{`{"feedback":"first\nline"}`, `{"feedback":"second"}`} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://supermarket.test/feedback", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Fatal(err)
		}
		if got, want := resp.StatusCode, http.StatusNoContent; got != want {
			t.Fatalf("ingest status = %d, want %d", got, want)
		}
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://supermarket.test/feedback", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got, want := resp.Header.Get("Content-Type"), "application/x-ndjson"; got != want {
		t.Errorf("content type = %s, want %s", got, want)
	}
	scanner := bufio.NewScanner(resp.Body)
	for i, want := range []string{"first\nline", "second"} {
		if !scanner.Scan() {
			t.Fatalf("missing record %d: %v", i+1, scanner.Err())
		}
		var wire struct {
			Seq      uint64 `json:"seq"`
			Feedback string `json:"feedback"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &wire); err != nil {
			t.Fatal(err)
		}
		if got := wire.Seq; got != uint64(i+1) {
			t.Errorf("sequence = %d, want %d", got, i+1)
		}
		if got := wire.Feedback; got != want {
			t.Errorf("feedback = %q, want %q", got, want)
		}
	}
	if scanner.Scan() {
		t.Errorf("extra record = %s", scanner.Bytes())
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
}
