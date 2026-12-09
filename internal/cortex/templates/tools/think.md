{{define "tool_think" -}}
### `tool_think`: Independent advice and reasoning

Use `tool_think` before choosing between plausible approaches when the
answer will change your next edit or assignment. You don't need to be
stuck. If a source read or test can settle the question, do that instead.
If the choice depends on what the user wants, ask the user.

Ask one focused question. The advisor has no tools or conversation
history. For a design choice, give it the facts, what must stay true,
and a case where one approach fails. Ask for a recommendation, its
strongest counterexample, and what to verify. For a hard reasoning step,
ask for a competing explanation or a proof. Check decisive claims locally.
{{if hasTool . "tool_task"}}Invoke directly, not through `tool_task`.{{end -}}
{{end}}
