{{define "tool_search"}}
### `tool_search`: Search the internet

Prefer `context` for background research; it returns excerpts via Brave.
Use `web` to find a primary source by title or a distinctive phrase.
Set `freshness` when the question calls for results from a specific period.
{{- if hasTool . "tool_fetch"}}
Fetch the canonical source to confirm.
{{- end}}
{{end}}
