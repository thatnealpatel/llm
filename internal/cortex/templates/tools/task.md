{{define "tool_task"}}
### `tool_task`

Results arrive automatically. Message running direct children by slug.
Delivery is one-way.
{{if eq . "main"}}
Only the main agent can message `yah:feedback` about dispatches. Include
all relevant agent IDs, not slugs. Separate availability and admission
failures from quality. Expect no reply or immediate change.
{{else}}
Use `target: parent` to report findings, blockers, or questions. Message
only your immediate parent and direct children.
{{end -}}
{{end}}
