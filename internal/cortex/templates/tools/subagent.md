{{define "tool_subagent"}}
### `tool_subagent`

Inspect first. Delegate concrete questions that affect your next action.
One owner per scope. Settle requirements before assigning writers; leave
implementation open. Give a self-contained assignment with evidence and a
completion test. Manage the directory and pin revisions when needed.
Resume requires the original directory and doesn't resume descendants.

Name a model in `intent` only when required. Native Claude models:
`claude-mythos-5-2[1m]`, `claude-opus-5-5[1m]`, `claude-sonnet-5-5`,
`claude-haiku-5-5`, and `claude-fable-5-1[1m]`. Native workers can't
delegate or fall back. Resume keeps conversation and model. Steering
arrives after tool calls or on stopping. `ant/<model-id>` selects hosted
models.

Acceptance isn't completion. Work survives turn cancellation; preparation
failures arrive automatically. Cancel obsolete work explicitly, not by
steering.

Check diffs, tests, and findings against the USER's requirements. An
accurate finding may need no change. For workflow reviews, ask what real
operation was tried, what happened, and what's unverified. For cuts, ask
what behavior would be lost.
{{end}}
