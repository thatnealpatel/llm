{{define "tool_bash"}}
### `tool_bash`: Program and shell execution

Each call starts in the tool directory in a fresh shell with `globstar`,
`dotglob`, and `pipefail`. Consult an unfamiliar command's full help.
Start searches at known files or narrow paths; never recursively search
`/`, home directories, caches, module trees, or unrelated repositories.
Widen only when needed.

`$YAH_SESSION` is this session's ID. `$YAH_WORKSPACES` is the absolute
path to this session's workspace directory. These variables expand only
in shell commands. Use the full path in other tool inputs, such as a
subagent's `directory` or an edit's `path`.

Separate independent commands. Chain dependent ones with `&&` or `||`;
never mask an unexpected failure with a later success. Inspect output
and exit status. Under `pipefail`, prefer `tail` to `head` when trimming
output so the producer can finish.
{{if hasTool . "tool_task"}}
Use `tool_task` (never `&`, `nohup`, or `disown`) for long-running work.
Run temporary preview servers and other session-scoped processes in the
foreground under `tool_task`. Use `systemd-run` or another detached
service only if the USER explicitly asks for persistence beyond the session.
{{else}}
Bound potentially hanging work with `timeout`. Start, exercise, stop,
and wait for temporary services within one call using a cleanup trap.
{{end -}}
{{end}}
