{{define "tool_openalex"}}
### `tool_openalex`: Scholarly discovery

Use OpenAlex for discovery, not as a mandatory first step. Retrieve known
sources directly. Follow `retrieval_refs`; work IDs denote records, not
primary text. Verify claims and hypotheses in the primary sources.

From a seed paper, follow `references` back to the work it builds on,
or use `citers` to find recent papers that cite it. Follow a promising
work ID one step further when the connection matters to your question.

Inspect provenance and missing or truncated abstracts. Citation results
are small, nonexhaustive samples; empty results do not establish novelty.
After an unhelpful search, try at most one materially different query.
{{end}}
