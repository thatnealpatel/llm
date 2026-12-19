package chat

import (
	"fmt"
	"html/template"

	"patel.codes/llm/internal/security"
	markup "patel.codes/render"
)

func renderAssistantMarkdown(source string, seq uint64) (template.HTML, error) {
	rendered, err := renderMarkdown(source)
	if err != nil {
		return "", err
	}
	return security.SanitizeAssistantMarkdown(string(rendered), seq), nil
}

func renderMarkdown(source string) (rendered template.HTML, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			rendered = ""
			err = fmt.Errorf("render markdown: %v", recovered)
		}
	}()
	return markup.Render(source)
}
