package gerrit

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"slices"
)

func noHumanExpression(project, ref string) string {
	return "(label:Code-Review=MAX OR (project:" + project + " AND branch:" + ref + ")) AND -label:Code-Review=MIN"
}

func (c *Client) getJSON(ctx context.Context, path string, dst any) error {
	data, err := c.request(ctx, http.MethodGet, path, nil, http.StatusOK)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte(")]}'\n")), dst); err != nil {
		return fmt.Errorf("%w: decode response: %w", ErrOperation, err)
	}
	return nil
}

// AgentSubmit reports whether the default branch has both parts of the -nohuman
// enrollment policy. It does not evaluate arbitrary Gerrit ACLs.
func (c *Client) AgentSubmit(ctx context.Context, project string) (bool, error) {
	path := "/projects/" + url.PathEscape(project)
	var rules []submitRequirement
	if err := c.getJSON(ctx, path+"/submit_requirements", &rules); err != nil || len(rules) == 0 {
		return false, err
	}
	var ref string
	if err := c.getJSON(ctx, path+"/HEAD", &ref); err != nil {
		return false, err
	}
	if !slices.ContainsFunc(rules, func(rule submitRequirement) bool {
		return rule.Name == "Code-Review" && rule.Expression == noHumanExpression(project, ref)
	}) {
		return false, nil
	}
	access, err := c.get(ctx, path+"/access")
	if err != nil {
		return false, err
	}
	groups, _ := access["groups"].(map[string]any)
	for id, raw := range groups {
		group, _ := raw.(map[string]any)
		if group["name"] == "Agents" {
			grant, _ := accessRule(access, ref, "submit", id)
			return grant["action"] == "ALLOW", nil
		}
	}
	return false, nil
}

func (c *Client) enableNoHuman(ctx context.Context, project, ref string) error {
	path := "/projects/" + url.PathEscape(project)
	var requirements []submitRequirement
	if err := c.getJSON(ctx, path+"/submit_requirements?inherited", &requirements); err != nil {
		return err
	}
	var review submitRequirement
	for _, r := range requirements {
		if r.Name == "Code-Review" && r.Project != project {
			review = r
			break
		}
	}
	if review.Expression != "label:Code-Review=MAX AND -label:Code-Review=MIN" {
		return fmt.Errorf("expected inherited Code-Review with MAX approval and MIN veto")
	}
	review.Project = ""
	review.Expression = noHumanExpression(project, ref)

	group, err := c.get(ctx, "/groups/Agents")
	if err != nil {
		return err
	}
	id, _ := group["id"].(string)
	if id == "" {
		return fmt.Errorf("could not resolve Agents group")
	}
	// Grant first so a failed grant leaves the
	// approval requirement in place.
	add := map[string]any{"add": map[string]any{
		ref: map[string]any{"permissions": map[string]any{
			"submit": map[string]any{"rules": map[string]any{id: map[string]any{"action": "ALLOW"}}},
		}},
	}}
	if _, err := c.request(ctx, http.MethodPost, path+"/access", add, http.StatusOK); err != nil {
		return err
	}
	_, err = c.request(ctx, http.MethodPost, path+"/submit_requirements/", map[string][]submitRequirement{"create": {review}}, http.StatusOK)
	return err
}

type submitRequirement struct {
	Name          string `json:"name"`
	Project       string `json:"project_name,omitzero"`
	Description   string `json:"description,omitzero"`
	Applicability string `json:"applicability_expression,omitzero"`
	Expression    string `json:"submittability_expression"`
	Override      string `json:"override_expression,omitzero"`
	ChildOverride bool   `json:"allow_override_in_child_projects"`
}
