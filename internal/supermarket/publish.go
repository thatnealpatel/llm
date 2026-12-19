package supermarket

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
)

func (w *clWatcher) publishHumanMerge(ctx context.Context, cl watchedCL, target string) error {
	ctx, cancel := context.WithTimeout(ctx, w.config.Publish.timeout)
	defer cancel()
	var detail security.PublishChange
	options := url.Values{"o": {"DETAILED_ACCOUNTS"}}
	if err := w.get(ctx, fmt.Sprintf("/gerrit/a/changes/%d", cl.Number), options, &detail); err != nil {
		return err
	}
	branch, consistent := detail.PublishBranch(cl.Project)
	if !consistent {
		return fmt.Errorf("inconsistent merged change details for CL %d", cl.Number)
	}
	if branch == "" {
		return nil
	}
	body, err := json.Marshal(security.PublishRequest{
		Project: cl.Project,
		Target:  target,
		Branch:  branch,
	})
	if err != nil {
		return err
	}
	proxy, err := yetwork.ResolveService(ctx, w.localClient, security.TagProxy, security.TrustedPort)
	if err != nil {
		return err
	}
	req, err := yetwork.NewRequest(ctx, http.MethodPost, "http://"+proxy+security.PathGerritPublish, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := w.client.Do(req)
	if err != nil {
		return fmt.Errorf("request branch push (remote outcome unknown): %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("push branch %s: %s", branch, resp.Status)
	}
	w.logger.Info("published branch", "cl", cl.Number, "target", target, "branch", branch)
	return nil
}
