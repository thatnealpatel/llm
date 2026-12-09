package security

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

const AgentProjectPrefix = "agent/"

var (
	ErrInvalidProject = errors.New("invalid Gerrit project")
	projectLabel      = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
)

func ValidateAgentProject(project string) error {
	if !strings.HasPrefix(project, AgentProjectPrefix) {
		return fmt.Errorf("%w: expected %s<name>, got %q", ErrInvalidProject, AgentProjectPrefix, project)
	}
	return validateProject(project)
}

func ValidateEnrollmentProject(project string, noHuman bool) error {
	if !noHuman && strings.HasPrefix(project, AgentProjectPrefix) {
		return fmt.Errorf("%w: tracking %q requires -nohuman", ErrInvalidProject, project)
	}
	return validateProject(project)
}

func validateProject(project string) error {
	if project == "all-projects" || project == "all-users" {
		return fmt.Errorf("%w: %q is reserved", ErrInvalidProject, project)
	}
	for label := range strings.SplitSeq(project, "/") {
		if !projectLabel.MatchString(label) {
			return fmt.Errorf("%w: %q must contain only slash-separated lowercase DNS labels", ErrInvalidProject, project)
		}
	}
	return nil
}
