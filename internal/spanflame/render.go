package spanflame

import (
	"bytes"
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

func RenderSidecarHTML(body []byte, name, title string) ([]byte, error) {
	rep, err := BuildReportFromSidecar(body, name, title)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := RenderHTML(&buf, rep); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
