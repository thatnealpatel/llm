package supermarket

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"patel.codes/llm/internal/security"
)

const claudeSchema = `
CREATE TABLE IF NOT EXISTS claude_requests (
    requesting_host         TEXT NOT NULL,
    session_id              TEXT NOT NULL,
    request_id              TEXT PRIMARY KEY,
    created_at_millis       INTEGER NOT NULL,
    prompt_id               TEXT,
    model                   TEXT,
    speed                   TEXT,
    effort                  TEXT,
    query_source            TEXT,
    uncached_input_tokens   INTEGER,
    output_tokens           INTEGER,
    cached_input_tokens     INTEGER,
    cache_write_tokens      INTEGER,
    cache_write_5m_tokens   INTEGER,
    cache_write_1h_tokens   INTEGER,
    cost_usd_micros         INTEGER NOT NULL,
    first_output_millis     INTEGER,
    total_millis            INTEGER
) STRICT, WITHOUT ROWID;
`

func (h *handlers) routeClaude(mux *http.ServeMux) {
	mux.HandleFunc("POST /claude/logs", h.serveClaudeLogs)
	mux.HandleFunc("GET /claude/usage", h.serveClaudeUsage)
	mux.HandleFunc("POST /claude/quota", h.publishClaudeQuota)
	mux.HandleFunc("GET /claude/quota", h.serveClaudeQuota)
}

func (h *handlers) publishClaudeQuota(w http.ResponseWriter, r *http.Request) {
	body, err := security.ReadAllLimited(r.Body, 128)
	var quota *float64
	if err != nil || json.Unmarshal(body, &quota) != nil || quota == nil || *quota < 0 || *quota > 100 {
		h.logger.Error("expected a Claude quota number between 0 and 100")
		http.Error(w, "expected a JSON number between 0 and 100", http.StatusBadRequest)
		return
	}
	h.claudeQuota.Store(quota)
	w.WriteHeader(http.StatusNoContent)
}

func (h *handlers) serveClaudeQuota(w http.ResponseWriter, _ *http.Request) {
	quota := h.claudeQuota.Load()
	if quota == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, *quota)
}

func (h *handlers) serveClaudeLogs(w http.ResponseWriter, r *http.Request) {
	select {
	case h.logs <- struct{}{}:
	case <-r.Context().Done():
		return
	}
	defer func() { <-h.logs }()

	body, err := security.ReadAllLimited(r.Body, security.MaxLogBody)
	if err != nil {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
		return
	}
	requests, err := h.parseClaudeRequests(body)
	if err != nil {
		h.logger.Error("parse Claude logs", "err", err)
		http.Error(w, "invalid OTLP logs", http.StatusBadRequest)
		return
	}
	if len(requests) != 0 {
		if err := h.store.putClaudeRequests(r.Context(), h.resolvePeer(r), requests); err != nil {
			h.logger.Error("store Claude requests", "err", err)
			http.Error(w, "store failed", http.StatusInternalServerError)
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte("{}"))
}

func (h *handlers) parseClaudeRequests(body []byte) ([][]any, error) {
	var logs otlpLogs
	if err := json.Unmarshal(body, &logs); err != nil {
		return nil, err
	}
	var requests [][]any
	for _, rl := range logs.ResourceLogs {
		for _, sl := range rl.ScopeLogs {
			for _, record := range sl.LogRecords {
				if record.Body.String != "claude_code.api_request" {
					continue
				}
				row, err := record.claudeRow()
				if err != nil {
					h.logger.Warn("skip invalid Claude request", "err", err)
					continue
				}
				requests = append(requests, row)
			}
		}
	}
	return requests, nil
}

type otlpLogs struct {
	ResourceLogs []struct {
		ScopeLogs []struct {
			LogRecords []otlpLogRecord `json:"logRecords"`
		} `json:"scopeLogs"`
	} `json:"resourceLogs"`
}

type otlpLogRecord struct {
	TimeUnixNano int64 `json:"timeUnixNano,string"`
	Body         struct {
		String string `json:"stringValue"`
	} `json:"body"`
	Attributes []struct {
		Key   string    `json:"key"`
		Value otlpValue `json:"value"`
	} `json:"attributes"`
}

type otlpValue struct {
	String *string `json:"stringValue"`
	Int    *int64  `json:"intValue"`
}

var (
	claudeTextAttrs = []string{"session.id", "request_id", "prompt.id", "model", "speed", "effort", "query_source"}
	claudeIntAttrs  = []string{"input_tokens", "output_tokens", "cache_read_tokens", "cache_creation_tokens",
		"cache_creation_5m_tokens", "cache_creation_1h_tokens", "cost_usd_micros", "ttft_ms", "duration_ms"}
)

func (r *otlpLogRecord) claudeRow() ([]any, error) {
	attrs := make(map[string]otlpValue, len(r.Attributes))
	for _, a := range r.Attributes {
		attrs[a.Key] = a.Value
	}
	if attrs["session.id"].String == nil || attrs["request_id"].String == nil || attrs["cost_usd_micros"].Int == nil {
		return nil, ErrInvalidRecord
	}
	row := []any{r.TimeUnixNano / int64(time.Millisecond)}
	for _, k := range claudeTextAttrs {
		row = append(row, attrs[k].String)
	}
	for _, k := range claudeIntAttrs {
		row = append(row, attrs[k].Int)
	}
	return row, nil
}

func (s *Store) putClaudeRequests(ctx context.Context, host string, requests [][]any) error {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("supermarket: begin Claude insert: %w", err)
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO claude_requests (
		requesting_host, created_at_millis, session_id, request_id, prompt_id, model, speed, effort, query_source,
		uncached_input_tokens, output_tokens, cached_input_tokens, cache_write_tokens,
		cache_write_5m_tokens, cache_write_1h_tokens, cost_usd_micros, first_output_millis, total_millis
	) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(request_id) DO NOTHING`)
	if err != nil {
		return fmt.Errorf("supermarket: prepare Claude insert: %w", err)
	}
	defer stmt.Close()
	for _, row := range requests {
		if _, err := stmt.ExecContext(ctx, append([]any{host}, row...)...); err != nil {
			return fmt.Errorf("supermarket: insert Claude request: %w", err)
		}
	}
	return tx.Commit()
}

func (h *handlers) serveClaudeUsage(w http.ResponseWriter, r *http.Request) {
	usage, err := h.store.claudeUsage(r.Context(), time.Now())
	if err != nil {
		h.logger.Error("query Claude usage", "err", err)
		http.Error(w, "usage query failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, usage)
}

func readClaudeCostCorrection(path string) (int64, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	usd, err := strconv.ParseFloat(strings.TrimSpace(string(data)), 64)
	return int64(math.Round(usd * 1e6)), err
}

func (s *Store) claudeUsage(ctx context.Context, now time.Time) (claudeUsage, error) {
	const day = 24 * time.Hour
	rows, err := s.reader.QueryContext(ctx, `SELECT CASE
		WHEN created_at_millis >= ? THEN 0
		WHEN created_at_millis >= ? THEN 1
		WHEN created_at_millis >= ? THEN 2
		ELSE 3
	END AS bucket,
		COALESCE(SUM(cost_usd_micros), 0),
		COALESCE(SUM(uncached_input_tokens), 0),
		COALESCE(SUM(output_tokens), 0),
		COALESCE(SUM(cached_input_tokens), 0),
		COALESCE(SUM(cache_write_tokens), 0),
		COALESCE(SUM(cache_write_5m_tokens), 0),
		COALESCE(SUM(cache_write_1h_tokens), 0)
	FROM claude_requests GROUP BY bucket`,
		now.Add(-day).UnixMilli(), now.Add(-7*day).UnixMilli(), now.Add(-30*day).UnixMilli(),
	)
	if err != nil {
		return claudeUsage{}, fmt.Errorf("supermarket: sum Claude usage: %w", err)
	}
	defer rows.Close()
	var buckets [4]struct {
		micros int64
		counts claudeTokenUsage
	}
	for rows.Next() {
		var (
			id     int
			micros int64
			counts claudeTokenUsage
		)
		if err := rows.Scan(&id, &micros, &counts.UncachedInput, &counts.Output, &counts.CachedInput,
			&counts.CacheWrite, &counts.CacheWrite5m, &counts.CacheWrite1h); err != nil {
			return claudeUsage{}, fmt.Errorf("supermarket: scan Claude usage: %w", err)
		}
		buckets[id].micros = micros
		buckets[id].counts = counts
	}
	if err := rows.Err(); err != nil {
		return claudeUsage{}, fmt.Errorf("supermarket: sum Claude usage: %w", err)
	}
	var usage claudeUsage
	usd := [...]*string{&usage.USD.OneDay, &usage.USD.SevenDays, &usage.USD.ThirtyDays, &usage.USD.All}
	tokens := [...]*claudeTokenUsage{&usage.Tokens.OneDay, &usage.Tokens.SevenDays, &usage.Tokens.ThirtyDays, &usage.Tokens.All}
	var (
		micros int64
		counts claudeTokenUsage
	)
	for i, b := range buckets {
		micros += b.micros
		counts.UncachedInput += b.counts.UncachedInput
		counts.Output += b.counts.Output
		counts.CachedInput += b.counts.CachedInput
		counts.CacheWrite += b.counts.CacheWrite
		counts.CacheWrite5m += b.counts.CacheWrite5m
		counts.CacheWrite1h += b.counts.CacheWrite1h
		if i == 3 {
			micros += s.claudeCostCorrectionMicros
		}
		counts.Input = counts.UncachedInput + counts.CachedInput + counts.CacheWrite
		*usd[i] = formatUSDMicros(micros)
		*tokens[i] = counts
	}
	return usage, nil
}

func formatUSDMicros(micros int64) string {
	return fmt.Sprintf("%d.%06d", micros/1_000_000, micros%1_000_000)
}

type claudeUsage struct {
	USD    claudeUSDWindows   `json:"usd"`
	Tokens claudeTokenWindows `json:"tokens"`
}

type claudeUSDWindows struct {
	OneDay     string `json:"1d"`
	SevenDays  string `json:"7d"`
	ThirtyDays string `json:"30d"`
	All        string `json:"all"`
}

type claudeTokenWindows struct {
	OneDay     claudeTokenUsage `json:"1d"`
	SevenDays  claudeTokenUsage `json:"7d"`
	ThirtyDays claudeTokenUsage `json:"30d"`
	All        claudeTokenUsage `json:"all"`
}

type claudeTokenUsage struct {
	Input         int64 `json:"input"`
	Output        int64 `json:"output"`
	UncachedInput int64 `json:"uncached_input"`
	CachedInput   int64 `json:"cached_input"`
	CacheWrite    int64 `json:"cache_write"`
	CacheWrite5m  int64 `json:"cache_write_5m"`
	CacheWrite1h  int64 `json:"cache_write_1h"`
}
