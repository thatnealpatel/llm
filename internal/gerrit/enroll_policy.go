package gerrit

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
)

func (c *Client) enableNoHuman(ctx context.Context, project, ref string) error {
	path := "/projects/" + url.PathEscape(project)
	data, err := c.request(ctx, http.MethodGet, path+"/submit_requirements?inherited", nil, http.StatusOK)
	if err != nil {
		return err
	}
	var requirements []submitRequirement
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte(")]}'\n")), &requirements); err != nil {
		return fmt.Errorf("%w: decode submit requirements: %w", ErrOperation, err)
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
	review.Expression = "(label:Code-Review=MAX OR (project:" + project + " AND branch:" + ref + ")) AND -label:Code-Review=MIN"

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
