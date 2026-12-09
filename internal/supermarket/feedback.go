package supermarket

import (
	"bufio"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"patel.codes/llm/internal/debug"
	"patel.codes/llm/internal/security"
	sessionstore "patel.codes/llm/internal/store"
)

type feedbackLog struct {
	mu   sync.Mutex
	file *os.File
	last uint64
	err  error
}

func openFeedbackLog(root string) (*feedbackLog, error) {
	f, err := os.OpenFile(filepath.Join(root, "feedback.jsonl"), os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("supermarket: open feedback: %w", err)
	}
	log := &feedbackLog{file: f}
	if err := log.recover(); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	dir, err := os.Open(root)
	if err != nil {
		return nil, errors.Join(err, f.Close())
	}
	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		return nil, errors.Join(err, f.Close())
	}
	return log, nil
}

func (l *feedbackLog) recover() error {
	reader := bufio.NewReader(l.file)
	var offset int64
	for {
		line, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			if len(line) != 0 {
				if err := l.file.Truncate(offset); err != nil {
					return fmt.Errorf("supermarket: truncate feedback tail: %w", err)
				}
			}
			return l.file.Sync()
		}
		if err != nil {
			return fmt.Errorf("supermarket: read feedback: %w", err)
		}
		var record debug.FeedbackRecord
		if err := json.Unmarshal(line, &record); err != nil {
			return fmt.Errorf("%w: feedback record at byte %d: %w", ErrInvalidRecord, offset, err)
		}
		l.last = record.Seq
		offset += int64(len(line))
	}
}

func validateFeedback(sessionID, feedback string) error {
	if sessionID != "" {
		if err := sessionstore.ValidateSessionID(sessionID); err != nil {
			return fmt.Errorf("%w: feedback session id", ErrInvalidRecord)
		}
	}
	if feedback == "" || !utf8.ValidString(feedback) {
		return fmt.Errorf("%w: feedback text", ErrInvalidRecord)
	}
	return nil
}

// PutFeedback appends a distinct server-sequenced record and syncs it
// before returning.
func (s *Store) PutFeedback(ctx context.Context, f *debug.Feedback) error {
	if err := validateFeedback(f.SessionID, f.Feedback); err != nil {
		return err
	}
	l := s.feedback
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return ErrStoreClosed
	}
	if l.err != nil {
		return l.err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	record := debug.FeedbackRecord{
		Seq:        l.last + 1,
		ReceivedAt: time.Now().UTC().Format(time.RFC3339Nano),
		SessionID:  f.SessionID,
		Feedback:   f.Feedback,
	}
	line, err := json.Marshal(&record)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	_, err = l.file.Write(line)
	if err == nil {
		err = l.file.Sync()
	}
	if err != nil {
		l.err = fmt.Errorf("supermarket: append feedback: %w", err)
		return l.err
	}
	l.last = record.Seq
	return nil
}

// Feedback returns up to limit records in ascending sequence order after the
// exclusive cursor.
func (s *Store) Feedback(ctx context.Context, after uint64, limit int) ([]debug.FeedbackRecord, error) {
	l := s.feedback
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil, ErrStoreClosed
	}
	if l.err != nil {
		return nil, l.err
	}
	records := make([]debug.FeedbackRecord, 0)
	reader := bufio.NewReader(io.NewSectionReader(l.file, 0, math.MaxInt64))
	for len(records) < limit {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		line, err := reader.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("supermarket: read feedback: %w", err)
		}
		var record debug.FeedbackRecord
		if err := json.Unmarshal(line, &record); err != nil {
			return nil, fmt.Errorf("supermarket: decode feedback: %w", err)
		}
		if record.Seq > after {
			records = append(records, record)
		}
	}
	return records, nil
}

func (l *feedbackLog) close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	err := l.file.Close()
	l.file = nil
	return err
}

const (
	defaultFeedbackLimit = 100
	maxFeedbackLimit     = 1000
)

func (h *handlers) routeFeedback(untrusted *http.ServeMux) {
	untrusted.HandleFunc("POST /feedback", h.serveFeedbackIngest)
	untrusted.HandleFunc("GET /feedback", h.serveFeedback)
}

func (h *handlers) serveFeedbackIngest(w http.ResponseWriter, r *http.Request) {
	body, err := security.ReadAllLimited(r.Body, debug.MaxFeedbackRequestBytes)
	if err != nil {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	var feedback debug.Feedback
	if !utf8.Valid(body) || json.Unmarshal(body, &feedback) != nil {
		http.Error(w, "invalid feedback", http.StatusBadRequest)
		return
	}
	if err := h.store.PutFeedback(r.Context(), &feedback); err != nil {
		if errors.Is(err, ErrInvalidRecord) {
			http.Error(w, "invalid feedback", http.StatusBadRequest)
			return
		}
		h.logger.Error("feedback ingest", "session_id", feedback.SessionID, "err", err)
		http.Error(w, "feedback ingest failed", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *handlers) serveFeedback(w http.ResponseWriter, r *http.Request) {
	var after uint64
	if raw := r.URL.Query().Get("after"); raw != "" {
		parsed, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			http.Error(w, "invalid after", http.StatusBadRequest)
			return
		}
		after = parsed
	}
	limit, err := queryLimit(r, "limit", defaultFeedbackLimit, maxFeedbackLimit)
	if err != nil {
		http.Error(w, "invalid limit", http.StatusBadRequest)
		return
	}
	feedback, err := h.store.Feedback(r.Context(), after, limit)
	if err != nil {
		h.logger.Error("feedback lookup", "err", err)
		http.Error(w, "feedback lookup failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson")
	encoder := jsontext.NewEncoder(w)
	for _, record := range feedback {
		if err := json.MarshalEncode(encoder, &record); err != nil {
			h.logger.Error("feedback response", "err", err)
			return
		}
	}
}
