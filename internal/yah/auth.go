package yah

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"patel.codes/llm/internal/llm"
	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
	"tailscale.com/client/local"
)

// Auth executes the auth subcommand.
func Auth(ctx context.Context, args []string) error {
	if len(args) != 1 || args[0] != string(llm.Codex) {
		return errors.New("auth accepts only: codex")
	}
	address, err := yetwork.ResolveService(ctx, new(local.Client), security.TagProxy, security.TrustedPort)
	if err != nil {
		return err
	}
	endpoint := (&url.URL{
		Scheme: "http",
		Host:   address,
		Path:   "/auth/codex",
	}).String()
	return AuthorizeCodexRemote(ctx, &http.Client{Timeout: 6 * time.Minute}, endpoint, os.Stdin, os.Stdout)
}

var ErrCodexAuthorization = errors.New("Codex authorization failed")

const codexAuthStatusTrailer = "X-Yah-Auth-Status"

type codexAuthStatus struct {
	CredentialsExist bool `json:"credentials_exist"`
}

func AuthorizeCodexRemote(ctx context.Context, client *http.Client, endpoint string, input io.Reader, output io.Writer) error {
	if output == nil {
		output = io.Discard
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("%w: build status request: %v", ErrCodexAuthorization, err)
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("%w: read status: %v", ErrCodexAuthorization, err)
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return fmt.Errorf("%w: status HTTP %d", ErrCodexAuthorization, response.StatusCode)
	}
	var status codexAuthStatus
	decodeErr := json.UnmarshalRead(http.MaxBytesReader(nil, response.Body, 1<<20), &status)
	closeErr := response.Body.Close()
	if decodeErr != nil {
		return fmt.Errorf("%w: decode status: %v", ErrCodexAuthorization, decodeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("%w: close status response: %v", ErrCodexAuthorization, closeErr)
	}

	name := ""
	if status.CredentialsExist {
		if input == nil {
			return fmt.Errorf("%w: additional account name input is required", ErrCodexAuthorization)
		}
		if _, err := io.WriteString(output, "Additional Codex account name: "); err != nil {
			return fmt.Errorf("%w: display account prompt: %v", ErrCodexAuthorization, err)
		}
		line, err := bufio.NewReader(io.LimitReader(input, 66)).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: read account name: %v", ErrCodexAuthorization, err)
		}
		name = strings.TrimSpace(line)
		if name == "" || len(name) > 64 {
			return fmt.Errorf("%w: additional account name must contain 1 to 64 bytes", ErrCodexAuthorization)
		}
	}

	request, err = http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewBufferString(name))
	if err != nil {
		return fmt.Errorf("%w: build authorization request: %v", ErrCodexAuthorization, err)
	}
	request.Header.Set("Content-Type", "text/plain; charset=utf-8")
	response, err = client.Do(request)
	if err != nil {
		return fmt.Errorf("%w: request: %v", ErrCodexAuthorization, err)
	}
	if response.StatusCode != http.StatusOK {
		io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
		response.Body.Close()
		return fmt.Errorf("%w: HTTP %d", ErrCodexAuthorization, response.StatusCode)
	}
	_, copyErr := io.Copy(output, response.Body)
	closeErr = response.Body.Close()
	if copyErr != nil {
		return fmt.Errorf("%w: display instructions: %v", ErrCodexAuthorization, copyErr)
	}
	if closeErr != nil {
		return fmt.Errorf("%w: close authorization response: %v", ErrCodexAuthorization, closeErr)
	}
	if response.Trailer.Get(codexAuthStatusTrailer) != "authorized" {
		return fmt.Errorf("%w: proxy did not confirm credential persistence", ErrCodexAuthorization)
	}
	return nil
}
