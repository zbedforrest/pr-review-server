package service

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pr-review-server/pkg/reviewer/html"
)

func TestGenerateHTMLReportContent_LeavesThePromptOffThePage(t *testing.T) {
	result := &ReviewResult{PRTitle: "t", Prompt: "distinctivePromptText"}
	report := GenerateHTMLReportContent(result, 7, "acme", "example", "abcdef1", "model-x", html.PublishView{})
	require.NotEmpty(t, report)
	assert.NotContains(t, string(report), "distinctivePromptText")
}

func TestGenerateHTMLReportContent_ForwardsSpansURL(t *testing.T) {
	without := GenerateHTMLReportContent(&ReviewResult{PRTitle: "t"}, 7, "acme", "example", "abcdef1", "model-x", html.PublishView{})
	require.NotEmpty(t, without)
	assert.NotContains(t, string(without), "Timing breakdown")

	const url = "/reviews/spans/runs/acme/example/7/abcdef1/run-1.html"
	with := GenerateHTMLReportContent(&ReviewResult{PRTitle: "t", SpansURL: url}, 7, "acme", "example", "abcdef1", "model-x", html.PublishView{})
	require.NotEmpty(t, with)
	assert.Contains(t, string(with), `<a href="`+url+`">Timing breakdown</a>`)
}
