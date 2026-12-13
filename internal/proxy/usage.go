package proxy

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"patel.codes/llm/internal/supermarket"
)

const generationPublishTimeout = 2 * time.Second

type generationPublisher struct {
	endpoint string
	client   *http.Client
	logger   *slog.Logger
}

func (p *generationPublisher) publish(ctx context.Context, generation *supermarket.Generation) {
	ctx, cancel := context.WithTimeout(ctx, generationPublishTimeout)
	defer cancel()
	body, err := json.Marshal(generation)
	if err != nil {
		p.logger.Error("marshal generation", "uuid", generation.UUID, "err", err)
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(body))
	if err != nil {
		p.logger.Error("create generation delivery", "uuid", generation.UUID, "err", err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		p.logger.Warn("deliver generation", "uuid", generation.UUID, "err", err)
		return
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		p.logger.Warn("drain generation delivery", "uuid", generation.UUID, "err", err)
	}
	if resp.StatusCode != http.StatusNoContent {
		p.logger.Warn("deliver generation", "uuid", generation.UUID, "status", resp.StatusCode)
	}
}

func generationEndpoint(address string) string {
	return (&url.URL{
		Scheme: "http",
		Host:   address,
		Path:   "/generations",
	}).String()
}
