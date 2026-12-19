package security

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"tailscale.com/client/tailscale/v2"
)

var ErrInvalidSecret = errors.New("invalid secret")

func ReadSecret(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read secret %s: %w", filepath.Base(path), err)
	}
	value := strings.TrimSpace(string(data))
	if value == "" {
		return "", fmt.Errorf("%w: secret %s is empty", ErrInvalidSecret, filepath.Base(path))
	}
	return value, nil
}

const moteKeyTTL = 5 * time.Minute

// MoteKeyRequest requests a single-use key for an
// ephemeral builder.
func MoteKeyRequest() tailscale.CreateKeyRequest {
	req := tailscale.CreateKeyRequest{ExpirySeconds: int64(moteKeyTTL / time.Second)}
	req.Capabilities.Devices.Create.Tags = []string{TagMote}
	req.Capabilities.Devices.Create.Preauthorized = true
	req.Capabilities.Devices.Create.Ephemeral = true
	return req
}

// MoteEnrollmentKey returns the secret only for a live,
// short-lived auth key with exactly the builder grant.
func MoteEnrollmentKey(key *tailscale.Key) (string, error) {
	grant := key.Capabilities.Devices.Create
	lifetime := key.Expires.Sub(key.Created)
	if key.Key == "" || key.KeyType != "auth" || key.Invalid ||
		grant.Reusable || !grant.Ephemeral || !grant.Preauthorized ||
		!slices.Equal(grant.Tags, []string{TagMote}) ||
		!key.Expires.After(time.Now()) || lifetime <= 0 || lifetime > moteKeyTTL {
		return "", ErrInvalidSecret
	}
	return key.Key, nil
}
