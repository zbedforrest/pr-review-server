package spanflame

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"pr-review-server/pkg/reviewer/payload"
)

func TestRenderSidecarHTML(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	doc := SidecarFile{
		Owner:     "acme",
		Repo:      "example",
		PRNumber:  42,
		CommitSHA: "abcdef1234567890",
		ReviewRun: &payload.ReviewRunInfo{RunID: "run-123"},
		Spans: []payload.Span{
			{ID: "run", Stage: "review_run", Start: t0, End: t0.Add(4 * time.Second), Status: "completed"},
			{ID: "agent:i1:a1", ParentID: "run", Stage: "agent", Invocation: 1, Attempt: 1, Start: t0, End: t0.Add(4 * time.Second), CostUSD: 0.05},
		},
	}
	raw, err := json.Marshal(doc)
	require.NoError(t, err)

	page, err := RenderSidecarHTML(raw, "runs/acme/example/42/abcdef1/run-123.json", "")
	require.NoError(t, err)

	html := string(page)
	assert.Contains(t, html, "<!DOCTYPE html>")
	assert.Contains(t, html, "<title>Span Flamegraph: acme/example#42 (abcdef1)</title>")
	assert.NotContains(t, html, "http://")
	assert.NotContains(t, html, "https://")

	startTag := `<script id="spanflame-data" type="application/json">`
	startIdx := strings.Index(html, startTag)
	require.Greater(t, startIdx, 0)
	rest := html[startIdx+len(startTag):]
	endIdx := strings.Index(rest, "</script>")
	require.Greater(t, endIdx, 0)

	var decoded Report
	require.NoError(t, json.Unmarshal([]byte(rest[:endIdx]), &decoded))
	require.Len(t, decoded.Groups, 1)
	assert.Equal(t, 1, decoded.Groups[0].SidecarCount)
	assert.Equal(t, "acme/example#42 (abcdef1)", decoded.Groups[0].Label)
	assert.Equal(t, "run-123", decoded.Groups[0].Reviews[0].RunID)
	assert.InDelta(t, 4.0, decoded.Groups[0].Headline.TotalSeconds, 1e-6)
}

func TestRenderSidecarHTMLNoSpansAndInvalidJSON(t *testing.T) {
	_, err := RenderSidecarHTML([]byte(`{"owner":"acme","repo":"example","pr_number":1}`), "pr1.json", "")
	require.ErrorIs(t, err, ErrNoSpans)

	_, err = RenderSidecarHTML([]byte(`{"owner":"acme","repo":"example","pr_number":1,"spans":[]}`), "pr1.json", "")
	require.ErrorIs(t, err, ErrNoSpans)

	_, err = RenderSidecarHTML([]byte(`{not json`), "pr1.json", "")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrNoSpans)
}
