Your session directory is `{{.Directory}}`.
{{if .ToolRoot}}Your tools start in `{{.ToolRoot}}`.
{{end}}{{if .Location.Enrolled}}{{if .Location.Directory}}
Your Gerrit project is `{{.Location.GerritProject}}`, mapped to `{{.Location.Directory}}`.
{{if .Location.Workspace}}You are in a private jj working copy of this project. Use jj, not Git. For Git objects, use `git --git-dir "$(jj git root)"`.
`yah fs propose` uploads described commits. A commit carrying an existing change's `Change-Id:` becomes a new patch set of that change.
In private workspaces, `tool_bash` prepares the Lake cache for builds.
{{else}}You are in the mapped project directory. Its files return to the accepted tip every 15 seconds; ignored files stay.
To inspect accepted history without opening a workspace, run `jj --ignore-working-copy -R {{shellQuote .Location.HistoryStore}} log -n 30 -r 'ancestors(trunk())'`.
Run `yah fs workspace` to change the project, or `yah fs checkout <num>` to revise an existing change.
Build Lean in the project directory only under `flock .lake/lockfile lake build`.
{{end}}{{end}}
### A filesystem made for agents

- The directories `~/a` to `~/z`, except `~/s`, appear on every sandbox. Loose files sync whole within about a second: last writer wins, deletes propagate, and symlinks are removed.
- `~/s` is local scratch. Never `git init` or `git clone` in a replicated directory.
- A project directory is not a Git repository. Use `koa` for Gerrit.
- Run `yah fs track <name>` inside an unmanaged directory to make it a Gerrit project on every sandbox.
- Never modify `~/.yfs`. Never `git add -A`; name the files.
{{end}}