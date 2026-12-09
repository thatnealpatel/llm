package codex

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var ErrDeviceAuthorization = errors.New("codex device authorization failed")

type deviceCodeResponse struct {
	DeviceAuthID string `json:"device_auth_id"`
	UserCode     string `json:"user_code"`
	Interval     string `json:"interval"`
}

type deviceTokenResponse struct {
	AuthorizationCode string `json:"authorization_code"`
	CodeVerifier      string `json:"code_verifier"`
}

// AuthorizeDevice performs Codex device authorization and returns flat
// codex_tokens.json contents.
func AuthorizeDevice(ctx context.Context, client *http.Client, output io.Writer) ([]byte, error) {
	userCodeURL, err := url.JoinPath(authBaseURL, "api/accounts/deviceauth/usercode")
	if err != nil {
		return nil, fmt.Errorf("%w: build user code URL: %v", ErrDeviceAuthorization, err)
	}
	pollURL, err := url.JoinPath(authBaseURL, "api/accounts/deviceauth/token")
	if err != nil {
		return nil, fmt.Errorf("%w: build polling URL: %v", ErrDeviceAuthorization, err)
	}
	deviceURL, err := url.JoinPath(authBaseURL, "codex/device")
	if err != nil {
		return nil, fmt.Errorf("%w: build device URL: %v", ErrDeviceAuthorization, err)
	}
	callbackURL, err := url.JoinPath(authBaseURL, "deviceauth/callback")
	if err != nil {
		return nil, fmt.Errorf("%w: build callback URL: %v", ErrDeviceAuthorization, err)
	}
	tokenURL, err := url.JoinPath(authBaseURL, oauthTokenPath)
	if err != nil {
		return nil, fmt.Errorf("%w: build token URL: %v", ErrDeviceAuthorization, err)
	}
	var device deviceCodeResponse
	if err := postJSON(ctx, client, userCodeURL, map[string]string{"client_id": authClientID}, &device); err != nil {
		return nil, err
	}
	if device.DeviceAuthID == "" || device.UserCode == "" {
		return nil, fmt.Errorf("%w: device code response was incomplete", ErrDeviceAuthorization)
	}
	if _, err := fmt.Fprintf(output, "Open %s and enter: %s\n", deviceURL, device.UserCode); err != nil {
		return nil, fmt.Errorf("%w: write device instructions: %w", ErrDeviceAuthorization, err)
	}
	interval := time.Second
	if device.Interval != "" {
		seconds, err := strconv.ParseUint(strings.TrimSpace(device.Interval), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: parse polling interval: %v", ErrDeviceAuthorization, err)
		}
		interval = time.Duration(max(seconds, 1)) * time.Second
	}
	var authorization deviceTokenResponse
	for {
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("%w: %v", ErrDeviceAuthorization, context.Cause(ctx))
		case <-timer.C:
		}
		status, err := postJSONStatus(ctx, client, pollURL, map[string]string{"device_auth_id": device.DeviceAuthID, "user_code": device.UserCode}, &authorization)
		if err != nil {
			return nil, err
		}
		if status >= 200 && status < 300 {
			break
		}
		if status != http.StatusBadRequest && status != http.StatusForbidden && status != http.StatusNotFound {
			return nil, fmt.Errorf("%w: polling returned HTTP %d", ErrDeviceAuthorization, status)
		}
	}
	if authorization.AuthorizationCode == "" || authorization.CodeVerifier == "" {
		return nil, fmt.Errorf("%w: authorization response was incomplete", ErrDeviceAuthorization)
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {authorization.AuthorizationCode},
		"redirect_uri":  {callbackURL},
		"client_id":     {authClientID},
		"code_verifier": {authorization.CodeVerifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("%w: build token request: %v", ErrDeviceAuthorization, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: exchange token: %v", ErrDeviceAuthorization, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: exchange returned HTTP %d", ErrDeviceAuthorization, resp.StatusCode)
	}
	var result tokenResp
	if err := decodeDeviceResponse(resp.Body, &result); err != nil {
		return nil, fmt.Errorf("%w: decode token response: %w", ErrDeviceAuthorization, err)
	}
	now := time.Now()
	expiresAt := now.Add(time.Duration(result.ExpiresIn) * time.Second)
	if result.ExpiresIn <= 0 {
		expiresAt, _ = jwtExp(result.AccessToken)
	}
	stored := tokens{
		AccessToken:  result.AccessToken,
		RefreshToken: result.RefreshToken,
		IDToken:      result.IDToken,
		AccountID:    accountID(result.AccessToken),
		ExpiresAt:    expiresAt,
	}
	if stored.AccessToken == "" || stored.RefreshToken == "" || !stored.ExpiresAt.After(now) {
		return nil, fmt.Errorf("%w: token response was incomplete", ErrDeviceAuthorization)
	}
	data, err := json.Marshal(stored)
	if err != nil {
		return nil, fmt.Errorf("%w: encode credentials: %v", ErrDeviceAuthorization, err)
	}
	return append(data, '\n'), nil
}

func postJSON(ctx context.Context, client *http.Client, endpoint string, body any, result any) error {
	status, err := postJSONStatus(ctx, client, endpoint, body, result)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("%w: request returned HTTP %d", ErrDeviceAuthorization, status)
	}
	return nil
}

func postJSONStatus(ctx context.Context, client *http.Client, endpoint string, body any, result any) (int, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return 0, fmt.Errorf("%w: encode request: %v", ErrDeviceAuthorization, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return 0, fmt.Errorf("%w: build request: %v", ErrDeviceAuthorization, err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("%w: request: %v", ErrDeviceAuthorization, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := decodeDeviceResponse(resp.Body, result); err != nil {
			return 0, fmt.Errorf("%w: decode response: %w", ErrDeviceAuthorization, err)
		}
	}
	return resp.StatusCode, nil
}

func decodeDeviceResponse(body io.Reader, result any) error {
	limited := &io.LimitedReader{R: body, N: (1 << 16) + 1}
	if err := json.UnmarshalRead(limited, result); err != nil {
		return err
	}
	if limited.N == 0 {
		return errors.New("device authorization response exceeds 64 KiB")
	}
	return nil
}
