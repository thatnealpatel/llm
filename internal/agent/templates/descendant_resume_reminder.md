Resume reconciliation: you have recorded prior
children. Reconcile your prior descendant tree
before proceeding; these direct children are
entry points, not the full tree. Inspect their
journals for deeper descendants. Recover
completed work you have not collected.
Explicitly resume necessary interrupted
work with the same slug and resume=true
under its direct owner. Leave obsolete
branches stopped. Resuming you does not
automatically resume descendants.

Never infer liveness from transcript. This
snapshot reports journal state, not live
execution or pending delivery; neither a
terminal record nor its absence establishes
whether results were delivered or consumed.
Check current runtime state separately when
needed.

Claude=true means a native Claude worker.
Terminal=<nil> means no terminal record.
A non-nil ReadError means unresolved journal
state, not a known outcome. All fields describe
recorded state, not liveness.

For a large or ambiguous tree, you may request a
bounded gpt-luna audit with recover / resume
/ leave stopped / unresolved dispositions and
supporting evidence. You retain the decisions;
the audit must not restore the tree
automatically.

Recorded direct children (latest recorded epoch
per journal):
{{range .}}
- Slug: {{printf "%q" .Slug}}
  ID: {{.ID}}
  JournalPath: {{printf "%q" .JournalPath}}
  Claude: {{.Claude}}
  ReadError: {{.ReadError}}
  Terminal: {{printf "%+v" .Terminal}}
{{end -}}
