package llm

import (
	"html"
	"strings"
)

func escapeYahBody(text string) string {
	return strings.NewReplacer(
		"&", "&amp;",
		"<yah", "&lt;yah",
		"</yah", "&lt;/yah",
	).Replace(text)
}

func YahHarness(text string) string {
	return `<yah type="harness">` + escapeYahBody(text) + `</yah>`
}

func YahExternal(source, text string) string {
	return `<yah type="external" source="` + html.EscapeString(source) + `">` + escapeYahBody(text) + `</yah>`
}

func YahReasoning(model, text string) string {
	return `<yah type="reasoning" model="` + html.EscapeString(model) + `">` + escapeYahBody(text) + `</yah>`
}

func YahCompaction(model, text string) string {
	return `<yah type="compaction" model="` + html.EscapeString(model) + `">` + escapeYahBody(text) + `</yah>`
}
