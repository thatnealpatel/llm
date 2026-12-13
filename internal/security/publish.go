package security

import (
	"errors"
	"regexp"
	"strings"
)

const PathGerritPublish = "/gerrit/publish"

var (
	ErrInvalidPublishTarget = errors.New("invalid GitHub publish target")
	publishTargetPattern    = regexp.MustCompile(`^github\.com/[A-Za-z0-9](?:[A-Za-z0-9-]*[A-Za-z0-9])?/[A-Za-z0-9_.-]+$`)
)

type PublishRequest struct {
	Project string `json:"project"`
	Target  string `json:"target"`
	Branch  string `json:"branch"`
}

func (r *PublishRequest) Validate() error {
	if err := ValidateEnrollmentProject(r.Project, true); err != nil {
		return err
	}
	return ValidatePublishTarget(r.Target)
}

// ValidatePublishTarget accepts a canonical
// github.com/owner/repo slug, not a URL or a
// clone path with a .git suffix.
func ValidatePublishTarget(target string) error {
	if !publishTargetPattern.MatchString(target) {
		return ErrInvalidPublishTarget
	}
	repo := target[strings.LastIndexByte(target, '/')+1:]
	if repo == "." || repo == ".." || strings.HasSuffix(strings.ToLower(repo), ".git") {
		return ErrInvalidPublishTarget
	}
	return nil
}
