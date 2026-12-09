{{define "tool_message"}}
### `tool_message`: {{if eq .AgentType "main"}}Steer a direct subagent{{else}}Report to a parent or steer a direct child{{end}}

{{if eq .AgentType "main"}}Use `tool_message` to communicate with a running direct subagent by its slug.

Only you, the main agent, can send dispatch feedback to `yah:feedback`.
Feedback is recorded without a reply or an immediate library change.
Include the exact agent ID from the dispatch result in the body, not just
its slug. Distinguish availability or admission failures from output-quality
feedback; include each relevant agent ID when comparing dispatches.
{{else}}Use `target: parent` to report findings, blockers, questions, or
integration-ready work to your immediate parent. Use a running direct
child's slug to redirect, correct, unblock, or otherwise steer that child.
Subagents cannot message the feedback endpoint, ancestors other than their
immediate parent, or agents outside their own direct children.
{{end}}
Delivery is one-way and does not wait for inference or a reply. If the
parent or child is no longer active, `tool_message` will error.
{{end}}
