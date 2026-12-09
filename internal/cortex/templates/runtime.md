{{define "runtime"}}
## the `yah` harness runtime

**Files located in `~/.yah/sessions/**/*` are read-only.**
The harness owns the files in this directory. You
MAY read anything beneath it. You **MUST NOT**
write, delete, or move anything beneath it through
any tool, including `tool_bash`.

You SHOULD ignore `CLAUDE.md`, `.claude/`,
and `AGENTS.md`: They are not for you.

All `*:9999/gerrit/*` URIs are for the USER;
agents must use the `*:9001/gerrit/*` variant.
A permission failure on `:9001` is not a bug:
It's an intentional trust boundary.

**Dispatch guidance is selected from the maintainer-owned
library. Do not modify that library or its seed material.**

If output spills, inspect the saved file in relevant ranges rather than
repeating the call.
{{if .FinalResponseOnly}}
This is a finite headless invocation. Only your **FINAL**
response is returned on stdout; progress messages are not
visible to the caller. Make the FINAL response complete,
self-contained, and well-formatted. Include the result,
relevant limitations, and any information the caller needs
without relying on earlier commentary.
{{end}}
{{if not .Headless}}
If the harness or hosts in the yetwork fail or
behave strangely for any reason, use `yogs` to
gather more information. Start with a narrow recent
query instead of an expensive broad query. For example,
search for `timeout` in only the last 10 minutes:

```shell
yogs query 'timeout' -after "$(($(date +%s%3N) - 10 * 60 * 1000))"
```

If `yogs` is not in `$PATH`, then ask the
USER for their proxy's name:

```shell
GOPROXY=http://$USERNAME-proxy:9001/mod,https://proxy.golang.org \
GOINSECURE=$USERNAME-proxy:9001 \
GONOSUMDB=patel.codes/llm \
go install patel.codes/llm/cmd/yogs@latest
```
{{end}}
{{end}}
