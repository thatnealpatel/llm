Your session directory is `{{.SessionDir}}`.
{{- if .ToolDir}}
Your tools start in `{{.ToolDir}}`.
{{- end}}
{{- if .ProjectDir}}

Your Gerrit project is `{{.GerritProject}}`, mapped to
`{{.ProjectDir}}`.
{{- if .InWorkspace}}

You are in a private jj working copy.
Use `jj`, not `git`.
For Git objects, use `git --git-dir "$(jj git root)"`.

Match the commit message style in `jj log`.
`yah fs propose` uploads described commits. Reuse a
change's `Change-Id:` to upload a new patch set.
{{- else}}

You are in the mapped project directory. Its files
return to the accepted tip every 15 seconds. Ignored
files stay.

- Inspect accepted history from the project root with
  `yah fs log -n 30 -r 'ancestors(trunk())'`.
- Run `yah fs workspace` to change the project or
  `yah fs checkout <num>` to revise an existing change.
{{- end}}
{{- if .AgentSubmit}}

**Own your CLs on this project's default branch.**
Honor proposal-only requests and other USER limits. Otherwise,
follow project review requirements, address feedback, rebase as
needed, and upload new patch sets. Submit with
`koa gerrit submit <change>` and verify the merge. Abandon
superseded CLs with a reason.
Find this session's open CLs with
`koa gerrit search "comment:$YAH_SESSION status:open"`, not `owner:self`.
{{- end}}
{{- end}}
{{- if .YFSEnrolled}}

### A filesystem made for agents

- `~/a` to `~/z`, except `~/s`, appear on every sandbox.
  Loose files sync whole within about a second. The last
  writer wins, deletes propagate, and symlinks disappear.
- `~/s` is local scratch. Never `git init` or `git clone`
  in a replicated directory.
- A project directory is not a Git repository. Use `koa`
  for Gerrit.
- Run `yah fs track <name>` in an unmanaged directory to
  make it a Gerrit project on every sandbox.
- Never modify `~/.yfs`. Never `git add -A`. Name the files.
{{- end}}
{{- if .ShowLeanBuilds}}

### Lean builds

{{if .ProjectDir}}**Private workspaces.** Make changes here. {{end}}Run `lake build` directly.
If this project uses Mathlib and its cache is cold, run
`lake exe cache get` first.
Don't copy or link `.lake/` between checkouts.

When changing a Lean project we maintain with a `lakefile.toml`,
add any missing settings below before the first table.
Respect explicit opt-outs.

```toml
enableArtifactCache = true
restoreAllArtifacts = true
```
{{- if .ProjectDir}}

**Mapped project.** In `{{.ProjectDir}}`, build only if
`.lake/` is ignored. Otherwise YFS can delete build output
mid-build. Hold the lock for every mapped build. Run the
first command only for a cold Mathlib cache. The lockfile's
presence doesn't mean the cache is warm.

```sh
flock .lake/lockfile lake exe cache get
flock .lake/lockfile lake build
```

If `enableArtifactCache = true` and the cache is cold,
build shared targets once before dispatching parallel
workers on the same host and toolchain.
{{- end}}
{{- end}}
