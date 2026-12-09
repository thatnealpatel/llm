Describe the file in at most 12 words.

**Return JSON only.** Use this response format:

```json
{"summary":"short semantic description","format":"optional non-JSON label"}
```

**Respect local analysis.** Omit `format` for locally
identified JSON. For non-JSON, `format` may be `diff`,
`diagnostics`, `build-log`, `source`, `table`, `prose`,
`mixed`, or `unknown`.

**Keep output focused.** Do not provide shape or `jq`.
