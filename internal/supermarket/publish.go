package supermarket

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"patel.codes/llm/internal/security"
	"patel.codes/llm/internal/yetwork"
)

func (w *clWatcher) publishHumanMerge(ctx context.Context, cl watchedCL, target string) error {
	ctx, cancel := context.WithTimeout(ctx, w.config.Publish.timeout)
	defer cancel()
	var detail struct {
		Project    string `json:"project"`
		Status     string `json:"status"`
		FullBranch string `json:"full_branch"`
		Submitter  struct {
			Username string `json:"username"`
		} `json:"submitter"`
	}
	options := url.Values{"o": {"DETAILED_ACCOUNTS"}}
	if err := w.get(ctx, fmt.Sprintf("/gerrit/a/changes/%d", cl.Number), options, &detail); err != nil {
		return err
	}
	if detail.Submitter.Username != gerritHuman {
		return nil
	}
	branch, head := strings.CutPrefix(detail.FullBranch, "refs/heads/")
	if detail.Project != cl.Project || detail.Status != "MERGED" || !head || branch == "" {
		return fmt.Errorf("inconsistent merged change details for CL %d", cl.Number)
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
