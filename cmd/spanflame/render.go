package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"strings"
)

//go:embed template.html
var htmlTemplate string

func RenderHTML(w io.Writer, rep Report) error {
	// json.Marshal escapes <, >, and & by default, preventing </script> injection.
	data, err := json.Marshal(rep)
	if err != nil {
		return fmt.Errorf("marshal report: %w", err)
	}
	page := strings.Replace(htmlTemplate, "__SPANFLAME_TITLE__", html.EscapeString(rep.Title), 1)
	page = strings.Replace(page, "__SPANFLAME_DATA__", string(data), 1)
	_, err = io.WriteString(w, page)
	return err
}
