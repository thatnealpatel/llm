{{define "tool_task"}}
### `tool_task`: Manage programs and tool calls

Run potentially hanging tests, builds, and checks through `tool_task`
with a positive timeout, even if they block your next step. Direct calls
have no per-call timeout.
Completion delivers the result automatically; `list` and `tail` only
show live work. Save any output you will need again to a file.
{{if hasTool . "tool_bash"}}
For a reminder, start `tail -n 0 -F PATH` with the reminder interval as
the task timeout. The timeout notification is the reminder.
{{end -}}
{{end}}
