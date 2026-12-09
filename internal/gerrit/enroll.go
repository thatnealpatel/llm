package gerrit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"patel.codes/llm/internal/security"
)

var (
	ErrEnrollment     = errors.New("gerrit enrollment failed")
	ErrRepository     = errors.New("invalid Git repository state")
	ErrRemoteConflict = errors.New("conflicting gerrit remote")
	ErrRefsChanged    = errors.New("selected Git refs changed")
)

const importCleanupTimeout = 5 * time.Second

type Controller struct {
	Client      *Client
	AdminGitURL string
	AgentGitURL string
	WorkDir     string
	Output      io.Writer
	NoHuman     bool
}

func Enroll(ctx context.Context, project string, controller *Controller) error {
	if err := security.ValidateEnrollmentProject(project, controller.NoHuman); err != nil {
		return err
	}
	repo, err := inspectRepository(ctx, controller)
	if err != nil {
		return fmt.Errorf("%w: preflight: %w", ErrEnrollment, err)
	}
	if _, _, err := selectBranch(repo.refs, project); err != nil {
		return fmt.Errorf("%w: preflight source branch %q: %w", ErrEnrollment, repo.branchRef, err)
	}
	if _, err := controller.Client.verifyHuman(ctx); err != nil {
		return fmt.Errorf("%w: verify Human administrator: %w", ErrEnrollment, err)
	}
	if controller.NoHuman {
		if err := controller.Client.createProject(ctx, project, false); err != nil {
			return fmt.Errorf("%w: create project: %w", ErrEnrollment, err)
		}
	} else if err := controller.Client.EnsureProject(ctx, project); err != nil {
		return fmt.Errorf("%w: create or reuse project: %w", ErrEnrollment, err)
	}
	if err := controller.Client.SetLinearPolicy(ctx, project); err != nil {
		return fmt.Errorf("%w: apply project policy: %w", ErrEnrollment, err)
	}
	if err := controller.Client.ensureImportAccess(ctx, project); err != nil {
		return fmt.Errorf("%w: grant import access: %w", ErrEnrollment, err)
	}
	if err := repo.verify(ctx); err != nil {
		return fmt.Errorf("%w: verify pre-import repository: %w", ErrEnrollment, err)
	}
	grantErr := controller.Client.grantImportPushMerge(ctx, project)
	var pushErr error
	if grantErr == nil {
		pushErr = repo.push(ctx)
	}
	cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), importCleanupTimeout)
	revokeErr := controller.Client.revokeImportPushMerge(cleanupCtx, project)
	policyErr := controller.Client.SetLinearPolicy(cleanupCtx, project)
	cancelCleanup()
	if err := errors.Join(grantErr, pushErr, revokeErr, policyErr); err != nil {
		return fmt.Errorf("%w: grant temporary pushMerge, import refs, and restore project policy: %w", ErrEnrollment, err)
	}
	if err := repo.verify(ctx); err != nil {
		return fmt.Errorf("%w: verify post-import repository: %w", ErrEnrollment, err)
	}
	if err := controller.Client.SetHead(ctx, project, repo.branchRef); err != nil {
		return fmt.Errorf("%w: set project HEAD: %w", ErrEnrollment, err)
	}
	if err := repo.verifySmartHTTP(ctx, project); err != nil {
		return fmt.Errorf("%w: verify Agent smart HTTP: %w", ErrEnrollment, err)
	}
	if !repo.hasRemote {
		if _, err := repo.git(ctx, "remote", "add", "gerrit", repo.adminURL); err != nil {
			return fmt.Errorf("%w: configure gerrit remote: %w", ErrEnrollment, err)
		}
	}
	if controller.NoHuman {
		if err := controller.Client.enableNoHuman(ctx, project, repo.branchRef); err != nil {
			return fmt.Errorf("%w: enable -nohuman: %w", ErrEnrollment, err)
		}
		if _, err := fmt.Fprintf(controller.Output, "Enabled -nohuman for %s on %s\n", project, repo.branchRef); err != nil {
			return fmt.Errorf("%w: write result: %w", ErrEnrollment, err)
		}
	}
	if repo.tagCount != 0 {
		noun := "tags were"
		if repo.tagCount == 1 {
			noun = "tag was"
		}
		if _, err := fmt.Fprintf(controller.Output, "Warning: %d local %s not pushed\n", repo.tagCount, noun); err != nil {
			return fmt.Errorf("%w: write tag warning: %w", ErrEnrollment, err)
		}
	}
	return nil
}
