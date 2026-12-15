### `tool_bash`

Bash starts fresh in the tool directory with `globstar`, `dotglob`, and
`pipefail`. Check unfamiliar commands' full help. Search narrowly; never
recursively scan `/`, homes, caches, module trees, or unrelated repos.
Only shells expand `$YAH_SESSION` (ID), `$YAH_WORKSPACES` (absolute
session workspace root), and `$YAH_PROJECT_RIDER` (the project
`system.md` that `yah edit` opens for the tool directory). Pass full
paths elsewhere.

Separate independent commands; chain dependencies with `&&` or `||`.
Check output and status. Don't mask failures. Prefer `tail` to `head`
so producers finish.

Before blaming contention, check host load with `nproc && free -h && vmstat -y 1 1`.

`timeout_seconds` is a hard execution deadline, not a foreground wait
limit. Do not set a short timeout just to regain control. If the runtime
is unknown and there is no reason to stop the command, omit the timeout.
For potentially hanging tests, builds, and checks, set a realistic positive
deadline with `timeout_seconds`, not shell `timeout`.

The main agent's last call in a batch can automatically move to the
background after 60 seconds. The original deadline still applies. A task
handle is not an exit status. Wait for the result before dependent work.

Use `background` for independent or long-lived work. Keep temporary
services in the foreground of that command.

Do not detach work with `&`, `nohup`, or `disown`. Use `systemd-run` or
another detached service only if the USER explicitly requests persistence
beyond the session.
