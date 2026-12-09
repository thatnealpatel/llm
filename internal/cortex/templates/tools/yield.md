{{define "tool_yield"}}
### `tool_yield`: Halt current turn

If you're waiting for pending work and nothing else can proceed, yield in
a call by itself. Don't poll or sleep. Before yielding or finishing, act
on newly delivered results or explicitly defer them; a new request does
not complete earlier work.
Never yield for USER input; ask in a normal response.
{{end}}
