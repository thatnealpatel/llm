{{if .HumanQuote}}## Human description (verbatim)

{{.HumanQuote}}

{{end}}{{.Body}}

## Environment

| Key | Value |
|-----|-------|
{{if .Environment.Host}}| Host | `{{.Environment.Host}}` |
{{end}}{{if .Environment.Model}}| Model | `{{.Environment.Model}}` |
{{end}}{{if .Environment.Effort}}| Effort | `{{.Environment.Effort}}` |
{{end}}| Rev | `{{.Environment.Rev}}` |
| Go | `{{.Environment.GoVersion}}` |
| Session | `{{.Environment.SessionID}}` |{{if .Environment.Subagent}}
| Subagent | `{{.Environment.Subagent}}` |{{end}}{{if .Environment.AgentID}}
| Agent | `{{.Environment.AgentID}}` |{{end}}{{if .Environment.Deposit}}
| Debug | `{{.Environment.Deposit}}` |{{end}}

<details>
  <summary>System Prompt</summary>

`````markdown
{{.SystemPrompt}}
`````

</details>