package debug

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"

	"patel.codes/llm/internal/yetwork"
)

// MaxFeedbackRequestBytes is the encoded
// JSON wire limit for [Feedback].
const MaxFeedbackRequestBytes = 128 << 10

type Feedback struct {
	SessionID string `json:"session_id,omitempty"`
	Feedback  string `json:"feedback"`
}

type FeedbackRecord struct {
	Seq        uint64 `json:"seq"`
	ReceivedAt string `json:"received_at"`
	SessionID  string `json:"session_id,omitempty"`
	Feedback   string `json:"feedback"`
}

// PostFeedback sends f to the configured feedback endpoint.
func PostFeedback(ctx context.Context, client *http.Client, feedbackURL string, f Feedback) error {
	if feedbackURL == "" {
		return ErrReportingDisabled
	}
	payload, err := json.Marshal(f)
	if err != nil {
		return fmt.Errorf("feedback: marshal: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, reportingRequestTimeout)
	defer cancel()
	req, err := yetwork.NewRequest(ctx, http.MethodPost, feedbackURL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("feedback: request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("feedback: post: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("feedback: %w %s", ErrRemoteStatus, resp.Status)
	}
	return nil
}
