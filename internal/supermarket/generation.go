package supermarket

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"uuid"
)

const generationSchema = `
CREATE TABLE IF NOT EXISTS generations (
    uuid                    TEXT PRIMARY KEY NOT NULL,
    created_at_millis       INTEGER NOT NULL,
    session_id              TEXT NOT NULL,
    requesting_host         TEXT NOT NULL,
    backend                 TEXT NOT NULL,
    model                   TEXT NOT NULL,
    provider_generation_id  TEXT,
    serving_provider        TEXT,
    input_tokens            INTEGER,
    output_tokens           INTEGER,
    total_tokens            INTEGER,
    cached_input_tokens     INTEGER,
    cache_write_tokens      INTEGER,
    reasoning_tokens        INTEGER,
    input_audio_tokens      INTEGER,
    input_video_tokens      INTEGER,
    output_audio_tokens     INTEGER,
    output_image_tokens     INTEGER,
    first_output_millis         INTEGER,
    total_millis                INTEGER
) STRICT;
CREATE INDEX IF NOT EXISTS generations_session ON generations(session_id, created_at_millis);
CREATE INDEX IF NOT EXISTS generations_host ON generations(requesting_host, created_at_millis);
CREATE INDEX IF NOT EXISTS generations_provider_generation ON generations(backend, provider_generation_id);
CREATE TABLE IF NOT EXISTS generation_metadata (
    singleton             INTEGER PRIMARY KEY CHECK (singleton = 1),
    lifetime_start_millis INTEGER NOT NULL
) STRICT;
`

// Generation is one provider-reported
// inference observation.
type Generation struct {
	UUID                 string `json:"uuid"`
	CreatedAtMillis      int64  `json:"created_at_millis"`
	SessionID            string `json:"session_id"`
	RequestingHost       string `json:"requesting_host"`
	Backend              string `json:"backend"`
	Model                string `json:"model"`
	ProviderGenerationID string `json:"provider_generation_id,omitempty"`
	ServingProvider      string `json:"serving_provider,omitempty"`
	InputTokens          *int64 `json:"input_tokens"`
	OutputTokens         *int64 `json:"output_tokens"`
	TotalTokens          *int64 `json:"total_tokens"`
	CachedInputTokens    *int64 `json:"cached_input_tokens"`
	CacheWriteTokens     *int64 `json:"cache_write_tokens"`
	ReasoningTokens      *int64 `json:"reasoning_tokens"`
	InputAudioTokens     *int64 `json:"input_audio_tokens"`
	InputVideoTokens     *int64 `json:"input_video_tokens"`
	OutputAudioTokens    *int64 `json:"output_audio_tokens"`
	OutputImageTokens    *int64 `json:"output_image_tokens"`
	FirstOutputMillis    *int64 `json:"first_output_millis"`
	TotalMillis          *int64 `json:"total_millis"`
}

// UsageTotals is a provider-reported
// sum. A nil field means no retained
// generation reported that field.
// Partial names identify sums that omit
// one or more generations where that
// field was absent.
type UsageTotals struct {
	InputTokens       *int64   `json:"input_tokens"`
	OutputTokens      *int64   `json:"output_tokens"`
	TotalTokens       *int64   `json:"total_tokens"`
	CachedInputTokens *int64   `json:"cached_input_tokens"`
	CacheWriteTokens  *int64   `json:"cache_write_tokens"`
	ReasoningTokens   *int64   `json:"reasoning_tokens"`
	InputAudioTokens  *int64   `json:"input_audio_tokens"`
	InputVideoTokens  *int64   `json:"input_video_tokens"`
	OutputAudioTokens *int64   `json:"output_audio_tokens"`
	OutputImageTokens *int64   `json:"output_image_tokens"`
	Partial           []string `json:"partial,omitempty"`
}

// UsageResponse contains one session sum
// and the retained lifetime sum.
type UsageResponse struct {
	Session             UsageTotals  `json:"session"`
	Host                *UsageTotals `json:"host,omitzero"`
	Lifetime            UsageTotals  `json:"lifetime"`
	LifetimeStartMillis int64        `json:"lifetime_start_millis"`
}

func (g *Generation) validate() error {
	id, err := uuid.Parse(g.UUID)
	if err != nil || id[6]>>4 != 7 {
		return fmt.Errorf("%w: uuid", ErrInvalidRecord)
	}
	if g.CreatedAtMillis <= 0 || g.SessionID == "" || g.RequestingHost == "" || g.Backend == "" || g.Model == "" {
		return fmt.Errorf("%w: required generation field", ErrInvalidRecord)
	}
	for _, n := range []*int64{g.InputTokens, g.OutputTokens, g.TotalTokens, g.CachedInputTokens, g.CacheWriteTokens, g.ReasoningTokens, g.InputAudioTokens, g.InputVideoTokens, g.OutputAudioTokens, g.OutputImageTokens} {
		if n != nil && *n < 0 {
			return fmt.Errorf("%w: negative token count", ErrInvalidRecord)
		}
	}
	for _, n := range []*int64{g.FirstOutputMillis, g.TotalMillis} {
		if n != nil && *n < 0 {
			return fmt.Errorf("%w: negative latency", ErrInvalidRecord)
		}
	}
	return nil
}

// PutGeneration records g idempotently by its Yah UUID.
func (s *Store) PutGeneration(ctx context.Context, g *Generation) error {
	if err := g.validate(); err != nil {
		return err
	}
	_, err := s.writer.ExecContext(ctx, `INSERT INTO generations (
		uuid, created_at_millis, session_id, requesting_host, backend, model,
		provider_generation_id, serving_provider, input_tokens, output_tokens,
		total_tokens, cached_input_tokens, cache_write_tokens, reasoning_tokens,
		input_audio_tokens, input_video_tokens, output_audio_tokens, output_image_tokens,
		first_output_millis, total_millis
	) VALUES (?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	ON CONFLICT(uuid) DO NOTHING`,
		g.UUID, g.CreatedAtMillis, g.SessionID, g.RequestingHost, g.Backend, g.Model,
		g.ProviderGenerationID, g.ServingProvider, g.InputTokens, g.OutputTokens,
		g.TotalTokens, g.CachedInputTokens, g.CacheWriteTokens, g.ReasoningTokens,
		g.InputAudioTokens, g.InputVideoTokens, g.OutputAudioTokens, g.OutputImageTokens,
		g.FirstOutputMillis, g.TotalMillis)
	if err != nil {
		return fmt.Errorf("supermarket: insert generation: %w", err)
	}
	return nil
}

// Generation returns one generation by Yah UUID.
func (s *Store) Generation(ctx context.Context, id string) (*Generation, error) {
	g := new(Generation)
	err := s.reader.QueryRowContext(ctx, `SELECT uuid, created_at_millis, session_id,
		requesting_host, backend, model, COALESCE(provider_generation_id, ''),
		COALESCE(serving_provider, ''), input_tokens, output_tokens, total_tokens,
		cached_input_tokens, cache_write_tokens, reasoning_tokens, input_audio_tokens,
		input_video_tokens, output_audio_tokens, output_image_tokens,
		first_output_millis, total_millis
		FROM generations WHERE uuid = ?`, id).Scan(
		&g.UUID, &g.CreatedAtMillis, &g.SessionID, &g.RequestingHost, &g.Backend,
		&g.Model, &g.ProviderGenerationID, &g.ServingProvider, &g.InputTokens,
		&g.OutputTokens, &g.TotalTokens, &g.CachedInputTokens, &g.CacheWriteTokens,
		&g.ReasoningTokens, &g.InputAudioTokens, &g.InputVideoTokens,
		&g.OutputAudioTokens, &g.OutputImageTokens,
		&g.FirstOutputMillis, &g.TotalMillis)
	if err != nil {
		return nil, err
	}
	return g, nil
}

func (s *Store) Usage(ctx context.Context, session, host string) (*UsageResponse, error) {
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("supermarket: begin usage query: %w", err)
	}
	defer tx.Rollback()
	sessionTotals, err := sumUsage(ctx, tx, "session_id = ?", session)
	if err != nil {
		return nil, err
	}
	lifetime, err := sumUsage(ctx, tx, "created_at_millis >= ?", s.lifetimeStartMillis)
	if err != nil {
		return nil, err
	}
	response := &UsageResponse{
		Session:             sessionTotals,
		Lifetime:            lifetime,
		LifetimeStartMillis: s.lifetimeStartMillis,
	}
	if host != "" {
		totals, err := sumUsage(ctx, tx, "requesting_host = ?", host)
		if err != nil {
			return nil, err
		}
		response.Host = &totals
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("supermarket: commit usage query: %w", err)
	}
	return response, nil
}

func sumUsage(ctx context.Context, tx *sql.Tx, where string, args ...any) (UsageTotals, error) {
	usageColumns := [...]string{
		"input_tokens", "output_tokens", "total_tokens", "cached_input_tokens",
		"cache_write_tokens", "reasoning_tokens", "input_audio_tokens",
		"input_video_tokens", "output_audio_tokens", "output_image_tokens",
	}
	parts := []string{"COUNT(*)"}
	for _, column := range usageColumns {
		parts = append(parts, "SUM("+column+")", "COUNT("+column+")")
	}
	query := "SELECT " + strings.Join(parts, ", ") + " FROM generations"
	row := tx.QueryRowContext(ctx, query+" WHERE "+where, args...)
	var rows int64
	values := make([]*int64, len(usageColumns))
	known := make([]int64, len(usageColumns))
	dests := []any{&rows}
	for i := range usageColumns {
		dests = append(dests, &values[i], &known[i])
	}
	if err := row.Scan(dests...); err != nil {
		return UsageTotals{}, fmt.Errorf("supermarket: sum usage: %w", err)
	}
	result := UsageTotals{
		InputTokens: values[0], OutputTokens: values[1], TotalTokens: values[2],
		CachedInputTokens: values[3], CacheWriteTokens: values[4], ReasoningTokens: values[5],
		InputAudioTokens: values[6], InputVideoTokens: values[7], OutputAudioTokens: values[8], OutputImageTokens: values[9],
	}
	for i, count := range known {
		if count > 0 && count < rows {
			result.Partial = append(result.Partial, usageColumns[i])
		}
	}
	return result, nil
}

func isNotFound(err error) bool { return errors.Is(err, sql.ErrNoRows) }
