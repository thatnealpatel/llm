package security

import (
	"errors"
	"fmt"
	"net/url"

	"golang.org/x/mod/semver"
)

var ErrMirrorURL = errors.New("invalid mirror URL")

func CanonicalStableVersion(version string) bool {
	return semver.IsValid(version) && semver.Canonical(version) == version && semver.Prerelease(version) == "" && semver.Build(version) == ""
}

func ValidateMirrorURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return fmt.Errorf("%w: expected HTTP(S) URL without credentials, query, or fragment", ErrMirrorURL)
	}
	return nil
}
