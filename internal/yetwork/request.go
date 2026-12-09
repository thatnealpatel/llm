package yetwork

import (
	"context"
	"io"
	"net/http"
)

const UserAgent = "Yah/0.0.0 (+https://patel.codes; bots@patel.codes)"

func NewRequest(ctx context.Context, method, url string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", UserAgent)
	return req, nil
}

// RejectRedirect returns the redirect response without
// following its location.
func RejectRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}
