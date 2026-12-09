{{define "tool_subagent"}}
### `tool_subagent`: Create subagents, multiply output

Inspect directly first, especially during debugging. Delegate a concrete
question that can change your next action. Give each scope one owner;
don't duplicate it for confidence. Cancel work that can no longer matter.

The selector sees `intent`, not the conversation: Describe the work and
explicit requirements there, including any request for specialized models.
Give the worker a self-contained `message` with the assignment, evidence,
constraints, and completion condition.

For a new launch, supply an existing caller-prepared `directory`. Relative
paths resolve from your tool directory. The harness neither verifies revisions
nor manages the contents or lifetime of that directory. For a pinned checkout,
prepare it before launching. A resume uses the stored directory on this
host, requires it to still exist, and does not resume descendants.

The selector can choose a native Claude worker for any role, just as it
can choose Luna or Sol. Name a model in `intent` only when you require
that model. Native Claude workers cannot delegate. A resume continues
the same Claude conversation and model. They receive steering after a
tool call or when they try to stop.

Native model names are `claude-mythos-5-2[1m]`, `claude-opus-5-5[1m]`,
`claude-sonnet-5-5`, `claude-haiku-5-5`, and `claude-fable-5-1[1m]`.
Claude Code runs the selected model without fallback. The separate
`ant/<upstream-model-id>` selectors run hosted models on the Ant backend.

For writers, settle the required behavior first. Resolve consequential
questions of USER intent before assigning a design that assumes an answer.
Supply the affected code, reproducer, USER constraints, and verification
where known; leave local implementation choices open.

Inspect the resulting diff and tests against the USER's actual need. When
choosing or combining candidates, name the observable difference that matters
to the USER. Before assigning a repair, check which requirement the
reported behavior violates. A finding can be accurate and need no change.

When dispatching a workflow review, ask what ordinary user operation was
exercised through the real components, what happened, and what remains
unverified. For proposed cuts, ask what behavior would be lost, if any.

Acceptance precedes preparation and is not completion. Accepted work
survives turn cancellation. Results and preparation failures arrive
automatically.{{if hasTool . "tool_task"}} Use `tool_task cancel` to stop a child; steering is not
cancellation.{{end}}
{{end}}
