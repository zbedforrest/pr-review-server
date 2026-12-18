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
	replacer := strings.NewReplacer(
		"__SPANFLAME_TITLE__", html.EscapeString(rep.Title),
		"__SPANFLAME_DATA__", string(data),
	)
	_, err = replacer.WriteString(w, htmlTemplate)
	return err
}
