package templates

import (
	"bytes"
	"embed"
	"fmt"
	"html/template"

	markup "patel.codes/render"
)

var (
	//go:embed *.tmpl
	webFS embed.FS

	templates = template.Must(template.New("").Funcs(template.FuncMap{
		"stylesheet": markup.Stylesheet,
	}).ParseFS(webFS, "*.tmpl"))
)

func Render(name string, view any) ([]byte, error) {
	var body bytes.Buffer
	if err := templates.ExecuteTemplate(&body, name, view); err != nil {
		return nil, fmt.Errorf("render %s: %w", name, err)
	}
	return bytes.ToValidUTF8(body.Bytes(), []byte("\uFFFD")), nil
}
