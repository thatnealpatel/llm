package yfs

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"patel.codes/llm/internal/yetwork"
	"patel.codes/llm/internal/yfspath"
)

const maxFileBytes int64 = 8 << 30

func transferLimit(size int64) time.Duration {
	return 30*time.Minute + time.Duration(size>>20)*time.Second
}

type policy struct {
	Epoch    string            `json:"epoch"`
	Projects map[string]string `json:"projects"`
}

func getPolicy(ctx context.Context, client *http.Client, base string) (policy, error) {
	var p policy
	if err := metadata(ctx, client, base+"policy", &p); err != nil {
		return p, err
	}
	if p.Epoch == "" || p.Projects == nil {
		return p, ErrProtocol
	}
	return p, nil
}

func (p policy) unmanaged(name string, write bool) bool {
	mapped, _ := mappedProject(p, name)
	return mapped == "" && p.allows(name, write)
}

func (p policy) allows(name string, write bool) bool {
	return yfspath.Allows(p.Projects, name, write) || yfspath.AllowsPolicy(name)
}

type entry struct {
	Seq     int64  `json:"seq"`
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Mode    uint32 `json:"mode"`
	Deleted bool   `json:"deleted"`
}

type page struct {
	Cursor  string  `json:"cursor"`
	More    bool    `json:"more"`
	Entries []entry `json:"entries"`
}

func (e entry) validate(p policy) error {
	if !p.allows(e.Path, false) || yfspath.Root(e.Path) || e.Size < 0 || e.Size > maxFileBytes {
		return ErrProtocol
	}
	if e.Deleted && (e.Size != 0 || e.Mode != 0) || !e.Deleted && e.Mode != 0o644 && e.Mode != 0o755 {
		return ErrProtocol
	}
	return nil
}

type httpError struct{ status int }

func (e *httpError) Error() string { return fmt.Sprintf("YFS HTTP %d", e.status) }

func metadata(ctx context.Context, client *http.Client, endpoint string, value any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := request(ctx, client, http.MethodGet, endpoint, nil, 0)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return json.UnmarshalRead(resp.Body, value)
}

func request(ctx context.Context, client *http.Client, method, endpoint string, body io.Reader, size int64) (*http.Response, error) {
	req, err := yetwork.NewRequest(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = size
	if method == http.MethodPut && size == 0 {
		req.Body = http.NoBody
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, &httpError{resp.StatusCode}
	}
	return resp, nil
}

func fileURL(base, name string) string { return base + "file?path=" + url.QueryEscape(name) }

func httpStatus(err error) int {
	var status *httpError
	if errors.As(err, &status) {
		return status.status
	}
	return 0
}
